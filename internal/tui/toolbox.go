package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Collapsed and expanded caps for a tool box body; ctrl+o toggles between them.
const (
	toolOutputLines   = 10
	toolExpandedLines = 500
	toolDiffLines     = 40
)

// bashTrailer is the "[exit N in D]" line the bash tool appends.
var bashTrailer = regexp.MustCompile(`\n?\[exit (-?\d+) in ([^\]]+)\]\n?$`)

// editFirstLine finds "first changed line N" in an edit result.
var editFirstLine = regexp.MustCompile(`first changed line (\d+)`)

// toolArgs is the union of argument fields the boxes display.
type toolArgs struct {
	Command     string `json:"command"`
	Description string `json:"description"`
	Path        string `json:"path"`
	Pattern     string `json:"pattern"`
	OldString   string `json:"old_string"`
	NewString   string `json:"new_string"`
	Content     string `json:"content"`
	Tasks       []struct {
		Agent       string `json:"agent"`
		Description string `json:"description"`
	} `json:"tasks"`
}

func parseToolArgs(raw string) (toolArgs, bool) {
	var args toolArgs
	return args, json.Unmarshal([]byte(raw), &args) == nil
}

// toolDiff builds the diff an edit or write call shows. Edit context lines
// come from the file on disk, which already holds the edited content.
func toolDiff(name, rawArgs, result, cwd string) *editDiff {
	args, ok := parseToolArgs(rawArgs)
	if !ok || args.Path == "" {
		return nil
	}
	switch name {
	case "write":
		if args.Content == "" {
			return nil
		}
		return writeDiff(args.Path, args.Content)
	case "edit":
		if args.OldString == "" && args.NewString == "" {
			return nil // hashline patches carry no old/new pair
		}
		start := 1
		if m := editFirstLine.FindStringSubmatch(result); m != nil {
			fmt.Sscan(m[1], &start)
		}
		path := args.Path
		if !filepath.IsAbs(path) {
			path = filepath.Join(cwd, path)
		}
		var after []string
		if info, err := os.Stat(path); err == nil && info.Size() <= 4<<20 {
			if data, err := os.ReadFile(path); err == nil {
				after = strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n"), "\n")
			}
		}
		return buildEditDiff(args.Path, args.OldString, args.NewString, start, after)
	}
	return nil
}

// renderToolBox draws one tool call and, once it arrived, its result:
//
//	╭─ bash · Run the tests ──────╮
//	│ go test ./...               │
//	├─ Output ────────────────────┤
//	│ ok  omp-lite/internal/tui   │
//	╰─ 1.2s ──────────────────────╯
func renderToolBox(r *row, width int) []string {
	if width < 20 {
		return renderToolCallLine(r, width)
	}
	inner := width - 4
	name := toolDisplayName(r)
	args, parsed := parseToolArgs(r.args)
	border := ansiDim
	if r.failed {
		border = ansiRed
	}

	title := ansiCyan + name + ansiReset
	var body []string
	switch {
	case !parsed:
		body = wrapBlock(compactArgs(r.args), inner, 2)
	case name == "bash":
		if args.Description != "" {
			title += ansiDim + " · " + ansiReset + segmentText(args.Description)
		}
		body = commandLines(args.Command, inner)
	case name == "task" && len(args.Tasks) > 0:
		count := fmt.Sprintf(" · %d agents", len(args.Tasks))
		if len(args.Tasks) == 1 {
			count = " · 1 agent"
		}
		title += ansiDim + count + ansiReset
		for _, task := range args.Tasks {
			label := segmentText(task.Description)
			if label == "" {
				label = "(no description)"
			}
			line := "• " + label
			if task.Agent != "" {
				line += ansiDim + " · " + segmentText(task.Agent) + ansiReset
			}
			body = append(body, line)
		}
	case r.diff != nil:
		title += " " + segmentText(r.diff.path)
		if r.diff.added > 0 {
			title += " " + ansiGreen + fmt.Sprintf("+%d", r.diff.added) + ansiReset
		}
		if r.diff.removed > 0 {
			title += " " + ansiRed + fmt.Sprintf("-%d", r.diff.removed) + ansiReset
		}
	case args.Path != "" || args.Pattern != "":
		title += " " + segmentText(strings.TrimSpace(args.Pattern+" "+args.Path))
	default:
		body = wrapBlock(compactArgs(r.args), inner, 2)
	}

	out := []string{boxRule("╭", "╮", title, inner, border)}
	for _, line := range body {
		out = append(out, boxLine(line, inner, border))
	}

	if !r.complete {
		if lines := outputLines(sanitize(r.live)); len(lines) > 0 {
			out = append(out, boxRule("├", "┤", "Output", inner, border))
			wrapped := wrapBlock(strings.Join(lines, "\n"), inner, 0)
			for _, line := range wrapped[maxInt(len(wrapped)-toolOutputLines, 0):] {
				out = append(out, boxLine(line, inner, border))
			}
		}
		return append(out, boxRule("╰", "╯", ansiDim+"running…"+ansiReset, inner, border))
	}
	footer := ""
	result := sanitize(r.result)
	if name == "bash" {
		if m := bashTrailer.FindStringSubmatch(result); m != nil {
			result = result[:len(result)-len(m[0])]
			footer = m[2]
			if m[1] != "0" {
				footer = "exit " + m[1] + " · " + footer
			}
		}
	}

	limit := toolOutputLines
	if r.expanded {
		limit = toolExpandedLines
	}
	if r.diff != nil && !r.failed {
		diffLimit := toolDiffLines
		if r.expanded {
			diffLimit = toolExpandedLines
		}
		for _, line := range renderEditDiff(r.diff, inner, diffLimit) {
			out = append(out, boxLine(line, inner, border))
		}
	} else if summary := outputSummary(name, result, r.expanded); summary != "" {
		footer = summary
	} else if lines := outputLines(result); len(lines) > 0 {
		out = append(out, boxRule("├", "┤", "Output", inner, border))
		wrapped := wrapBlock(strings.Join(lines, "\n"), inner, 0)
		for i, line := range wrapped {
			if i >= limit {
				more := fmt.Sprintf("… %d more lines · ctrl+o expand", len(wrapped)-limit)
				if r.expanded {
					more = fmt.Sprintf("… %d more lines", len(wrapped)-limit)
				}
				out = append(out, boxLine(ansiDim+more+ansiReset, inner, border))
				break
			}
			if r.failed {
				line = ansiRed + line + ansiReset
			}
			out = append(out, boxLine(line, inner, border))
		}
	}
	if footer != "" {
		footer = ansiDim + footer + ansiReset
		if r.failed {
			footer = ansiRed + stripANSI(footer) + ansiReset
		}
	}
	return append(out, boxRule("╰", "╯", footer, inner, border))
}

// outputSummary replaces a collapsed read, grep or glob result with its size.
func outputSummary(name, result string, expanded bool) string {
	lines := outputLines(result)
	if expanded || len(lines) < 2 {
		return ""
	}
	switch name {
	case "read":
		if strings.HasPrefix(lines[0], "[") {
			return fmt.Sprintf("%d lines · ctrl+o expand", len(lines)-1)
		}
	case "grep", "glob":
		return fmt.Sprintf("%d results · ctrl+o expand", len(lines))
	}
	return ""
}

func outputLines(result string) []string {
	result = strings.TrimRight(result, "\n")
	if strings.TrimSpace(result) == "" {
		return nil
	}
	return strings.Split(result, "\n")
}

// commandLines splits a shell command at top-level && || ; and | so a long
// pipeline reads one step per line, with the program names highlighted.
func commandLines(command string, width int) []string {
	command = sanitize(strings.TrimSpace(command))
	var steps []string
	for _, logical := range strings.Split(command, "\n") {
		steps = append(steps, splitShellSteps(logical)...)
	}
	var out []string
	for i, step := range steps {
		indent := 0
		if i > 0 {
			indent = 2
		}
		for j, part := range hardWrap(step, maxInt(width-indent, 4)) {
			if j == 0 {
				part = highlightCommand(part)
			}
			out = append(out, strings.Repeat(" ", indent)+part)
		}
	}
	return out
}

// splitShellSteps breaks one line before each unquoted &&, ||, ; or |.
func splitShellSteps(line string) []string {
	var steps []string
	var quote rune
	start := 0
	runes := []rune(line)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else if r == '\\' && quote == '"' {
				i++
			}
		case r == '\'' || r == '"':
			quote = r
		case r == '\\':
			i++
		case (r == '&' || r == '|') && i+1 < len(runes) && runes[i+1] == r, r == ';', r == '|':
			if i > start {
				steps = append(steps, strings.TrimSpace(string(runes[start:i])))
				start = i
			}
			if r != ';' && i+1 < len(runes) && runes[i+1] == r {
				i++
			}
		}
	}
	if tail := strings.TrimSpace(string(runes[start:])); tail != "" {
		steps = append(steps, tail)
	}
	return steps
}

// highlightCommand colours a step's operator and program name.
func highlightCommand(step string) string {
	op := ""
	for _, candidate := range []string{"&&", "||", ";", "|"} {
		if strings.HasPrefix(step, candidate) {
			op = candidate
			step = strings.TrimSpace(step[len(candidate):])
			break
		}
	}
	program, rest, _ := strings.Cut(step, " ")
	out := ansiGreen + program + ansiReset
	if rest != "" {
		out += " " + rest
	}
	if op != "" {
		out = ansiAccent + op + ansiReset + " " + out
	}
	return out
}

// compactArgs renders JSON arguments on one line for tools without a layout.
func compactArgs(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "{}" {
		return ""
	}
	var value any
	if json.Unmarshal([]byte(raw), &value) == nil {
		if data, err := json.Marshal(value); err == nil {
			raw = string(data)
		}
	}
	return strings.Join(strings.Fields(sanitize(raw)), " ")
}

// wrapBlock hard-wraps text to width, keeping at most maxLines (0 = all).
func wrapBlock(text string, width, maxLines int) []string {
	if text == "" {
		return nil
	}
	var out []string
	for _, logical := range strings.Split(text, "\n") {
		for _, part := range hardWrap(logical, width) {
			if maxLines > 0 && len(out) >= maxLines {
				out[len(out)-1] = truncatePlain(out[len(out)-1], maxInt(width-1, 1)) + "…"
				return out
			}
			out = append(out, part)
		}
	}
	return out
}

// boxRule draws a top, separator or bottom border with an optional label.
func boxRule(left, right, label string, inner int, border string) string {
	fill := inner + 2
	if label == "" {
		return border + left + strings.Repeat("─", fill) + right + ansiReset
	}
	label = trimStyled(label, maxInt(inner-2, 1))
	used := 1 + 1 + displayWidth(label) + 1
	return border + left + "─ " + ansiReset + label + border + " " + strings.Repeat("─", maxInt(fill-used, 0)) + right + ansiReset
}

// boxLine pads one styled line inside the side borders.
func boxLine(line string, inner int, border string) string {
	line = trimStyled(line, inner)
	pad := maxInt(inner-displayWidth(line), 0)
	return border + "│ " + ansiReset + line + strings.Repeat(" ", pad) + border + " │" + ansiReset
}

// toolDisplayName is the model-supplied tool name made safe to print: no
// escape sequences or line breaks, and clamped so it cannot push the border off
// screen.
func toolDisplayName(r *row) string {
	name := truncatePlain(strings.ReplaceAll(sanitize(r.name), "\n", " "), 64)
	if name == "" {
		return "tool"
	}
	return name
}

// renderToolCallLine is the one-line form used when the terminal is too narrow
// for a box.
func renderToolCallLine(r *row, width int) []string {
	name := toolDisplayName(r)
	return []string{trimStyled(ansiCyan+name+ansiReset+ansiDim+" "+compactArgs(r.args)+ansiReset, width)}
}
