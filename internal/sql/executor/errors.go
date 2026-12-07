package executor

import (
	"errors"
	"fmt"
	"strings"

	"github.com/makeshift-engineering/penguin-db/internal/bridge/catalog"
	"github.com/makeshift-engineering/penguin-db/internal/sql/diagnostic"
	"github.com/makeshift-engineering/penguin-db/internal/sql/planner"
)

// Executor diagnostic codes occupy the 4000-4999 range.
const (
	CodeNullPrimaryKey               diagnostic.Code = 4001
	CodeNotNullViolation             diagnostic.Code = 4002
	CodeDuplicateKey                 diagnostic.Code = 4003
	CodeTypeMismatch                 diagnostic.Code = 4004
	CodeDivisionByZero               diagnostic.Code = 4005
	CodeUnsupportedPlan              diagnostic.Code = 4006
	CodeVarcharTooLong               diagnostic.Code = 4007
	CodeUnsupportedExpression        diagnostic.Code = 4008
	CodeUnsupportedCondition         diagnostic.Code = 4009
	CodeUnsupportedRelationalNode    diagnostic.Code = 4010
	CodeUnsupportedAggregateFunction diagnostic.Code = 4011
	CodeColumnCountMismatch          diagnostic.Code = 4012
	CodeInvalidLikePattern           diagnostic.Code = 4013
	CodeNumericOverflow              diagnostic.Code = 4014
	CodePKColumnNotFound             diagnostic.Code = 4015
	CodeSchemaViolation              diagnostic.Code = 4016

	// CodeUnknown is returned by ErrorCode for errors that are not SQL
	// errors, such as storage outages and context cancellation.
	CodeUnknown diagnostic.Code = 4999
)

// Sentinel errors returned by the executor.
var (
	// ErrNullPrimaryKey is returned when an INSERT or UPDATE produces a
	// NULL value for a primary key column.
	ErrNullPrimaryKey = errors.New("executor: NULL value in primary key column")

	// ErrNotNullViolation is returned when an INSERT or UPDATE attempts
	// to write NULL into a NOT NULL column.
	ErrNotNullViolation = errors.New("executor: NOT NULL constraint violation")

	// ErrDuplicateKey is returned when an INSERT would overwrite an
	// existing primary key.
	ErrDuplicateKey = errors.New("executor: duplicate primary key")

	// ErrTypeMismatch is returned when a value cannot be converted to the
	// target column type.
	ErrTypeMismatch = errors.New("executor: type mismatch")

	// ErrDivisionByZero is returned when a division or modulo expression
	// encounters a zero denominator.
	ErrDivisionByZero = errors.New("executor: division by zero")

	// ErrNumericOverflow is returned when arithmetic exceeds the supported
	// range of its integer result type.
	ErrNumericOverflow = errors.New("executor: numeric overflow")

	// ErrUnsupportedPlan is returned when Execute receives a plan type
	// it does not know how to handle.
	ErrUnsupportedPlan = errors.New("executor: unsupported plan type")

	// ErrVarcharTooLong is returned when a string value exceeds the
	// column's declared VARCHAR length.
	ErrVarcharTooLong = errors.New("executor: value exceeds VARCHAR length")

	// ErrUnsupportedExpr is returned when evalExpr encounters an
	// expression type it does not handle.
	ErrUnsupportedExpr = errors.New("executor: unsupported expression type")

	// ErrUnsupportedCond is returned when evalCond encounters a
	// condition type it does not handle.
	ErrUnsupportedCond = errors.New("executor: unsupported condition type")

	// ErrUnsupportedRelNode is returned when the query executor encounters
	// a RelNode type it does not handle.
	ErrUnsupportedRelNode = errors.New("executor: unsupported relational node type")

	// ErrUnsupportedAggFunc is returned when an aggregate function name
	// is not recognized by the executor.
	ErrUnsupportedAggFunc = errors.New("executor: unsupported aggregate function")

	// ErrColumnCountMismatch is returned when the number of values in an
	// INSERT row does not match the number of target columns.
	ErrColumnCountMismatch = errors.New("executor: column count mismatch")

	// ErrInvalidLikePattern is returned when a LIKE pattern operand is
	// not a string.
	ErrInvalidLikePattern = errors.New("executor: LIKE pattern must be a string")
)

// SpannedError binds an execution error to a source diagnostic.Span.
type SpannedError struct {
	Err  error
	Span diagnostic.Span
}

func (e *SpannedError) Error() string {
	return e.Err.Error()
}

func (e *SpannedError) Unwrap() error {
	return e.Err
}

func (e *SpannedError) ErrorSpan() diagnostic.Span {
	return e.Span
}

// withSpan attaches a span to err unless err already carries a valid span.
func withSpan(err error, span diagnostic.Span) error {
	if err == nil || span.Start.Line <= 0 {
		return err
	}
	type spanned interface {
		ErrorSpan() diagnostic.Span
	}
	var sp spanned
	if errors.As(err, &sp) && sp.ErrorSpan().Start.Line > 0 {
		return err
	}
	return &SpannedError{Err: err, Span: span}
}

// ExecutionDiagnosticError wraps an executor error with structured compiler diagnostics,
// including line, column, source code snippet, and carets (^^^^).
type ExecutionDiagnosticError struct {
	Diagnostic *diagnostic.Diagnostic
	Err        error
}

func (e *ExecutionDiagnosticError) Error() string {
	if e.Diagnostic != nil {
		return e.Diagnostic.FullString()
	}
	return e.Err.Error()
}

func (e *ExecutionDiagnosticError) Unwrap() error {
	return e.Err
}

func (e *ExecutionDiagnosticError) As(target any) bool {
	if d, ok := target.(**diagnostic.Diagnostic); ok {
		*d = e.Diagnostic
		return true
	}
	return errors.As(e.Err, target)
}

func (e *ExecutionDiagnosticError) ErrorSpan() diagnostic.Span {
	if e.Diagnostic != nil {
		return e.Diagnostic.Span
	}
	return diagnostic.Span{}
}

// ErrorCode maps an executor or catalog sentinel error to its diagnostic.Code,
// returning CodeUnknown for unrecognised and infrastructure errors.
func ErrorCode(err error) diagnostic.Code {
	switch {
	case errors.Is(err, ErrNullPrimaryKey):
		return CodeNullPrimaryKey
	case errors.Is(err, ErrNotNullViolation):
		return CodeNotNullViolation
	case errors.Is(err, ErrDuplicateKey):
		return CodeDuplicateKey
	case errors.Is(err, ErrDivisionByZero):
		return CodeDivisionByZero
	case errors.Is(err, ErrNumericOverflow):
		return CodeNumericOverflow
	case errors.Is(err, ErrVarcharTooLong):
		return CodeVarcharTooLong
	case errors.Is(err, ErrTypeMismatch):
		return CodeTypeMismatch
	case errors.Is(err, ErrColumnCountMismatch):
		return CodeColumnCountMismatch
	case errors.Is(err, ErrInvalidLikePattern):
		return CodeInvalidLikePattern
	case errors.Is(err, ErrUnsupportedPlan):
		return CodeUnsupportedPlan
	case errors.Is(err, ErrUnsupportedExpr):
		return CodeUnsupportedExpression
	case errors.Is(err, ErrUnsupportedCond):
		return CodeUnsupportedCondition
	case errors.Is(err, ErrUnsupportedRelNode):
		return CodeUnsupportedRelationalNode
	case errors.Is(err, ErrUnsupportedAggFunc):
		return CodeUnsupportedAggregateFunction
	case errors.Is(err, catalog.ErrDatabaseExists):
		return planner.CodeDuplicateDatabase
	case errors.Is(err, catalog.ErrTableExists):
		return planner.CodeDuplicateTable
	case errors.Is(err, catalog.ErrDatabaseNotFound), errors.Is(err, catalog.ErrCatalogDBMissing):
		return planner.CodeUnknownDatabase
	case errors.Is(err, catalog.ErrTableNotFound):
		return planner.CodeUnknownTable
	case errors.Is(err, catalog.ErrColumnNotFound):
		return planner.CodeUnknownAlterColumn
	case errors.Is(err, catalog.ErrPKColumnNotFound):
		return CodePKColumnNotFound
	case errors.Is(err, catalog.ErrDuplicateColumn):
		return planner.CodeDuplicateColumn
	case errors.Is(err, catalog.ErrCannotDropPKColumn):
		return planner.CodeCannotDropPKColumn
	case errors.Is(err, catalog.ErrSchemaViolation):
		return CodeSchemaViolation
	case errors.Is(err, catalog.ErrUnsupportedAlter):
		return planner.CodeUnsupportedAlter
	default:
		return CodeUnknown
	}
}

// opError records what the executor was doing when err happened. Its
// Error text is "executor: <op>: <err>", which keeps logs informative, but
// CleanErrorMessage leaves the operation out of the message users see and
// keeps only subject (such as column "price") when one is set.
type opError struct {
	op      string
	subject string
	err     error
}

func (e *opError) Error() string {
	if e.op == "" {
		return "executor: " + e.err.Error()
	}
	return "executor: " + e.op + ": " + e.err.Error()
}

func (e *opError) Unwrap() error { return e.err }

// wrapOp wraps err with the operation described by format and args.
func wrapOp(err error, format string, args ...any) error {
	if err == nil {
		return nil
	}
	return &opError{op: fmt.Sprintf(format, args...), err: err}
}

// wrapColumn is wrapOp for an operation on one column. The column name stays
// in the user facing message.
func wrapColumn(err error, format, column string) error {
	if err == nil {
		return nil
	}
	return &opError{
		op:      fmt.Sprintf(format, column),
		subject: fmt.Sprintf("column %q", column),
		err:     err,
	}
}

// packagePrefixes are the prefixes that sentinel and wrapped error messages
// of the SQL layers start with. They are noise to an end user.
var packagePrefixes = []string{"executor: ", "catalog: ", "kv: ", "planner: "}

// CleanErrorMessage returns the user facing text of an execution error:
// the message without the executor's operation context and without package
// prefixes.
func CleanErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	return userMessage(err)
}

// cleanMessager is implemented by the executor's own error wrappers, which
// know how to turn themselves into user facing text.
type cleanMessager interface {
	error
	cleanMessage() string
}

func (e *opError) cleanMessage() string {
	inner := userMessage(e.err)
	if e.subject != "" {
		return e.subject + ": " + inner
	}
	return inner
}

func (e *SpannedError) cleanMessage() string {
	return userMessage(e.Err)
}

func (e *ExecutionDiagnosticError) cleanMessage() string {
	if e.Diagnostic != nil {
		return e.Diagnostic.Msg
	}
	return userMessage(e.Err)
}

func userMessage(err error) string {
	// errors.As finds the outermost executor wrapper. Any other wrapper in
	// front of it, such as fmt.Errorf with %w, has text that ends with the
	// executor wrapper's text, so clean the part in front and the executor
	// wrapper separately. When err is itself the executor wrapper, the part
	// in front is empty.
	var cm cleanMessager
	if errors.As(err, &cm) {
		if head, ok := strings.CutSuffix(err.Error(), cm.Error()); ok {
			return stripPackagePrefixes(head) + cm.cleanMessage()
		}
	}
	return stripPackagePrefixes(err.Error())
}

// stripPackagePrefixes removes leading package prefixes, and the ones that
// follow a ": " separator inside the message.
func stripPackagePrefixes(msg string) string {
	for changed := true; changed; {
		changed = false
		for _, prefix := range packagePrefixes {
			if trimmed, ok := strings.CutPrefix(msg, prefix); ok {
				msg, changed = trimmed, true
			}
		}
	}
	for _, prefix := range packagePrefixes {
		msg = strings.ReplaceAll(msg, ": "+prefix, ": ")
	}
	return msg
}

func enrichExecutorError(err error, plan planner.Plan) error {
	if err == nil {
		return nil
	}
	var existingDiag *diagnostic.Diagnostic
	if errors.As(err, &existingDiag) && existingDiag != nil {
		return err
	}

	var span diagnostic.Span
	type spanned interface {
		ErrorSpan() diagnostic.Span
	}
	var sp spanned
	if errors.As(err, &sp) {
		span = sp.ErrorSpan()
	}
	if span.Start.Line <= 0 && plan != nil {
		span = plan.PlanSpan()
	}
	if span.Start.Line <= 0 {
		return err
	}

	var src *diagnostic.Source
	if plan != nil {
		src = plan.PlanSource()
	}

	code := ErrorCode(err)
	if code == CodeUnknown {
		// Infrastructure error (context, kv, gRPC): leave it unwrapped so the
		// wire layer can sanitise it and assign the correct SQLSTATE.
		return err
	}
	msg := CleanErrorMessage(err)

	diag := &diagnostic.Diagnostic{
		Severity: diagnostic.SeverityError,
		Code:     code,
		Category: "Runtime Error",
		Span:     span,
		Msg:      msg,
		Source:   src,
	}

	return &ExecutionDiagnosticError{
		Diagnostic: diag,
		Err:        err,
	}
}

// spanDivByZero attaches rightExpr's span to err when err is ErrDivisionByZero
// and rightExpr carries a valid source span.
func spanDivByZero(err error, rightExpr planner.ResolvedExpr) error {
	if errors.Is(err, ErrDivisionByZero) && rightExpr != nil && rightExpr.Span().Start.Line > 0 {
		return withSpan(err, rightExpr.Span())
	}
	return err
}
