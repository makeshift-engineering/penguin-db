package executor

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/makeshift-engineering/penguin-db/internal/bridge/catalog"
	"github.com/makeshift-engineering/penguin-db/internal/bridge/kv"
	"github.com/makeshift-engineering/penguin-db/internal/sql/diagnostic"
	"github.com/makeshift-engineering/penguin-db/internal/sql/planner"
)

func TestEnrichExecutorError_LeavesInfrastructureErrorsUnwrapped(t *testing.T) {
	span := diagnostic.Span{
		Start: diagnostic.Pos{Line: 1, Col: 1, Offset: 0},
		End:   diagnostic.Pos{Line: 1, Col: 10, Offset: 9},
	}
	plan := &planner.QueryPlan{}
	plan.SetPlanSpan(span)
	plan.SetPlanSource(&diagnostic.Source{Name: "query", Text: "SELECT 1;"})

	infraErrs := []error{
		context.Canceled,
		context.DeadlineExceeded,
		fmt.Errorf("executor: scanning: %w", context.DeadlineExceeded),
		fmt.Errorf("%w: connection error: desc = transport: Error while dialing", kv.ErrUnavailable),
		wrapOp(fmt.Errorf("%w: key too large", kv.ErrInvalidArgument), "writing INSERT"),
	}

	for _, orig := range infraErrs {
		got := enrichExecutorError(orig, plan)
		if !errors.Is(got, orig) || got.Error() != orig.Error() {
			t.Errorf("expected infrastructure error %v to be returned unwrapped, got %T (%v)", orig, got, got)
		}
		var d *diagnostic.Diagnostic
		if errors.As(got, &d) {
			t.Errorf("expected no diagnostic on infrastructure error %v, got %+v", orig, d)
		}
	}
}

func TestErrorCodeForExecutorError_CatalogCodes(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want diagnostic.Code
	}{
		{"ErrColumnNotFound", catalog.ErrColumnNotFound, planner.CodeUnknownAlterColumn},
		{"ErrPKColumnNotFound", catalog.ErrPKColumnNotFound, CodePKColumnNotFound},
		{"ErrDuplicateColumn", catalog.ErrDuplicateColumn, planner.CodeDuplicateColumn},
		{"ErrCannotDropPKColumn", catalog.ErrCannotDropPKColumn, planner.CodeCannotDropPKColumn},
		{"ErrSchemaViolation", catalog.ErrSchemaViolation, CodeSchemaViolation},
		{"unknown error", kv.ErrUnavailable, CodeUnknown},
		{"wrapped sentinel", wrapOp(ErrDivisionByZero, "evaluating WHERE"), CodeDivisionByZero},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ErrorCode(tt.err); got != tt.want {
				t.Errorf("ErrorCode(%v) = %d, want %d", tt.err, got, tt.want)
			}
		})
	}
}

func TestCleanErrorMessage_KeepsColumnContext(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "insert conversion",
			err:  wrapOp(wrapColumn(ErrTypeMismatch, "converting value for column %q", "price"), "evaluating INSERT value"),
			want: `column "price": ` + ErrTypeMismatch.Error()[len("executor: "):],
		},
		{
			name: "update conversion",
			err:  wrapColumn(ErrNumericOverflow, "converting updated value for column %q", "qty"),
			want: `column "qty": ` + ErrNumericOverflow.Error()[len("executor: "):],
		},
		{
			name: "operation context is dropped",
			err:  wrapOp(wrapOp(fmt.Errorf("%w: in \"d\".\"t\"", ErrDuplicateKey), "checking PK existence"), "writing INSERT"),
			want: ErrDuplicateKey.Error()[len("executor: "):] + `: in "d"."t"`,
		},
		{
			name: "operation below a plain wrapper",
			err:  fmt.Errorf("projection: %w", wrapOp(ErrDivisionByZero, "evaluating projection item %d", 0)),
			want: "projection: " + ErrDivisionByZero.Error()[len("executor: "):],
		},
		{
			name: "span wrapper",
			err:  withSpan(wrapOp(ErrDivisionByZero, "evaluating WHERE"), diagnostic.Span{Start: diagnostic.Pos{Line: 1, Col: 1}}),
			want: ErrDivisionByZero.Error()[len("executor: "):],
		},
		{
			name: "diagnostic below a plain wrapper",
			err: fmt.Errorf("projection: %w", &ExecutionDiagnosticError{
				Diagnostic: &diagnostic.Diagnostic{Msg: "division by zero", Span: diagnostic.Span{Start: diagnostic.Pos{Line: 1, Col: 8}}},
				Err:        wrapOp(ErrDivisionByZero, "evaluating projection item %d", 0),
			}),
			want: "projection: division by zero",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := CleanErrorMessage(tc.err); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
