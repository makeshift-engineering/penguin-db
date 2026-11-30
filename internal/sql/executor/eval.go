package executor

import (
	"fmt"
	"math"
	"math/big"

	"github.com/makeshift-engineering/penguin-db/internal/sql/ast"
	"github.com/makeshift-engineering/penguin-db/internal/sql/planner"
)

// row is the in-memory representation of a single row during query
// execution. Values are indexed by active-column position, matching
// ResolvedColumn.Index. For joins, values from multiple tables are
// concatenated: the left table's columns occupy indices [0, leftLen),
// and the right table's columns occupy [leftLen, leftLen+rightLen).
type row struct {
	values []any
}

// evalExpr evaluates a resolved expression against a concrete row,
// returning the result as a Go any value. NULL is represented as nil.
func evalExpr(expr planner.ResolvedExpr, r row) (any, error) {
	val, err := evalExprInternal(expr, r)
	if err != nil {
		if expr != nil {
			return nil, withSpan(err, expr.Span())
		}
		return nil, err
	}
	return val, nil
}

func evalExprInternal(expr planner.ResolvedExpr, r row) (any, error) {
	switch e := expr.(type) {
	case *planner.ResolvedIntLiteral:
		return e.Value, nil
	case *planner.ResolvedFloatLiteral:
		return e.Value, nil
	case *planner.ResolvedStringLiteral:
		return e.Value, nil
	case *planner.ResolvedTimestampLiteral:
		return e.Value, nil
	case *planner.ResolvedBoolLiteral:
		return e.Value, nil
	case *planner.ResolvedNullLiteral:
		return nil, nil
	case *planner.ResolvedColumnRef:
		idx := e.Column.Index
		if idx < 0 || idx >= len(r.values) {
			return nil, fmt.Errorf("column index %d out of range (row has %d values)", idx, len(r.values))
		}
		return r.values[idx], nil
	case *planner.ResolvedBinaryExpr:
		return evalBinaryExpr(e, r)
	case *planner.ResolvedUnaryExpr:
		return evalUnaryExpr(e, r)
	case *planner.ResolvedFunctionCall:
		// Aggregate functions are not evaluated per-row here — they are
		// handled by the aggregate node in exec_query.go. If we reach
		// here, it means a function call appeared outside aggregation
		// context, which shouldn't happen after planning. Return an error.
		return nil, fmt.Errorf("%w: aggregate function %q in non-aggregate context", ErrUnsupportedExpr, e.Name)
	case *planner.ResolvedConditionExpr:
		res, err := evalCondValue(e.Cond, r)
		if err != nil {
			return nil, err
		}
		if res.unknown {
			return nil, nil
		}
		return res.value, nil
	default:
		return nil, fmt.Errorf("%w: %T", ErrUnsupportedExpr, expr)
	}
}

// computeBinaryArithmetic applies a binary arithmetic operation (add, sub, mul, div, mod)
// to two float64 operands, returning ErrDivisionByZero if dividing or modding by zero.
func computeBinaryArithmetic(op planner.Op, lf, rf float64) (float64, error) {
	switch op {
	case planner.OpAdd:
		return lf + rf, nil
	case planner.OpSub:
		return lf - rf, nil
	case planner.OpMul:
		return lf * rf, nil
	case planner.OpDiv:
		if rf == 0 {
			return 0, ErrDivisionByZero
		}
		return lf / rf, nil
	case planner.OpMod:
		if rf == 0 {
			return 0, ErrDivisionByZero
		}
		return math.Mod(lf, rf), nil
	default:
		return 0, fmt.Errorf("%w: unknown binary operator %d", ErrUnsupportedExpr, op)
	}
}

// computeIntegerArithmetic evaluates integer arithmetic without converting
// operands through float64, preserving BIGINT precision and detecting overflow.
func computeIntegerArithmetic(op planner.Op, left, right int64) (int64, error) {
	if op == planner.OpMod {
		if right == 0 {
			return 0, ErrDivisionByZero
		}
		return left % right, nil
	}

	result := new(big.Int)
	switch op {
	case planner.OpAdd:
		result.Add(big.NewInt(left), big.NewInt(right))
	case planner.OpSub:
		result.Sub(big.NewInt(left), big.NewInt(right))
	case planner.OpMul:
		result.Mul(big.NewInt(left), big.NewInt(right))
	default:
		return 0, fmt.Errorf("%w: unknown integer operator %d", ErrUnsupportedExpr, op)
	}

	if !result.IsInt64() {
		return 0, ErrNumericOverflow
	}
	return result.Int64(), nil
}

// computeDecimalArithmetic evaluates binary arithmetic on big.Rat values.
func computeDecimalArithmetic(op planner.Op, lr, rr *big.Rat) (*big.Rat, error) {
	switch op {
	case planner.OpAdd:
		return new(big.Rat).Add(lr, rr), nil
	case planner.OpSub:
		return new(big.Rat).Sub(lr, rr), nil
	case planner.OpMul:
		return new(big.Rat).Mul(lr, rr), nil
	case planner.OpDiv:
		if rr.Sign() == 0 {
			return nil, ErrDivisionByZero
		}
		return new(big.Rat).Quo(lr, rr), nil
	case planner.OpMod:
		if rr.Sign() == 0 {
			return nil, ErrDivisionByZero
		}
		quo := new(big.Rat).Quo(lr, rr)
		trunc := new(big.Int).Quo(quo.Num(), quo.Denom())
		truncRat := new(big.Rat).SetInt(trunc)
		sub := new(big.Rat).Mul(rr, truncRat)
		mod := new(big.Rat).Sub(lr, sub)
		return mod, nil
	default:
		return nil, fmt.Errorf("%w: unknown decimal operator %d", ErrUnsupportedExpr, op)
	}
}

// evalBinaryExpr evaluates a binary arithmetic expression.
func evalBinaryExpr(e *planner.ResolvedBinaryExpr, r row) (any, error) {
	left, err := evalExpr(e.Left, r)
	if err != nil {
		return nil, err
	}
	right, err := evalExpr(e.Right, r)
	if err != nil {
		return nil, err
	}
	// NULL propagation: any operand NULL → result NULL.
	if left == nil || right == nil {
		return nil, nil
	}
	if isDecimalAny(left) || isDecimalAny(right) || e.ResolvedType() == ast.TypeDecimal {
		lr, err := toRat(left)
		if err != nil {
			return nil, err
		}
		rr, err := toRat(right)
		if err != nil {
			return nil, err
		}
		result, err := computeDecimalArithmetic(e.Op, lr, rr)
		if err != nil {
			return nil, spanDivByZero(err, e.Right)
		}
		return coerceRatResult(result, e.ResolvedType())
	}
	if isIntegerAny(left) && isIntegerAny(right) && e.Op != planner.OpDiv {
		li, _ := toInt64(left)
		ri, _ := toInt64(right)
		result, err := computeIntegerArithmetic(e.Op, li, ri)
		if err != nil {
			return nil, spanDivByZero(err, e.Right)
		}
		return coerceIntegerResult(result, e.ResolvedType())
	}

	lf, err := toFloat64(left)
	if err != nil {
		return nil, err
	}
	rf, err := toFloat64(right)
	if err != nil {
		return nil, err
	}

	result, err := computeBinaryArithmetic(e.Op, lf, rf)
	if err != nil {
		return nil, spanDivByZero(err, e.Right)
	}

	return coerceResultByKind(result, e.ResolvedType())
}

// evalUnaryExpr evaluates a prefix +/- expression.
func evalUnaryExpr(e *planner.ResolvedUnaryExpr, r row) (any, error) {
	operand, err := evalExpr(e.Operand, r)
	if err != nil {
		return nil, err
	}
	if operand == nil {
		return nil, nil
	}
	if e.Op == planner.OpAdd {
		return operand, nil
	}
	// TOKEN_MINUS: negate.
	if isDecimalAny(operand) || e.ResolvedType() == ast.TypeDecimal {
		rat, err := toRat(operand)
		if err != nil {
			return nil, err
		}
		neg := new(big.Rat).Neg(rat)
		return coerceRatResult(neg, e.ResolvedType())
	}
	if isIntegerAny(operand) {
		value, _ := toInt64(operand)
		result, err := computeIntegerArithmetic(planner.OpSub, 0, value)
		if err != nil {
			return nil, err
		}
		return coerceIntegerResult(result, e.ResolvedType())
	}
	f, err := toFloat64(operand)
	if err != nil {
		return nil, err
	}
	neg := -f
	return coerceResultByKind(neg, e.ResolvedType())
}

type condResult struct {
	value   bool
	unknown bool
}

type exprEvalFunc func(planner.ResolvedExpr) (any, error)

// evalCond converts SQL UNKNOWN to false at the WHERE boundary.
func evalCond(cond planner.ResolvedCond, r row) (bool, error) {
	return evalCondWith(cond, func(e planner.ResolvedExpr) (any, error) {
		return evalExpr(e, r)
	})
}

// evalAggregateCond evaluates a HAVING condition in aggregate group context.
func evalAggregateCond(cond planner.ResolvedCond, groupRows []row) (bool, error) {
	return evalCondWith(cond, func(e planner.ResolvedExpr) (any, error) {
		return evalAggregateExpr(e, groupRows)
	})
}

// evalCondWith is evalCondValueWith with UNKNOWN turned into false. The
// error already carries a span from evalCondValueWith.
func evalCondWith(cond planner.ResolvedCond, evalFn exprEvalFunc) (bool, error) {
	result, err := evalCondValueWith(cond, evalFn)
	if err != nil {
		return false, err
	}
	return result.value && !result.unknown, nil
}

// evalCondValue evaluates a condition against a row while preserving SQL UNKNOWN.
func evalCondValue(cond planner.ResolvedCond, r row) (condResult, error) {
	return evalCondValueWith(cond, func(e planner.ResolvedExpr) (any, error) {
		return evalExpr(e, r)
	})
}

func evalCondValueWith(cond planner.ResolvedCond, evalFn exprEvalFunc) (condResult, error) {
	res, err := evalCondValueInternalWith(cond, evalFn)
	if err != nil {
		if cond != nil {
			return condResult{}, withSpan(err, cond.Span())
		}
		return condResult{}, err
	}
	return res, nil
}

func evalCondValueInternalWith(cond planner.ResolvedCond, evalFn exprEvalFunc) (condResult, error) {
	switch c := cond.(type) {
	case *planner.ResolvedComparison:
		return evalComparisonValueWith(c, evalFn)
	case *planner.ResolvedBinaryCond:
		return evalBinaryCondValueWith(c, evalFn)
	case *planner.ResolvedNotCond:
		result, err := evalCondValueWith(c.Operand, evalFn)
		if err != nil || result.unknown {
			return result, err
		}
		return condResult{value: !result.value}, nil
	case *planner.ResolvedLike:
		return evalLikeValueWith(c, evalFn)
	case *planner.ResolvedIsNull:
		value, err := evalIsNullWith(c, evalFn)
		return condResult{value: value}, err
	case *planner.ResolvedIn:
		return evalInValueWith(c, evalFn)
	case *planner.ResolvedBetween:
		return evalBetweenValueWith(c, evalFn)
	case *planner.ResolvedExprCond:
		value, err := evalFn(c.Expr)
		if err != nil {
			return condResult{}, err
		}
		if value == nil {
			return condResult{unknown: true}, nil
		}
		boolean, ok := value.(bool)
		if !ok {
			return condResult{}, fmt.Errorf("%w: expected bool from expression condition, got %T", ErrTypeMismatch, value)
		}
		return condResult{value: boolean}, nil
	default:
		return condResult{}, fmt.Errorf("%w: %T", ErrUnsupportedCond, cond)
	}
}

// evalComparisonValueWith evaluates a comparison and preserves NULL as UNKNOWN.
func evalComparisonValueWith(c *planner.ResolvedComparison, evalFn exprEvalFunc) (condResult, error) {
	left, err := evalFn(c.Left)
	if err != nil {
		return condResult{}, err
	}
	right, err := evalFn(c.Right)
	if err != nil {
		return condResult{}, err
	}
	if left == nil || right == nil {
		return condResult{unknown: true}, nil
	}
	cmp, err := compareValues(left, right)
	if err != nil {
		return condResult{}, err
	}
	switch c.Op {
	case planner.OpEq:
		return condResult{value: cmp == 0}, nil
	case planner.OpNeq:
		return condResult{value: cmp != 0}, nil
	case planner.OpLt:
		return condResult{value: cmp < 0}, nil
	case planner.OpGt:
		return condResult{value: cmp > 0}, nil
	case planner.OpLte:
		return condResult{value: cmp <= 0}, nil
	case planner.OpGte:
		return condResult{value: cmp >= 0}, nil
	default:
		return condResult{}, fmt.Errorf("%w: unknown comparison operator %d", ErrUnsupportedCond, c.Op)
	}
}

// evalBinaryCondValueWith evaluates AND and OR using SQL three-valued logic.
func evalBinaryCondValueWith(c *planner.ResolvedBinaryCond, evalFn exprEvalFunc) (condResult, error) {
	left, err := evalCondValueWith(c.Left, evalFn)
	if err != nil {
		return condResult{}, err
	}
	right, err := evalCondValueWith(c.Right, evalFn)
	if err != nil {
		return condResult{}, err
	}
	switch c.Op {
	case planner.OpAnd:
		if (!left.unknown && !left.value) || (!right.unknown && !right.value) {
			return condResult{value: false}, nil
		}
		if left.unknown || right.unknown {
			return condResult{unknown: true}, nil
		}
		return condResult{value: true}, nil
	case planner.OpOr:
		if (!left.unknown && left.value) || (!right.unknown && right.value) {
			return condResult{value: true}, nil
		}
		if left.unknown || right.unknown {
			return condResult{unknown: true}, nil
		}
		return condResult{value: false}, nil
	default:
		return condResult{}, fmt.Errorf("%w: unknown binary condition operator %d", ErrUnsupportedCond, c.Op)
	}
}

// evalLikeValueWith evaluates a LIKE predicate and preserves NULL as UNKNOWN.
func evalLikeValueWith(c *planner.ResolvedLike, evalFn exprEvalFunc) (condResult, error) {
	leftVal, err := evalFn(c.Left)
	if err != nil {
		return condResult{}, err
	}
	patternVal, err := evalFn(c.Pattern)
	if err != nil {
		return condResult{}, err
	}
	if leftVal == nil || patternVal == nil {
		return condResult{unknown: true}, nil
	}
	str, ok := leftVal.(string)
	if !ok {
		return condResult{}, fmt.Errorf("%w: LIKE left operand must be a string, got %T", ErrTypeMismatch, leftVal)
	}
	pattern, ok := patternVal.(string)
	if !ok {
		return condResult{}, ErrInvalidLikePattern
	}
	matched := matchLike(str, pattern)
	if c.Negated {
		return condResult{value: !matched}, nil
	}
	return condResult{value: matched}, nil
}

// matchLike implements SQL LIKE pattern matching over Unicode runes.
// '%' matches zero or more characters, '_' matches exactly one Unicode character.
// SQL LIKE is case-sensitive according to the SQL standard.
func matchLike(str, pattern string) bool {
	s := []rune(str)
	p := []rune(pattern)
	sIdx, pIdx := 0, 0
	starIdx := -1
	sMatch := 0

	for sIdx < len(s) {
		switch {
		case pIdx < len(p) && p[pIdx] == '%':
			starIdx = pIdx
			sMatch = sIdx
			pIdx++
		case pIdx < len(p) && (p[pIdx] == '_' || p[pIdx] == s[sIdx]):
			sIdx++
			pIdx++
		case starIdx != -1:
			pIdx = starIdx + 1
			sMatch++
			sIdx = sMatch
		default:
			return false
		}
	}

	for pIdx < len(p) && p[pIdx] == '%' {
		pIdx++
	}

	return pIdx == len(p)
}

// evalIsNull evaluates an IS [NOT] NULL predicate against a row.
func evalIsNull(c *planner.ResolvedIsNull, r row) (bool, error) {
	return evalIsNullWith(c, func(e planner.ResolvedExpr) (any, error) {
		return evalExpr(e, r)
	})
}

// evalIsNullWith evaluates an IS [NOT] NULL predicate.
func evalIsNullWith(c *planner.ResolvedIsNull, evalFn exprEvalFunc) (bool, error) {
	val, err := evalFn(c.Expr)
	if err != nil {
		return false, err
	}
	isNull := val == nil
	if c.Negated {
		return !isNull, nil
	}
	return isNull, nil
}

// evalInValueWith evaluates an IN predicate and preserves NULL as UNKNOWN.
func evalInValueWith(c *planner.ResolvedIn, evalFn exprEvalFunc) (condResult, error) {
	left, err := evalFn(c.Expr)
	if err != nil {
		return condResult{}, err
	}
	if left == nil {
		return condResult{unknown: true}, nil
	}
	found := false
	hasNull := false
	for _, vExpr := range c.Values {
		right, err := evalFn(vExpr)
		if err != nil {
			return condResult{}, err
		}
		if right == nil {
			hasNull = true
			continue
		}
		cmp, err := compareValues(left, right)
		if err != nil {
			return condResult{}, err
		}
		if cmp == 0 {
			found = true
			break
		}
	}
	if !found && hasNull {
		return condResult{unknown: true}, nil
	}
	if c.Negated {
		return condResult{value: !found}, nil
	}
	return condResult{value: found}, nil
}

// evalBetweenValueWith evaluates a BETWEEN predicate and preserves NULL as UNKNOWN.
func evalBetweenValueWith(c *planner.ResolvedBetween, evalFn exprEvalFunc) (condResult, error) {
	val, err := evalFn(c.Expr)
	if err != nil {
		return condResult{}, err
	}
	low, err := evalFn(c.Low)
	if err != nil {
		return condResult{}, err
	}
	high, err := evalFn(c.High)
	if err != nil {
		return condResult{}, err
	}
	if val == nil || low == nil || high == nil {
		return condResult{unknown: true}, nil
	}
	cmpLow, err := compareValues(val, low)
	if err != nil {
		return condResult{}, err
	}
	cmpHigh, err := compareValues(val, high)
	if err != nil {
		return condResult{}, err
	}
	between := cmpLow >= 0 && cmpHigh <= 0
	if c.Negated {
		return condResult{value: !between}, nil
	}
	return condResult{value: between}, nil
}

// isIntegerAny reports whether v is an integer type (int32 or int64).
func isIntegerAny(v any) bool {
	switch v.(type) {
	case int32, int64:
		return true
	default:
		return false
	}
}

// coerceIntegerResult converts an int64 arithmetic result to the integer type
// indicated by the planner's resolved type kind. Returns ErrNumericOverflow if
// the value overflows the target integer type.
func coerceIntegerResult(value int64, kind ast.DataTypeKind) (any, error) {
	switch kind {
	case ast.TypeInt:
		if value < math.MinInt32 || value > math.MaxInt32 {
			return nil, ErrNumericOverflow
		}
		return int32(value), nil
	case ast.TypeBigInt:
		return value, nil
	case ast.TypeDecimal:
		return ratToDecimal(new(big.Rat).SetInt64(value))
	default:
		return coerceResultByKind(float64(value), kind)
	}
}

// coerceResultByKind converts a float64 result to the appropriate Go type.
// Returns ErrNumericOverflow if an integer target type overflows or if f is NaN/Inf.
func coerceResultByKind(f float64, kind ast.DataTypeKind) (any, error) {
	switch kind {
	case ast.TypeInt:
		if math.IsNaN(f) || math.IsInf(f, 0) || f < math.MinInt32 || f > math.MaxInt32 {
			return nil, ErrNumericOverflow
		}
		return int32(f), nil
	case ast.TypeBigInt:
		if math.IsNaN(f) || math.IsInf(f, 0) || f < math.MinInt64 || f >= float64(uint64(1)<<63) {
			return nil, ErrNumericOverflow
		}
		return int64(f), nil
	case ast.TypeFloat:
		return float32(f), nil
	case ast.TypeDouble:
		return f, nil
	default:
		return f, nil
	}
}

// accumulateNumericGroup evaluates a numeric aggregate expression (for SUM or AVG)
// over group rows, respecting DISTINCT filtering. It returns the running sum and
// the count of non-NULL evaluated values.
func accumulateNumericGroup(fn *planner.ResolvedFunctionCall, groupRows []row) (sum float64, count int64, err error) {
	var seen map[any]struct{}
	if fn.Distinct {
		seen = make(map[any]struct{})
	}

	for _, r := range groupRows {
		v, err := evalExpr(fn.Args[0], r)
		if err != nil {
			return 0, 0, err
		}
		if v == nil {
			continue
		}
		if fn.Distinct {
			if _, ok := seen[v]; ok {
				continue
			}
			seen[v] = struct{}{}
		}
		f, err := toFloat64(v)
		if err != nil {
			return 0, 0, err
		}
		sum += f
		count++
	}
	return sum, count, nil
}
