package main

import (
	"bytes"
	"database/sql"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// TestTypingDoesNotScrollOutput guards against the viewport's default bindings
// (b, space, f, j, k and friends) scrolling the output while SQL is typed.
func TestTypingDoesNotScrollOutput(t *testing.T) {
	m := NewModel(nil, "localhost", 5432, "")
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 10})
	m.appendOutput(strings.Repeat("line\n", 200))
	bottom := m.viewport.YOffset()
	if bottom == 0 {
		t.Fatal("expected output taller than the viewport")
	}

	typeText(m, "b fjkudhl")
	if got := m.viewport.YOffset(); got != bottom {
		t.Fatalf("typing scrolled the output: offset %d, want %d", got, bottom)
	}
	if got := m.input.Value(); got != "b fjkudhl" {
		t.Fatalf("input = %q, want %q", got, "b fjkudhl")
	}

	// Editing keys the input box uses must not scroll the output too.
	for _, k := range []tea.KeyPressMsg{
		{Code: tea.KeyLeft, Mod: tea.ModCtrl},
		{Code: tea.KeyRight, Mod: tea.ModCtrl},
		{Code: tea.KeyLeft, Mod: tea.ModAlt},
		{Code: 'd', Mod: tea.ModCtrl},
		{Code: 'u', Mod: tea.ModCtrl},
	} {
		m.Update(k)
		if got := m.viewport.YOffset(); got != bottom {
			t.Fatalf("%s scrolled the output: offset %d, want %d", k, got, bottom)
		}
		if got := m.viewport.XOffset(); got != 0 {
			t.Fatalf("%s scrolled the output sideways to %d", k, got)
		}
	}
	// alt+left moved before "fjkudhl", ctrl+d deleted the f and ctrl+u the
	// text before the cursor.
	if got := m.input.Value(); got != "jkudhl" {
		t.Fatalf("editing keys left input = %q, want %q", got, "jkudhl")
	}

	m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
	if got := m.viewport.YOffset(); got >= bottom {
		t.Fatalf("pgup did not scroll: offset %d, bottom %d", got, bottom)
	}
}

func TestInputBarFitsNarrowTerminals(t *testing.T) {
	for _, db := range []string{"", "testdb", "a_long_database_name"} {
		for _, width := range []int{20, 31, 45, 60, 61, 80, 120} {
			m := NewModel(nil, "localhost", 5432, db)
			m.Update(tea.WindowSizeMsg{Width: width, Height: 20})
			// The box can never be narrower than its prompt plus one column.
			limit := max(width, m.promptWidth+1)
			if got := lipgloss.Width(m.inputBarView()); got > limit {
				t.Errorf("db %q: input bar at width %d renders %d columns wide", db, width, got)
			}
		}
	}
}

func typeText(m *Model, s string) {
	for _, r := range s {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

var (
	keyEnter    = tea.KeyPressMsg{Code: tea.KeyEnter}
	keyAltEnter = tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModAlt}
	keyUp       = tea.KeyPressMsg{Code: tea.KeyUp}
)

func TestMultiLineInput(t *testing.T) {
	m := NewModel(nil, "localhost", 5432, "")
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	// Enter without a ';' starts a new line instead of running anything.
	typeText(m, "SELECT a")
	m.Update(keyEnter)
	if got := m.input.Value(); got != "SELECT a\n" {
		t.Fatalf("after enter, input = %q, want %q", got, "SELECT a\n")
	}
	if m.loading || len(m.history) != 0 {
		t.Fatal("an unfinished statement was run")
	}
	if m.input.Height() != 2 {
		t.Fatalf("input height = %d, want 2", m.input.Height())
	}

	// Earlier lines stay editable: go up, fix the column, come back down.
	m.Update(keyUp)
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnd})
	m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	typeText(m, "b")
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	typeText(m, "FROM t;")

	_, cmd := m.Update(keyEnter)
	const want = "SELECT b\nFROM t;"
	if cmd == nil || !m.loading {
		t.Fatal("a finished statement was not run")
	}
	if len(m.history) != 1 || m.history[0] != want {
		t.Fatalf("history = %q, want [%q]", m.history, want)
	}
	if m.input.Value() != "" || m.input.Height() != 1 {
		t.Fatalf("input not reset: %q, height %d", m.input.Value(), m.input.Height())
	}
	if !strings.Contains(m.output, FormatContinuationPrompt("")+"FROM t;") {
		t.Fatal("output does not echo the second line with the continuation prompt")
	}

	// Up on an empty box recalls the whole statement.
	m.loading = false
	m.Update(keyUp)
	if got := m.input.Value(); got != want {
		t.Fatalf("recalled %q, want %q", got, want)
	}
}

func TestMultiLineInputNewlineKeysAndPaste(t *testing.T) {
	m := NewModel(nil, "localhost", 5432, "")
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	typeText(m, "SELECT 1;")
	m.Update(keyAltEnter)
	if got := m.input.Value(); got != "SELECT 1;\n" {
		t.Fatalf("after alt+enter, input = %q, want %q", got, "SELECT 1;\n")
	}
	if m.loading {
		t.Fatal("alt+enter ran the statement")
	}

	m.clearInput()
	const pasted = "SELECT a\n  FROM t -- note\nWHERE a = 1;"
	m.Update(tea.PasteMsg{Content: pasted})
	if got := m.input.Value(); got != pasted {
		t.Fatalf("pasted input = %q, want %q", got, pasted)
	}
}

func TestMetaCommandsRunWithoutSemicolon(t *testing.T) {
	m := NewModel(nil, "localhost", 5432, "")
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	typeText(m, `\dt`)
	if _, cmd := m.Update(keyEnter); cmd == nil || m.history[0] != "SHOW TABLES;" {
		t.Fatalf("\\dt did not run SHOW TABLES, history %q", m.history)
	}

	// A trailing ';' typed out of habit is not passed into the statement.
	for _, tt := range []struct{ in, want string }{
		{`\d users;`, "DESCRIBE users;"},
		{`\c shop ;`, "USE shop;"},
		{`\dt;`, "SHOW TABLES;"},
	} {
		m.loading = false
		typeText(m, tt.in)
		if _, cmd := m.Update(keyEnter); cmd == nil || m.history[len(m.history)-1] != tt.want {
			t.Fatalf("%s ran %q, want %q", tt.in, m.history[len(m.history)-1], tt.want)
		}
	}

	m.loading = false
	typeText(m, `\nope`)
	m.Update(keyEnter)
	if m.input.Value() != "" || !strings.Contains(m.output, "unknown command") {
		t.Fatal("an unknown meta-command was not rejected")
	}
}

func TestIsDestructive(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want bool
	}{
		{name: "update without where", sql: "UPDATE users SET name = 'x';", want: true},
		{name: "update with where", sql: "UPDATE users SET name = 'x' WHERE id = 1;", want: false},
		{name: "WHERE inside a string literal", sql: "UPDATE users SET note = 'WHERE';", want: true},
		{name: "delete without where", sql: "DELETE FROM users;", want: true},
		{name: "delete with where", sql: "DELETE FROM users WHERE id = 1;", want: false},
		{name: "drop table", sql: "DROP TABLE users;", want: true},
		{name: "drop table if exists", sql: "drop table if exists users;", want: true},
		{name: "drop database", sql: "DROP DATABASE shop;", want: true},
		{name: "drop after line comment", sql: "-- cleanup\nDROP TABLE users;", want: true},
		{name: "drop after block comment", sql: "/* cleanup */ DROP TABLE users;", want: true},
		{name: "drop as second statement", sql: "SELECT * FROM users; DROP TABLE users;", want: true},
		{name: "DROP inside a string literal", sql: "SELECT * FROM users WHERE name = 'DROP TABLE users';", want: false},
		{name: "plain select", sql: "SELECT * FROM users;", want: false},
		{name: "unparseable input", sql: "DELETE FROM WHERE;", want: false},
		{name: "alter table drop column", sql: "ALTER TABLE users DROP COLUMN email;", want: true},
		{name: "alter table add column", sql: "ALTER TABLE users ADD COLUMN email TEXT;", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, reason := isDestructive(tt.sql)
			if got != tt.want {
				t.Fatalf("isDestructive(%q) = %v (%q), want %v", tt.sql, got, reason, tt.want)
			}
			if got && reason == "" {
				t.Fatalf("isDestructive(%q): flagged without a reason", tt.sql)
			}
		})
	}
}

func TestWriteResultCSV(t *testing.T) {
	res := &QueryResult{
		Columns: []ColumnHeader{{Name: "id"}, {Name: "note"}},
		Rows: [][]sql.NullString{
			{{String: "1", Valid: true}, {String: "a,b", Valid: true}},
			{{String: "2", Valid: true}, {}},
			{{String: "3", Valid: true}, {String: "NULL", Valid: true}},
		},
	}
	var buf bytes.Buffer
	if err := writeResultCSV(&buf, res); err != nil {
		t.Fatalf("writeResultCSV: %v", err)
	}
	want := "id,note\n1,\"a,b\"\n2,\n3,NULL\n"
	if buf.String() != want {
		t.Fatalf("writeResultCSV wrote %q, want %q", buf.String(), want)
	}
}

func TestExecQueryCmdNeverSendsNilResult(t *testing.T) {
	c := NewPGClient("127.0.0.1", closedPort(t), "", "")
	msg, ok := execQueryCmd(c, "SELECT 1;")().(QueryResultMsg)
	if !ok {
		t.Fatal("execQueryCmd did not return a QueryResultMsg")
	}
	if len(msg.Results) != 1 || msg.Results[0].Error == nil {
		t.Fatalf("execQueryCmd results = %+v, want one result carrying the connection error", msg.Results)
	}
}

func TestEveryStatementResultIsShown(t *testing.T) {
	m := NewModel(nil, "localhost", 5432, "")
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	sel := &QueryResult{
		Columns:    []ColumnHeader{{Name: "colA"}},
		Rows:       [][]sql.NullString{{{String: "1", Valid: true}}},
		CommandTag: "SELECT 1",
	}
	ins := &QueryResult{CommandTag: "INSERT 0 1", ActiveDatabase: "shop"}
	fail := &QueryResult{Error: &PGError{Message: "no such table"}, ActiveDatabase: "shop"}
	m.Update(QueryResultMsg{Results: []*QueryResult{sel, ins, fail}})

	for _, want := range []string{"colA", "INSERT 0 1", "no such table"} {
		if !strings.Contains(m.output, want) {
			t.Errorf("output is missing %q", want)
		}
	}
	if m.activeDb != "shop" || m.lastResult != fail {
		t.Errorf("activeDb = %q, lastResult = %+v", m.activeDb, m.lastResult)
	}
}
