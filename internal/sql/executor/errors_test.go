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
		if got != orig {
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
