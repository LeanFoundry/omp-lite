package tui

import (
	"encoding/base64"
	"io"
	"os"
	"strings"
	"sync"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
)

// lockedOutput serializes writes to the terminal so an OSC 52 copy cannot
// interleave with a frame Bubble Tea is writing. It keeps Fd so Bubble Tea
// still detects the terminal size and raw mode.
type lockedOutput struct {
	mu sync.Mutex
	f  *os.File
}

func (o *lockedOutput) Read(p []byte) (int, error) { return o.f.Read(p) }
func (o *lockedOutput) Close() error               { return o.f.Close() }
func (o *lockedOutput) Fd() uintptr                { return o.f.Fd() }
func (o *lockedOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.f.Write(p)
}

// selPoint is a transcript position: an absolute body line and a display column.
type selPoint struct{ line, col int }

func (a selPoint) before(b selPoint) bool {
	return a.line < b.line || (a.line == b.line && a.col < b.col)
}

// selection is a mouse drag over the transcript. It is kept in body-line
// coordinates so the highlight stays on its text while output streams in.
type selection struct {
	active   bool
	dragging bool
	anchor   selPoint
	head     selPoint
}

// ordered returns the selection's start and end, start first.
func (s selection) ordered() (selPoint, selPoint) {
	if s.head.before(s.anchor) {
		return s.head, s.anchor
	}
	return s.anchor, s.head
}

// columns returns the selected display columns [from,to) of body line n.
func (s selection) columns(n int) (int, int, bool) {
	if !s.active {
		return 0, 0, false
	}
	start, end := s.ordered()
	if n < start.line || n > end.line {
		return 0, 0, false
	}
	from, to := 0, int(^uint(0)>>1)
	if n == start.line {
		from = start.col
	}
	if n == end.line {
		to = end.col + 1
	}
	return from, to, from < to
}

// screenLayout records where the last frame put the transcript and editor, so
// mouse coordinates can be mapped back to text.
type screenLayout struct {
	shift     int // composed rows cut from the top to fit the terminal
	bodyStart int // body line index shown on the first row
	bodyRows  int // rows given to the body
	bodyLen   int // body lines that exist (the rest is padding)
	inputTop  int // composed row of the first editor row
}

// inputRow is one visible editor row: the buffer offset of its first rune and
// the runes it shows.
type inputRow struct {
	start int
	runes []rune
}

func (m *model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	switch {
	case msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonWheelUp:
		m.scrollBy(wheelScrollLines)
	case msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonWheelDown:
		m.scrollBy(-wheelScrollLines)
	case msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft:
		m.sel = selection{}
		row := msg.Y + m.layout.shift
		if line, ok := m.bodyLineAt(row); ok {
			p := selPoint{line: line, col: msg.X}
			m.sel = selection{dragging: true, anchor: p, head: p}
			return m, nil
		}
		if i := row - m.layout.inputTop; i >= 0 && i < len(m.inputRows) {
			m.clickInput(m.inputRows[i], msg.X)
		}
	case msg.Action == tea.MouseActionMotion && m.sel.dragging:
		row := msg.Y + m.layout.shift
		if row >= m.layout.bodyRows {
			row = m.layout.bodyRows - 1
		}
		if row < 0 {
			row = 0
		}
		if line, ok := m.bodyLineAt(row); ok {
			m.sel.head = selPoint{line: line, col: msg.X}
			m.sel.active = m.sel.head != m.sel.anchor
		}
	case msg.Action == tea.MouseActionRelease && m.sel.dragging:
		m.sel.dragging = false
		if !m.sel.active {
			m.sel = selection{}
			return m, nil
		}
		return m, m.copyCmd(m.selectedText())
	}
	return m, nil
}

// bodyLineAt maps a composed row to a body line that holds text.
func (m *model) bodyLineAt(row int) (int, bool) {
	if row < 0 || row >= m.layout.bodyRows {
		return 0, false
	}
	line := m.layout.bodyStart + row
	return line, line < m.layout.bodyLen
}

// clickInput moves the editor cursor to the clicked cell of one editor row.
// Every row carries a two-column prompt prefix.
func (m *model) clickInput(row inputRow, x int) {
	col := x - 2
	offset := 0
	used := 0
	for offset < len(row.runes) {
		w := runeWidth(row.runes[offset])
		if used+w > col {
			break
		}
		used += w
		offset++
	}
	if col < 0 {
		offset = 0
	}
	m.editor.cur = minInt(row.start+offset, len(m.editor.buf))
}

// selectedText is the plain text under the selection. Box side borders and
// the padding after each line are dropped so copied output pastes cleanly.
func (m *model) selectedText() string {
	body := m.bodyLines(m.contentWidth())
	start, end := m.sel.ordered()
	var lines []string
	for n := start.line; n <= end.line && n < len(body); n++ {
		from, to, ok := m.sel.columns(n)
		if !ok {
			continue
		}
		text := columnSlice(stripANSI(body[n]), from, to)
		text = strings.TrimPrefix(text, "│ ")
		text = strings.TrimRight(text, " ")
		text = strings.TrimSuffix(text, " │")
		lines = append(lines, strings.TrimRight(text, " "))
	}
	return strings.Join(lines, "\n")
}

// columnSlice returns the runes of plain text that start in display columns
// [from,to), the same runes highlightColumns reverses.
func columnSlice(s string, from, to int) string {
	var b strings.Builder
	col := 0
	for _, r := range s {
		w := runeWidth(r)
		if col >= from && col < to {
			b.WriteRune(r)
		}
		col += w
		if col >= to {
			break
		}
	}
	return b.String()
}

// highlightColumns reverses display columns [from,to) of a styled line. A
// reset inside the range would end the reverse attribute, so it is reapplied
// after every escape sequence.
func highlightColumns(s string, from, to int) string {
	var b strings.Builder
	col := 0
	on := false
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			end := skipEscape(s, i)
			b.WriteString(s[i:end])
			if on {
				b.WriteString(ansiInv)
			}
			i = end
			continue
		}
		if !on && col >= from && col < to {
			b.WriteString(ansiInv)
			on = true
		}
		if on && col >= to {
			b.WriteString("\x1b[27m")
			on = false
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		b.WriteRune(r)
		col += runeWidth(r)
		i += size
	}
	if on {
		b.WriteString("\x1b[27m")
	}
	return b.String()
}

// copyCmd sends text to the system clipboard with OSC 52, which Windows
// Terminal, iTerm2, kitty, WezTerm and most modern terminals accept.
func (m *model) copyCmd(text string) tea.Cmd {
	out := m.clipboard
	if out == nil || text == "" {
		return nil
	}
	return func() tea.Msg {
		_, _ = io.WriteString(out, "\x1b]52;c;"+base64.StdEncoding.EncodeToString([]byte(text))+"\a")
		return nil
	}
}
