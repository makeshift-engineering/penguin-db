package main

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
)

func sum(ws []int) int {
	total := 0
	for _, w := range ws {
		total += w
	}
	return total
}

func TestComputeColumnWidthsFitsBudget(t *testing.T) {
	long := strings.Repeat("x", 60)
	tests := []struct {
		name       string
		numCols    int
		availWidth int
	}{
		{name: "roomy", numCols: 3, availWidth: 200},
		{name: "moderate", numCols: 4, availWidth: 80},
		{name: "budget just above min total", numCols: 6, availWidth: 6*3 + 1 + 6*minColWidth + 2},
		{name: "budget below min total", numCols: 8, availWidth: 40},
		{name: "budget equals column count", numCols: 5, availWidth: 5*3 + 1 + 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			headers := make([]string, tt.numCols)
			row := make([]string, tt.numCols)
			for c := range headers {
				headers[c] = "h"
				row[c] = long[:10+c*7]
			}
			widths, _ := computeColumnWidths(headers, [][]string{row}, tt.availWidth, tt.numCols)

			budget := tt.availWidth - (tt.numCols + 1) - tt.numCols*2
			if got := sum(widths); got > budget {
				t.Fatalf("widths %v sum to %d, over budget %d", widths, got, budget)
			}
			for c, w := range widths {
				if w < 1 {
					t.Fatalf("column %d width %d, want at least 1", c, w)
				}
			}
		})
	}
}

func TestComputeColumnWidthsReportsCaps(t *testing.T) {
	long := strings.Repeat("x", maxColWidth+20)
	headers := []string{"#", "description"}
	data := [][]string{{"1", long}}

	// With no width limit the table scrolls sideways, so nothing is cut.
	widths, truncated := computeColumnWidths(headers, data, 0, 2)
	if widths[1] != len(long) || truncated {
		t.Errorf("availWidth 0: widths %v truncated %v, want full width %d and no truncation", widths, truncated, len(long))
	}

	// Within a width the cap applies and is reported.
	widths, truncated = computeColumnWidths(headers, data, 500, 2)
	if widths[1] != maxColWidth || !truncated {
		t.Errorf("availWidth 500: widths %v truncated %v, want cap %d and truncation", widths, truncated, maxColWidth)
	}

	res := &QueryResult{
		Columns: []ColumnHeader{{Name: "description"}},
		Rows:    [][]sql.NullString{{{String: long, Valid: true}}},
	}
	if out := FormatResultTable(res, 0); !strings.Contains(out, long) {
		t.Error("table at natural width cut a long value")
	}
}

func TestIsNumericColumnSkipsOnlySQLNull(t *testing.T) {
	data := [][]string{{"1"}, {"NULL"}}
	if !isNumericColumn(data, [][]bool{{false}, {true}}, 0) {
		t.Error("a SQL NULL made the column non-numeric")
	}
	if isNumericColumn(data, [][]bool{{false}, {false}}, 0) {
		t.Error("the text NULL was treated as a number")
	}
}

func TestShrinkWidthsUsesBudget(t *testing.T) {
	natural := []int{40, 10, 4, 25}
	got := shrinkWidths(natural, sum(natural), 50)
	if sum(got) != 50 {
		t.Fatalf("shrinkWidths = %v (sum %d), want the full budget of 50", got, sum(got))
	}
	for c := range got {
		if got[c] < minColWidth || got[c] > natural[c] {
			t.Fatalf("column %d width %d outside [%d, %d]", c, got[c], minColWidth, natural[c])
		}
	}
}

func TestTruncateCell(t *testing.T) {
	tests := []struct {
		name  string
		in    string
		width int
		want  string
	}{
		{name: "fits", in: "abc", width: 3, want: "abc"},
		{name: "ascii", in: "abcdef", width: 5, want: "ab..."},
		{name: "wide chars", in: "日本語", width: 5, want: "日..."},
		{name: "narrow", in: "abcdef", width: 2, want: ".."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncateCell(tt.in, tt.width)
			if got != tt.want {
				t.Fatalf("truncateCell(%q, %d) = %q, want %q", tt.in, tt.width, got, tt.want)
			}
			if w := lipgloss.Width(got); w > tt.width {
				t.Fatalf("truncateCell(%q, %d) is %d columns wide", tt.in, tt.width, w)
			}
		})
	}
}

func TestSanitizeText(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "SGR color", in: "\x1b[31mred\x1b[0m", want: "red"},
		{name: "OSC title", in: "\x1b]0;pwned\x07ok", want: "ok"},
		{name: "carriage return", in: "safe\rfake", want: "safefake"},
		{name: "C1 CSI", in: "a\u009b2Jb", want: "a2Jb"},
		{name: "bell and backspace", in: "a\x07\x08b", want: "ab"},
		{name: "keeps newline and tab", in: "a\nb\tc", want: "a\nb\tc"},
		{name: "keeps unicode", in: "café 日本", want: "café 日本"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sanitizeText(tt.in); got != tt.want {
				t.Fatalf("sanitizeText(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
	if got := sanitizeLine("a\nb\tc\x1b[2J"); got != "a b c" {
		t.Fatalf("sanitizeLine = %q, want %q", got, "a b c")
	}
}

func TestFormatResultTableStripsEscapes(t *testing.T) {
	res := &QueryResult{
		Columns:    []ColumnHeader{{Name: "n\x1b]0;x\x07ame"}},
		Rows:       [][]sql.NullString{{{String: "\x1b[2Jvalue", Valid: true}}},
		CommandTag: "SELECT 1",
	}
	out := FormatResultTable(res, 80)
	for _, bad := range []string{"\x1b]", "\x1b[2J", "\x07"} {
		if strings.Contains(out, bad) {
			t.Fatalf("rendered table contains %q:\n%q", bad, out)
		}
	}
	errOut := FormatResultTable(&QueryResult{Error: errors.New("boom\x1b]0;x\x07")}, 80)
	if strings.Contains(errOut, "\x1b]") {
		t.Fatalf("rendered error contains an OSC sequence: %q", errOut)
	}
}

func TestPanelsFitNarrowTerminals(t *testing.T) {
	history := []string{strings.Repeat("SELECT * FROM very_long_table_name ", 5) + ";"}
	for _, width := range []int{24, 30, 40, 50, 60, 80, 120} {
		pgErr := &PGError{
			Severity: "ERROR",
			Code:     "42601",
			Message:  strings.Repeat("bad ", 20),
			Detail:   "  SELECT very_long_column_name_here FROM very_long_table_name_here;\n         ^^^^^^^^^^^^^^^^^^^^^^^^^^^",
			Hint:     "check your query syntax",
			Position: 8,
		}
		panels := map[string]string{
			"banner":   RenderBanner("127.0.0.1", 5433, "testdb", width),
			"history":  FormatHistory(history, width),
			"help":     FormatHelpPanel(width),
			"error":    FormatErrorBox(strings.Repeat("bad ", 40), width),
			"pg_error": FormatPGErrorBox(pgErr, width),
		}
		for name, out := range panels {
			if got := lipgloss.Width(out); got > width {
				t.Errorf("%s at width %d renders %d columns wide", name, width, got)
			}
		}
	}
}

func TestFormatResultTable_RichPGError(t *testing.T) {
	res := &QueryResult{
		Error: &PGError{
			Severity: "ERROR",
			Code:     "42703",
			Message:  `1:8: [E3006] Semantic Error: column "missing" does not exist`,
			Detail:   "  SELECT missing FROM users;\n         ^^^^^^^\n... and 1 more error(s)",
			Hint:     "verify column name",
			Position: 8,
		},
	}
	out := FormatResultTable(res, 100)
	for _, want := range []string{"ERROR", "SQLSTATE 42703", "pos 8", "[E3006]", "SELECT missing FROM users;", "^^^^^^^", "... and 1 more error(s)", "Hint:", "verify column name"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q in rendered error box:\n%s", want, out)
		}
	}
}
