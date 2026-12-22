package tui

import (
	"fmt"
	"strings"
)

const diffLineCap = 200

// isUnifiedDiff reports whether text is a unified diff rather than an ordinary
// tool message. A hunk header plus at least one +/- line is required so a
// result that merely starts with a dash is not mistranslated.
func isUnifiedDiff(text string) bool {
	hasHunk, hasChange := false, false
	for _, line := range strings.Split(text, "\n") {
		switch {
		case strings.HasPrefix(line, "@@"):
			hasHunk = true
		case strings.HasPrefix(line, "diff --git "):
			hasHunk = true
		case (strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++")) ||
			(strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---")):
			hasChange = true
		}
	}
	return hasHunk && hasChange
}

// renderDiff colours a unified diff: additions green, removals red, hunk and
// file headers dim, context unchanged. Long lines are clamped, tabs expanded,
// and the block is capped so one huge patch cannot swamp the transcript.
func renderDiff(text string, width int) []string {
	lines := strings.Split(sanitize(text), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	out := make([]string, 0, minInt(len(lines), diffLineCap))
	for i, line := range lines {
		if i >= diffLineCap {
			out = append(out, ansiDim+fmt.Sprintf("… %d more diff lines", len(lines)-diffLineCap)+ansiReset)
			break
		}
		line = truncatePlain(line, width)
		switch {
		case strings.HasPrefix(line, "@@"):
			out = append(out, ansiDim+line+ansiReset)
		case strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"),
			strings.HasPrefix(line, "diff "), strings.HasPrefix(line, "index "):
			out = append(out, ansiDim+line+ansiReset)
		case strings.HasPrefix(line, "+"):
			out = append(out, ansiGreen+line+ansiReset)
		case strings.HasPrefix(line, "-"):
			out = append(out, ansiRed+line+ansiReset)
		default:
			out = append(out, line)
		}
	}
	return plainLines(out)
}

// plainLines drops the ANSI styling from lines when plain mode is on.
func plainLines(lines []string) []string {
	if PlainMode() {
		for i, line := range lines {
			lines[i] = stripANSI(line)
		}
	}
	return lines
}

// diffLine is one row of an edit diff: ' ' context, '-' removed, '+' added.
// span marks the changed runes [from,to) of a paired removal/addition; to is
// zero when the whole line is new.
type diffLine struct {
	kind     byte
	num      int
	text     string
	from, to int
}

// editDiff is the rendered change of one edit or write call.
type editDiff struct {
	path           string
	lines          []diffLine
	added, removed int
}

const diffContextLines = 3

// buildEditDiff derives a numbered diff from an edit call. start is the file
// line where oldText began (edit reports it as "first changed line"), and
// after is the file content after the edit, used only for context lines.
// Lines shared at the ends of oldText and newText count as context.
func buildEditDiff(path, oldText, newText string, start int, after []string) *editDiff {
	oldLines, newLines := splitBlock(oldText), splitBlock(newText)
	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(oldLines)-prefix && suffix < len(newLines)-prefix &&
		oldLines[len(oldLines)-1-suffix] == newLines[len(newLines)-1-suffix] {
		suffix++
	}
	removed := oldLines[prefix : len(oldLines)-suffix]
	added := newLines[prefix : len(newLines)-suffix]
	if start < 1 {
		start = 1
	}
	changeAt := start + prefix // first changed line in both numberings
	d := &editDiff{path: path, added: len(added), removed: len(removed)}

	context := func(from, to int) {
		for n := maxInt(from, 1); n <= to && n <= len(after); n++ {
			d.lines = append(d.lines, diffLine{kind: ' ', num: n, text: sanitize(after[n-1])})
		}
	}
	context(changeAt-diffContextLines, changeAt-1)
	for i, line := range removed {
		dl := diffLine{kind: '-', num: changeAt + i, text: line}
		if i < len(added) {
			dl.from, dl.to = changedSpan(line, added[i])
		}
		d.lines = append(d.lines, dl)
	}
	for i, line := range added {
		dl := diffLine{kind: '+', num: changeAt + i, text: line}
		if i < len(removed) {
			dl.from, dl.to = changedSpan(added[i], removed[i])
		}
		d.lines = append(d.lines, dl)
	}
	afterStart := changeAt + len(added)
	context(afterStart, afterStart+diffContextLines-1)
	return d
}

// writeDiff shows a written file as added lines numbered from 1.
func writeDiff(path, content string) *editDiff {
	lines := splitBlock(content)
	d := &editDiff{path: path, added: len(lines)}
	for i, line := range lines {
		d.lines = append(d.lines, diffLine{kind: '+', num: i + 1, text: line})
	}
	return d
}

// changedSpan returns the rune range of line that differs from other, after
// their common prefix and suffix. It returns 0,0 when the lines share nothing,
// so a rewritten line is not drawn as one big highlight.
func changedSpan(line, other string) (int, int) {
	a, b := []rune(line), []rune(other)
	p := 0
	for p < len(a) && p < len(b) && a[p] == b[p] {
		p++
	}
	s := 0
	for s < len(a)-p && s < len(b)-p && a[len(a)-1-s] == b[len(b)-1-s] {
		s++
	}
	if p+s == 0 || p == len(a)-s {
		return 0, 0
	}
	return p, len(a) - s
}

func splitBlock(text string) []string {
	text = strings.TrimSuffix(sanitize(text), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// diff backgrounds per colour depth: removed, removed span, added, added span.
func diffBackgrounds() (removed, removedSpan, added, addedSpan string) {
	if PlainMode() {
		return "", "", "", ""
	}
	switch terminalColorDepth() {
	case colorTrue:
		return "\x1b[48;2;90;10;10m", "\x1b[48;2;150;35;35m", "\x1b[48;2;10;75;10m", "\x1b[48;2;25;135;25m"
	case color256:
		return "\x1b[48;5;52m", "\x1b[48;5;88m", "\x1b[48;5;22m", "\x1b[48;5;28m"
	default:
		return "\x1b[41m", "\x1b[41;1m", "\x1b[42m", "\x1b[42;1m"
	}
}

// renderEditDiff draws numbered diff lines Claude-Code style: a full-width red
// or green background per changed line, the changed words brighter, and long
// lines wrapped with the marker repeated. limit caps the rows shown.
func renderEditDiff(d *editDiff, width, limit int) []string {
	if d == nil || len(d.lines) == 0 {
		return nil
	}
	numWidth := 1
	for _, line := range d.lines {
		numWidth = maxInt(numWidth, len(fmt.Sprint(line.num)))
	}
	bgRemoved, bgRemovedSpan, bgAdded, bgAddedSpan := diffBackgrounds()
	textWidth := maxInt(width-numWidth-3, 4)
	var out []string
	for i, line := range d.lines {
		if limit > 0 && len(out) >= limit {
			out = append(out, ansiDim+fmt.Sprintf("… %d more diff lines · ctrl+o expand", len(d.lines)-i)+ansiReset)
			break
		}
		base, span, marker := "", "", " "
		switch line.kind {
		case '-':
			base, span, marker = bgRemoved, bgRemovedSpan, "-"
		case '+':
			base, span, marker = bgAdded, bgAddedSpan, "+"
		}
		numColor := ansiDim
		if line.kind == '-' {
			numColor = ansiRed
		} else if line.kind == '+' {
			numColor = ansiGreen
		}
		runes := []rune(line.text)
		chunks := editorChunks(runes, textWidth)
		for c, chunk := range chunks {
			num := strings.Repeat(" ", numWidth)
			if c == 0 {
				num = fmt.Sprintf("%*d", numWidth, line.num)
			}
			var b strings.Builder
			b.WriteString(base + numColor + num + ansiReset + base + " " + marker + " ")
			used := 0
			if line.to > 0 && chunk[0] > line.from && chunk[0] < line.to {
				b.WriteString(span) // the span continues from the previous row
			}
			for j := chunk[0]; j < chunk[1]; j++ {
				if line.to > 0 && j == line.from {
					b.WriteString(span)
				}
				if line.to > 0 && j == line.to {
					b.WriteString(ansiReset + base)
				}
				b.WriteRune(runes[j])
				used += runeWidth(runes[j])
			}
			if base != "" {
				b.WriteString(ansiReset + base + strings.Repeat(" ", maxInt(textWidth-used, 0)))
			}
			b.WriteString(ansiReset)
			out = append(out, b.String())
		}
	}
	return plainLines(out)
}
