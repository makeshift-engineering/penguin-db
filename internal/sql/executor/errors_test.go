package executor

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/makeshift-engineering/penguin-db/internal/bridge/catalog"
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
		errors.New("kv: storage server unavailable: connection error: desc = transport: Error while dialing"),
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
		{"unknown error", errors.New("kv: storage server unavailable"), diagnostic.Code(4999)},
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
			err:  fmt.Errorf("executor: evaluating INSERT value: executor: converting value for column %q: %w", "price", ErrTypeMismatch),
			want: `column "price": ` + ErrTypeMismatch.Error()[len("executor: "):],
		},
		{
			name: "update conversion",
			err:  fmt.Errorf("executor: converting updated value for column %q: %w", "qty", ErrNumericOverflow),
			want: `column "qty": ` + ErrNumericOverflow.Error()[len("executor: "):],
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
