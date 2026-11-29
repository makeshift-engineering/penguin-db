package wire

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/makeshift-engineering/penguin-db/internal/sql/diagnostic"
	"github.com/makeshift-engineering/penguin-db/internal/sql/executor"
	"github.com/makeshift-engineering/penguin-db/internal/sql/lexer"
	"github.com/makeshift-engineering/penguin-db/internal/sql/parser"
	"github.com/makeshift-engineering/penguin-db/internal/sql/planner"
)

// diagCodeToSQLSTATE maps PenguinDB diagnostic codes to PostgreSQL SQLSTATE
// codes. Lexer and parser codes map to 42601 (syntax_error). Planner codes
// are mapped to granular SQLSTATE values matching PostgreSQL conventions.
func diagCodeToSQLSTATE(code diagnostic.Code) string {
	switch code {
	// ── Lexer (1000–1999) ────────────────────────────────────────────────
	case lexer.CodeUnexpectedChar:
		return "42601" // syntax_error
	case lexer.CodeUnterminatedString:
		return "42601"
	case lexer.CodeUnterminatedComment:
		return "42601"

	// ── Parser (2000–2999) ───────────────────────────────────────────────
	case parser.CodeUnexpectedToken,
		parser.CodeUnexpectedEOF,
		parser.CodeInvalidDataType,
		parser.CodeInvalidAlterAction,
		parser.CodeInvalidJoinType,
		parser.CodeExpectedExpression,
		parser.CodeExpectedCondition,
		parser.CodeInvalidIntegerLiteral,
		parser.CodeMalformedStatement:
		return "42601" // syntax_error

	// ── Planner / Semantic (3000–3999) ───────────────────────────────────
	case planner.CodeNoActiveDatabase:
		return "3D000" // invalid_catalog_name
	case planner.CodeUnknownDatabase:
		return "3D000" // invalid_catalog_name
	case planner.CodeUnknownTable:
		return "42P01" // undefined_table
	case planner.CodeDuplicateTableBinding:
		return "42712" // duplicate_alias
	case planner.CodeUnknownTableBinding:
		return "42P01" // undefined_table
	case planner.CodeUnknownColumn:
		return "42703" // undefined_column
	case planner.CodeAmbiguousColumn:
		return "42702" // ambiguous_column
	case planner.CodeUnsupportedJoinType:
		return "0A000" // feature_not_supported
	case planner.CodeUnknownFunction:
		return "42883" // undefined_function
	case planner.CodeInvalidFunctionArgs:
		return "42804" // datatype_mismatch
	case planner.CodeTypeMismatch:
		return "42804" // datatype_mismatch
	case planner.CodeNonNumericOperand:
		return "42804" // datatype_mismatch
	case planner.CodeNonBooleanCondition:
		return "42804" // datatype_mismatch
	case planner.CodeLiteralOverflow:
		return "22003" // numeric_value_out_of_range
	case planner.CodeNonStringOperand:
		return "42804" // datatype_mismatch
	case planner.CodeUnsupportedExpression,
		planner.CodeUnsupportedCondition:
		return "0A000" // feature_not_supported
	case planner.CodeDuplicateColumn:
		return "42701" // duplicate_column
	case planner.CodeInvalidDefaultValue:
		return "22P02" // invalid_text_representation
	case planner.CodeUnknownAlterColumn:
		return "42703" // undefined_column
	case planner.CodeCannotDropPKColumn:
		return "42P16" // invalid_table_definition
	case planner.CodeDuplicateDatabase:
		return "42P04" // duplicate_database
	case planner.CodeDuplicateTable:
		return "42P07" // duplicate_table
	case planner.CodeUnsupportedDataType:
		return "0A000" // feature_not_supported
	case planner.CodeUnsupportedConstraint:
		return "0A000" // feature_not_supported
	case planner.CodeUnsupportedAlter:
		return "0A000" // feature_not_supported
	case planner.CodeInvalidAlterAction:
		return "42601" // syntax_error (bad ALTER action)
	case planner.CodeColumnCountMismatch:
		return "42601" // syntax_error
	case planner.CodeUnknownInsertColumn:
		return "42703" // undefined_column
	case planner.CodeDuplicateInsertColumn:
		return "42701" // duplicate_column
	case planner.CodeAggregateInWhere:
		return "42803" // grouping_error
	case planner.CodeMissingGroupBy:
		return "42803" // grouping_error
	case planner.CodeAggregateWithoutFrom:
		return "42803" // grouping_error
	case planner.CodeWhereWithoutFrom:
		return "42P10" // invalid_column_reference
	case planner.CodeEmptyStarExpansion:
		return "42P10" // invalid_column_reference
	case planner.CodeOrdinalOutOfRange:
		return "42P10" // invalid_column_reference
	case planner.CodeAggregateInJoin:
		return "42803" // grouping_error
	case planner.CodeNonOrderableType:
		return "42804" // datatype_mismatch
	case planner.CodeInvalidForeignKey:
		return "42830" // invalid_foreign_key
	case planner.CodeDuplicateSetColumn:
		return "42701" // duplicate_column
	case planner.CodeNegativeLimit:
		return "2201W" // invalid_row_count_in_limit_clause
	case planner.CodeInvalidInsertPlan:
		return "XX000" // internal_error
	case planner.CodeNestedAggregate:
		return "42803" // grouping_error
	case planner.CodeNullComparison:
		return "01003" // warning: null_value_eliminated_in_set_function
	case planner.CodeNullInList:
		return "01003"
	case planner.CodeNullAggregate:
		return "01003"

	// ── Executor (4000–4999) ─────────────────────────────────────────────
	case executor.CodeNullPrimaryKey,
		executor.CodeNotNullViolation:
		return "23502" // not_null_violation
	case executor.CodeDuplicateKey:
		return "23505" // unique_violation
	case executor.CodeTypeMismatch:
		return "42804" // datatype_mismatch
	case executor.CodeDivisionByZero:
		return "22012" // division_by_zero
	case executor.CodeNumericOverflow:
		return "22003" // numeric_value_out_of_range
	case executor.CodeUnsupportedPlan,
		executor.CodeUnsupportedExpression,
		executor.CodeUnsupportedCondition,
		executor.CodeUnsupportedRelationalNode:
		return "0A000" // feature_not_supported
	case executor.CodeVarcharTooLong:
		return "22001" // string_data_right_truncation
	case executor.CodeUnsupportedAggregateFunction:
		return "42883" // undefined_function
	case executor.CodeColumnCountMismatch:
		return "42611" // invalid_column_definition
	case executor.CodeInvalidLikePattern:
		return "22025" // invalid_escape_sequence
	case executor.CodePKColumnNotFound:
		return "42703" // undefined_column
	case executor.CodeSchemaViolation:
		return "42P16" // invalid_table_definition

	case planner.CodeMalformedAST:
		return "XX000" // internal_error

	default:
		return "42000" // syntax_error_or_access_rule_violation
	}
}

// severityToWire converts a diagnostic.Severity to the PostgreSQL wire
// severity string used in ErrorResponse and NoticeResponse packets.
func severityToWire(s diagnostic.Severity) string {
	switch s {
	case diagnostic.SeverityError:
		return "ERROR"
	case diagnostic.SeverityWarning:
		return "WARNING"
	case diagnostic.SeverityHint:
		return "NOTICE"
	default:
		return "ERROR"
	}
}

// diagToWireError converts a single diagnostic.Diagnostic into a WireError
// with the correct SQLSTATE code and, when a source snippet is available,
// fills the Detail and Position fields so psql can render a caret pointer.
func diagToWireError(d *diagnostic.Diagnostic) *WireError {
	msg := fmt.Sprintf("[E%d] %s: %s", int(d.Code), d.Category, d.Msg)
	if d.Span.Start.Line > 0 && d.Span.Start.Col > 0 {
		msg = fmt.Sprintf("%d:%d: [E%d] %s: %s", d.Span.Start.Line, d.Span.Start.Col, int(d.Code), d.Category, d.Msg)
	}

	we := &WireError{
		Severity: severityToWire(d.Severity),
		Code:     diagCodeToSQLSTATE(d.Code),
		Message:  msg,
	}

	// PostgreSQL Position is a 1-based character offset from the start of the
	// query string. psql uses it to render the caret on the correct line.
	if d.Span.Start.Offset >= 0 && d.Span.Start.Line > 0 {
		if d.Source != nil && d.Span.Start.Offset <= len(d.Source.Text) {
			we.Position = utf8.RuneCountInString(d.Source.Text[:d.Span.Start.Offset]) + 1
		} else {
			we.Position = d.Span.Start.Offset + 1
		}
	}

	// Include the source snippet as Detail for clients that display it.
	if snip := d.Snippet(); snip != "" {
		we.Detail = snip
	}

	return we
}

// diagListToWireError selects the first error-severity diagnostic from the
// list and converts it into a WireError. If additional errors exist, a
// count is appended to the Detail field.
func diagListToWireError(dl diagnostic.List) *WireError {
	var first *diagnostic.Diagnostic
	var errorCount int
	for _, d := range dl {
		if d.Severity == diagnostic.SeverityError {
			errorCount++
			if first == nil {
				first = d
			}
		}
	}
	if first == nil {
		return nil
	}

	we := diagToWireError(first)
	if errorCount > 1 {
		extra := fmt.Sprintf("\n... and %d more error(s)", errorCount-1)
		we.Detail += extra
	}
	return we
}

// execErrToWireError converts an executor runtime error into a WireError
// with an appropriate SQLSTATE code. Internal details that are unsafe for
// end-user display are sanitised.
func execErrToWireError(err error) *WireError {
	var d *diagnostic.Diagnostic
	if errors.As(err, &d) && d != nil {
		return diagToWireError(d)
	}

	we := &WireError{Severity: "ERROR"}

	switch {
	case errors.Is(err, context.DeadlineExceeded):
		we.Code = "57014" // query_canceled
		we.Message = "query execution timed out"
	case errors.Is(err, context.Canceled):
		we.Code = "57014" // query_canceled
		we.Message = "query execution canceled"
	default:
		if code := executor.ErrorCode(err); code != diagnostic.Code(4999) {
			we.Code = diagCodeToSQLSTATE(code)
			we.Message = fmt.Sprintf("[E%d] %s", int(code), executor.CleanErrorMessage(err))
		} else {
			we.Message = sanitiseInternalError(err)
			switch we.Message {
			case "storage server unavailable":
				// Retryable outage of the backing store, distinct from a server bug.
				we.Code = "08006" // connection_failure
			case "invalid argument":
				we.Code = "22023" // invalid_parameter_value
			default:
				we.Code = "XX000" // internal_error
			}
		}
	}

	return we
}

// sanitiseInternalError returns a generic message for unexpected errors,
// preventing internal implementation details from leaking to the client.
func sanitiseInternalError(err error) string {
	if err == nil {
		return "internal server error"
	}

	msg := executor.CleanErrorMessage(err)

	// If the message contains gRPC error traces, sanitize them
	if strings.Contains(msg, "rpc error:") || strings.Contains(msg, "grpc.") {
		if strings.Contains(msg, "unavailable") || strings.Contains(msg, "connection refused") {
			return "storage server unavailable"
		}
		return "storage service error"
	}

	// Check for well-known user-safe error messages.
	for _, safe := range []string{
		"storage server unavailable",
		"precondition failed",
		"invalid argument",
		"internal storage error",
	} {
		if strings.Contains(msg, safe) {
			return safe
		}
	}

	return "internal server error"
}
