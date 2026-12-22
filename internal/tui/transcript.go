package tui

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
)

// ANSI styles used by the renderers. They are written directly instead of
// through Lip Gloss so that tests and piped output observe the same bytes.
const (
	ansiReset  = "\x1b[0m"
	ansiDim    = "\x1b[2m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiCyan   = "\x1b[36m"
	ansiAccent = "\x1b[1;34m"
	ansiInv    = "\x1b[7m"
)

type rowKind int

const (
	rowUser rowKind = iota
	rowAssistant
	rowThinking
	rowToolCall
	rowToolResult
	rowError
	rowInfo
	rowImage
)

// row is one transcript entry. Rendered lines are cached per width so a long
// history is not re-wrapped on every frame.
type row struct {
	kind   rowKind
	text   string
	name   string
	args   string
	callID string
	failed bool
	// complete marks a tool call whose result arrived and whose arguments are
	// therefore known in full.
	complete bool
	image    []string
	// preview numbers an image row whose decode has not finished.
	preview int
	// result, diff and expanded belong to a tool call row: the result text,
	// the edit/write diff, and whether ctrl+o expanded the box. live is the
	// output a running bash call has streamed so far.
	result   string
	diff     *editDiff
	expanded bool
	live     string

	width int
	lines []string
	// stream renders an answer that is still arriving, in place of lines.
	stream *streamRender
}

func (r *row) render(width int) []string {
	if r.stream != nil {
		return r.stream.lines(r.text, width)
	}
	if r.lines != nil && r.width == width {
		return r.lines
	}
	var lines []string
	switch r.kind {
	case rowUser:
		lines = renderUser(r.text, width)
	case rowAssistant:
		lines = markdownLines(r.text, width)
	case rowThinking:
		lines = renderThinking(r.text, width)
	case rowToolCall:
		lines = renderToolBox(r, width)
	case rowToolResult:
		lines = renderToolResult(r.text, width, r.failed)
	case rowError:
		lines = renderError(r.text, width)
	case rowInfo:
		lines = renderInfo(r.text, width)
	case rowImage:
		lines = append([]string(nil), r.image...)
	}
	for i, line := range lines {
		lines[i] = trimStyled(line, width)
	}
	r.width = width
	r.lines = lines
	return lines
}

func renderUser(text string, width int) []string {
	text = sanitize(text)
	var out []string
	first := true
	for _, logical := range strings.Split(text, "\n") {
		parts := wrapPlain(logical, maxInt(width-2, 1))
		if len(parts) == 0 {
			parts = []string{""}
		}
		for _, part := range parts {
			prefix := "  "
			if first {
				prefix = "> "
				first = false
			}
			out = append(out, ansiAccent+prefix+ansiReset+part)
		}
	}
	return out
}

func renderThinking(text string, width int) []string {
	text = sanitize(text)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	var out []string
	for _, logical := range strings.Split(text, "\n") {
		for _, part := range wrapPlain(logical, width) {
			if part == "" {
				out = append(out, ansiDim+ansiReset)
				continue
			}
			out = append(out, ansiDim+part+ansiReset)
		}
	}
	return out
}

func renderError(text string, width int) []string {
	text = sanitize(text)
	if text == "" {
		return nil
	}
	var out []string
	for n, logical := range strings.Split(text, "\n") {
		if n == 0 {
			logical = "! " + logical
		}
		for i, part := range wrapPlain(logical, width) {
			if i > 0 && strings.TrimSpace(part) == "" {
				continue
			}
			out = append(out, ansiRed+part+ansiReset)
		}
	}
	return out
}

func renderInfo(text string, width int) []string {
	text = sanitize(text)
	if text == "" {
		return nil
	}
	var out []string
	for _, logical := range strings.Split(text, "\n") {
		for _, part := range wrapPlain(logical, width) {
			out = append(out, ansiDim+part+ansiReset)
		}
	}
	return out
}

func renderToolResult(text string, width int, failed bool) []string {
	text = sanitize(text)
	if isUnifiedDiff(text) {
		return renderDiff(text, width)
	}
	one := strings.Join(strings.Fields(text), " ")
	one = truncatePlain(one, 120)
	prefix := "  ↳ "
	parts := wrapPlain(prefix+one, width)
	if len(parts) == 0 {
		return nil
	}
	color := ansiDim
	if failed {
		color = ansiRed
	}
	out := make([]string, len(parts))
	for i, part := range parts {
		out[i] = color + part + ansiReset
	}
	return out
}

// --- sanitizing and width ---------------------------------------------------

// sanitize strips terminal escape sequences and control characters (C0 and
// C1), expands tabs to four spaces, and normalizes line endings. Provider text
// and tool output may contain any of these; the transcript must never forward
// them.
func sanitize(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == 0x1b:
			i = skipEscape(s, i)
		case c == '\n':
			b.WriteByte('\n')
			i++
		case c == '\t':
			b.WriteString("    ")
			i++
		case c < 0x20 || c == 0x7f:
			i++
		default:
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				i++
				continue
			}
			i += size
			if r >= 0x80 && r <= 0x9f {
				continue // C1 control (e.g. U+009B CSI)
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

// VisibleControls is sanitize for text the user approves: a control, invisible
// or direction-changing character or invalid byte is written out as \x1b
// instead of being removed, because the shell or tool still receives it. Line breaks stay and tabs become spaces.
func VisibleControls(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r == '\n':
			b.WriteByte('\n')
		case r == '\t':
			b.WriteString("    ")
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r >= 0x80 && r <= 0x9f:
			fmt.Fprintf(&b, `\u%04x`, r)
		case unicode.Is(unicode.Cf, r) && r > 0xffff:
			fmt.Fprintf(&b, `\U%08x`, r)
		case unicode.Is(unicode.Cf, r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

func skipEscape(s string, i int) int {
	j := i + 1
	if j >= len(s) {
		return len(s)
	}
	switch s[j] {
	case '[': // CSI: parameters then one final byte 0x40-0x7e
		j++
		for j < len(s) {
			c := s[j]
			j++
			if c >= 0x40 && c <= 0x7e {
				break
			}
		}
		return j
	case ']': // OSC: terminated by BEL or ESC \
		j++
		for j < len(s) {
			if s[j] == 0x07 {
				return j + 1
			}
			if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
			j++
		}
		return j
	case 'P', 'X', '^', '_': // DCS, SOS, PM, APC: payload up to ST (ESC \ or U+009C)
		j++
		for j < len(s) {
			if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
			if strings.HasPrefix(s[j:], "\u009c") {
				return j + 2
			}
			j++
		}
		return j
	default:
		// Intermediate bytes 0x20-0x2f (e.g. ESC ( B, ESC % G, ESC # 8) take one
		// final byte; otherwise a two-byte escape (e.g. ESC 7, ESC =).
		for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
			j++
		}
		if j < len(s) {
			j++
		}
		return j
	}
}

func stripANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			i = skipEscape(s, i)
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		b.WriteRune(r)
		i += size
	}
	return b.String()
}

// displayWidth is the column count of s with ANSI sequences ignored.
func displayWidth(s string) int {
	width := 0
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			i = skipEscape(s, i)
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		width += runeWidth(r)
		i += size
	}
	return width
}

// runeWidth is the column count of r by the measure Bubble Tea cuts lines with.
func runeWidth(r rune) int {
	switch {
	case r == 0:
		return 0
	case r < 0x80:
		return 1
	case r == 0xfe0f:
		return 1 // emoji presentation widens the narrow character before it
	default:
		return ansi.StringWidth(string(r))
	}
}

// trimStyled clamps one styled line to width columns while preserving ANSI
// sequences and appending a reset when it had to cut.
func trimStyled(s string, width int) string {
	if width <= 0 {
		return ""
	}
	var b strings.Builder
	used := 0
	cut := false
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			end := skipEscape(s, i)
			b.WriteString(s[i:end])
			i = end
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		w := runeWidth(r)
		if used+w > width {
			cut = true
			break
		}
		b.WriteRune(r)
		used += w
		i += size
	}
	out := b.String()
	if cut && strings.Contains(out, "\x1b[") {
		out += ansiReset
	}
	return out
}

// ellipsizeStyled is trimStyled with a visible ellipsis, used by the status
// row so a clipped segment is not silently cut mid-glyph.
func ellipsizeStyled(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if displayWidth(s) <= width {
		return s
	}
	if width <= 3 {
		if width == 1 {
			return "."
		}
		return strings.Repeat(".", width)
	}
	return trimStyled(s, width-3) + "..."
}

// truncatePlain clamps plain (unstyled) text to width and marks the cut.
func truncatePlain(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if displayWidth(s) <= width {
		return s
	}
	mark := "…"
	if width == 1 {
		return mark
	}
	var b strings.Builder
	used := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		w := runeWidth(r)
		if used+w > width-displayWidth(mark) {
			break
		}
		b.WriteRune(r)
		used += w
		i += size
	}
	return b.String() + mark
}

// wrapPlain word-wraps one logical line. Words longer than the width are hard
// split so a URL or base64 fragment can never overflow the viewport.
func wrapPlain(line string, width int) []string {
	if width < 1 {
		width = 1
	}
	if line == "" {
		return []string{""}
	}
	if displayWidth(line) <= width {
		return []string{line}
	}
	var out []string
	var cur strings.Builder
	curWidth := 0
	flush := func() {
		out = append(out, cur.String())
		cur.Reset()
		curWidth = 0
	}
	for _, word := range strings.Split(line, " ") {
		wordWidth := displayWidth(word)
		if wordWidth > width {
			if curWidth > 0 {
				flush()
			}
			for _, chunk := range hardWrap(word, width) {
				out = append(out, chunk)
			}
			continue
		}
		switch {
		case curWidth == 0:
			cur.WriteString(word)
			curWidth = wordWidth
		case curWidth+1+wordWidth <= width:
			cur.WriteByte(' ')
			cur.WriteString(word)
			curWidth += 1 + wordWidth
		default:
			flush()
			cur.WriteString(word)
			curWidth = wordWidth
		}
	}
	if curWidth > 0 || len(out) == 0 {
		out = append(out, cur.String())
	}
	return out
}

// hardWrap splits a single token at width columns without breaking runes.
func hardWrap(s string, width int) []string {
	if width < 1 {
		width = 1
	}
	if s == "" {
		return []string{""}
	}
	var out []string
	var cur strings.Builder
	curWidth := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		w := runeWidth(r)
		if curWidth+w > width && cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
			curWidth = 0
		}
		cur.WriteRune(r)
		curWidth += w
		i += size
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	if len(out) == 0 {
		out = []string{""}
	}
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
