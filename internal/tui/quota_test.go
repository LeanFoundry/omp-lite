package tui

import (
	"strings"
	"testing"
	"time"

	"omp-lite/internal/config"
	"omp-lite/internal/usage"
)

func quotaReport(tier string, five, seven *usage.Limit) *usage.Report {
	r := &usage.Report{Provider: "commandcode", PlanType: tier}
	for _, l := range []*usage.Limit{five, seven} {
		if l != nil {
			r.Limits = append(r.Limits, *l)
		}
	}
	return r
}

func TestQuotaFromReportDerivesPercentAndResets(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	q := quotaFromReport(quotaReport("pro",
		&usage.Limit{ID: "5h", UsedFraction: 0.4, HasFraction: true, ResetsAt: now.Add(135*time.Minute + 20*time.Second)},
		&usage.Limit{ID: "7d", UsedFraction: 0.03, HasFraction: true, ResetsAt: now.Add(76 * time.Hour)}), now)
	if q == nil || q.tier != "pro" || q.fiveHour == nil || q.sevenDay == nil {
		t.Fatalf("quota = %+v", q)
	}
	if q.fiveHour.percent != 40 || q.fiveHour.reset != 135 || !q.fiveHour.hasReset {
		t.Fatalf("5h = %+v", q.fiveHour)
	}
	if q.sevenDay.percent != 3 || q.sevenDay.reset != 76 || !q.sevenDay.hasReset {
		t.Fatalf("7d = %+v", q.sevenDay)
	}
}

func TestQuotaFromReportSkipsWindowsWithoutFractionAndClampsPastReset(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	q := quotaFromReport(quotaReport("",
		&usage.Limit{ID: "5h"},
		&usage.Limit{ID: "7d", UsedFraction: 0.5, HasFraction: true, ResetsAt: now.Add(-time.Hour)}), now)
	if q == nil || q.fiveHour != nil || q.sevenDay == nil || q.sevenDay.reset != 0 || !q.sevenDay.hasReset {
		t.Fatalf("quota = %+v", q)
	}
	if q := quotaFromReport(quotaReport("pro", &usage.Limit{ID: "5h"}, nil), now); q != nil {
		t.Fatalf("no window with a fraction should give nil, got %+v", q)
	}
	if q := quotaFromReport(nil, now); q != nil {
		t.Fatalf("nil report should give nil, got %+v", q)
	}
	q = quotaFromReport(quotaReport("", &usage.Limit{ID: "5h", UsedFraction: 0.1, HasFraction: true}, nil), now)
	if q == nil || q.fiveHour.hasReset {
		t.Fatalf("a limit without a reset time has no reset: %+v", q)
	}
}

func TestQuotaFromReportTakesFirstLimitPerWindow(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r := &usage.Report{Limits: []usage.Limit{
		{ID: "5h", UsedFraction: 0.1, HasFraction: true},
		{ID: "5h", UsedFraction: 0.9, HasFraction: true},
	}}
	if q := quotaFromReport(r, now); q == nil || q.fiveHour.percent != 10 {
		t.Fatalf("quota = %+v", q)
	}
}

func TestQuotaSegmentExactText(t *testing.T) {
	q := &statusQuota{tier: "pro",
		fiveHour: &quotaWindow{percent: 40, reset: 135, hasReset: true},
		sevenDay: &quotaWindow{percent: 3, reset: 76, hasReset: true}}
	if got, want := stripANSI(quotaSegment(q)), "⏱ pro · 5h 40% (2h 15m) · 7d 3% (3d 4h)"; got != want {
		t.Fatalf("segment = %q, want %q", got, want)
	}
	only := &statusQuota{sevenDay: &quotaWindow{percent: 12.5}}
	if got, want := stripANSI(quotaSegment(only)), "⏱ 7d 13%"; got != want {
		t.Fatalf("segment = %q, want %q", got, want)
	}
}

func TestQuotaSegmentNilRendersNothing(t *testing.T) {
	if got := quotaSegment(nil); got != "" {
		t.Fatalf("nil quota = %q", got)
	}
	if got := quotaSegment(&statusQuota{tier: "pro"}); got != "" {
		t.Fatalf("empty quota = %q", got)
	}
}

func TestQuotaSegmentColorThresholds(t *testing.T) {
	for _, tc := range []struct {
		percent float64
		color   string
	}{{49, ansiDim}, {49.6, ansiDim}, {50, ansiYellow}, {79, ansiYellow}, {80, ansiRedL}, {100, ansiRedL}} {
		seg := quotaSegment(&statusQuota{fiveHour: &quotaWindow{percent: tc.percent}})
		pct := strings.TrimSpace(stripANSI(seg)[len("⏱ 5h "):])
		if !strings.Contains(seg, tc.color+pct+ansiReset) {
			t.Errorf("percent %v: segment %q lacks %q colour", tc.percent, seg, tc.color)
		}
	}
}

func TestQuotaSegmentTierTruncationAndSanitizing(t *testing.T) {
	long := strings.Repeat("é", 41)
	seg := stripANSI(quotaSegment(&statusQuota{tier: long, fiveHour: &quotaWindow{percent: 1}}))
	if want := "⏱ " + strings.Repeat("é", 39) + "… · 5h 1%"; seg != want {
		t.Fatalf("segment = %q, want %q", seg, want)
	}
	exact := strings.Repeat("a", 40)
	if seg := stripANSI(quotaSegment(&statusQuota{tier: exact, fiveHour: &quotaWindow{percent: 1}})); !strings.Contains(seg, exact+" ·") {
		t.Fatalf("a 40-rune tier must not be cut: %q", seg)
	}
	seg = quotaSegment(&statusQuota{tier: "pro \x1b[31m\n  plus", fiveHour: &quotaWindow{percent: 1}})
	if got, want := stripANSI(seg), "⏱ pro plus · 5h 1%"; got != want || strings.Contains(seg, "\x1b[31m") {
		t.Fatalf("segment = %q, want %q", seg, want)
	}
	if !strings.Contains(seg, ansiAccent) {
		t.Fatalf("tier lacks the accent colour: %q", seg)
	}
}

func TestResetSpan(t *testing.T) {
	for _, tc := range []struct {
		value int
		unit  string
		want  string
	}{
		{0, "m", "0m"}, {45, "m", "45m"}, {60, "m", "1h"}, {61, "m", "1h 1m"}, {135, "m", "2h 15m"},
		{5, "h", "5h"}, {24, "h", "1d"}, {72, "h", "3d"}, {76, "h", "3d 4h"},
	} {
		if got := resetSpan(tc.value, tc.unit); got != tc.want {
			t.Errorf("resetSpan(%d,%q) = %q, want %q", tc.value, tc.unit, got, tc.want)
		}
	}
}

func TestStatusLineShowsQuotaAfterUsage(t *testing.T) {
	cfg := config.StatusLineConfig{Configured: true, Preset: "custom"}
	facts := statusFacts{
		Model: "acme/alpha",
		Quota: &statusQuota{tier: "pro", fiveHour: &quotaWindow{percent: 40, reset: 135, hasReset: true}},
	}
	line := stripANSI(renderStatusLine(cfg, facts, 240))
	// With no token usage the Σ text is empty but the quota still shows.
	if !strings.Contains(line, "⏱ pro · 5h 40% (2h 15m)") {
		t.Fatalf("line %q lacks the quota", line)
	}
	facts.Usage = usageTotals{inputTokens: 1000, outputTokens: 200, cacheReadTokens: 50}
	line = stripANSI(renderStatusLine(cfg, facts, 240))
	if !strings.Contains(line, "Σ50·1k·200 ⏱ pro") {
		t.Fatalf("quota should follow the usage group: %q", line)
	}
	facts.Quota = nil
	if line := stripANSI(renderStatusLine(cfg, facts, 240)); strings.Contains(line, "pro") {
		t.Fatalf("nil quota rendered: %q", line)
	}
}

func TestQuotaKeepsUsagePriorityOnNarrowLine(t *testing.T) {
	cfg := config.StatusLineConfig{Configured: true, Preset: "custom"}
	facts := statusFacts{
		Model:   "acme/alpha",
		Cwd:     "/srv/projects/some/long/path",
		Context: 5000, ContextLimit: 10000,
		Quota: &statusQuota{fiveHour: &quotaWindow{percent: 40}},
	}
	if line := stripANSI(renderStatusLine(cfg, facts, 40)); !strings.Contains(line, "5h 40%") {
		t.Fatalf("narrow line %q dropped the quota", line)
	}
}
