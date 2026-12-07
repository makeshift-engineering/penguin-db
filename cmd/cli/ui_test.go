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

	for _, r := range "b fjkudhl" {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	if got := m.viewport.YOffset(); got != bottom {
		t.Fatalf("typing scrolled the output: offset %d, want %d", got, bottom)
	}
	if got := m.textInput.Value(); got != "b fjkudhl" {
		t.Fatalf("input = %q, want %q", got, "b fjkudhl")
	}

	m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
	if got := m.viewport.YOffset(); got >= bottom {
		t.Fatalf("pgup did not scroll: offset %d, bottom %d", got, bottom)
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
