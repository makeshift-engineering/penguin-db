package executor

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/makeshift-engineering/penguin-db/internal/bridge/catalog"
	"github.com/makeshift-engineering/penguin-db/internal/bridge/encoding"
	"github.com/makeshift-engineering/penguin-db/internal/bridge/kv"
	"github.com/makeshift-engineering/penguin-db/internal/sql/ast"
	"github.com/makeshift-engineering/penguin-db/internal/sql/planner"
)

// execCreateDatabase executes a CREATE DATABASE plan.
func (e *Executor) execCreateDatabase(ctx context.Context, plan *planner.CreateDatabasePlan) (*Result, error) {
	if plan.NoOp {
		return &Result{
			Type:    ResultDDL,
			Message: fmt.Sprintf("database %q already exists (IF NOT EXISTS)", plan.Name),
		}, nil
	}

	meta := &catalog.DatabaseMeta{
		Name:      plan.Name,
		CreatedAt: time.Now(),
	}
	ops, err := catalog.BuildCreateDatabaseOps(meta)
	if err != nil {
		return nil, wrapOp(err, "building CREATE DATABASE ops")
	}
	if err := e.kv.WriteBatch(ctx, ops); err != nil {
		return nil, wrapOp(err, "writing CREATE DATABASE")
	}
	e.catalog.ApplyCreateDatabase(meta)

	return &Result{
		Type:    ResultDDL,
		Message: fmt.Sprintf("database %q created", plan.Name),
	}, nil
}

// execUseDatabase executes a USE statement. No KV writes — just signals
// the caller to update the session's active database.
func (e *Executor) execUseDatabase(_ context.Context, plan *planner.UseDatabasePlan) (*Result, error) {
	return &Result{
		Type:    ResultDDL,
		Message: fmt.Sprintf("database changed to %q", plan.Name),
		SessionUpdate: &SessionUpdate{
			ActiveDatabase: plan.Name,
		},
	}, nil
}

// execShowDatabases returns all databases sorted alphabetically.
func (e *Executor) execShowDatabases() (*Result, error) {
	dbs := e.catalog.ListDatabases()
	names := make([]string, len(dbs))
	for i, db := range dbs {
		names[i] = db.Name
	}
	sort.Strings(names)

	rows := make([][]any, len(names))
	for i, name := range names {
		rows[i] = []any{name}
	}
	return &Result{
		Type:    ResultQuery,
		Columns: []ColumnInfo{{Name: "Database", Type: ast.TypeVarchar}},
		Rows:    rows,
	}, nil
}

// execShowTables returns all tables in plan.Database sorted alphabetically.
func (e *Executor) execShowTables(plan *planner.ShowTablesPlan) (*Result, error) {
	tables, err := e.catalog.ListTables(plan.Database)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(tables))
	for i, tbl := range tables {
		names[i] = tbl.Name
	}
	sort.Strings(names)

	rows := make([][]any, len(names))
	for i, name := range names {
		rows[i] = []any{name}
	}
	return &Result{
		Type:    ResultQuery,
		Columns: []ColumnInfo{{Name: fmt.Sprintf("Tables_in_%s", plan.Database), Type: ast.TypeVarchar}},
		Rows:    rows,
	}, nil
}

// execDescribeTable returns column metadata rows for plan.Schema.
func (e *Executor) execDescribeTable(plan *planner.DescribeTablePlan) (*Result, error) {
	cols := plan.Schema.ActiveColumns()
	rows := make([][]any, 0, len(cols))
	for _, col := range cols {
		nullable := "YES"
		if col.NotNull {
			nullable = "NO"
		}
		key := ""
		if col.PrimaryKey {
			key = "PRI"
		} else if col.Unique {
			key = "UNI"
		}
		var defVal any
		if col.DefaultValue != nil {
			defVal = *col.DefaultValue
		}
		extra := ""
		if col.ForeignKey != nil {
			extra = fmt.Sprintf("REFERENCES %s.%s(%s)", col.ForeignKey.ReferencedDB, col.ForeignKey.ReferencedTable, col.ForeignKey.ReferencedColumn)
		}
		rows = append(rows, []any{col.Name, formatColumnType(col), nullable, key, defVal, extra})
	}
	return &Result{
		Type: ResultQuery,
		Columns: []ColumnInfo{
			{Name: "Field", Type: ast.TypeVarchar},
			{Name: "Type", Type: ast.TypeVarchar},
			{Name: "Null", Type: ast.TypeVarchar},
			{Name: "Key", Type: ast.TypeVarchar},
			{Name: "Default", Type: ast.TypeVarchar},
			{Name: "Extra", Type: ast.TypeVarchar},
		},
		Rows: rows,
	}, nil
}

func formatColumnType(col catalog.ColumnMeta) string {
	switch col.Type {
	case ast.TypeInt:
		return "INT"
	case ast.TypeBigInt:
		return "BIGINT"
	case ast.TypeVarchar:
		if col.VarcharLen != nil {
			return fmt.Sprintf("VARCHAR(%d)", *col.VarcharLen)
		}
		return "VARCHAR"
	case ast.TypeBoolean:
		return "BOOLEAN"
	case ast.TypeText:
		return "TEXT"
	case ast.TypeTimestamp:
		return "TIMESTAMP"
	case ast.TypeFloat:
		return "FLOAT"
	case ast.TypeDouble:
		return "DOUBLE"
	case ast.TypeDecimal:
		return "DECIMAL"
	default:
		return "UNKNOWN"
	}
}

// execDropDatabase executes a DROP DATABASE plan.
func (e *Executor) execDropDatabase(ctx context.Context, plan *planner.DropDatabasePlan) (*Result, error) {
	if plan.NoOp {
		return &Result{
			Type:    ResultDDL,
			Message: fmt.Sprintf("database %q does not exist (IF EXISTS)", plan.Name),
		}, nil
	}

	locks := make([]*sync.RWMutex, 0, len(plan.Tables))
	defer func() {
		for _, mu := range locks {
			mu.Unlock()
		}
	}()
	for _, t := range plan.Tables {
		mu := e.tableLock(plan.Name, t.Name)
		mu.Lock()
		locks = append(locks, mu)
	}

	ops, err := catalog.BuildDropDatabaseOps(plan.Name, plan.Tables)
	if err != nil {
		return nil, wrapOp(err, "building DROP DATABASE ops")
	}

	// Delete all user data rows for each table in the database.
	for _, t := range plan.Tables {
		ops, err = e.appendTableDeleteOps(ctx, ops, plan.Name, t.Name)
		if err != nil {
			return nil, err
		}
	}

	if err := e.kv.WriteBatch(ctx, ops); err != nil {
		return nil, wrapOp(err, "writing DROP DATABASE")
	}
	e.catalog.ApplyDropDatabase(plan.Name)

	return &Result{
		Type:    ResultDDL,
		Message: fmt.Sprintf("database %q dropped", plan.Name),
	}, nil
}

// execCreateTable executes a CREATE TABLE plan.
func (e *Executor) execCreateTable(ctx context.Context, plan *planner.CreateTablePlan) (*Result, error) {
	if plan.NoOp {
		return &Result{
			Type:    ResultDDL,
			Message: fmt.Sprintf("table %q already exists (IF NOT EXISTS)", plan.Table),
		}, nil
	}

	ops, err := catalog.BuildCreateTableOps(e.catalog, plan.Schema)
	if err != nil {
		return nil, wrapOp(err, "building CREATE TABLE ops")
	}

	// If the table has a snowflake ID, initialise the sequence counter to 0.
	if plan.Schema.HasSnowflakeID {
		seqKey, err := encoding.EncodeCatalogSeqKey(plan.Database, plan.Table)
		if err != nil {
			return nil, wrapOp(err, "encoding seq key")
		}
		ops = append(ops, kv.Op{
			Type:  kv.OpPut,
			Key:   seqKey,
			Value: encodeSequenceValue(0),
		})
	}

	if err := e.kv.WriteBatch(ctx, ops); err != nil {
		return nil, wrapOp(err, "writing CREATE TABLE")
	}
	e.catalog.ApplyCreateTable(plan.Schema)

	return &Result{
		Type:    ResultDDL,
		Message: fmt.Sprintf("table %q.%q created", plan.Database, plan.Table),
	}, nil
}

// execDropTable executes a DROP TABLE plan.
func (e *Executor) execDropTable(ctx context.Context, plan *planner.DropTablePlan) (*Result, error) {
	if plan.NoOp {
		return &Result{
			Type:    ResultDDL,
			Message: fmt.Sprintf("table %q does not exist (IF EXISTS)", plan.Table),
		}, nil
	}

	mu := e.tableLock(plan.Database, plan.Table)
	mu.Lock()
	defer mu.Unlock()

	ops, err := catalog.BuildDropTableOps(plan.Database, plan.Table)
	if err != nil {
		return nil, wrapOp(err, "building DROP TABLE ops")
	}

	// Delete all user data rows for the table.
	ops, err = e.appendTableDeleteOps(ctx, ops, plan.Database, plan.Table)
	if err != nil {
		return nil, err
	}

	seqKey, err := encoding.EncodeCatalogSeqKey(plan.Database, plan.Table)
	if err != nil {
		return nil, wrapOp(err, "encoding seq key")
	}
	ops = append(ops, kv.Op{Type: kv.OpDelete, Key: seqKey})

	if err := e.kv.WriteBatch(ctx, ops); err != nil {
		return nil, wrapOp(err, "writing DROP TABLE")
	}
	e.catalog.ApplyDropTable(plan.Database, plan.Table)

	return &Result{
		Type:    ResultDDL,
		Message: fmt.Sprintf("table %q.%q dropped", plan.Database, plan.Table),
	}, nil
}

// execAlterTable executes an ALTER TABLE plan (add/modify/drop column).
func (e *Executor) execAlterTable(ctx context.Context, plan *planner.AlterTablePlan) (*Result, error) {
	mu := e.tableLock(plan.OldSchema.Database, plan.OldSchema.Name)
	mu.Lock()
	defer mu.Unlock()

	ops, finalMeta, err := catalog.BuildAlterTableOps(plan.OldSchema, plan.NewSchema)
	if err != nil {
		return nil, wrapOp(err, "building ALTER TABLE ops")
	}
	if err := e.kv.WriteBatch(ctx, ops); err != nil {
		return nil, wrapOp(err, "writing ALTER TABLE")
	}
	e.catalog.ApplyAlterTable(finalMeta)

	return &Result{
		Type:    ResultDDL,
		Message: fmt.Sprintf("table %q.%q altered", finalMeta.Database, finalMeta.Name),
	}, nil
}

// execRenameTable executes an ALTER TABLE ... RENAME TO plan.
func (e *Executor) execRenameTable(ctx context.Context, plan *planner.RenameTablePlan) (*Result, error) {
	oldMu := e.tableLock(plan.Database, plan.OldName)
	oldMu.Lock()
	defer oldMu.Unlock()
	newMu := e.tableLock(plan.Database, plan.NewName)
	newMu.Lock()
	defer newMu.Unlock()

	e.sequenceMu.Lock()
	defer e.sequenceMu.Unlock()

	// Read the current sequence counter value, if any.
	seqKey, err := encoding.EncodeCatalogSeqKey(plan.Database, plan.OldName)
	if err != nil {
		return nil, wrapOp(err, "encoding seq key")
	}
	var seqValue []byte
	seqValue, err = e.kv.Get(ctx, seqKey)
	if err != nil && !errors.Is(err, kv.ErrKeyNotFound) {
		return nil, wrapOp(err, "reading seq counter")
	}

	ops, err := catalog.BuildRenameTableOps(plan.Database, plan.OldName, plan.NewName, plan.Schema, seqValue)
	if err != nil {
		return nil, wrapOp(err, "building RENAME TABLE ops")
	}

	// Update existing row keys to the new table name prefix.
	oldPrefix, err := encoding.EncodeScanPrefix(plan.Database, plan.OldName)
	if err != nil {
		return nil, wrapOp(err, "encoding scan prefix for %q.%q", plan.Database, plan.OldName)
	}
	newPrefix, err := encoding.EncodeScanPrefix(plan.Database, plan.NewName)
	if err != nil {
		return nil, wrapOp(err, "encoding scan prefix for %q.%q", plan.Database, plan.NewName)
	}
	iter, err := e.kv.Scan(ctx, oldPrefix)
	if err != nil {
		return nil, wrapOp(err, "scanning rows for rename")
	}
	defer iter.Close()

	for iter.Valid() {
		key, val := iter.Next()
		if key != nil {
			pk := key[len(oldPrefix):]
			newKey := make([]byte, len(newPrefix)+len(pk))
			copy(newKey, newPrefix)
			copy(newKey[len(newPrefix):], pk)

			ops = append(ops,
				kv.Op{Type: kv.OpDelete, Key: key},
				kv.Op{Type: kv.OpPut, Key: newKey, Value: val},
			)
		}
	}
	if err := iter.Err(); err != nil {
		return nil, wrapOp(err, "scanning rows for rename")
	}

	if err := e.kv.WriteBatch(ctx, ops); err != nil {
		return nil, wrapOp(err, "writing RENAME TABLE")
	}
	e.catalog.ApplyRenameTable(plan.Database, plan.OldName, plan.NewName, plan.Schema)

	return &Result{
		Type:    ResultDDL,
		Message: fmt.Sprintf("table %q.%q renamed to %q", plan.Database, plan.OldName, plan.NewName),
	}, nil
}

// appendTableDeleteOps scans all user data row keys for db.table and appends kv.OpDelete operations to ops.
func (e *Executor) appendTableDeleteOps(ctx context.Context, ops []kv.Op, db, table string) ([]kv.Op, error) {
	prefix, err := encoding.EncodeScanPrefix(db, table)
	if err != nil {
		return nil, wrapOp(err, "encoding scan prefix for %q.%q", db, table)
	}
	iter, err := e.kv.Scan(ctx, prefix)
	if err != nil {
		return nil, wrapOp(err, "scanning rows for %q.%q", db, table)
	}
	defer iter.Close()

	for iter.Valid() {
		key, _ := iter.Next()
		if key != nil {
			ops = append(ops, kv.Op{Type: kv.OpDelete, Key: key})
		}
	}
	if err := iter.Err(); err != nil {
		return nil, wrapOp(err, "scanning rows for %q.%q", db, table)
	}
	return ops, nil
}
