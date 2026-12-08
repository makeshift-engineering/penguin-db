package main

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
	"github.com/charmbracelet/x/ansi"
)

// Lipgloss Theme Palette (Professional, non-emoji, #92E3A9 anchored)
var (
	ColorPrimary    = lipgloss.Color("#92E3A9")
	ColorPrimaryDim = lipgloss.Color("#5CB87A")
	ColorSurface    = lipgloss.Color("#1A1B26")
	ColorSurfaceAlt = lipgloss.Color("#1E2030")
	ColorText       = lipgloss.Color("#C8D3DC")
	ColorTextDim    = lipgloss.Color("#6B7280")
	ColorError      = lipgloss.Color("#E05252")
	ColorWarning    = lipgloss.Color("#D4A843")
	ColorWhite      = lipgloss.Color("#FFFFFF")
)

// Lipgloss Styles
var (
	StyleTitle = lipgloss.NewStyle().
			Bold(true).
			Foreground(ColorPrimary)

	StylePromptText = lipgloss.NewStyle().
			Bold(true).
			Foreground(ColorPrimary)

	StylePromptDb = lipgloss.NewStyle().
			Foreground(ColorPrimaryDim)

	StylePromptArrow = lipgloss.NewStyle().
				Foreground(ColorText)

	StyleHeader = lipgloss.NewStyle().
			Bold(true).
			Foreground(ColorPrimary).
			Background(ColorSurface).
			Padding(0, 1)

	StyleRowNumCell = lipgloss.NewStyle().
			Foreground(ColorTextDim).
			Padding(0, 1)

	StyleAltRowNumCell = lipgloss.NewStyle().
				Foreground(ColorTextDim).
				Background(ColorSurfaceAlt).
				Padding(0, 1)

	StyleCell = lipgloss.NewStyle().
			Foreground(ColorText).
			Padding(0, 1)

	StyleAltCell = lipgloss.NewStyle().
			Foreground(ColorText).
			Background(ColorSurfaceAlt).
			Padding(0, 1)

	StyleNullCell = lipgloss.NewStyle().
			Italic(true).
			Foreground(ColorTextDim).
			Padding(0, 1)

	StyleAltNullCell = lipgloss.NewStyle().
				Italic(true).
				Foreground(ColorTextDim).
				Background(ColorSurfaceAlt).
				Padding(0, 1)

	StyleStatusTag = lipgloss.NewStyle().
			Foreground(ColorText)

	StyleTiming = lipgloss.NewStyle().
			Foreground(ColorWarning)

	StyleErrorTitle = lipgloss.NewStyle().
			Bold(true).
			Foreground(ColorWhite).
			Background(ColorError).
			Padding(0, 1)

	StyleWarningTitle = lipgloss.NewStyle().
				Bold(true).
				Foreground(ColorSurface).
				Background(ColorWarning).
				Padding(0, 1)

	StyleErrorBox = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(ColorError).
			Padding(1, 2).
			MarginTop(1).
			MarginBottom(1)

	StyleSuccessBox = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(ColorPrimaryDim).
			Padding(0, 1).
			MarginTop(1)

	StyleWarningBox = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(ColorWarning).
			Padding(1, 2).
			MarginTop(1).
			MarginBottom(1)

	StyleWarningText = lipgloss.NewStyle().
				Bold(true).
				Foreground(ColorWarning)

	StyleHelpKey = lipgloss.NewStyle().
			Bold(true).
			Foreground(ColorPrimary)

	StyleHelpDesc = lipgloss.NewStyle().
			Foreground(ColorTextDim)

	StyleMuted = lipgloss.NewStyle().
			Foreground(ColorTextDim)
)

// displayDB is how a database name appears in the prompt and banner. An
// empty name means the session has none selected.
func displayDB(db string) string {
	if db == "" {
		return "none"
	}
	return db
}

// FormatPrompt constructs the dynamic colored prompt "penguin (dbname) > "
func FormatPrompt(db string) string {
	db = displayDB(db)
	return fmt.Sprintf("%s %s %s ",
		StylePromptText.Render("penguin"),
		StylePromptDb.Render("("+db+")"),
		StylePromptArrow.Render(">"),
	)
}

// FormatContinuationPrompt constructs the prompt for the second and later lines
// of a statement: "->" right-aligned under FormatPrompt(db), so the SQL on every
// line starts in the same column.
func FormatContinuationPrompt(db string) string {
	arrow := StylePromptArrow.Render("->") + " "
	pad := max(lipgloss.Width(FormatPrompt(db))-lipgloss.Width(arrow), 0)
	return strings.Repeat(" ", pad) + arrow
}

// FormatConfirmPrompt constructs the destructive-statement confirmation prompt.
func FormatConfirmPrompt() string {
	return fmt.Sprintf("%s %s ",
		StylePromptText.Render("penguin"),
		StyleWarningText.Render("(confirm y/n)"),
	)
}

// bannerArtWidth is the width in columns of the widest ASCII-art title line.
const (
	bannerArtWidth        = 74
	compactBannerArtWidth = 35
)

// RenderBanner renders a startup banner with an ASCII-art logo scaled to fit
// availWidth: full 6-line shadow art at >= 82 cols, 3-line half-block art at
// 43–81 cols, and a plain bold title below that.
func RenderBanner(host string, port int, db string, availWidth int) string {
	contentWidth := panelContentWidth(availWidth, 0)

	var title []string
	switch {
	case contentWidth == 0 || contentWidth >= bannerArtWidth:
		title = []string{
			`██████╗ ███████╗███╗   ██╗ ██████╗ ██╗   ██╗██╗███╗   ██╗██████╗ ██████╗ `,
			`██╔══██╗██╔════╝████╗  ██║██╔════╝ ██║   ██║██║████╗  ██║██╔══██╗██╔══██╗`,
			`██████╔╝█████╗  ██╔██╗ ██║██║  ███╗██║   ██║██║██╔██╗ ██║██║  ██║██████╔╝`,
			`██╔═══╝ ██╔══╝  ██║╚██╗██║██║   ██║██║   ██║██║██║╚██╗██║██║  ██║██╔══██╗`,
			`██║     ███████╗██║ ╚████║╚██████╔╝╚██████╔╝██║██║ ╚████║██████╔╝██████╔╝`,
			`╚═╝     ╚══════╝╚═╝  ╚═══╝ ╚═════╝  ╚═════╝ ╚═╝╚═╝  ╚═══╝╚═════╝ ╚═════╝ `,
		}
	case contentWidth >= compactBannerArtWidth:
		title = []string{
			`█▀█ █▀▀ █▄ █ █▀▀ █ █ █ █▄ █ █▀▄ █▀▄`,
			`█▀▀ ██▄ █ ▀█ █▄█ █▄█ █ █ ▀█ █▄▀ █▀▄`,
			`▀   ▀▀▀ ▀  ▀ ▀▀▀ ▀▀▀ ▀ ▀  ▀ ▀▀  ▀▀ `,
		}
	}

	var top string
	titleStyle := lipgloss.NewStyle().Foreground(ColorPrimary).Bold(true)
	if len(title) == 0 {
		top = titleStyle.Render("PENGUINDB")
	} else {
		var sb strings.Builder
		for i, line := range title {
			sb.WriteString(titleStyle.Render(line))
			if i < len(title)-1 {
				sb.WriteString("\n")
			}
		}
		top = sb.String()
	}

	if contentWidth == 0 {
		contentWidth = bannerArtWidth
	}
	wrapStyle := lipgloss.NewStyle().Width(contentWidth)

	statusLine := wrapStyle.Render(fmt.Sprintf(" %s %s  %s %s:%d  %s %s",
		lipgloss.NewStyle().Foreground(ColorPrimary).Render("* Connected"),
		lipgloss.NewStyle().Foreground(ColorTextDim).Render("|"),
		lipgloss.NewStyle().Foreground(ColorPrimary).Bold(true).Render("Host:"),
		host, port,
		lipgloss.NewStyle().Foreground(ColorPrimary).Bold(true).Render("Database:"),
		lipgloss.NewStyle().Foreground(ColorPrimary).Bold(true).Render(displayDB(db)),
	))

	helpShortcuts := wrapStyle.Render(fmt.Sprintf(" %s %s   %s %s   %s %s   %s %s   %s %s",
		StyleHelpKey.Render("\\q"), StyleHelpDesc.Render("quit"),
		StyleHelpKey.Render("\\d"), StyleHelpDesc.Render("tables"),
		StyleHelpKey.Render("\\c <db>"), StyleHelpDesc.Render("use database"),
		StyleHelpKey.Render("\\history"), StyleHelpDesc.Render("past queries"),
		StyleHelpKey.Render("\\h"), StyleHelpDesc.Render("help"),
	))

	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(ColorPrimaryDim).
		Padding(1, 2).
		Render(fmt.Sprintf("%s\n\n\n%s\n%s", top, statusLine, helpShortcuts))
}

// Table layout tuning knobs.
const (
	minColWidth = 4
	maxColWidth = 40
)

var reNumeric = regexp.MustCompile(`^-?\d+(\.\d+)?$`)

// FormatResultTable builds a Lipgloss-styled data table from QueryResult headers and data rows.
// availWidth is the current terminal width; columns are truncated proportionally to fit it.
// Pass 0 to disable width-fitting (columns render at natural width).
func FormatResultTable(res *QueryResult, availWidth int) string {
	if res == nil {
		return ""
	}

	if res.Error != nil {
		var pgErr *PGError
		if errors.As(res.Error, &pgErr) && pgErr != nil {
			return FormatPGErrorBox(pgErr, availWidth)
		}
		return FormatErrorBox(res.Error.Error(), availWidth)
	}

	// Everything below comes from the server, so it is sanitized before it
	// reaches the terminal.
	tag := sanitizeLine(res.CommandTag)
	if len(res.Columns) == 0 {
		if tag == "" {
			tag = "OK"
		}
		stats := fmt.Sprintf("%s %s   %s %s",
			StyleStatusTag.Render("OK "+tag),
			lipgloss.NewStyle().Foreground(ColorTextDim).Render("|"),
			StyleTiming.Render(fmt.Sprintf("time: %v", res.ExecutionTime)),
			lipgloss.NewStyle().Foreground(ColorPrimary).Render(fmt.Sprintf("[db: %s]", sanitizeLine(res.ActiveDatabase))),
		)
		return StyleSuccessBox.Render(stats)
	}

	// Column 0 is a synthetic row-number column; the rest mirror res.Columns.
	headers := make([]string, 0, len(res.Columns)+1)
	headers = append(headers, "#")
	for _, col := range res.Columns {
		headers = append(headers, sanitizeLine(col.Name))
	}
	numCols := len(headers)

	// nulls marks SQL NULL cells, shown as a dim NULL. A text value that
	// happens to read NULL is styled like any other text.
	data := make([][]string, 0, len(res.Rows))
	nulls := make([][]bool, 0, len(res.Rows))
	for i, row := range res.Rows {
		newRow := make([]string, 0, numCols)
		nullRow := make([]bool, 0, numCols)
		newRow = append(newRow, strconv.Itoa(i+1))
		nullRow = append(nullRow, false)
		for _, v := range row {
			if v.Valid {
				newRow = append(newRow, sanitizeLine(v.String))
			} else {
				newRow = append(newRow, "NULL")
			}
			nullRow = append(nullRow, !v.Valid)
		}
		data = append(data, newRow)
		nulls = append(nulls, nullRow)
	}

	widths, wasTruncated := computeColumnWidths(headers, data, availWidth, numCols)

	rightAlign := make([]bool, numCols)
	rightAlign[0] = true
	for c := 1; c < numCols; c++ {
		rightAlign[c] = isNumericColumn(data, nulls, c)
	}

	rendered := make([][]string, len(data))
	for r, row := range data {
		newRow := make([]string, numCols)
		for c := 0; c < numCols; c++ {
			val := ""
			if c < len(row) {
				val = row[c]
			}
			newRow[c] = truncateCell(val, widths[c])
		}
		rendered[r] = newRow
	}

	t := table.New().
		Headers(headers...).
		Rows(rendered...).
		Border(lipgloss.NormalBorder()).
		BorderStyle(lipgloss.NewStyle().Foreground(ColorPrimaryDim)).
		StyleFunc(func(row, col int) lipgloss.Style {
			if row == table.HeaderRow {
				return StyleHeader
			}
			isAltRow := row%2 == 1
			isNull := row >= 0 && row < len(nulls) && col >= 0 && col < len(nulls[row]) && nulls[row][col]

			var style lipgloss.Style
			switch {
			case col == 0:
				if isAltRow {
					style = StyleAltRowNumCell
				} else {
					style = StyleRowNumCell
				}
			case isNull:
				if isAltRow {
					style = StyleAltNullCell
				} else {
					style = StyleNullCell
				}
			case isAltRow:
				style = StyleAltCell
			default:
				style = StyleCell
			}

			if col < len(rightAlign) && rightAlign[col] {
				style = style.Align(lipgloss.Right)
			}
			return style
		})

	var sb strings.Builder
	sb.WriteString(t.Render())

	footer := fmt.Sprintf("%s  %s  %s  %s",
		StyleStatusTag.Render(fmt.Sprintf("%d row(s)", len(res.Rows))),
		lipgloss.NewStyle().Foreground(ColorTextDim).Render("|"),
		StyleTiming.Render(fmt.Sprintf("time: %v", res.ExecutionTime)),
		lipgloss.NewStyle().Foreground(ColorPrimary).Render(tag),
	)
	if wasTruncated {
		footer += "  " + StyleMuted.Render("(columns truncated - widen terminal for full view)")
	}
	sb.WriteString("\n" + footer)

	return sb.String()
}

// computeColumnWidths returns a per-column render width. If availWidth <= 0, columns
// are sized to their full content width, for output that scrolls sideways. Otherwise
// each column is capped at maxColWidth and widths are scaled down so the table fits
// within availWidth; see shrinkWidths. The second return value reports whether any
// column is narrower than its content.
func computeColumnWidths(headers []string, data [][]string, availWidth, numCols int) ([]int, bool) {
	natural := make([]int, numCols)
	capped := false
	for c := 0; c < numCols; c++ {
		w := lipgloss.Width(headers[c])
		for _, row := range data {
			if c < len(row) {
				if cw := lipgloss.Width(row[c]); cw > w {
					w = cw
				}
			}
		}
		if availWidth > 0 && w > maxColWidth {
			w = maxColWidth
			capped = true
		}
		if w < minColWidth {
			w = minColWidth
		}
		natural[c] = w
	}

	if availWidth <= 0 {
		return natural, false
	}

	total := 0
	for _, w := range natural {
		total += w
	}

	// Reserve space for borders (numCols+1 verticals) and cell padding (2 per column).
	overhead := (numCols + 1) + (numCols * 2)
	budget := availWidth - overhead
	if total <= budget {
		return natural, capped
	}
	return shrinkWidths(natural, total, budget), true
}

// shrinkWidths scales natural widths (each at least minColWidth, summing to
// total > budget) so they sum to at most budget. Each column keeps minColWidth
// when the budget allows it, and the rest of the budget is shared in proportion
// to how far each column's natural width exceeds that floor. Below that, the
// budget is split evenly with a floor of 1 column each, the narrowest a cell
// can render, so only a budget smaller than the column count can overflow.
func shrinkWidths(natural []int, total, budget int) []int {
	n := len(natural)
	out := make([]int, n)
	if budget < n*minColWidth {
		even := max(budget/n, 1)
		for c := range out {
			out[c] = even
		}
		return out
	}

	spare := budget - n*minColWidth
	excess := total - n*minColWidth // greater than spare, since total > budget
	used := 0
	for c, w := range natural {
		out[c] = minColWidth + (w-minColWidth)*spare/excess
		used += out[c]
	}
	// Integer division rounds down; hand the leftover columns back one at a time.
	for c := 0; c < n && used < budget; c++ {
		if out[c] < natural[c] {
			out[c]++
			used++
		}
	}
	return out
}

// isNumericColumn reports whether every non-null value in a column looks numeric,
// used to right-align that column for readability. nulls marks SQL NULL cells.
func isNumericColumn(data [][]string, nulls [][]bool, col int) bool {
	seenValue := false
	for r, row := range data {
		if col >= len(row) {
			continue
		}
		v := row[col]
		if v == "" || (r < len(nulls) && col < len(nulls[r]) && nulls[r][col]) {
			continue
		}
		if !reNumeric.MatchString(v) {
			return false
		}
		seenValue = true
	}
	return seenValue
}

// truncateCell shortens a cell's text to fit width display columns, appending an
// ellipsis when cut. Wide characters such as CJK count as two columns.
func truncateCell(s string, width int) string {
	if lipgloss.Width(s) <= width {
		return s
	}
	if width <= 3 {
		return strings.Repeat(".", max(width, 0))
	}
	return ansi.Truncate(s, width, "...")
}

// sanitizeText strips terminal escape sequences and control characters from
// untrusted text (server errors, column names, cell values) so it cannot move
// the cursor, recolor output or retitle the terminal. Newline and tab survive.
func sanitizeText(s string) string {
	s = ansi.Strip(s)
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// sanitizeLine is sanitizeText for single-line slots such as table cells,
// where a newline or tab would break the row layout; both become a space.
func sanitizeLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		return r
	}, sanitizeText(s))
}

// panelOverhead is the horizontal space a rounded border with Padding(1, 2)
// takes up (6 columns), plus 2 columns of slack at the terminal edge.
const panelOverhead = 8

// panelContentWidth returns the width available for content inside a bordered
// panel on a terminal availWidth columns wide, after reserving columns for a
// fixed-width prefix. It returns 0 when the terminal width is unknown
// (availWidth <= 0), meaning render at natural width, and at least 1 otherwise.
// Every panel formatter sizes its content with this so they behave the same
// on narrow terminals.
func panelContentWidth(availWidth, reserved int) int {
	if availWidth <= 0 {
		return 0
	}
	return max(availWidth-panelOverhead-reserved, 1)
}

// FormatErrorBox renders an error diagnostic panel, wrapped to fit the terminal width.
func FormatErrorBox(errText string, availWidth int) string {
	msg := lipgloss.NewStyle().Foreground(ColorError)
	if w := panelContentWidth(availWidth, 0); w > 0 {
		msg = msg.Width(w)
	}
	content := fmt.Sprintf("%s\n\n%s",
		StyleErrorTitle.Render("ERROR DIAGNOSTIC"),
		msg.Render(sanitizeText(errText)),
	)
	return StyleErrorBox.Render(content)
}

// isCaretLine reports whether line is a diagnostic caret underline (spaces/tabs
// followed by one or more '^' characters).
func isCaretLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	for _, r := range trimmed {
		if r != '^' {
			return false
		}
	}
	return true
}

// FormatPGErrorBox renders a structured PostgreSQL ErrorResponse with severity
// badge, SQLSTATE, position, primary message, highlighted source snippet with
// caret underline, and optional hint, using the CLI's theme palette.
func FormatPGErrorBox(pgErr *PGError, availWidth int) string {
	if pgErr == nil {
		return ""
	}

	severity := strings.ToUpper(strings.TrimSpace(sanitizeLine(pgErr.Severity)))
	if severity == "" {
		severity = "ERROR"
	}

	isWarn := severity == "WARNING" || severity == "NOTICE"
	accent := ColorError
	titleStyle := StyleErrorTitle
	boxStyle := StyleErrorBox
	if isWarn {
		accent = ColorWarning
		titleStyle = StyleWarningTitle
		boxStyle = StyleWarningBox
	}

	// Header: [SEVERITY] SQLSTATE <code>  pos <N>
	var headerParts []string
	headerParts = append(headerParts, titleStyle.Render(severity))
	if pgErr.Code != "" {
		headerParts = append(headerParts, StyleMuted.Render("SQLSTATE "+sanitizeLine(pgErr.Code)))
	}
	if pgErr.Position > 0 {
		headerParts = append(headerParts, StyleMuted.Render(fmt.Sprintf("pos %d", pgErr.Position)))
	}
	contentWidth := panelContentWidth(availWidth, 0)
	header := strings.Join(headerParts, "  ")
	if contentWidth > 0 {
		header = lipgloss.NewStyle().Width(contentWidth).Render(header)
	}

	// Primary diagnostic message
	msgStyle := lipgloss.NewStyle().Foreground(accent)
	if contentWidth > 0 {
		msgStyle = msgStyle.Width(contentWidth)
	}

	var sections []string
	sections = append(sections, header)
	if pgErr.Message != "" {
		sections = append(sections, msgStyle.Render(sanitizeText(pgErr.Message)))
	}

	// Source snippet and caret underline (from Diagnostic.Snippet())
	if pgErr.Detail != "" {
		detailLines := strings.Split(sanitizeText(pgErr.Detail), "\n")
		codeStyle := lipgloss.NewStyle().Foreground(ColorText)
		caretStyle := lipgloss.NewStyle().Bold(true).Foreground(accent)
		moreStyle := StyleMuted.Italic(true)

		var rendered []string
		for _, line := range detailLines {
			if contentWidth > 0 && lipgloss.Width(line) > contentWidth {
				line = truncateCell(line, contentWidth)
			}
			switch {
			case isCaretLine(line):
				rendered = append(rendered, caretStyle.Render(line))
			case strings.HasPrefix(strings.TrimSpace(line), "... and "):
				rendered = append(rendered, moreStyle.Render(line))
			default:
				rendered = append(rendered, codeStyle.Render(line))
			}
		}
		sections = append(sections, strings.Join(rendered, "\n"))
	}

	// Optional remediation hint
	if pgErr.Hint != "" {
		hintStyle := lipgloss.NewStyle().Foreground(ColorText)
		if contentWidth > 0 {
			hintStyle = hintStyle.Width(contentWidth)
		}
		hintText := StyleWarningText.Render("Hint:") + " " + sanitizeText(pgErr.Hint)
		sections = append(sections, hintStyle.Render(hintText))
	}

	return boxStyle.Render(strings.Join(sections, "\n\n"))
}

// FormatConfirmBox renders the "are you sure?" panel shown before a destructive
// statement runs. availWidth wraps the embedded SQL so long statements don't
// overflow the terminal.
func FormatConfirmBox(sql, reason string, availWidth int) string {
	sqlStyle := lipgloss.NewStyle().Foreground(ColorText)
	if w := panelContentWidth(availWidth, 0); w > 0 {
		sqlStyle = sqlStyle.Width(w)
	}
	content := fmt.Sprintf("%s\n\n%s\n\n%s\n\n%s",
		StyleWarningText.Render("CONFIRMATION REQUIRED"),
		StyleMuted.Render(reason),
		sqlStyle.Render(sanitizeText(sql)),
		StyleHelpDesc.Render("[y] run it    [n / esc] cancel"),
	)
	return StyleWarningBox.Render(content)
}

// FormatConfirmResolved renders a short one-line record of how a confirmation was resolved.
func FormatConfirmResolved(confirmed bool) string {
	if confirmed {
		return StyleTiming.Render("-> confirmed, executing...")
	}
	return StyleMuted.Render("-> cancelled")
}

// FormatHistory renders the list of previously executed statements, wrapping each
// entry to availWidth so long statements don't push the box past the terminal edge.
func FormatHistory(history []string, availWidth int) string {
	if len(history) == 0 {
		return StyleMuted.Render("No statements executed yet this session.")
	}

	// historyIndexWidth reserves room for the "[NN] " prefix plus one column of slack.
	const historyIndexWidth = 6
	entryStyle := lipgloss.NewStyle().Foreground(ColorText)
	if w := panelContentWidth(availWidth, historyIndexWidth); w > 0 {
		entryStyle = entryStyle.Width(w)
	}

	var sb strings.Builder
	sb.WriteString(StyleTitle.Render("QUERY HISTORY") + "\n\n")
	for i, h := range history {
		idx := StyleHelpKey.Render(fmt.Sprintf("[%2d]", i+1))
		sb.WriteString(lipgloss.JoinHorizontal(lipgloss.Top, idx+" ", entryStyle.Render(sanitizeText(h))) + "\n")
	}

	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(ColorPrimaryDim).
		Padding(1, 2).
		Render(strings.TrimRight(sb.String(), "\n"))
}

// FormatHelpPanel renders the SQL syntax and commands helper reference card.
func FormatHelpPanel(availWidth int) string {
	title := StyleTitle.Render("PENGUINDB SQL COMMAND CHEAT SHEET")

	commands := []struct {
		cmd  string
		desc string
	}{
		{"SELECT col1, col2 FROM tbl WHERE cond ORDER BY col ASC;", "Query records with filters and sorting"},
		{"INSERT INTO tbl VALUES (val1, val2), (...);", "Insert single or multiple row tuples"},
		{"UPDATE tbl SET col = val WHERE cond;", "Modify column values of matching rows"},
		{"DELETE FROM tbl WHERE cond;", "Delete matching row tuples from table"},
		{"CREATE DATABASE db_name; / USE db_name;", "Create or switch active target database"},
		{"SHOW DATABASES; / SHOW TABLES;", "List databases or tables in active database"},
		{"DESCRIBE tbl; / DESC tbl;", "Inspect columns, types, keys, and defaults"},
		{"CREATE TABLE tbl (id INT PRIMARY KEY, name VARCHAR(50));", "Create new database table schema"},
		{"DROP TABLE tbl; / DROP DATABASE db_name;", "Drop table or database entity"},
		{"\\d or \\dt", "Shortcut: list all tables in active database"},
		{"\\d tbl", "Shortcut: describe table schema"},
		{"\\l or \\databases", "Shortcut: list all databases"},
		{"\\c db_name", "Shortcut: switch active working database"},
		{"\\history", "Shortcut: list previously executed statements"},
		{"\\export file.csv", "Shortcut: export the last result set to CSV"},
		{"Enter", "Run input ending in ; or a \\ command, else start a new line"},
		{"Alt+Enter / Shift+Enter", "Always start a new line, even after ;"},
		{"Up / Down", "Move between lines; recall history from the first or last line"},
		{"Ctrl+C", "Discard the current input; quit when the input is empty"},
		{"PgUp / PgDn, Shift+Up / Shift+Down", "Scroll the output by a page or a line"},
		{"\\clear", "Clear TUI screen terminal output"},
		{"PgUp / PgDn / Wheel", "Scroll output vertically (also Shift+↑/↓)"},
		{"Shift+← / →", "Scroll wide tables horizontally (or ←/→ on empty prompt)"},
		{"\\q or exit", "Disconnect wire client and exit PenguinDB CLI"},
	}

	// The command column is up to 40 wide and gives way so descriptions keep at
	// least 20 columns. When the command column would drop below 16, each
	// description goes on its own indented line under its command instead.
	const (
		maxCmdColWidth = 40
		minCmdColWidth = 16
		minDescWidth   = 20
		stackedIndent  = 2
	)
	keyStyle := StyleHelpKey.Width(maxCmdColWidth)
	descStyle := lipgloss.NewStyle().Foreground(ColorTextDim)
	stacked := false
	if content := panelContentWidth(availWidth, 0); content > 0 {
		title = StyleTitle.Width(content).Render("PENGUINDB SQL COMMAND CHEAT SHEET")
		cmdWidth := min(maxCmdColWidth, content-minDescWidth)
		if cmdWidth < minCmdColWidth {
			stacked = true
			keyStyle = StyleHelpKey.Width(content)
			descStyle = descStyle.Width(content).PaddingLeft(stackedIndent)
		} else {
			keyStyle = StyleHelpKey.Width(cmdWidth)
			descStyle = descStyle.Width(content - cmdWidth)
		}
	}

	var sb strings.Builder
	sb.WriteString(title + "\n\n")

	for _, c := range commands {
		key := keyStyle.Render(c.cmd)
		desc := descStyle.Render(c.desc)
		if stacked {
			sb.WriteString(key + "\n" + desc + "\n")
		} else {
			sb.WriteString(lipgloss.JoinHorizontal(lipgloss.Top, key, desc) + "\n")
		}
	}

	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(ColorPrimaryDim).
		Padding(1, 2).
		Render(sb.String())
}
