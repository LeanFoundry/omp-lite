package tui

import (
	"context"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"omp-lite/internal/usage"
)

const (
	// usageTTL is the least time between two quota fetches.
	usageTTL = 5 * time.Minute
	// usageStartDelay lets startup paint before the first fetch.
	usageStartDelay = 1500 * time.Millisecond
	// usageDeadline is how long a fetch blocks the next one; a late answer
	// still applies unless a newer one did.
	usageDeadline = 2 * time.Second
)

type usageStartMsg struct {
	seq      int
	key      string
	modelKey string
}
type usageDeadlineMsg struct{ seq int }
type usageMsg struct {
	seq    int
	key    string
	report *usage.Report
	err    error
}

// usageState is the status line's provider quota and its refresh timing,
// ported from omp's StatusLineComponent.
type usageState struct {
	quota          *statusQuota
	usageKey       string // provider + NUL + model id, thinking excluded
	usageFetchedAt time.Time
	usageInFlight  bool
	usageSeq       int
}

// syncUsage schedules a quota fetch when the model changed, a turn failed, or
// the last fetch is older than the TTL. A failed turn may have just recorded a
// limit, so it refreshes at once.
func (m *model) syncUsage(failed bool) tea.Cmd {
	if m.rt == nil || m.rt.Usage == nil {
		return nil
	}
	base, _ := splitThinkingSuffix(m.modelKey)
	provider, id, ok := strings.Cut(base, "/")
	if !ok || provider == "" {
		return nil
	}
	key := provider + "\x00" + id
	supersede := false
	if key != m.usageKey {
		m.usageKey = key
		m.usageFetchedAt = time.Time{}
		m.quota = nil
		supersede = true
	}
	if failed {
		m.usageFetchedAt = time.Time{}
		supersede = true
	}
	if supersede && m.usageInFlight {
		// The running fetch is stale: it must not stamp the TTL when it ends.
		m.usageInFlight = false
		m.usageSeq++
	}
	if m.usageInFlight || (!m.usageFetchedAt.IsZero() && time.Since(m.usageFetchedAt) < usageTTL) {
		return nil
	}
	m.usageInFlight = true
	m.usageSeq++
	start := usageStartMsg{seq: m.usageSeq, key: key, modelKey: m.modelKey}
	return tea.Tick(usageStartDelay, func(time.Time) tea.Msg { return start })
}

// usageFetchCmd runs the hook off the update loop.
func usageFetchCmd(ctx context.Context, rt *Runtime, start usageStartMsg) tea.Cmd {
	fetch := rt.Usage
	return func() tea.Msg {
		report, err := fetch(ctx, start.modelKey)
		return usageMsg{seq: start.seq, key: start.key, report: report, err: err}
	}
}

// releaseUsage lets the next refresh run once the fetch finished or hit its
// deadline.
func (m *model) releaseUsage(seq int) {
	if m.usageSeq != seq || !m.usageInFlight {
		return
	}
	m.usageInFlight = false
	m.usageFetchedAt = time.Now()
}

func (m *model) handleUsage(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case usageStartMsg:
		return tea.Batch(
			usageFetchCmd(m.baseCtx, m.rt, msg),
			tea.Tick(usageDeadline, func(time.Time) tea.Msg { return usageDeadlineMsg{seq: msg.seq} }),
		)
	case usageDeadlineMsg:
		m.releaseUsage(msg.seq)
	case usageMsg:
		defer m.releaseUsage(msg.seq)
		if msg.key != m.usageKey || msg.seq != m.usageSeq || msg.err != nil {
			return nil
		}
		m.quota = quotaFromReport(msg.report, time.Now())
	}
	return nil
}
