package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
)

// --- editor -----------------------------------------------------------------

// editor is a multiline rune buffer with a cursor. Enter is handled by the
// shell; ctrl+j inserts a newline through insert("\n").
type editor struct {
	buf []rune
	cur int
}

func (e *editor) String() string { return string(e.buf) }

func (e *editor) reset() {
	e.buf = e.buf[:0]
	e.cur = 0
}

func (e *editor) set(s string) {
	e.buf = []rune(sanitize(s))
	e.cur = len(e.buf)
}

func (e *editor) insert(s string) {
	runes := []rune(s)
	if len(runes) == 0 {
		return
	}
	e.buf = append(e.buf, make([]rune, len(runes))...)
	copy(e.buf[e.cur+len(runes):], e.buf[e.cur:len(e.buf)-len(runes)])
	copy(e.buf[e.cur:], runes)
	e.cur += len(runes)
}

func (e *editor) backspace() {
	if e.cur == 0 {
		return
	}
	copy(e.buf[e.cur-1:], e.buf[e.cur:])
	e.buf = e.buf[:len(e.buf)-1]
	e.cur--
}

func (e *editor) delete() {
	if e.cur >= len(e.buf) {
		return
	}
	copy(e.buf[e.cur:], e.buf[e.cur+1:])
	e.buf = e.buf[:len(e.buf)-1]
}

func (e *editor) left() {
	if e.cur > 0 {
		e.cur--
	}
}

func (e *editor) right() {
	if e.cur < len(e.buf) {
		e.cur++
	}
}

func (e *editor) home() { e.cur = e.lineStart() }
func (e *editor) end()  { e.cur = e.lineEnd() }

func (e *editor) lineStart() int {
	start := e.cur
	for start > 0 && e.buf[start-1] != '\n' {
		start--
	}
	return start
}

func (e *editor) lineEnd() int {
	end := e.cur
	for end < len(e.buf) && e.buf[end] != '\n' {
		end++
	}
	return end
}

func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// wordLeftPos is the start of the word before the cursor, skipping any
// separators first, as readline's backward-word does.
func (e *editor) wordLeftPos() int {
	i := e.cur
	for i > 0 && !isWordRune(e.buf[i-1]) {
		i--
	}
	for i > 0 && isWordRune(e.buf[i-1]) {
		i--
	}
	return i
}

// wordRightPos is the end of the word after the cursor.
func (e *editor) wordRightPos() int {
	i := e.cur
	for i < len(e.buf) && !isWordRune(e.buf[i]) {
		i++
	}
	for i < len(e.buf) && isWordRune(e.buf[i]) {
		i++
	}
	return i
}

func (e *editor) wordLeft()  { e.cur = e.wordLeftPos() }
func (e *editor) wordRight() { e.cur = e.wordRightPos() }

// deleteRange removes buf[from:to] and leaves the cursor at from.
func (e *editor) deleteRange(from, to int) {
	if from >= to {
		return
	}
	e.buf = append(e.buf[:from], e.buf[to:]...)
	e.cur = from
}

func (e *editor) deleteWordBack()    { e.deleteRange(e.wordLeftPos(), e.cur) }
func (e *editor) deleteWordForward() { e.deleteRange(e.cur, e.wordRightPos()) }

// killToEnd deletes to the end of the line; at the end it joins the next line.
func (e *editor) killToEnd() {
	end := e.lineEnd()
	if end == e.cur && end < len(e.buf) {
		end++
	}
	e.deleteRange(e.cur, end)
}

// up moves to the previous logical line, preserving the column. It reports
// false when the cursor is already on the first line, so the shell can fall
// back to prompt history.
func (e *editor) up() bool {
	start := e.lineStart()
	if start == 0 {
		return false
	}
	end := start - 1
	prevStart := end
	for prevStart > 0 && e.buf[prevStart-1] != '\n' {
		prevStart--
	}
	col := e.cur - start
	e.cur = prevStart + minInt(col, end-prevStart)
	return true
}

func (e *editor) down() bool {
	start := e.lineStart()
	end := e.lineEnd()
	if end >= len(e.buf) {
		return false
	}
	nextStart := end + 1
	nextEnd := nextStart
	for nextEnd < len(e.buf) && e.buf[nextEnd] != '\n' {
		nextEnd++
	}
	col := e.cur - start
	e.cur = nextStart + minInt(col, nextEnd-nextStart)
	return true
}

// position returns the 1-based line and display column of the cursor.
func (e *editor) position() (line, col int) {
	line, col = 1, 1
	for i := range minInt(e.cur, len(e.buf)) {
		if e.buf[i] == '\n' {
			line++
			col = 1
		} else {
			col += runeWidth(e.buf[i])
		}
	}
	return line, col
}

// --- prompt history ---------------------------------------------------------

func (m *model) navUp() {
	if m.editor.up() {
		return
	}
	if len(m.history) == 0 {
		return
	}
	if m.histIdx == -1 {
		m.draft = m.editor.String()
		m.histIdx = len(m.history)
	}
	if m.histIdx > 0 {
		m.histIdx--
		m.editor.set(m.history[m.histIdx])
	}
}

func (m *model) navDown() {
	if m.editor.down() {
		return
	}
	if m.histIdx == -1 {
		return
	}
	m.histIdx++
	if m.histIdx >= len(m.history) {
		m.histIdx = -1
		m.editor.set(m.draft)
		return
	}
	m.editor.set(m.history[m.histIdx])
}

// --- slash completion -------------------------------------------------------

type slashCommand struct {
	name string
	help string
}

var slashCommands = []slashCommand{
	{"/resume", "Resume a different session"},
	{"/sessions", "List native sessions"},
	{"/new", "Start a new session"},
	{"/agents", "Monitor subagents"},
	{"/login", "Store an API key for a provider"},
	{"/model", "Show or switch the active model"},
	{"/preview", "Preview an image file"},
	{"/details", "Show session and tool details"},
	{"/clear", "Clear the transcript"},
	{"/help", "List commands and key bindings"},
	{"/quit", "Exit omp-lite"},
}

// slashMatches returns the commands whose name starts with the current editor
// prefix. Whitespace means the user is typing arguments, so the menu closes.
func (m *model) slashMatches() []slashCommand {
	if m.slashOff {
		return nil
	}
	s := m.editor.String()
	if !strings.HasPrefix(s, "/") || strings.ContainsAny(s, " \n\t") {
		return nil
	}
	var out []slashCommand
	for _, command := range slashCommands {
		if strings.HasPrefix(command.name, s) {
			out = append(out, command)
		}
	}
	return out
}

func (m *model) slashOpen() bool { return len(m.slashMatches()) > 0 }

func (m *model) slashMove(delta int) {
	matches := m.slashMatches()
	if len(matches) == 0 {
		return
	}
	m.slashIndex = (m.slashIndex + delta + len(matches)) % len(matches)
}

// slashAccept completes the highlighted command into the editor. It returns
// false when the editor already names exactly that command, so the next Enter
// submits it instead of adding a trailing space forever.
func (m *model) slashAccept() bool {
	matches := m.slashMatches()
	if len(matches) == 0 {
		return false
	}
	if m.slashIndex >= len(matches) {
		m.slashIndex = len(matches) - 1
	}
	chosen := matches[m.slashIndex].name
	if strings.TrimSpace(m.editor.String()) == chosen {
		return false
	}
	m.editor.set(chosen + " ")
	m.slashIndex = 0
	m.histIdx = -1
	return true
}

// slashView renders the filtered command menu above the prompt.
func (m *model) slashView(width int) []string {
	matches := m.slashMatches()
	if len(matches) == 0 {
		return nil
	}
	if m.slashIndex >= len(matches) {
		m.slashIndex = len(matches) - 1
	}
	if width < 12 {
		width = 12
	}
	out := make([]string, 0, len(matches))
	for i, command := range matches {
		prefix := "  "
		style := ansiDim
		if i == m.slashIndex {
			prefix = "> "
			style = ansiAccent
		}
		line := prefix + style + command.name + ansiReset
		if gap := 12 - displayWidth(prefix+command.name); gap > 0 {
			line += strings.Repeat(" ", gap)
		} else {
			line += " "
		}
		line += ansiDim + command.help + ansiReset
		out = append(out, trimStyled(line, width))
	}
	return out
}

// --- history search (ctrl+r) ------------------------------------------------

type searchState struct {
	active bool
	query  string
	items  []string
	sel    int
	err    string
}

func (m *model) openSearch() tea.Cmd {
	m.search = searchState{active: true}
	m.search.items = m.filterLocal("")
	if m.rt.History == nil {
		return nil
	}
	return m.queryHistory("")
}

func (m *model) seedHistoryCmd() tea.Cmd {
	return func() tea.Msg {
		items, err := m.rt.History("")
		return historySeedMsg{items: items, err: err}
	}
}

// seedHistoryReady loads the shared recent prompts into the local up/down
// ring. RecentHistory is newest-first; navUp expects oldest-first.
func (m *model) seedHistoryReady(msg historySeedMsg) {
	if msg.err != nil || len(msg.items) == 0 {
		return
	}
	seeded := make([]string, 0, len(msg.items)+len(m.history))
	seen := make(map[string]bool, len(msg.items)+len(m.history))
	for i := len(msg.items) - 1; i >= 0; i-- {
		prompt := msg.items[i]
		if prompt == "" || seen[prompt] {
			continue
		}
		seen[prompt] = true
		seeded = append(seeded, prompt)
	}
	for _, prompt := range m.history {
		if prompt == "" || seen[prompt] {
			continue
		}
		seen[prompt] = true
		seeded = append(seeded, prompt)
	}
	m.history = seeded
	m.histIdx = -1
}

func (m *model) queryHistory(query string) tea.Cmd {
	if m.rt.History == nil {
		return nil
	}
	return func() tea.Msg {
		items, err := m.rt.History(query)
		return historyMsg{query: query, items: items, err: err}
	}
}

func (m *model) historyReady(msg historyMsg) {
	if !m.search.active || msg.query != m.search.query {
		return
	}
	items := mergePrompts(msg.items, m.filterLocal(msg.query))
	m.search.items = items
	if msg.err != nil {
		m.search.err = msg.err.Error()
	} else {
		m.search.err = ""
	}
	m.clampSelection()
}

func (m *model) filterLocal(query string) []string {
	query = strings.ToLower(query)
	out := make([]string, 0, minInt(len(m.history), 100))
	for i := len(m.history) - 1; i >= 0 && len(out) < 100; i-- {
		prompt := m.history[i]
		if query == "" || strings.Contains(strings.ToLower(prompt), query) {
			out = append(out, prompt)
		}
	}
	return out
}

func mergePrompts(remote, local []string) []string {
	seen := make(map[string]bool, len(remote)+len(local))
	out := make([]string, 0, len(remote)+len(local))
	for _, list := range [][]string{remote, local} {
		for _, prompt := range list {
			if prompt == "" || seen[prompt] {
				continue
			}
			seen[prompt] = true
			out = append(out, prompt)
			if len(out) >= 100 {
				return out
			}
		}
	}
	return out
}

func (m *model) clampSelection() {
	if len(m.search.items) == 0 {
		m.search.sel = 0
		return
	}
	if m.search.sel < 0 {
		m.search.sel = 0
	}
	if m.search.sel >= len(m.search.items) {
		m.search.sel = len(m.search.items) - 1
	}
}

func (m *model) handleSearchKey(key tea.KeyMsg) tea.Cmd {
	changed := false
	switch key.Type {
	case tea.KeyCtrlC, tea.KeyEsc:
		m.search.active = false
	case tea.KeyEnter:
		m.clampSelection()
		if len(m.search.items) > 0 {
			m.editor.set(m.search.items[m.search.sel])
			m.histIdx = -1
			m.slashOff = false
		}
		m.search.active = false
	case tea.KeyUp:
		if len(m.search.items) > 0 {
			m.search.sel--
			if m.search.sel < 0 {
				m.search.sel = len(m.search.items) - 1
			}
		}
	case tea.KeyDown:
		if len(m.search.items) > 0 {
			m.search.sel++
			if m.search.sel >= len(m.search.items) {
				m.search.sel = 0
			}
		}
	case tea.KeyBackspace:
		if runes := []rune(m.search.query); len(runes) > 0 {
			m.search.query = string(runes[:len(runes)-1])
			changed = true
		}
	case tea.KeyCtrlU:
		if m.search.query != "" {
			m.search.query = ""
			changed = true
		}
	case tea.KeySpace:
		m.search.query += " "
		changed = true
	case tea.KeyRunes:
		m.search.query += strings.ReplaceAll(sanitize(string(key.Runes)), "\n", " ")
		changed = true
	}
	if !changed {
		return nil
	}
	m.search.items = m.filterLocal(m.search.query)
	m.search.err = ""
	m.search.sel = 0
	return m.queryHistory(m.search.query)
}

func (m *model) searchView(width int) []string {
	if !m.search.active {
		return nil
	}
	out := []string{ansiAccent + "history search" + ansiReset + ansiDim + "  enter insert · esc close" + ansiReset}
	query := m.search.query
	out = append(out, ansiDim+"? "+ansiReset+query+ansiInv+" "+ansiReset)
	const maxItems = 8
	start := 0
	if m.search.sel >= maxItems {
		start = m.search.sel - maxItems + 1
	}
	for i := start; i < len(m.search.items) && i < start+maxItems; i++ {
		item := sanitize(strings.ReplaceAll(m.search.items[i], "\n", " "))
		item = truncatePlain(item, maxInt(width-2, 8))
		if i == m.search.sel {
			out = append(out, ansiInv+"> "+item+ansiReset)
		} else {
			out = append(out, "  "+item)
		}
	}
	if start > 0 {
		out = append(out, ansiDim+fmt.Sprintf("… %d more", start)+ansiReset)
	}
	if m.search.err != "" {
		out = append(out, ansiRed+truncatePlain(m.search.err, width)+ansiReset)
	}
	return out
}

// --- input rendering --------------------------------------------------------

func (m *model) inputView(width int) []string {
	if width < 8 {
		width = 8
	}
	lineNo, colNo := m.editor.position()
	marker := fmt.Sprintf("%d:%d", lineNo, colNo)
	markerWidth := 0
	if width >= 24 {
		markerWidth = displayWidth(marker) + 2
	}
	avail := width - 2 - markerWidth
	if markerWidth == 0 {
		avail-- // keep a cell for the trailing cursor
	}
	if avail < 1 {
		avail = 1
	}

	raw := m.editor.String()
	lines := strings.Split(raw, "\n")
	lineStarts := make([]int, len(lines))
	offset := 0
	for i, line := range lines {
		lineStarts[i] = offset
		offset += len([]rune(line)) + 1
	}
	cursorLine := lineNo - 1
	cursorCol := m.editor.cur - lineStarts[cursorLine]

	var out []string
	var rows []inputRow
	cursorRow := -1 // screen row that holds the cursor
	for i, line := range lines {
		runes := []rune(line)
		showCursor := i == cursorLine
		chunks := editorChunks(runes, avail)
		for chunkIndex, chunk := range chunks {
			if showCursor && cursorRow < 0 && (cursorCol < chunk[1] || chunkIndex == len(chunks)-1) {
				cursorRow = len(out)
			}
			rows = append(rows, inputRow{start: lineStarts[i] + chunk[0], runes: runes[chunk[0]:chunk[1]]})
			var b strings.Builder
			for j := chunk[0]; j < chunk[1]; j++ {
				if showCursor && j == cursorCol {
					b.WriteString(ansiInv)
					b.WriteRune(runes[j])
					b.WriteString(ansiReset)
					continue
				}
				b.WriteRune(runes[j])
			}
			if showCursor && cursorCol >= chunk[1] && chunkIndex == len(chunks)-1 && cursorCol >= len(runes) {
				b.WriteString(ansiInv + " " + ansiReset)
			}
			prefix := "  "
			if i == 0 && chunkIndex == 0 {
				prefix = ansiAccent + "> " + ansiReset
			}
			out = append(out, prefix+b.String())
		}
	}
	// Keep the cursor row visible for a tall prompt.
	const maxInputLines = 6
	if len(out) > maxInputLines {
		first := 0
		if cursorRow >= maxInputLines {
			first = cursorRow - maxInputLines + 1
		}
		end := first + maxInputLines
		if end > len(out) {
			end = len(out)
			first = end - maxInputLines
		}
		out = out[first:end]
		rows = rows[first:end]
	}
	m.inputRows = rows
	if markerWidth > 0 && len(out) > 0 {
		pad := width - displayWidth(out[0]) - displayWidth(marker)
		if pad > 0 {
			out[0] += strings.Repeat(" ", pad) + ansiDim + marker + ansiReset
		}
	}
	return out
}

// editorChunks splits one logical line into [start,end) rune ranges of at most
// width display columns. An empty line yields one empty chunk.
func editorChunks(runes []rune, width int) [][2]int {
	if len(runes) == 0 {
		return [][2]int{{0, 0}}
	}
	var chunks [][2]int
	start := 0
	used := 0
	for i, r := range runes {
		w := runeWidth(r)
		if used+w > width && i > start {
			chunks = append(chunks, [2]int{start, i})
			start = i
			used = 0
		}
		used += w
	}
	chunks = append(chunks, [2]int{start, len(runes)})
	return chunks
}

// --- @file completion -------------------------------------------------------

// completeFile expands the last whitespace-delimited token when it starts with
// '@'. Names come from one directory listing relative to the session cwd; the
// completion is deterministic and never walks the tree.
func (m *model) completeFile() bool {
	text := m.editor.String()
	start := strings.LastIndexAny(text, " \n") + 1
	token := text[start:]
	if !strings.HasPrefix(token, "@") || len(token) > 256 {
		return false
	}
	spec := token[1:]
	// Repeated tabs cycle through the matches of the text the cycle started
	// from, not of the name the last tab completed to.
	orig := spec
	if m.fileCycle.token == token {
		orig = m.fileCycle.orig
	}
	dirPart, base := filepath.Split(orig)
	root := m.workingDir()
	dir := dirPart
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dirPart)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	var matches []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, base) {
			continue
		}
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(base, ".") {
			continue
		}
		match := dirPart + name
		if entry.IsDir() {
			match += "/"
		}
		matches = append(matches, match)
		if len(matches) >= 50 {
			break
		}
	}
	if len(matches) == 0 {
		return false
	}
	sort.Strings(matches)
	next := matches[0]
	for i, match := range matches {
		if match == spec {
			next = matches[(i+1)%len(matches)]
			break
		}
	}
	replacement := "@" + sanitize(next)
	m.fileCycle.token, m.fileCycle.orig = replacement, orig
	newText := text[:start] + replacement
	m.editor.buf = []rune(newText)
	m.editor.cur = len([]rune(text[:start])) + len([]rune(replacement))
	m.histIdx = -1
	return true
}

func (m *model) workingDir() string {
	if m.rt != nil && m.rt.Session != nil {
		if cwd := m.rt.Session.Header().Cwd; cwd != "" {
			return cwd
		}
	}
	cwd, _ := os.Getwd()
	return cwd
}
