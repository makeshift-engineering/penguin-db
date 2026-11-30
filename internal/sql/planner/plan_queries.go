package planner

import (
	"slices"
	"strconv"
	"strings"

	"github.com/makeshift-engineering/penguin-db/internal/sql/ast"
	"github.com/makeshift-engineering/penguin-db/internal/sql/diagnostic"
)

// planSelect plans a full SELECT statement, following SQL's logical
// evaluation order rather than its written order: FROM, WHERE, GROUP BY,
// HAVING, the SELECT list, DISTINCT, ORDER BY, then LIMIT. The return type
// is kept concrete (*QueryPlan, not Plan) so planInsert can read
// Source.Columns directly for INSERT ... SELECT — planStatement widens it
// to Plan when dispatching.
func (pc *planContext) planSelect(stmt *ast.SelectStmt) (*QueryPlan, error) {
	root, scope, err := pc.buildFromPlan(stmt.From)
	if err != nil {
		return nil, err
	}

	if stmt.Where != nil {
		if root == nil {
			return nil, pc.errorf(stmt.Where.Span(), CodeWhereWithoutFrom, "WHERE requires a FROM clause")
		}
		cond, err := pc.resolveCond(scope, stmt.Where.Cond)
		if err != nil {
			return nil, err
		}
		if condHasAggregate(cond) {
			return nil, pc.errorf(stmt.Where.Span(), CodeAggregateInWhere, "aggregate functions are not allowed in WHERE")
		}
		root = &FilterNode{Input: root, Cond: cond}
	}

	items, itemSpans, err := pc.resolveSelectList(scope, stmt.Columns)
	if err != nil {
		return nil, err
	}

	var havingCond ResolvedCond
	var havingSpan diagnostic.Span
	if stmt.Having != nil {
		havingSpan = stmt.Having.Span()
		havingCond, err = pc.resolveCond(scope, stmt.Having.Cond)
		if err != nil {
			return nil, err
		}
	}

	isAggregate := stmt.GroupBy != nil || anyItemHasAggregate(items) || condHasAggregate(havingCond)

	// Resolve GROUP BY keys early so they're available to both
	// buildAggregatePlan (SELECT list / HAVING validation) and
	// buildSortPlan (ORDER BY validation for aggregate queries).
	var groupExprs []ResolvedExpr
	var groupCols []ResolvedColumn
	if stmt.GroupBy != nil {
		for _, id := range stmt.GroupBy.Columns {
			col, err := pc.resolveColumn(scope, id)
			if err != nil {
				return nil, err
			}
			groupExprs = append(groupExprs, &ResolvedColumnRef{Column: *col})
			groupCols = append(groupCols, *col)
		}
	}

	switch {
	case isAggregate && root == nil:
		return nil, pc.errorf(stmt.Span(), CodeAggregateWithoutFrom, "aggregate queries require a FROM clause")
	case isAggregate:
		root, err = pc.buildAggregatePlan(root, groupExprs, groupCols, items, itemSpans, havingCond, havingSpan)
		if err != nil {
			return nil, err
		}
		aggNode, _ := root.(*AggregateNode)
		if stmt.OrderBy != nil {
			root, err = pc.buildSortPlan(root, scope, items, stmt.OrderBy, isAggregate, stmt.Distinct, groupCols)
			if err != nil {
				return nil, err
			}
		}
		// If buildSortPlan appended hidden ORDER BY items to AggregateNode.Aggregates,
		// project back down to the visible SELECT items before DISTINCT / LIMIT / output.
		if aggNode != nil && len(aggNode.Aggregates) > len(items) {
			trimItems := make([]ProjectItem, len(items))
			for i, item := range items {
				trimItems[i] = ProjectItem{
					Expr:  &ResolvedColumnRef{Column: ResolvedColumn{Name: item.Alias, Index: i, Type: item.Expr.ResolvedType()}},
					Alias: item.Alias,
				}
			}
			root = &ProjectNode{Input: root, Items: trimItems}
		}
	case stmt.Having != nil:
		return nil, pc.errorf(havingSpan, CodeMissingGroupBy, "HAVING requires GROUP BY or an aggregate function")
	default:
		if stmt.OrderBy != nil {
			root, err = pc.buildSortPlan(root, scope, items, stmt.OrderBy, isAggregate, stmt.Distinct, groupCols)
			if err != nil {
				return nil, err
			}
		}
		root = &ProjectNode{Input: root, Items: items}
	}

	if stmt.Distinct {
		root = &DistinctNode{Input: root}
	}

	if stmt.Limit != nil {
		count := int64(stmt.Limit.Count)
		if count < 0 {
			return nil, pc.errorf(stmt.Limit.Span(), CodeNegativeLimit, "LIMIT count must be non-negative, got %d", count)
		}
		var offset int64
		if stmt.Limit.Offset != nil {
			offset = int64(*stmt.Limit.Offset)
			if offset < 0 {
				return nil, pc.errorf(stmt.Limit.Span(), CodeNegativeLimit, "OFFSET must be non-negative, got %d", offset)
			}
		}
		root = &LimitNode{Input: root, Count: count, Offset: offset}
	}

	return &QueryPlan{Root: root, Columns: outputColumns(items)}, nil
}

// buildFromPlan resolves every table reference in a FROM clause, building
// both the RelNode scan/join tree that will actually read rows at
// execution time and the Scope used to resolve column identifiers against
// it. root is nil when refs is empty (a FROM-less SELECT, e.g. SELECT
// 1+1). Comma-separated top-level references are chained together with an
// implicit CROSS JOIN, matching how ast.TableRef's own Joins list is
// folded within a single reference.
//
// Every reference is still walked even after one fails, so a FROM clause
// with several unrelated problems reports all of them in one pass — but
// the first failure is returned as err, since resolving WHERE or the
// SELECT list against a FROM tree that's known to be broken would just
// produce further, less meaningful diagnostics on top of it.
func (pc *planContext) buildFromPlan(refs []*ast.TableRef) (root RelNode, scope *Scope, err error) {
	scope = newScope()
	for _, ref := range refs {
		if ctxErr := pc.checkContext(); ctxErr != nil {
			return nil, scope, ctxErr
		}
		next, refErr := pc.walkTableRefPlan(ref, scope)
		if refErr != nil && err == nil {
			err = refErr
		}
		if next == nil {
			continue
		}
		if root == nil {
			root = next
			continue
		}
		root = &JoinNode{Left: root, Right: next, Type: ast.JoinCross}
	}
	return root, scope, err
}

// buildScope builds only the Scope for a FROM clause, discarding the
// RelNode tree and any error — used by tests and helpers that only need
// name resolution against a set of table references, not a runnable
// relational plan.
func (pc *planContext) buildScope(refs []*ast.TableRef) *Scope {
	_, scope, _ := pc.buildFromPlan(refs)
	return scope
}

// walkTableRefPlan is buildFromPlan's per-TableRef worker: it builds the
// scan/join subtree for one FROM-clause entry — recursing through
// parentheses, then folding its Joins left-to-right — while registering
// every table it touches in scope.
func (pc *planContext) walkTableRefPlan(ref *ast.TableRef, scope *Scope) (RelNode, error) {
	var root RelNode
	var err error
	if ref.Paren != nil {
		root, err = pc.walkTableRefPlan(ref.Paren, scope)
	} else {
		root, err = pc.addTablePrimaryPlan(ref.Primary, scope)
	}
	if root == nil {
		return nil, err
	}

	for _, join := range ref.Joins {
		switch join.Type {
		case ast.JoinLeft, ast.JoinRight, ast.JoinFull:
			joinErr := pc.errorf(
				join.Span(), CodeUnsupportedJoinType,
				"join type not supported yet: only INNER and CROSS JOIN are implemented",
			)
			if err == nil {
				err = joinErr
			}
			continue
		}

		right, rightErr := pc.addTablePrimaryPlan(join.Right, scope)
		if rightErr != nil && err == nil {
			err = rightErr
		}
		if right == nil {
			continue
		}

		var on ResolvedCond
		if join.On != nil {
			cond, condErr := pc.resolveCond(scope, join.On)
			if condErr != nil {
				if err == nil {
					err = condErr
				}
				continue
			}
			if condHasAggregate(cond) {
				joinErr := pc.errorf(
					join.On.Span(),
					CodeAggregateInJoin,
					"aggregate functions are not allowed in JOIN conditions",
				)
				if err == nil {
					err = joinErr
				}
				continue
			}
			on = cond
		}
		root = &JoinNode{Left: root, Right: right, Type: join.Type, On: on}
	}
	return root, err
}

// addTablePrimaryPlan resolves a single named table, registers it in scope
// under its alias (or its own name), and returns the ScanNode that reads
// it.
func (pc *planContext) addTablePrimaryPlan(primary *ast.TablePrimary, scope *Scope) (RelNode, error) {
	meta, _, err := pc.resolveTableIdentifier(primary.Name)
	if err != nil {
		return nil, err
	}

	binding := primary.Alias
	if binding == "" {
		binding = primary.Name.Name
	}

	rt := newResolvedTable(meta, binding)
	if err := scope.addTable(rt); err != nil {
		dupErr := pc.errorf(
			primary.Span(), CodeDuplicateTableBinding,
			"table or alias %q is already used in this FROM clause", binding,
		)
		return nil, dupErr
	}
	return &ScanNode{Table: rt}, nil
}

// resolveSelectList resolves a SELECT statement's column list against
// scope, expanding * and table.* into every visible column. The returned
// spans slice is parallel to items and records each item's source
// position — used only during GROUP BY validation, then discarded.
func (pc *planContext) resolveSelectList(scope *Scope, cols []*ast.SelectColumn) ([]ProjectItem, []diagnostic.Span, error) {
	var items []ProjectItem
	var spans []diagnostic.Span
	var firstErr error

	for _, col := range cols {
		if err := pc.checkContext(); err != nil {
			return nil, nil, err
		}
		switch {
		case col.Star:
			expanded, expandedSpans := expandStar(scope.Tables(), col.Span())
			if len(expanded) == 0 {
				firstErr = recordErr(firstErr, pc.errorf(col.Span(), CodeEmptyStarExpansion, "SELECT * matched no columns: no tables in scope"))
				continue
			}
			items = append(items, expanded...)
			spans = append(spans, expandedSpans...)

		case col.QualifiedStar != nil:
			// table.* uses Identifier{Name: table}; db.table.* uses
			// Identifier{Qualifier: db, Name: table} — Qualifier here is a
			// database name, not a table alias, unlike every other use of
			// Identifier.Qualifier in this grammar. See parseSelectColumn.
			table, err := pc.resolveTableBinding(scope, col.QualifiedStar.Name, col.QualifiedStar.Span())
			if err != nil || (col.QualifiedStar.Qualifier != "" && table.Database != col.QualifiedStar.Qualifier) {
				if err == nil {
					err = pc.errorf(col.QualifiedStar.Span(), CodeUnknownTableBinding, "unknown table %q", col.QualifiedStar.Name)
				}
				firstErr = recordErr(firstErr, err)
				continue
			}
			for _, rc := range table.Columns() {
				items = append(items, ProjectItem{Expr: &ResolvedColumnRef{Column: *rc}, Alias: rc.Name})
				spans = append(spans, col.Span())
			}

		default:
			expr, err := pc.resolveSelectExpression(scope, col.Expr)
			if err != nil {
				firstErr = recordErr(firstErr, err)
				continue
			}
			alias := col.Alias
			if alias == "" {
				alias = defaultAlias(expr)
			}
			items = append(items, ProjectItem{Expr: expr, Alias: alias})
			spans = append(spans, col.Span())
		}
	}

	if firstErr != nil {
		return nil, nil, firstErr
	}
	return items, spans, nil
}

func expandStar(tables []*ResolvedTable, span diagnostic.Span) ([]ProjectItem, []diagnostic.Span) {
	var items []ProjectItem
	var spans []diagnostic.Span
	for _, table := range tables {
		for _, rc := range table.Columns() {
			items = append(items, ProjectItem{Expr: &ResolvedColumnRef{Column: *rc}, Alias: rc.Name})
			spans = append(spans, span)
		}
	}
	return items, spans
}

// defaultAlias picks a display name for a SELECT-list item with no
// explicit AS alias. A bare column reference uses its own column name — a
// function call uses the function's name (COUNT, SUM, ...), matching what
// most engines default to. Anything else (a computed expression, a
// literal) is left blank; the executor or client is expected to synthesize
// a positional name.
func defaultAlias(expr ResolvedExpr) string {
	switch e := expr.(type) {
	case *ResolvedColumnRef:
		return e.Column.Name
	case *ResolvedFunctionCall:
		return strings.ToLower(e.Name)
	default:
		return "?column?"
	}
}

func outputColumns(items []ProjectItem) []OutputColumn {
	cols := make([]OutputColumn, len(items))
	for i, item := range items {
		cols[i] = OutputColumn{Name: item.Alias, Type: item.Expr.ResolvedType()}
	}
	return cols
}

// buildAggregatePlan validates that every SELECT-list item and the HAVING
// condition (if any) are legal under the resolved grouping (see
// aggregate.go), and wraps root in an AggregateNode that also evaluates
// HAVING per group. groupExprs and groupCols are
// resolved by planSelect before this call so buildSortPlan can share them.
func (pc *planContext) buildAggregatePlan(
	root RelNode, groupExprs []ResolvedExpr, groupCols []ResolvedColumn, items []ProjectItem, itemSpans []diagnostic.Span, having ResolvedCond, havingSpan diagnostic.Span,
) (RelNode, error) {
	for i, item := range items {
		if err := pc.validateGroupedExpr(item.Expr, groupCols, itemSpans[i]); err != nil {
			return nil, err
		}
	}
	if having != nil {
		if err := pc.validateGroupedCond(having, groupCols, havingSpan); err != nil {
			return nil, err
		}
	}

	// Aggregates gets its own copy: buildSortPlan may append hidden ORDER BY
	// keys to it, and those must never show up in the caller's items.
	return &AggregateNode{Input: root, GroupBy: groupExprs, Aggregates: slices.Clone(items), Having: having}, nil
}

// exprEqual reports whether two resolved expressions are structurally equal.
func exprEqual(a, b ResolvedExpr) bool {
	if a == nil || b == nil {
		return a == b
	}
	switch ea := a.(type) {
	case *ResolvedColumnRef:
		eb, ok := b.(*ResolvedColumnRef)
		if !ok {
			return false
		}
		return ea.Column.Table == eb.Column.Table && ea.Column.Name == eb.Column.Name && ea.Column.Index == eb.Column.Index
	case *ResolvedFunctionCall:
		eb, ok := b.(*ResolvedFunctionCall)
		if !ok {
			return false
		}
		if ea.Name != eb.Name || ea.Distinct != eb.Distinct || len(ea.Args) != len(eb.Args) {
			return false
		}
		for i := range ea.Args {
			if !exprEqual(ea.Args[i], eb.Args[i]) {
				return false
			}
		}
		return true
	case *ResolvedIntLiteral:
		eb, ok := b.(*ResolvedIntLiteral)
		return ok && ea.Value == eb.Value
	case *ResolvedFloatLiteral:
		eb, ok := b.(*ResolvedFloatLiteral)
		return ok && ea.Value == eb.Value
	case *ResolvedStringLiteral:
		eb, ok := b.(*ResolvedStringLiteral)
		return ok && ea.Value == eb.Value
	case *ResolvedTimestampLiteral:
		eb, ok := b.(*ResolvedTimestampLiteral)
		return ok && ea.Value.Equal(eb.Value)
	case *ResolvedBoolLiteral:
		eb, ok := b.(*ResolvedBoolLiteral)
		return ok && ea.Value == eb.Value
	case *ResolvedBinaryExpr:
		eb, ok := b.(*ResolvedBinaryExpr)
		return ok && ea.Op == eb.Op && exprEqual(ea.Left, eb.Left) && exprEqual(ea.Right, eb.Right)
	case *ResolvedUnaryExpr:
		eb, ok := b.(*ResolvedUnaryExpr)
		return ok && ea.Op == eb.Op && exprEqual(ea.Operand, eb.Operand)
	default:
		return false
	}
}

// buildSortPlan resolves an ORDER BY clause. When isAggregate is true, any
// expression resolved via the scope fallback (i.e. not an ordinal or alias)
// is validated against the GROUP BY keys through validateGroupedExpr. When
// distinct is true, every sort key must be one of the SELECT items, as in
// PostgreSQL: sorting by anything else would make DISTINCT pick arbitrary
// rows.
func (pc *planContext) buildSortPlan(root RelNode, scope *Scope, items []ProjectItem, ob *ast.OrderByClause, isAggregate, distinct bool, groupKeys []ResolvedColumn) (RelNode, error) {
	sortItems := make([]SortItem, 0, len(ob.Items))
	var firstErr error
	notInDistinct := func(span diagnostic.Span) error {
		return pc.errorf(span, CodeOrderByNotInDistinct, "for SELECT DISTINCT, ORDER BY expressions must appear in select list")
	}

	if isAggregate {
		aggNode, _ := root.(*AggregateNode)
		for _, item := range ob.Items {
			dir := item.Direction

			if lit, ok := item.Expr.(*ast.IntegerLiteral); ok {
				n, convErr := strconv.Atoi(lit.Value)
				if convErr == nil && n >= 1 && n <= len(items) {
					sortItems = append(sortItems, SortItem{
						Expr:      &ResolvedColumnRef{Column: ResolvedColumn{Index: n - 1}},
						Direction: dir,
					})
					continue
				}
				if firstErr == nil {
					firstErr = pc.errorf(
						lit.Span(), CodeOrdinalOutOfRange,
						"ORDER BY position %s is out of range (SELECT list has %d columns)", lit.Value, len(items),
					)
				}
				continue
			}

			matchedAlias := false
			if id, ok := item.Expr.(*ast.Identifier); ok && id.Qualifier == "" {
				for idx, projItem := range items {
					if projItem.Alias != "" && projItem.Alias == id.Name {
						sortItems = append(sortItems, SortItem{
							Expr:      &ResolvedColumnRef{Column: ResolvedColumn{Index: idx}},
							Direction: dir,
						})
						matchedAlias = true
						break
					}
				}
			}
			if matchedAlias {
				continue
			}

			resolved, err := pc.resolveExpr(scope, item.Expr)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}

			if err := pc.validateGroupedExpr(resolved, groupKeys, item.Expr.Span()); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}

			matchedExpr := false
			if aggNode != nil {
				for idx, aggItem := range aggNode.Aggregates {
					if exprEqual(aggItem.Expr, resolved) {
						sortItems = append(sortItems, SortItem{
							Expr:      &ResolvedColumnRef{Column: ResolvedColumn{Index: idx}},
							Direction: dir,
						})
						matchedExpr = true
						break
					}
				}
			}

			if matchedExpr {
				continue
			}
			if distinct {
				if firstErr == nil {
					firstErr = notInDistinct(item.Expr.Span())
				}
				continue
			}

			if aggNode != nil {
				idx := len(aggNode.Aggregates)
				aggNode.Aggregates = append(aggNode.Aggregates, ProjectItem{Expr: resolved, Alias: ""})
				sortItems = append(sortItems, SortItem{
					Expr:      &ResolvedColumnRef{Column: ResolvedColumn{Index: idx}},
					Direction: dir,
				})
			} else {
				sortItems = append(sortItems, SortItem{Expr: resolved, Direction: dir})
			}
		}
	} else {
		for _, item := range ob.Items {
			expr, fromScope, err := pc.resolveOrderByExpr(scope, items, item.Expr)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if distinct && fromScope && !slices.ContainsFunc(items, func(p ProjectItem) bool { return exprEqual(p.Expr, expr) }) {
				if firstErr == nil {
					firstErr = notInDistinct(item.Expr.Span())
				}
				continue
			}
			sortItems = append(sortItems, SortItem{Expr: expr, Direction: item.Direction})
		}
	}

	if firstErr != nil {
		return nil, firstErr
	}
	return &SortNode{Input: root, Items: sortItems}, nil
}

// resolveOrderByExpr resolves one ORDER BY key by trying, in order: an
// ordinal position into the SELECT list (a bare integer literal, e.g.
// ORDER BY 1), a SELECT-list alias (ORDER BY some_alias), and finally a
// normal expression resolved against scope (ORDER BY some_column) — the
// three common ORDER BY forms.
//
// The returned fromScope flag is true when the expression was resolved via
// the scope fallback (the third path). In an aggregate query, such
// expressions must be validated against the GROUP BY keys.
func (pc *planContext) resolveOrderByExpr(scope *Scope, items []ProjectItem, expr ast.Expression) (ResolvedExpr, bool, error) {
	if lit, ok := expr.(*ast.IntegerLiteral); ok {
		n, convErr := strconv.Atoi(lit.Value)
		if convErr == nil && n >= 1 && n <= len(items) {
			return items[n-1].Expr, false, nil
		}
		return nil, false, pc.errorf(
			lit.Span(), CodeOrdinalOutOfRange,
			"ORDER BY position %s is out of range (SELECT list has %d columns)", lit.Value, len(items),
		)
	}

	if id, ok := expr.(*ast.Identifier); ok && id.Qualifier == "" {
		for _, item := range items {
			if item.Alias != "" && item.Alias == id.Name {
				return item.Expr, false, nil
			}
		}
	}

	resolved, err := pc.resolveExpr(scope, expr)
	if err != nil {
		return nil, false, err
	}
	return resolved, true, nil
}
