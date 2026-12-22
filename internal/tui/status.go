package tui

import (
	"fmt"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
)

// usageTotals accumulates provider-reported usage across turns.
type usageTotals struct {
	calls            int
	inputTokens      int64
	outputTokens     int64
	cacheReadTokens  int64
	cacheWriteTokens int64
}

func (u *usageTotals) add(usage agent.Usage) {
	u.calls++
	u.inputTokens += int64(usage.InputTokens)
	u.outputTokens += int64(usage.OutputTokens)
	u.cacheReadTokens += int64(usage.CacheReadTokens)
	u.cacheWriteTokens += int64(usage.CacheWriteTokens)
}

func formatTokens(n int64) string {
	switch {
	case n < 0:
		return "0"
	case n < 1000:
		return fmt.Sprintf("%d", n)
	case n < 1_000_000:
		return compactNumber(float64(n)/1000, "k")
	default:
		return compactNumber(float64(n)/1_000_000, "M")
	}
}

// compactNumber keeps one decimal for a fractional value and drops it for a
// whole one, matching the status line's 986k / 51.8M style.
func compactNumber(value float64, suffix string) string {
	if value == float64(int64(value)) {
		return fmt.Sprintf("%.0f%s", value, suffix)
	}
	return fmt.Sprintf("%.1f%s", value, suffix)
}

func formatCost(cost float64) string {
	if cost > 0 && cost < 0.01 {
		return "<$0.01"
	}
	return fmt.Sprintf("$%.2f", cost)
}

// statusView renders the bottom status line: model, role, busy state, cursor
// position, token totals, cost, and session id. Fields are added by priority
// so a narrow terminal keeps the model and cursor position readable.
func (m *model) statusView(width int) []string {
	if m.rt != nil && m.rt.StatusLine != nil && m.rt.StatusLine.Configured {
		if line := m.customStatusView(width); line != "" {
			return []string{line}
		}
	}
	if width >= 50 {
		if line := renderStatusLine(config.StatusLineConfig{Preset: "default"}, m.statusFacts(), width); line != "" {
			return []string{ellipsizeStyled(line, width)}
		}
	}
	line, col := m.editor.position()
	state := ansiDim + "○ idle" + ansiReset
	if m.busy {
		state = ansiCyan + "● working (esc stops)" + ansiReset
	}
	base := ansiAccent + sanitize(m.modelKey) + ansiReset
	if m.role != "" {
		base += ansiDim + " · role " + ansiReset + sanitize(m.role)
	}
	base += ansiDim + " · " + ansiReset + state
	base += ansiDim + fmt.Sprintf(" · %d:%d", line, col) + ansiReset

	segments := []string{
		fmt.Sprintf("in %s out %s cr %s cw %s", formatTokens(m.usage.inputTokens),
			formatTokens(m.usage.outputTokens), formatTokens(m.usage.cacheReadTokens),
			formatTokens(m.usage.cacheWriteTokens)),
	}
	if m.costKnown {
		segments = append(segments, formatCost(m.cost))
	}
	if m.rt != nil && m.rt.Session != nil {
		if id := m.rt.Session.Header().ID; id != "" {
			segments = append(segments, "session "+sanitize(id))
		}
	}
	for _, segment := range segments {
		candidate := base + ansiDim + " · " + ansiReset + segment
		if displayWidth(candidate) <= width {
			base = candidate
		}
	}
	return []string{trimStyled(base, width)}
}
