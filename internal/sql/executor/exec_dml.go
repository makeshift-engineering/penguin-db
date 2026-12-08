package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/makeshift-engineering/penguin-db/internal/sql/diagnostic"

	"github.com/makeshift-engineering/penguin-db/internal/bridge/catalog"
	"github.com/makeshift-engineering/penguin-db/internal/bridge/codec"
	"github.com/makeshift-engineering/penguin-db/internal/bridge/encoding"
	"github.com/makeshift-engineering/penguin-db/internal/bridge/kv"
	"github.com/makeshift-engineering/penguin-db/internal/sql/ast"
	"github.com/makeshift-engineering/penguin-db/internal/sql/planner"
)

type kvPair struct {
	key   []byte
	value []byte
}

// execInsert executes an INSERT plan by delegating to INSERT ... VALUES or INSERT ... SELECT handlers.
func (e *Executor) execInsert(ctx context.Context, plan *planner.InsertPlan) (*Result, error) {
	e.insertMu.Lock()
	defer e.insertMu.Unlock()

	mu := e.tableLock(plan.Database, plan.Table)
	mu.Lock()
	defer mu.Unlock()

	if plan.Source != nil {
		return e.execInsertSelect(ctx, plan)
	}
	return e.execInsertValues(ctx, plan)
}

// execInsertValues handles INSERT INTO ... VALUES.
func (e *Executor) execInsertValues(ctx context.Context, plan *planner.InsertPlan) (*Result, error) {
	schema := plan.Schema
	activeColumns := schema.ActiveColumns()

	pkTypes, err := e.catalog.PKColumnTypes(plan.Database, plan.Table)
	if err != nil {
		return nil, wrapOp(err, "getting PK types")
	}

	// Handle snowflake ID sequence if needed.
	var nextSeq uint64
	if schema.HasSnowflakeID {
		e.sequenceMu.Lock()
		defer e.sequenceMu.Unlock()
		nextSeq, err = e.readSequence(ctx, plan.Database, plan.Table)
		if err != nil {
			return nil, err
		}
	}

	var ops []kv.Op
	seenKeys := make(map[string]struct{}, len(plan.Rows))

	for _, rowExprs := range plan.Rows {
		exprValues := make([]any, len(rowExprs))
		for i, expr := range rowExprs {
			v, err := evalExpr(expr, row{})
			if err != nil {
				return nil, wrapOp(err, "evaluating INSERT value")
			}
			exprValues[i] = v
		}

		op, err := e.prepareInsertOp(ctx, plan.Database, plan.Table, schema, activeColumns, pkTypes, exprValues, plan.Columns, rowExprs, &nextSeq, seenKeys)
		if err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}

	// Update sequence counter if we used snowflake IDs.
	if schema.HasSnowflakeID {
		seqKey, err := encoding.EncodeCatalogSeqKey(plan.Database, plan.Table)
		if err != nil {
			return nil, wrapOp(err, "encoding seq key")
		}
		ops = append(ops, kv.Op{Type: kv.OpPut, Key: seqKey, Value: encodeSequenceValue(nextSeq)})
	}

	if err := e.kv.WriteBatch(ctx, ops); err != nil {
		return nil, wrapOp(err, "writing INSERT")
	}

	return &Result{
		Type:         ResultDML,
		RowsAffected: int64(len(plan.Rows)),
	}, nil
}

// execInsertSelect handles INSERT INTO ... SELECT.
func (e *Executor) execInsertSelect(ctx context.Context, plan *planner.InsertPlan) (*Result, error) {
	queryResult, err := e.execQuery(ctx, plan.Source)
	if err != nil {
		return nil, wrapOp(err, "executing INSERT ... SELECT source")
	}

	schema := plan.Schema
	activeColumns := schema.ActiveColumns()

	pkTypes, err := e.catalog.PKColumnTypes(plan.Database, plan.Table)
	if err != nil {
		return nil, wrapOp(err, "getting PK types")
	}

	var nextSeq uint64
	if schema.HasSnowflakeID {
		e.sequenceMu.Lock()
		defer e.sequenceMu.Unlock()
		nextSeq, err = e.readSequence(ctx, plan.Database, plan.Table)
		if err != nil {
			return nil, err
		}
	}

	var ops []kv.Op
	seenKeys := make(map[string]struct{}, len(queryResult.Rows))

	for _, srcRow := range queryResult.Rows {
		if len(srcRow) != len(plan.Columns) {
			return nil, fmt.Errorf("%w: SELECT produces %d columns, INSERT expects %d",
				ErrColumnCountMismatch, len(srcRow), len(plan.Columns))
		}

		op, err := e.prepareInsertOp(ctx, plan.Database, plan.Table, schema, activeColumns, pkTypes, srcRow, plan.Columns, nil, &nextSeq, seenKeys)
		if err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}

	if schema.HasSnowflakeID {
		seqKey, err := encoding.EncodeCatalogSeqKey(plan.Database, plan.Table)
		if err != nil {
			return nil, wrapOp(err, "encoding seq key")
		}
		ops = append(ops, kv.Op{Type: kv.OpPut, Key: seqKey, Value: encodeSequenceValue(nextSeq)})
	}

	if err := e.kv.WriteBatch(ctx, ops); err != nil {
		return nil, wrapOp(err, "writing INSERT ... SELECT")
	}

	return &Result{
		Type:         ResultDML,
		RowsAffected: int64(len(queryResult.Rows)),
	}, nil
}

// execUpdate executes an UPDATE plan against target table rows.
func (e *Executor) execUpdate(ctx context.Context, plan *planner.UpdatePlan) (*Result, error) {
	mu := e.tableLock(plan.Database, plan.Table)
	mu.Lock()
	defer mu.Unlock()

	schema := plan.Schema
	activeColumns := schema.ActiveColumns()

	prefix, err := encoding.EncodeScanPrefix(plan.Database, plan.Table)
	if err != nil {
		return nil, wrapOp(err, "encoding scan prefix")
	}

	pkTypes, err := e.catalog.PKColumnTypes(plan.Database, plan.Table)
	if err != nil {
		return nil, wrapOp(err, "getting PK types")
	}

	activeCount := catalog.CountActiveColumns(schema)
	indexMap := catalog.BuildColumnIndexMap(len(schema.Columns), schema)

	allPairs, err := e.scanTableKVPairs(ctx, prefix)
	if err != nil {
		return nil, wrapOp(err, "scanning for UPDATE")
	}

	type updateCandidate struct {
		oldKey []byte
		newKey []byte
		value  []byte
	}
	existingKeys := make(map[string]struct{}, len(allPairs))
	for _, pair := range allPairs {
		existingKeys[string(pair.key)] = struct{}{}
	}
	candidates := make([]updateCandidate, 0, len(allPairs))
	var affected int64

	for _, pair := range allPairs {
		encoded, err := codec.Decode(pair.value)
		if err != nil {
			return nil, wrapOp(err, "decoding row")
		}

		vals, err := decodeRowToAny(encoded, activeCount, indexMap)
		if err != nil {
			return nil, wrapOp(err, "converting row")
		}

		r := row{values: vals}

		if plan.Where != nil {
			match, err := evalCond(plan.Where, r)
			if err != nil {
				return nil, err
			}
			if !match {
				continue
			}
		}

		newVals := make([]any, len(vals))
		copy(newVals, vals)
		for _, assign := range plan.Assignments {
			v, err := evalExpr(assign.Value, r)
			if err != nil {
				return nil, withSpan(wrapOp(err, "evaluating SET value"), assign.Value.Span())
			}

			col := assign.Column
			if err := validateColumnValue(col.Name, col.Type, col.VarcharLen, col.Nullable, v); err != nil {
				return nil, withSpan(err, assign.Value.Span())
			}
			newVals[col.Index] = v
		}

		colValues := make([]codec.ColumnValue, len(activeColumns))
		for i, col := range activeColumns {
			cv, err := anyToColumnValue(newVals[i], col.Type)
			if err != nil {
				return nil, wrapColumn(err, "converting updated value for column %q", col.Name)
			}
			colValues[i] = cv
		}

		codecRow := &codec.Row{Values: colValues}
		newEncoded, err := codec.Encode(codecRow)
		if err != nil {
			return nil, wrapOp(err, "encoding updated row")
		}

		newKey := pair.key
		if !schema.HasSnowflakeID {
			newKey, err = e.buildRowKey(plan.Database, plan.Table, colValues, schema, activeColumns, pkTypes)
			if err != nil {
				return nil, err
			}
		}

		candidates = append(candidates, updateCandidate{oldKey: pair.key, newKey: newKey, value: newEncoded})
		affected++
	}

	deletedKeys := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		if !bytes.Equal(candidate.oldKey, candidate.newKey) {
			deletedKeys[string(candidate.oldKey)] = struct{}{}
		}
	}

	var pkSpan diagnostic.Span
	for _, assign := range plan.Assignments {
		for _, pkName := range schema.PrimaryKey {
			if strings.EqualFold(assign.Column.Name, pkName) {
				pkSpan = assign.Value.Span()
				break
			}
		}
		if pkSpan.Start.Line > 0 {
			break
		}
	}

	seenNewKeys := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		newKeyString := string(candidate.newKey)
		if _, exists := seenNewKeys[newKeyString]; exists {
			return nil, withSpan(fmt.Errorf("%w: UPDATE produces duplicate primary key in %q.%q", ErrDuplicateKey, plan.Database, plan.Table), pkSpan)
		}
		seenNewKeys[newKeyString] = struct{}{}
		if _, exists := existingKeys[newKeyString]; exists && !bytes.Equal(candidate.oldKey, candidate.newKey) {
			if _, deleted := deletedKeys[newKeyString]; !deleted {
				return nil, withSpan(fmt.Errorf("%w: UPDATE target key already exists in %q.%q", ErrDuplicateKey, plan.Database, plan.Table), pkSpan)
			}
		}
	}

	var ops []kv.Op
	for _, candidate := range candidates {
		if !bytes.Equal(candidate.newKey, candidate.oldKey) {
			ops = append(ops, kv.Op{Type: kv.OpDelete, Key: candidate.oldKey})
		}
	}
	for _, candidate := range candidates {
		ops = append(ops, kv.Op{Type: kv.OpPut, Key: candidate.newKey, Value: candidate.value})
	}

	if len(ops) > 0 {
		if err := e.kv.WriteBatch(ctx, ops); err != nil {
			return nil, wrapOp(err, "writing UPDATE")
		}
	}

	return &Result{
		Type:         ResultDML,
		RowsAffected: affected,
	}, nil
}

// execDelete executes a DELETE plan by deleting matching table rows.
func (e *Executor) execDelete(ctx context.Context, plan *planner.DeletePlan) (*Result, error) {
	mu := e.tableLock(plan.Database, plan.Table)
	mu.Lock()
	defer mu.Unlock()

	if _, err := e.catalog.GetTable(plan.Database, plan.Table); err != nil {
		return nil, wrapOp(err, "")
	}

	schema := plan.Schema
	prefix, err := encoding.EncodeScanPrefix(plan.Database, plan.Table)
	if err != nil {
		return nil, wrapOp(err, "encoding scan prefix")
	}

	activeCount := catalog.CountActiveColumns(schema)
	indexMap := catalog.BuildColumnIndexMap(len(schema.Columns), schema)

	candidates, err := e.scanTableKVPairs(ctx, prefix)
	if err != nil {
		return nil, wrapOp(err, "scanning for DELETE")
	}

	var ops []kv.Op
	var affected int64

	for _, c := range candidates {
		if plan.Where != nil {
			encoded, err := codec.Decode(c.value)
			if err != nil {
				return nil, wrapOp(err, "decoding row")
			}
			vals, err := decodeRowToAny(encoded, activeCount, indexMap)
			if err != nil {
				return nil, wrapOp(err, "converting row")
			}
			match, err := evalCond(plan.Where, row{values: vals})
			if err != nil {
				return nil, err
			}
			if !match {
				continue
			}
		}
		ops = append(ops, kv.Op{Type: kv.OpDelete, Key: c.key})
		affected++
	}

	if len(ops) > 0 {
		if err := e.kv.WriteBatch(ctx, ops); err != nil {
			return nil, wrapOp(err, "writing DELETE")
		}
	}

	return &Result{
		Type:         ResultDML,
		RowsAffected: affected,
	}, nil
}

// validateColumnValue checks NOT NULL and VARCHAR max length constraints for a column.
func validateColumnValue(name string, typ ast.DataTypeKind, varcharLen *int, nullable bool, val any) error {
	if val == nil && !nullable {
		return fmt.Errorf("%w: column %q", ErrNotNullViolation, name)
	}
	if typ == ast.TypeVarchar && varcharLen != nil && val != nil {
		if s, ok := val.(string); ok && utf8.RuneCountInString(s) > *varcharLen {
			return fmt.Errorf("%w: column %q (max %d, got %d)",
				ErrVarcharTooLong, name, *varcharLen, utf8.RuneCountInString(s))
		}
	}
	return nil
}

// scanTableKVPairs performs a prefix scan over KV storage and returns copied key-value pairs.
func (e *Executor) scanTableKVPairs(ctx context.Context, prefix []byte) ([]kvPair, error) {
	iter, err := e.kv.Scan(ctx, prefix)
	if err != nil {
		return nil, err
	}
	defer iter.Close()

	var pairs []kvPair
	for iter.Valid() {
		key, value := iter.Next()
		if key == nil || value == nil {
			continue
		}
		keyCopy := make([]byte, len(key))
		copy(keyCopy, key)
		valueCopy := make([]byte, len(value))
		copy(valueCopy, value)
		pairs = append(pairs, kvPair{key: keyCopy, value: valueCopy})
	}
	if err := iter.Err(); err != nil {
		return nil, err
	}
	return pairs, nil
}

// buildRowKey extracts primary key column values and encodes the storage row key db.table.pkBytes.
func (e *Executor) buildRowKey(db, table string, colValues []codec.ColumnValue, schema *catalog.TableMeta, activeColumns []catalog.ColumnMeta, pkTypes []ast.DataTypeKind) ([]byte, error) {
	pkVals, err := e.extractPKValues(colValues, schema, activeColumns)
	if err != nil {
		return nil, err
	}
	pkBytes, err := encoding.EncodePK(pkTypes, pkVals)
	if err != nil {
		return nil, wrapOp(err, "encoding PK")
	}
	rowKey, err := encoding.EncodeRowKey(db, table, pkBytes)
	if err != nil {
		return nil, wrapOp(err, "encoding row key")
	}
	return rowKey, nil
}

// prepareInsertOp validates column values, encodes a row, checks for duplicate primary keys, and returns a put Op.
func (e *Executor) prepareInsertOp(ctx context.Context, db, table string, schema *catalog.TableMeta, activeColumns []catalog.ColumnMeta, pkTypes []ast.DataTypeKind, rowValues []any, targetCols []planner.ResolvedColumn, rowExprs []planner.ResolvedExpr, nextSeq *uint64, seenKeys map[string]struct{}) (kv.Op, error) {
	colValues := make([]codec.ColumnValue, len(activeColumns))

	for i, col := range targetCols {
		val := rowValues[i]
		var exprSpan diagnostic.Span
		if i < len(rowExprs) && rowExprs[i] != nil {
			exprSpan = rowExprs[i].Span()
		}
		if err := validateColumnValue(col.Name, col.Type, col.VarcharLen, col.Nullable, val); err != nil {
			return kv.Op{}, withSpan(err, exprSpan)
		}
		cv, err := anyToColumnValue(val, col.Type)
		if err != nil {
			return kv.Op{}, withSpan(wrapColumn(err, "converting value for column %q", col.Name), exprSpan)
		}
		colValues[col.Index] = cv
	}

	var snowflakeID int64
	if schema.HasSnowflakeID {
		*nextSeq++
		snowflakeID = int64(*nextSeq)
		// A schema may carry the sequence as its own BIGINT "id" primary key
		// column. The planner only sets HasSnowflakeID when no column is a
		// primary key, so a user column named id is never filled here.
		if len(activeColumns) > 0 && activeColumns[0].PrimaryKey && activeColumns[0].Name == "id" && activeColumns[0].Type == ast.TypeBigInt && colValues[0].Type == 0 && colValues[0].Raw == nil && !colValues[0].IsNull {
			colValues[0] = codec.BigIntValue(snowflakeID)
		}
	}

	for i := range colValues {
		if colValues[i].Type == 0 && colValues[i].Raw == nil && !colValues[i].IsNull {
			if activeColumns[i].DefaultValue != nil {
				val, err := parseDefaultValue(*activeColumns[i].DefaultValue, activeColumns[i].Type)
				if err != nil {
					return kv.Op{}, wrapOp(err, "parsing default value for column %q", activeColumns[i].Name)
				}
				cv, err := anyToColumnValue(val, activeColumns[i].Type)
				if err != nil {
					return kv.Op{}, wrapOp(err, "converting default value for column %q", activeColumns[i].Name)
				}
				colValues[i] = cv
			} else {
				colValues[i] = codec.NullValue(activeColumns[i].Type)
			}
		}
		value, err := columnValueToAny(colValues[i])
		if err != nil {
			return kv.Op{}, wrapOp(err, "reading column %q", activeColumns[i].Name)
		}
		if err := validateColumnValue(activeColumns[i].Name, activeColumns[i].Type, activeColumns[i].VarcharLen, !activeColumns[i].NotNull, value); err != nil {
			return kv.Op{}, err
		}
	}

	codecRow := &codec.Row{Values: colValues}
	encoded, err := codec.Encode(codecRow)
	if err != nil {
		return kv.Op{}, wrapOp(err, "encoding row")
	}

	var rowKey []byte
	if schema.HasSnowflakeID {
		pkBytes, err := encoding.EncodePK([]ast.DataTypeKind{ast.TypeBigInt}, []any{snowflakeID})
		if err != nil {
			return kv.Op{}, wrapOp(err, "encoding PK")
		}
		rowKey, err = encoding.EncodeRowKey(db, table, pkBytes)
		if err != nil {
			return kv.Op{}, wrapOp(err, "encoding row key")
		}
	} else {
		rowKey, err = e.buildRowKey(db, table, colValues, schema, activeColumns, pkTypes)
		if err != nil {
			return kv.Op{}, err
		}
	}

	_, err = e.kv.Get(ctx, rowKey)
	if err == nil {
		dupErr := fmt.Errorf("%w: key already exists in %q.%q", ErrDuplicateKey, db, table)
		return kv.Op{}, withSpan(dupErr, findPKSpan(targetCols, schema.PrimaryKey, rowExprs))
	}
	if _, exists := seenKeys[string(rowKey)]; exists {
		dupMultiErr := fmt.Errorf("%w: key appears more than once in %q.%q", ErrDuplicateKey, db, table)
		return kv.Op{}, withSpan(dupMultiErr, findPKSpan(targetCols, schema.PrimaryKey, rowExprs))
	}
	seenKeys[string(rowKey)] = struct{}{}
	if !errors.Is(err, kv.ErrKeyNotFound) {
		return kv.Op{}, wrapOp(err, "checking PK existence")
	}

	return kv.Op{Type: kv.OpPut, Key: rowKey, Value: encoded}, nil
}

// findPKSpan returns the source span of the first primary key expression in
// rowExprs, or a zero span if unavailable (e.g. INSERT ... SELECT).
func findPKSpan(targetCols []planner.ResolvedColumn, pkCols []string, rowExprs []planner.ResolvedExpr) diagnostic.Span {
	for i, col := range targetCols {
		for _, pkName := range pkCols {
			if strings.EqualFold(col.Name, pkName) && i < len(rowExprs) && rowExprs[i] != nil {
				if sp := rowExprs[i].Span(); sp.Start.Line > 0 {
					return sp
				}
			}
		}
	}
	return diagnostic.Span{}
}

// extractPKValues extracts primary key column values from a row's codec.ColumnValue slice.
func (e *Executor) extractPKValues(colValues []codec.ColumnValue, schema *catalog.TableMeta, activeColumns []catalog.ColumnMeta) ([]any, error) {
	pkColNames := schema.PrimaryKey
	if schema.HasSnowflakeID {
		pkColNames = []string{"id"}
	}

	pkVals := make([]any, len(pkColNames))
	for i, pkName := range pkColNames {
		// Find the active column index for this PK column.
		found := false
		for j, col := range activeColumns {
			if col.Name != pkName {
				continue
			}
			v, err := columnValueToAny(colValues[j])
			if err != nil {
				return nil, wrapOp(err, "reading PK column %q", pkName)
			}
			if v == nil {
				return nil, fmt.Errorf("%w: column %q", ErrNullPrimaryKey, pkName)
			}
			pkv, err := anyToPKValue(v, col.Type)
			if err != nil {
				return nil, err
			}
			pkVals[i] = pkv
			found = true
			break
		}
		if !found {
			return nil, fmt.Errorf("executor: PK column %q not found in active columns", pkName)
		}
	}
	return pkVals, nil
}

// readSequence reads the current sequence counter value for a table.
func (e *Executor) readSequence(ctx context.Context, db, table string) (uint64, error) {
	seqKey, err := encoding.EncodeCatalogSeqKey(db, table)
	if err != nil {
		return 0, wrapOp(err, "encoding seq key")
	}
	seqBytes, err := e.kv.Get(ctx, seqKey)
	if errors.Is(err, kv.ErrKeyNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, wrapOp(err, "reading seq counter")
	}
	return decodeSequenceValue(seqBytes)
}

// parseDefaultValue parses the string representation of a column default value into its typed Go value.
func parseDefaultValue(raw string, typ ast.DataTypeKind) (any, error) {
	switch typ {
	case ast.TypeInt:
		v, err := strconv.ParseInt(raw, 10, 32)
		if err != nil {
			return nil, err
		}
		return int32(v), nil
	case ast.TypeBigInt:
		return strconv.ParseInt(raw, 10, 64)
	case ast.TypeFloat:
		v, err := strconv.ParseFloat(raw, 32)
		if err != nil {
			return nil, err
		}
		return float32(v), nil
	case ast.TypeDouble:
		return strconv.ParseFloat(raw, 64)
	case ast.TypeDecimal:
		return decimalValue(raw), nil
	case ast.TypeVarchar, ast.TypeText:
		return raw, nil
	case ast.TypeBoolean:
		return strconv.ParseBool(raw)
	case ast.TypeTimestamp:
		return planner.ParseTimestamp(raw)
	default:
		return nil, fmt.Errorf("unsupported default value type %d", typ)
	}
}
