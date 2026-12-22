package tui

import (
	"context"
	"errors"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"omp-lite/internal/loop"
	"omp-lite/internal/usage"
)

func usageTestModel(t *testing.T) *model {
	t.Helper()
	rt, _ := newTestRuntime(t, fakeProvider{})
	rt.Usage = func(context.Context, string) (*usage.Report, error) { return nil, nil }
	return newTestModel(t, rt)
}

func fiveHourReport(fraction float64) *usage.Report {
	return &usage.Report{PlanType: "pro", Limits: []usage.Limit{{ID: "5h", UsedFraction: fraction, HasFraction: true}}}
}

// applyUsage delivers a fetch result for the fetch syncUsage last scheduled.
func applyUsage(m *model, report *usage.Report, err error) {
	m.Update(usageMsg{seq: m.usageSeq, key: m.usageKey, report: report, err: err})
}

func TestSyncUsageHonorsTTL(t *testing.T) {
	m := usageTestModel(t)
	if m.syncUsage(false) == nil || !m.usageInFlight {
		t.Fatal("first sync should schedule a fetch")
	}
	if m.syncUsage(false) != nil {
		t.Fatal("a sync while a fetch is in flight must not schedule another")
	}
	applyUsage(m, fiveHourReport(0.4), nil)
	if m.usageInFlight || m.usageFetchedAt.IsZero() || m.quota == nil || m.quota.fiveHour.percent != 40 {
		t.Fatalf("after result: inFlight=%v fetchedAt=%v quota=%+v", m.usageInFlight, m.usageFetchedAt, m.quota)
	}
	if m.syncUsage(false) != nil {
		t.Fatal("within the TTL no fetch is scheduled")
	}
	m.usageFetchedAt = m.usageFetchedAt.Add(-6 * time.Minute)
	if m.syncUsage(false) == nil {
		t.Fatal("after the TTL a fetch is scheduled")
	}
}

func TestSyncUsageWithoutHookOrProviderDoesNothing(t *testing.T) {
	m := usageTestModel(t)
	m.rt.Usage = nil
	if m.syncUsage(false) != nil || m.usageInFlight {
		t.Fatal("no hook, no fetch")
	}
	m = usageTestModel(t)
	m.modelKey = "unknown"
	if m.syncUsage(false) != nil || m.usageInFlight {
		t.Fatal("no provider, no fetch")
	}
}

func TestUsageModelChangeClearsQuota(t *testing.T) {
	m := usageTestModel(t)
	m.syncUsage(false)
	applyUsage(m, fiveHourReport(0.4), nil)
	m.modelKey = "acme/test:high" // thinking is not part of the key
	if m.syncUsage(false) != nil || m.quota == nil {
		t.Fatalf("a thinking change must keep the quota and the TTL, quota=%+v", m.quota)
	}
	m.modelKey = "acme/other"
	if cmd := m.syncUsage(false); cmd == nil || m.quota != nil {
		t.Fatalf("a model change must clear the quota and refetch, cmd=%v quota=%+v", cmd != nil, m.quota)
	}
}

func TestUsageNilReportHidesAndErrorKeeps(t *testing.T) {
	m := usageTestModel(t)
	m.syncUsage(false)
	applyUsage(m, fiveHourReport(0.4), nil)

	m.usageFetchedAt = m.usageFetchedAt.Add(-6 * time.Minute)
	m.syncUsage(false)
	applyUsage(m, nil, errors.New("boom"))
	if m.quota == nil || m.quota.fiveHour.percent != 40 {
		t.Fatalf("an error must keep the quota, got %+v", m.quota)
	}

	m.usageFetchedAt = m.usageFetchedAt.Add(-6 * time.Minute)
	m.syncUsage(false)
	applyUsage(m, nil, nil)
	if m.quota != nil {
		t.Fatalf("a nil report must hide the quota, got %+v", m.quota)
	}
}

func TestUsageIgnoresStaleResults(t *testing.T) {
	m := usageTestModel(t)
	m.syncUsage(false)
	seq, key := m.usageSeq, m.usageKey
	m.Update(usageMsg{seq: seq, key: "other\x00key", report: fiveHourReport(0.9)})
	if m.quota != nil {
		t.Fatalf("a result for another key applied: %+v", m.quota)
	}
	m.syncUsage(true) // a failed turn supersedes the running fetch
	if m.usageSeq == seq {
		t.Fatal("the failed turn did not start a newer fetch")
	}
	m.Update(usageMsg{seq: seq, key: key, report: fiveHourReport(0.9)})
	if m.quota != nil {
		t.Fatalf("a superseded fetch applied: %+v", m.quota)
	}
}

func TestUsageDeadlineReleasesAndLateResultStillApplies(t *testing.T) {
	m := usageTestModel(t)
	m.syncUsage(false)
	seq := m.usageSeq
	m.Update(usageDeadlineMsg{seq: seq - 1}) // a stale deadline changes nothing
	if !m.usageInFlight || !m.usageFetchedAt.IsZero() {
		t.Fatalf("stale deadline released the fetch: inFlight=%v fetchedAt=%v", m.usageInFlight, m.usageFetchedAt)
	}
	m.Update(usageDeadlineMsg{seq: seq})
	if m.usageInFlight || m.usageFetchedAt.IsZero() {
		t.Fatalf("deadline: inFlight=%v fetchedAt=%v", m.usageInFlight, m.usageFetchedAt)
	}
	m.Update(usageMsg{seq: seq, key: m.usageKey, report: fiveHourReport(0.2)})
	if m.quota == nil || m.quota.fiveHour.percent != 20 {
		t.Fatalf("late result: quota=%+v", m.quota)
	}
}

func TestUsageStartRunsHookWithModelKey(t *testing.T) {
	m := usageTestModel(t)
	var got string
	m.rt.Usage = func(_ context.Context, key string) (*usage.Report, error) {
		got = key
		return fiveHourReport(0.5), nil
	}
	_, cmd := m.Update(usageStartMsg{seq: 3, key: "k", modelKey: "acme/test:low"})
	if cmd == nil {
		t.Fatal("start must schedule the fetch and the deadline")
	}
	batch, ok := cmd().(tea.BatchMsg)
	if !ok || len(batch) != 2 {
		t.Fatalf("start cmd = %#v, want the fetch and the deadline", batch)
	}
	msg := batch[0]() // batch[1] is the 2 s deadline tick
	res, ok := msg.(usageMsg)
	if !ok || res.seq != 3 || res.key != "k" || res.err != nil || got != "acme/test:low" || res.report == nil {
		t.Fatalf("fetch result = %#v, hook key %q", msg, got)
	}
}

func TestFailedTurnRefetchesButAbortDoesNot(t *testing.T) {
	m := usageTestModel(t)
	m.syncUsage(false)
	applyUsage(m, fiveHourReport(0.4), nil)

	for name, err := range map[string]error{
		"abort":       context.Canceled,
		"round limit": &loop.RoundLimitError{},
	} {
		m.busy, m.inTurn = true, true
		if _, cmd := m.Update(turnDoneMsg{err: err}); cmd != nil {
			t.Fatalf("%s must not refetch", name)
		}
	}
	m.busy, m.inTurn = true, true
	if _, cmd := m.Update(turnDoneMsg{err: errors.New("provider failed")}); cmd == nil || !m.usageInFlight {
		t.Fatalf("a failed turn must refetch within the TTL, inFlight=%v", m.usageInFlight)
	}
}

func TestInitSchedulesUsageAndFactsCarryQuota(t *testing.T) {
	m := usageTestModel(t)
	m.Init()
	if !m.usageInFlight {
		t.Fatal("Init must schedule the first usage fetch")
	}
	applyUsage(m, fiveHourReport(0.4), nil)
	if f := m.statusFacts(); f.Quota == nil || f.Quota.fiveHour.percent != 40 {
		t.Fatalf("facts quota = %+v", f.Quota)
	}
	m.usageFetchedAt = m.usageFetchedAt.Add(-6 * time.Minute)
	m.Update(statusTickMsg{})
	if !m.usageInFlight {
		t.Fatal("the status tick must refresh an expired quota")
	}
}

func TestLoginRefetchesUsage(t *testing.T) {
	m := usageTestModel(t)
	m.syncUsage(false)
	applyUsage(m, fiveHourReport(0.4), nil)
	if _, cmd := m.Update(loginDoneMsg{err: errors.New("bad key")}); cmd != nil || m.usageInFlight {
		t.Fatal("a failed login must not refetch the quota")
	}
	if _, cmd := m.Update(loginDoneMsg{lines: []string{"saved"}}); cmd == nil || !m.usageInFlight {
		t.Fatal("a saved key must refetch the quota at once")
	}
}

func TestUsageKeyKeepsColonInModelID(t *testing.T) {
	m := usageTestModel(t)
	m.modelKey = "or/x"
	m.syncUsage(false)
	applyUsage(m, fiveHourReport(0.4), nil)
	m.modelKey = "or/x:free" // ":free" is part of the id, not a thinking level
	if cmd := m.syncUsage(false); cmd == nil || m.quota != nil {
		t.Fatalf("a different id must clear the quota and refetch, cmd=%v quota=%+v", cmd != nil, m.quota)
	}
}

func TestUsageStaleFetchDoesNotSuppressRefetch(t *testing.T) {
	m := usageTestModel(t)
	m.modelKey = "acme/test"
	m.syncUsage(false)
	staleSeq, staleKey := m.usageSeq, m.usageKey
	m.modelKey = "acme/other"
	if m.syncUsage(false) == nil || !m.usageInFlight {
		t.Fatal("a model change during a fetch must schedule the new fetch")
	}
	m.Update(usageMsg{seq: staleSeq, key: staleKey, report: fiveHourReport(0.9)})
	m.Update(usageDeadlineMsg{seq: staleSeq})
	if !m.usageInFlight || !m.usageFetchedAt.IsZero() || m.quota != nil {
		t.Fatalf("stale fetch ended the new one: inFlight=%v fetchedAt=%v quota=%+v", m.usageInFlight, m.usageFetchedAt, m.quota)
	}
	applyUsage(m, fiveHourReport(0.2), nil)
	if m.quota == nil || m.quota.fiveHour.percent != 20 {
		t.Fatalf("new fetch result lost: %+v", m.quota)
	}
}

func TestUsageFailedTurnDuringFetchRefetches(t *testing.T) {
	m := usageTestModel(t)
	m.syncUsage(false)
	staleSeq := m.usageSeq
	if m.syncUsage(true) == nil {
		t.Fatal("a failed turn during a fetch must schedule a fresh fetch")
	}
	m.Update(usageDeadlineMsg{seq: staleSeq})
	if !m.usageInFlight || !m.usageFetchedAt.IsZero() {
		t.Fatalf("stale deadline stamped the TTL: inFlight=%v fetchedAt=%v", m.usageInFlight, m.usageFetchedAt)
	}
}
