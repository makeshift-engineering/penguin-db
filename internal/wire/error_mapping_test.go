package wire

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	goast "go/ast"
	goparser "go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/makeshift-engineering/penguin-db/internal/bridge/catalog"
	"github.com/makeshift-engineering/penguin-db/internal/bridge/kv"
	"github.com/makeshift-engineering/penguin-db/internal/sql/diagnostic"
	"github.com/makeshift-engineering/penguin-db/internal/sql/executor"
	"github.com/makeshift-engineering/penguin-db/internal/sql/lexer"
	"github.com/makeshift-engineering/penguin-db/internal/sql/parser"
	"github.com/makeshift-engineering/penguin-db/internal/sql/planner"
)

func TestDiagCodeToSQLSTATE(t *testing.T) {
	tests := []struct {
		code diagnostic.Code
		want string
	}{
		{lexer.CodeUnexpectedChar, "42601"},
		{lexer.CodeUnterminatedString, "42601"},
		{parser.CodeUnexpectedToken, "42601"},
		{parser.CodeExpectedExpression, "42601"},
		{planner.CodeUnknownTable, "42P01"},
		{planner.CodeUnknownColumn, "42703"},
		{planner.CodeAmbiguousColumn, "42702"},
		{planner.CodeNoActiveDatabase, "3D000"},
		{planner.CodeTypeMismatch, "42804"},
		{planner.CodeDuplicateDatabase, "42P04"},
		{planner.CodeDuplicateTable, "42P07"},
		{planner.CodeAggregateInWhere, "42803"},
		{planner.CodeLiteralOverflow, "22003"},
		{planner.CodeNegativeLimit, "2201W"},
		{planner.CodeColumnCountMismatch, "42601"},
		{planner.CodeNullComparison, "01000"},
		{planner.CodeNullInList, "01000"},
		{planner.CodeNullAggregate, "01000"},
		{executor.CodeColumnCountMismatch, "42601"},
		{executor.CodeInvalidLikePattern, "42804"},
		{executor.CodePKColumnNotFound, "42703"},
		{executor.CodeSchemaViolation, "42P16"},
		{diagnostic.Code(99999), "XX000"},
	}

	for _, tt := range tests {
		got := diagCodeToSQLSTATE(tt.code)
		if got != tt.want {
			t.Errorf("diagCodeToSQLSTATE(%d) = %q, want %q", tt.code, got, tt.want)
		}
	}
}

func TestDiagToWireError(t *testing.T) {
	src := &diagnostic.Source{
		Name: "query",
		Text: "SELECT 42abc FROM users;",
	}
	d := &diagnostic.Diagnostic{
		Severity: diagnostic.SeverityError,
		Code:     parser.CodeUnexpectedToken,
		Category: "Syntax Error",
		Span: diagnostic.Span{
			Start: diagnostic.Pos{Line: 1, Col: 8, Offset: 7},
			End:   diagnostic.Pos{Line: 1, Col: 13, Offset: 12},
		},
		Msg:    `expected IDENTIFIER, got INTEGER "42"`,
		Source: src,
	}

	we := diagToWireError(d)
	if we.Severity != "ERROR" {
		t.Errorf("expected Severity ERROR, got %q", we.Severity)
	}
	if we.Code != "42601" {
		t.Errorf("expected Code 42601, got %q", we.Code)
	}
	expectedMsg := `1:8: [E2001] Syntax Error: expected IDENTIFIER, got INTEGER "42"`
	if we.Message != expectedMsg {
		t.Errorf("expected Message %q, got %q", expectedMsg, we.Message)
	}
	if we.Position != 8 { // 1-based offset: 7 + 1
		t.Errorf("expected Position 8, got %d", we.Position)
	}
	if !strings.Contains(we.Detail, "^") {
		t.Errorf("expected Detail to contain caret underline, got:\n%s", we.Detail)
	}

	// Test non-ASCII character offset conversion
	// 'café' has 4 runes, but 'é' is 2 bytes (bytes 3 and 4).
	// Query: "SELECT café + $;"
	// "SELECT " = 7 bytes / 7 runes
	// "café" = 5 bytes (c-a-f are 3 bytes, é is 2 bytes) / 4 runes
	// " + " = 3 bytes / 3 runes
	// Total byte offset before '$' is 7 + 5 + 3 = 15 bytes.
	// But in runes: 7 + 4 + 3 = 14 runes.
	// 1-based position for '$' should be 14 + 1 = 15, not 15 + 1 = 16.
	unicodeSrc := &diagnostic.Source{
		Name: "query",
		Text: "SELECT café + $;",
	}
	unicodeDiag := &diagnostic.Diagnostic{
		Severity: diagnostic.SeverityError,
		Code:     lexer.CodeUnexpectedChar,
		Category: "Syntax Error",
		Span: diagnostic.Span{
			Start: diagnostic.Pos{Line: 1, Col: 15, Offset: 15},
			End:   diagnostic.Pos{Line: 1, Col: 16, Offset: 16},
		},
		Msg:    `unexpected character '$'`,
		Source: unicodeSrc,
	}
	unicodeWE := diagToWireError(unicodeDiag)
	if unicodeWE.Position != 15 {
		t.Errorf("expected rune-based Position 15, got %d", unicodeWE.Position)
	}
}

func TestDiagListToWireError_Multiple(t *testing.T) {
	src := &diagnostic.Source{Name: "query", Text: "SELECT foo, bar"}
	dl := diagnostic.List{
		&diagnostic.Diagnostic{
			Severity: diagnostic.SeverityError,
			Code:     planner.CodeUnknownColumn,
			Category: "Semantic Error",
			Span:     diagnostic.Span{Start: diagnostic.Pos{Line: 1, Col: 8, Offset: 7}},
			Msg:      `column "foo" does not exist`,
			Source:   src,
		},
		&diagnostic.Diagnostic{
			Severity: diagnostic.SeverityError,
			Code:     planner.CodeUnknownColumn,
			Category: "Semantic Error",
			Span:     diagnostic.Span{Start: diagnostic.Pos{Line: 1, Col: 13, Offset: 12}},
			Msg:      `column "bar" does not exist`,
			Source:   src,
		},
	}

	we := diagListToWireError(dl)
	if we == nil {
		t.Fatal("expected non-nil WireError")
	}
	if we.Code != "42703" {
		t.Errorf("expected Code 42703, got %q", we.Code)
	}
	if !strings.Contains(we.Detail, "1 more error(s)") {
		t.Errorf("expected Detail to mention additional errors, got:\n%s", we.Detail)
	}
}

// TestDiagCodeToSQLSTATE_AllCodesMapped reads every diagnostic.Code constant
// declared by the SQL packages and checks that each one has an explicit
// SQLSTATE, so a new code cannot silently fall back to internal_error.
func TestDiagCodeToSQLSTATE_AllCodesMapped(t *testing.T) {
	seen := 0
	for _, dir := range []string{"../sql/lexer", "../sql/parser", "../sql/planner", "../sql/executor"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("reading %s: %v", dir, err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			file, err := goparser.ParseFile(token.NewFileSet(), filepath.Join(dir, name), nil, 0)
			if err != nil {
				t.Fatalf("parsing %s: %v", name, err)
			}
			for _, decl := range file.Decls {
				gen, ok := decl.(*goast.GenDecl)
				if !ok || gen.Tok != token.CONST {
					continue
				}
				for _, spec := range gen.Specs {
					vs := spec.(*goast.ValueSpec)
					sel, ok := vs.Type.(*goast.SelectorExpr)
					if !ok || sel.Sel.Name != "Code" {
						continue
					}
					for i, ident := range vs.Names {
						lit, ok := vs.Values[i].(*goast.BasicLit)
						if !ok || ident.Name == "CodeUnknown" {
							continue
						}
						n, err := strconv.Atoi(lit.Value)
						if err != nil {
							t.Fatalf("%s: %s has non integer value %s", dir, ident.Name, lit.Value)
						}
						seen++
						if _, ok := lookupSQLSTATE(diagnostic.Code(n)); !ok {
							t.Errorf("%s.%s (%d) has no SQLSTATE mapping in diagCodeToSQLSTATE", file.Name.Name, ident.Name, n)
						}
					}
				}
			}
		}
	}
	if seen < 50 {
		t.Fatalf("found only %d diagnostic codes; the source scan is probably broken", seen)
	}
}

func TestExecErrToWireError(t *testing.T) {
	t.Run("duplicate key", func(t *testing.T) {
		err := fmt.Errorf("executor: writing INSERT: %w: key already exists in \"mydb\".\"users\"", executor.ErrDuplicateKey)
		we := execErrToWireError(err)
		if we.Code != "23505" {
			t.Errorf("expected Code 23505, got %q", we.Code)
		}
		if !strings.Contains(we.Message, "[E4003]") || !strings.Contains(we.Message, "duplicate primary key") {
			t.Errorf("unexpected Message: %q", we.Message)
		}
		if strings.Contains(we.Message, "executor: ") {
			t.Errorf("message should not contain internal prefixes: %q", we.Message)
		}
	})

	t.Run("not null violation", func(t *testing.T) {
		err := fmt.Errorf("executor: %w: column \"email\"", executor.ErrNotNullViolation)
		we := execErrToWireError(err)
		if we.Code != "23502" {
			t.Errorf("expected Code 23502, got %q", we.Code)
		}
		if !strings.Contains(we.Message, "[E4002]") {
			t.Errorf("expected [E4002] in Message: %q", we.Message)
		}
	})

	t.Run("catalog table not found", func(t *testing.T) {
		err := catalog.ErrTableNotFound
		we := execErrToWireError(err)
		if we.Code != "42P01" {
			t.Errorf("expected Code 42P01, got %q", we.Code)
		}
	})

	t.Run("catalog PK column not found", func(t *testing.T) {
		we := execErrToWireError(catalog.ErrPKColumnNotFound)
		if we.Code != "42703" {
			t.Errorf("expected Code 42703, got %q", we.Code)
		}
		if !strings.Contains(we.Message, "[E4015]") {
			t.Errorf("expected [E4015] in Message, got %q", we.Message)
		}
	})

	t.Run("catalog schema violation", func(t *testing.T) {
		we := execErrToWireError(catalog.ErrSchemaViolation)
		if we.Code != "42P16" {
			t.Errorf("expected Code 42P16, got %q", we.Code)
		}
		if !strings.Contains(we.Message, "[E4016]") {
			t.Errorf("expected [E4016] in Message, got %q", we.Message)
		}
	})

	t.Run("storage error sanitization", func(t *testing.T) {
		err := fmt.Errorf("executor: writing INSERT: %w: panic: nil pointer dereference", kv.ErrStorage)
		we := execErrToWireError(err)
		if we.Code != "XX000" {
			t.Errorf("expected Code XX000, got %q", we.Code)
		}
		if we.Message != "storage service error" {
			t.Errorf("expected 'storage service error', got %q", we.Message)
		}
	})

	t.Run("storage server unavailable hides details", func(t *testing.T) {
		err := fmt.Errorf("executor: scanning for UPDATE: %w: connection refused to 10.0.0.1:50051", kv.ErrUnavailable)
		we := execErrToWireError(err)
		if we.Code != "08006" {
			t.Errorf("expected Code 08006, got %q", we.Code)
		}
		if we.Message != "storage server unavailable" {
			t.Errorf("expected safe message 'storage server unavailable', got %q", we.Message)
		}
	})

	t.Run("invalid argument maps to invalid_parameter_value", func(t *testing.T) {
		err := fmt.Errorf("executor: writing INSERT: %w: key too large", kv.ErrInvalidArgument)
		we := execErrToWireError(err)
		if we.Code != "22023" {
			t.Errorf("expected Code 22023, got %q", we.Code)
		}
		if we.Message != "invalid argument" {
			t.Errorf("expected 'invalid argument', got %q", we.Message)
		}
	})

	t.Run("precondition maps to object_not_in_prerequisite_state", func(t *testing.T) {
		we := execErrToWireError(fmt.Errorf("%w: engine closed", kv.ErrPrecondition))
		if we.Code != "55000" || we.Message != "precondition failed" {
			t.Errorf("expected 55000 'precondition failed', got %q %q", we.Code, we.Message)
		}
	})

	t.Run("message text alone is not trusted", func(t *testing.T) {
		// Only the kv error classes are recognised; similar text from
		// anywhere else is an internal error and its text stays hidden.
		err := errors.New("open /var/lib/x: invalid argument; storage server unavailable")
		we := execErrToWireError(err)
		if we.Code != "XX000" || we.Message != "internal server error" {
			t.Errorf("expected XX000 'internal server error', got %q %q", we.Code, we.Message)
		}
	})
}

type failingKV struct {
	err error
}

func (f failingKV) Get(context.Context, []byte) ([]byte, error)       { return nil, f.err }
func (f failingKV) Put(context.Context, []byte, []byte) error         { return f.err }
func (f failingKV) Delete(context.Context, []byte) error              { return f.err }
func (f failingKV) Scan(context.Context, []byte) (kv.Iterator, error) { return nil, f.err }
func (f failingKV) WriteBatch(context.Context, []kv.Op) error         { return f.err }

func TestExecuteThenExecErrToWireError_InfrastructureErrors(t *testing.T) {
	span := diagnostic.Span{
		Start: diagnostic.Pos{Line: 1, Col: 1, Offset: 0},
		End:   diagnostic.Pos{Line: 1, Col: 15, Offset: 14},
	}
	plan := &planner.CreateDatabasePlan{
		Name: "d",
	}
	plan.SetPlanSpan(span)
	plan.SetPlanSource(&diagnostic.Source{Name: "query", Text: "CREATE DATABASE d;"})

	tests := []struct {
		name     string
		kvErr    error
		wantCode string
		wantMsg  string
	}{
		{
			name:     "context deadline exceeded",
			kvErr:    context.DeadlineExceeded,
			wantCode: "57014",
			wantMsg:  "query execution timed out",
		},
		{
			name:     "context canceled",
			kvErr:    context.Canceled,
			wantCode: "57014",
			wantMsg:  "query execution canceled",
		},
		{
			name:     "storage server unavailable",
			kvErr:    fmt.Errorf("%w: connection error: desc = transport: Error while dialing 10.0.0.1:50051", kv.ErrUnavailable),
			wantCode: "08006",
			wantMsg:  "storage server unavailable",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exec := executor.New(failingKV{err: tt.kvErr}, catalog.NewEmptyCatalog())
			_, err := exec.Execute(context.Background(), plan)
			if err == nil {
				t.Fatal("expected error from Execute")
			}
			we := execErrToWireError(err)
			if we.Code != tt.wantCode {
				t.Errorf("expected SQLSTATE %q, got %q (msg=%q)", tt.wantCode, we.Code, we.Message)
			}
			if we.Message != tt.wantMsg {
				t.Errorf("expected Message %q, got %q", tt.wantMsg, we.Message)
			}
		})
	}
}

func TestEncodeRichErrorResponse(t *testing.T) {
	we := &WireError{
		Severity: "ERROR",
		Code:     "42601",
		Message:  `1:8: [E2001] Syntax Error: expected IDENTIFIER, got INTEGER "42"`,
		Detail:   "  SELECT 42abc FROM users;\n         ^^",
		Hint:     "check your query syntax",
		Position: 8,
	}

	raw := encodeRichErrorResponse(we)
	if len(raw) < 5 {
		t.Fatalf("packet too short: %d", len(raw))
	}
	if raw[0] != MessageErrorResponse {
		t.Fatalf("expected MessageErrorResponse 'E', got %c", raw[0])
	}

	// Parse fields
	fields := make(map[byte]string)
	r := bytes.NewReader(raw[5:]) // skip 'E' and 4-byte length
	for r.Len() > 0 {
		tag, err := r.ReadByte()
		if err != nil || tag == 0 {
			break
		}
		var val bytes.Buffer
		for {
			b, err := r.ReadByte()
			if err != nil || b == 0 {
				break
			}
			val.WriteByte(b)
		}
		fields[tag] = val.String()
	}

	if fields['S'] != "ERROR" {
		t.Errorf("expected S=ERROR, got %q", fields['S'])
	}
	if fields['C'] != "42601" {
		t.Errorf("expected C=42601, got %q", fields['C'])
	}
	if fields['M'] != we.Message {
		t.Errorf("expected M=%q, got %q", we.Message, fields['M'])
	}
	if fields['D'] != we.Detail {
		t.Errorf("expected D=%q, got %q", we.Detail, fields['D'])
	}
	if fields['H'] != we.Hint {
		t.Errorf("expected H=%q, got %q", we.Hint, fields['H'])
	}
	if fields['P'] != "8" {
		t.Errorf("expected P=8, got %q", fields['P'])
	}
}
