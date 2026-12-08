package main

import (
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"strings"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/makeshift-engineering/penguin-db/internal/sql/ast"
	"github.com/makeshift-engineering/penguin-db/internal/sql/diagnostic"
	"github.com/makeshift-engineering/penguin-db/internal/sql/lexer"
	"github.com/makeshift-engineering/penguin-db/internal/sql/parser"
)

// QueryResultMsg is emitted when a SQL query execution completes. It holds
// one result per statement that ran and is never empty.
type QueryResultMsg struct {
	Results []*QueryResult
}

// isDestructive flags statements that can cause irreversible or broad data loss,
// returning a human-readable reason to show in the confirmation panel.
//
// It runs the gateway's own lexer and parser, so string literals, comments and
// subquery clauses cannot hide a DROP or fake a WHERE, and every statement in a
// multi-statement input is checked. Input that fails to parse is not flagged:
// the gateway rejects the whole query before running any of it.
func isDestructive(sql string) (destructive bool, reason string) {
	lex := lexer.NewLexer("query", sql)
	tokens := lex.Tokenize()
	if lex.Diagnostics().HasErrors() {
		return false, ""
	}
	prog, err := parser.New(tokens, &diagnostic.Source{Name: "query", Text: sql}).Parse()
	if err != nil || prog == nil {
		return false, ""
	}

	const noWhere = "No WHERE clause detected - this will affect every row."
	for _, stmt := range prog.Statements {
		switch s := stmt.(type) {
		case *ast.DropTableStmt, *ast.DropDatabaseStmt:
			return true, "This permanently drops a table or database."
		case *ast.UpdateStmt:
			if s.Where == nil {
				return true, noWhere
			}
		case *ast.DeleteStmt:
			if s.Where == nil {
				return true, noWhere
			}
		case *ast.AlterTableStmt:
			if s.Action != nil && s.Action.Kind == ast.AlterDropColumn {
				return true, "This permanently drops a column and all of its data."
			}
		}
	}
	return false, ""
}

// Model defines the Bubbletea application state machine.
type Model struct {
	client     *PGClient
	input      textarea.Model
	viewport   viewport.Model
	spinner    spinner.Model
	history    []string
	historyIdx int
	entries    []func(width int) string
	output     string
	loading    bool
	host       string
	port       int
	activeDb   string
	width      int
	height     int
	lastResult *QueryResult
	// promptWidth is the width of the input's widest prompt.
	promptWidth int

	// confirmSQL holds a pending destructive statement awaiting y/n confirmation.
	confirmSQL  string
	confirmDesc string
}

// maxInputRows caps how tall the input box grows. Longer statements scroll
// inside it.
const maxInputRows = 8

// NewModel instantiates a new Bubbletea TUI Model.
func NewModel(client *PGClient, host string, port int, activeDb string) *Model {
	ta := textarea.New()
	ta.Placeholder = "Enter SQL ending with ; (Alt+Enter for a new line) or \\h for help..."
	ta.ShowLineNumbers = false
	ta.CharLimit = 64 * 1024
	ta.MaxWidth = 0
	ta.DynamicHeight = true
	ta.MinHeight = 1
	ta.MaxHeight = maxInputRows
	// Without this the textarea stops accepting text once a statement reaches
	// MaxHeight lines. With it, the box stops growing and scrolls instead.
	ta.MaxContentHeight = 1000
	ta.KeyMap = inputKeyMap()
	ta.SetStyles(inputStyles())
	ta.Focus()

	vp := viewport.New(viewport.WithWidth(80), viewport.WithHeight(20))
	vp.SoftWrap = false
	vp.MouseWheelEnabled = true
	vp.SetHorizontalStep(4)
	vp.KeyMap = outputKeyMap()

	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = lipgloss.NewStyle().Foreground(ColorPrimary)

	m := &Model{
		client:     client,
		input:      ta,
		viewport:   vp,
		spinner:    sp,
		history:    make([]string, 0),
		historyIdx: -1,
		host:       host,
		port:       port,
		activeDb:   activeDb,
	}
	m.resetPrompt()

	m.appendEntry(func(w int) string {
		return RenderBanner(host, port, activeDb, w)
	})
	return m
}

// inputKeyMap returns the key bindings for the SQL input box. Enter is handled
// by the model, which runs a finished statement or adds a line, so the box's
// own newline binding is moved to keys that always add a line.
func inputKeyMap() textarea.KeyMap {
	km := textarea.DefaultKeyMap()
	km.InsertNewline = key.NewBinding(
		key.WithKeys("alt+enter", "shift+enter", "ctrl+j"),
		key.WithHelp("alt+enter", "insert newline"),
	)
	// These keys scroll the output instead, see outputKeyMap.
	km.PageUp.SetEnabled(false)
	km.PageDown.SetEnabled(false)
	km.SelectLineUp.SetEnabled(false)
	km.SelectLineDown.SetEnabled(false)
	km.SelectCharacterForward.SetEnabled(false)
	km.SelectCharacterBackward.SetEnabled(false)
	return km
}

// inputStyles drops the textarea's highlighted cursor line and prompt color so
// the input box looks like a plain prompt. The prompts carry their own colors.
func inputStyles() textarea.Styles {
	s := textarea.DefaultDarkStyles()
	for _, st := range []*textarea.StyleState{&s.Focused, &s.Blurred} {
		st.CursorLine = lipgloss.NewStyle()
		st.Prompt = lipgloss.NewStyle()
		st.Text = lipgloss.NewStyle().Foreground(ColorText)
		st.Placeholder = StyleMuted
		st.EndOfBuffer = lipgloss.NewStyle()
	}
	return s
}

// outputKeyMap returns the scroll bindings for the output viewport. Every key
// press reaches both the input box and the viewport, so the viewport's default
// bindings (b, f, space, u, d, j, k, h, l and the arrows) would scroll the output
// while the user types SQL. Only keys that inputKeyMap leaves unbound are used.
func outputKeyMap() viewport.KeyMap {
	return viewport.KeyMap{
		PageUp:   key.NewBinding(key.WithKeys("pgup"), key.WithHelp("pgup", "page up")),
		PageDown: key.NewBinding(key.WithKeys("pgdown"), key.WithHelp("pgdn", "page down")),
		Up:       key.NewBinding(key.WithKeys("shift+up"), key.WithHelp("shift+up", "scroll up")),
		Down:     key.NewBinding(key.WithKeys("shift+down"), key.WithHelp("shift+down", "scroll down")),
		Left:     key.NewBinding(key.WithKeys("shift+left"), key.WithHelp("shift+left", "scroll left")),
		Right:    key.NewBinding(key.WithKeys("shift+right"), key.WithHelp("shift+right", "scroll right")),
	}
}

func (m *Model) Init() tea.Cmd {
	return textarea.Blink
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	model, cmd := m.update(msg)
	// The input box grows and shrinks with the statement, so the output gets
	// whatever height is left after every message.
	m.syncLayout()
	return model, cmd
}

func (m *Model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.syncInputWidth()
		m.viewport.SetWidth(msg.Width)
		m.rebuildOutput()

	case spinner.TickMsg:
		if !m.loading {
			return m, nil
		}
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd

	case tea.KeyPressMsg:
		// A destructive statement is awaiting explicit confirmation; every
		// other key binding is suspended until it's resolved.
		if m.confirmSQL != "" {
			switch strings.ToLower(msg.String()) {
			case "y":
				sql := m.confirmSQL
				m.confirmSQL = ""
				m.confirmDesc = ""
				m.resetPrompt()
				m.history = append(m.history, sql)
				m.appendOutput(FormatConfirmResolved(true))
				m.loading = true
				return m, tea.Batch(execQueryCmd(m.client, sql), m.spinner.Tick)
			default:
				m.confirmSQL = ""
				m.confirmDesc = ""
				m.resetPrompt()
				m.appendOutput(FormatConfirmResolved(false))
				return m, nil
			}
		}

		switch msg.String() {
		case "ctrl+c":
			// With text in the box ctrl+c discards it; on an empty box it quits.
			if m.input.Value() != "" {
				m.clearInput()
				return m, nil
			}
			m.client.Close()
			return m, tea.Quit

		case "up":
			// Up moves between the lines of a statement and recalls history
			// only from the first line.
			if m.onFirstRow() {
				m.recallHistory(-1)
				return m, nil
			}

		case "down":
			if m.onLastRow() {
				m.recallHistory(1)
				return m, nil
			}

		case "left":
			if m.input.Value() == "" {
				m.viewport.ScrollLeft(4)
				return m, nil
			}

		case "right":
			if m.input.Value() == "" {
				m.viewport.ScrollRight(4)
				return m, nil
			}

		case "enter":
			// One statement at a time: the client has a single connection, so
			// input waits until the running query's result arrives.
			if m.loading {
				return m, nil
			}
			return m.submit()
		}

	case QueryResultMsg:
		m.loading = false
		for _, res := range msg.Results {
			if res == nil {
				continue
			}
			m.lastResult = res
			// The client keeps this in step with the server, empty included.
			if res.ActiveDatabase != m.activeDb {
				m.activeDb = res.ActiveDatabase
				m.resetPrompt()
			}
			m.appendEntry(func(w int) string {
				if res.Error == nil && len(res.Columns) > 0 {
					return FormatResultTable(res, 0)
				}
				return FormatResultTable(res, w)
			})
		}
	}

	var inCmd, vpCmd tea.Cmd
	m.input, inCmd = m.input.Update(msg)
	m.viewport, vpCmd = m.viewport.Update(msg)

	return m, tea.Batch(inCmd, vpCmd)
}

// submit handles Enter. Meta-commands and statements ending in ';' run. Any
// other text gets a newline at the cursor so the statement can go on.
func (m *Model) submit() (tea.Model, tea.Cmd) {
	sql := strings.TrimSpace(m.input.Value())
	if sql == "" {
		m.clearInput()
		return m, nil
	}
	// Meta-commands run without a ';', but one typed out of SQL habit is
	// dropped so it does not end up inside the statement they expand to.
	if strings.HasPrefix(sql, "\\") {
		sql = strings.TrimRight(sql, "; \t\r\n")
	}

	lower := strings.ToLower(sql)
	switch lower {
	case "\\q", "exit", "quit":
		m.client.Close()
		return m, tea.Quit

	case "\\h", "help":
		m.clearInput()
		m.appendEntry(func(w int) string {
			return "\n" + FormatHelpPanel(w)
		})
		return m, nil

	case "\\clear", "clear":
		m.clearInput()
		m.entries = nil
		m.output = ""
		m.appendEntry(func(w int) string {
			return RenderBanner(m.host, m.port, m.activeDb, w)
		})
		return m, nil

	case "\\history":
		m.clearInput()
		hist := append([]string(nil), m.history...)
		m.appendEntry(func(w int) string {
			return "\n" + FormatHistory(hist, w)
		})
		return m, nil

	case "\\export":
		m.clearInput()
		m.appendOutput(m.exportLastResultCSV(""))
		return m, nil

	case "\\d", "\\dt":
		sql = "SHOW TABLES;"

	case "\\l", "\\databases":
		sql = "SHOW DATABASES;"

	default:
		switch {
		case strings.HasPrefix(lower, "\\d "):
			sql = fmt.Sprintf("DESCRIBE %s;", strings.TrimSpace(sql[len("\\d "):]))
		case strings.HasPrefix(lower, "\\c "):
			sql = fmt.Sprintf("USE %s;", strings.TrimSpace(sql[len("\\c "):]))
		case strings.HasPrefix(lower, "\\export "):
			m.clearInput()
			m.appendOutput(m.exportLastResultCSV(strings.TrimSpace(sql[len("\\export "):])))
			return m, nil
		case strings.HasPrefix(sql, "\\"):
			m.clearInput()
			m.appendOutput(FormatErrorBox(fmt.Sprintf("unknown command %s (type \\h for help)", sanitizeLine(sql)), m.termWidth()))
			return m, nil
		case !strings.HasSuffix(sql, ";"):
			// Not finished yet: start a new line.
			m.input.InsertRune('\n')
			return m, nil
		}
	}

	m.clearInput()
	m.echoStatement(sql)

	if destructive, reason := isDestructive(sql); destructive {
		m.confirmSQL = sql
		m.confirmDesc = reason
		m.setPrompt(FormatConfirmPrompt(), "")
		m.appendOutput(FormatConfirmBox(sql, reason, m.termWidth()))
		return m, nil
	}

	m.history = append(m.history, sql)
	m.loading = true
	return m, tea.Batch(execQueryCmd(m.client, sql), m.spinner.Tick)
}

// echoStatement copies a submitted statement into the output with the same
// prompts it had in the input box.
func (m *Model) echoStatement(sql string) {
	var sb strings.Builder
	sb.WriteString("\n")
	for i, line := range strings.Split(sql, "\n") {
		if i == 0 {
			sb.WriteString(FormatPrompt(m.activeDb))
		} else {
			sb.WriteString("\n")
			sb.WriteString(FormatContinuationPrompt(m.activeDb))
		}
		sb.WriteString(line)
	}
	m.appendOutput(sb.String())
}

// clearInput empties the input box and leaves history browsing.
func (m *Model) clearInput() {
	m.input.SetValue("")
	m.historyIdx = -1
}

// onFirstRow reports whether the cursor is on the top screen row of the input.
func (m *Model) onFirstRow() bool {
	return m.input.Line() == 0 && m.input.LineInfo().RowOffset == 0
}

// onLastRow reports whether the cursor is on the bottom screen row of the input.
func (m *Model) onLastRow() bool {
	info := m.input.LineInfo()
	return m.input.Line() == m.input.LineCount()-1 && info.RowOffset >= info.Height-1
}

// recallHistory steps through earlier statements: delta -1 goes back, 1 goes
// forward, and stepping past the newest one empties the input.
func (m *Model) recallHistory(delta int) {
	if len(m.history) == 0 {
		return
	}
	switch {
	case delta < 0:
		if m.historyIdx == -1 {
			m.historyIdx = len(m.history) - 1
		} else if m.historyIdx > 0 {
			m.historyIdx--
		}
	case m.historyIdx == -1:
		return
	case m.historyIdx < len(m.history)-1:
		m.historyIdx++
	default:
		m.clearInput()
		return
	}
	m.input.SetValue(m.history[m.historyIdx])
}

// statusWidth is the column budget reserved for the status indicator beside
// the input box (loading spinner, confirm hint, or "db: x | NN%"). Longer
// status content is truncated rather than allowed to overflow.
const statusWidth = 30

// minInputWidth is the narrowest the input box gets while the status
// indicator is shown. Below that the status gives up its columns first. The
// box is never narrower than its prompt plus one column, see inputFloor.
const minInputWidth = 30

// termWidth returns the current terminal width, falling back to a sane default
// before the first tea.WindowSizeMsg arrives.
func (m *Model) termWidth() int {
	if m.width <= 0 {
		return 80
	}
	return m.width
}

// resetPrompt restores the normal SQL prompts for the active database.
func (m *Model) resetPrompt() {
	m.setPrompt(FormatPrompt(m.activeDb), FormatContinuationPrompt(m.activeDb))
}

// setPrompt sets the input's prompts: first for its top row and cont for every
// row below. The input is resized because the prompt width changes with the
// active database and input mode.
func (m *Model) setPrompt(first, cont string) {
	w := max(lipgloss.Width(first), lipgloss.Width(cont))
	m.promptWidth = w
	m.input.SetPromptFunc(w, func(info textarea.PromptInfo) string {
		if info.LineNumber == 0 {
			return first
		}
		return cont
	})
	m.syncInputWidth()
}

// inputFloor is the narrowest the input box should get while the status
// indicator is shown: minInputWidth, or the prompt plus one column of text
// when the prompt is wider.
func (m *Model) inputFloor() int {
	return max(minInputWidth, m.promptWidth+1)
}

// statusBudget returns how many columns the status indicator may use. It is
// statusWidth when the terminal has room, less on narrow terminals, and 0
// (hidden) when even the input box alone barely fits.
func (m *Model) statusBudget() int {
	return min(statusWidth, max(m.termWidth()-m.inputFloor()-1, 0))
}

// syncInputWidth sizes the input box, prompt included, so that it and the
// status indicator never exceed the terminal width.
func (m *Model) syncInputWidth() {
	w := m.termWidth()
	if b := m.statusBudget(); b > 0 {
		w -= b + 1
	}
	m.input.SetWidth(max(w, 1))
}

// syncLayout gives the output viewport the rows the input box leaves free,
// keeping the output pinned to the bottom if it was there.
func (m *Model) syncLayout() {
	if m.height <= 0 {
		return
	}
	h := max(m.height-m.input.Height()-3, 1)
	if h == m.viewport.Height() {
		return
	}
	atBottom := m.viewport.AtBottom()
	m.viewport.SetHeight(h)
	if atBottom {
		m.viewport.GotoBottom()
	}
}

func (m *Model) appendOutput(text string) {
	m.appendEntry(func(int) string { return text })
}

func (m *Model) appendEntry(render func(width int) string) {
	m.entries = append(m.entries, render)
	if m.output != "" {
		m.output += "\n"
	}
	m.output += render(m.termWidth())
	m.viewport.SetContent(m.output)
	m.viewport.GotoBottom()
}

func (m *Model) rebuildOutput() {
	w := m.termWidth()
	var sb strings.Builder
	for i, render := range m.entries {
		if i > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(render(w))
	}
	m.output = sb.String()
	m.viewport.SetContent(m.output)
}

// exportLastResultCSV writes the most recent result set to a CSV file on disk.
func (m *Model) exportLastResultCSV(filename string) string {
	if filename == "" {
		return FormatErrorBox("usage: \\export <filename.csv>", m.termWidth())
	}
	res := m.lastResult
	if res == nil || res.Error != nil || len(res.Columns) == 0 {
		return FormatErrorBox("no exportable result set - run a SELECT first", m.termWidth())
	}

	f, err := os.Create(filename)
	if err != nil {
		return FormatErrorBox(fmt.Sprintf("could not create file: %v", err), m.termWidth())
	}
	if err := writeResultCSV(f, res); err != nil {
		_ = f.Close()
		return FormatErrorBox(fmt.Sprintf("failed writing csv: %v", err), m.termWidth())
	}
	// Close can surface a write the OS deferred, so check it before reporting success.
	if err := f.Close(); err != nil {
		return FormatErrorBox(fmt.Sprintf("failed writing csv: %v", err), m.termWidth())
	}

	return StyleSuccessBox.Render(fmt.Sprintf("Exported %d row(s) to %s", len(res.Rows), filename))
}

// writeResultCSV writes a header row of column names followed by every data row.
func writeResultCSV(out io.Writer, res *QueryResult) error {
	w := csv.NewWriter(out)
	headers := make([]string, len(res.Columns))
	for i, c := range res.Columns {
		headers[i] = c.Name
	}
	if err := w.Write(headers); err != nil {
		return err
	}
	// SQL NULL is written as an empty field, so it never reads back as the
	// text NULL.
	rec := make([]string, len(res.Columns))
	for _, row := range res.Rows {
		rec = rec[:len(row)]
		for i, v := range row {
			rec[i] = v.String
		}
		if err := w.Write(rec); err != nil {
			return err
		}
	}
	w.Flush()
	return w.Error()
}

func (m *Model) View() tea.View {
	w := m.width
	if w <= 0 {
		w = 80
	}

	divider := lipgloss.NewStyle().
		Foreground(ColorPrimaryDim).
		Render(strings.Repeat("-", w))

	v := tea.NewView(lipgloss.JoinVertical(
		lipgloss.Left,
		m.viewport.View(),
		divider,
		m.inputBarView(),
	))
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	return v
}

// inputBarView renders the input box with the status indicator beside it,
// together no wider than the terminal.
func (m *Model) inputBarView() string {
	budget := m.statusBudget()
	if budget == 0 {
		return m.input.View()
	}

	var statusIndicator string
	switch {
	case m.loading:
		statusIndicator = StyleWarningText.Render(fmt.Sprintf(" %s Executing query...", m.spinner.View()))
	case m.confirmSQL != "":
		statusIndicator = StyleWarningText.Render(" awaiting confirmation (y/n)")
	default:
		if xOff := m.viewport.XOffset(); xOff > 0 {
			statusIndicator = StyleMuted.Render(fmt.Sprintf(" db: %s | %3.0f%% <->%d", m.activeDb, m.viewport.ScrollPercent()*100, xOff))
		} else {
			statusIndicator = StyleMuted.Render(fmt.Sprintf(" db: %s | %3.0f%%", m.activeDb, m.viewport.ScrollPercent()*100))
		}
	}
	statusIndicator = lipgloss.NewStyle().MaxWidth(budget).Render(statusIndicator)

	return lipgloss.JoinHorizontal(
		lipgloss.Top,
		m.input.View(),
		statusIndicator,
	)
}

func execQueryCmd(client *PGClient, sql string) tea.Cmd {
	return func() tea.Msg {
		results, err := client.ExecuteQuery(sql)
		if len(results) == 0 {
			// Guard the renderer: with no results nothing would be shown.
			results = []*QueryResult{{Error: err}}
		}
		return QueryResultMsg{Results: results}
	}
}
