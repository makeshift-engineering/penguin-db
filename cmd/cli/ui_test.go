package main

import (
	"bytes"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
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

	m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
	if got := m.viewport.YOffset(); got >= bottom {
		t.Fatalf("pgup did not scroll: offset %d, bottom %d", got, bottom)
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
		Rows:    [][]string{{"1", "a,b"}, {"2", "NULL"}},
	}
	var buf bytes.Buffer
	if err := writeResultCSV(&buf, res); err != nil {
		t.Fatalf("writeResultCSV: %v", err)
	}
	want := "id,note\n1,\"a,b\"\n2,NULL\n"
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
	if msg.Result == nil || msg.Result.Error == nil {
		t.Fatalf("execQueryCmd result = %+v, want a result carrying the connection error", msg.Result)
	}
}
