package subagent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/provider"
	"omp-lite/internal/tools"
)

func TestResolveSoftRequestBudget(t *testing.T) {
	for _, tc := range []struct {
		agent      string
		configured int
		want       int
	}{
		{"", 200, 200},
		{"", 50, 50},
		{"", 500, 200},
		{"scout", 200, 100},
		{"scout", 40, 40},
		{"", 0, 0},
	} {
		if got := resolveSoftRequestBudget(tc.agent, tc.configured); got != tc.want {
			t.Errorf("resolveSoftRequestBudget(%q, %d) = %d, want %d", tc.agent, tc.configured, got, tc.want)
		}
	}
}

// budgetChild runs one child whose provider calls a tool on every request
// (each with new arguments, so the repeat guard stays quiet). With no tools
// offered it answers in text unless keepCalling is set.
func budgetChild(t *testing.T, budget int, keepCalling bool) (tools.TaskReport, []provider.Request) {
	t.Helper()
	cfg := testConfig(t)
	cfg.Task.SoftRequestBudget = budget
	cfg.MaxToolRounds = 2 // the budget, not the round limit, bounds a child
	var mu sync.Mutex
	var requests []provider.Request
	runner := newTestRunner(t, cfg, func(config.ResolvedModel) (provider.Provider, error) {
		return providerFunc(func(_ context.Context, req provider.Request) error {
			mu.Lock()
			requests = append(requests, req)
			n := len(requests)
			mu.Unlock()
			if len(req.Tools) == 0 && !keepCalling {
				return req.Stream(agent.StreamEvent{Type: "text", Delta: "final report"})
			}
			return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{
				ID: fmt.Sprintf("call-%d", n), Name: "read", Arguments: fmt.Sprintf(`{"path":"missing-%d"}`, n),
			}})
		}), nil
	})
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "loop forever"})
	return report, requests
}

func lastUserText(req provider.Request) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if msg := req.Messages[i]; msg.Role == agent.RoleUser {
			return msg.Content[0].Text
		}
	}
	return ""
}

// TestBudgetNoticeThenForcedReport: budget 4 steers a notice after request 4,
// stops the turn at request 6 and gets the final report from a toolless turn.
func TestBudgetNoticeThenForcedReport(t *testing.T) {
	report, requests := budgetChild(t, 4, false)
	if report.Error != "" || report.Canceled {
		t.Fatalf("report error %q canceled %v", report.Error, report.Canceled)
	}
	if len(requests) != 7 {
		t.Fatalf("got %d requests, want 7", len(requests))
	}
	if got := lastUserText(requests[4]); !strings.HasPrefix(got, "[budget notice] You have used 4 requests") || !strings.Contains(got, "At 6 requests") {
		t.Fatalf("request 5 last user message = %q, want the budget notice", got)
	}
	if got := lastUserText(requests[6]); got != budgetStopPrompt {
		t.Fatalf("request 7 last user message = %q, want the forced wrap-up prompt", got)
	}
	if len(requests[6].Tools) != 0 {
		t.Fatalf("forced turn offered %d tools, want none", len(requests[6].Tools))
	}
	if !strings.Contains(report.Text, "final report") {
		t.Fatalf("report text %q lacks the final report", report.Text)
	}
}

// TestBudgetHardAbort: a child that keeps calling tools after the stop is
// aborted budgetStopGraceRequests requests later.
func TestBudgetHardAbort(t *testing.T) {
	report, requests := budgetChild(t, 4, true)
	if want := 6 + budgetStopGraceRequests; len(requests) != want {
		t.Fatalf("got %d requests, want %d", len(requests), want)
	}
	if report.Error != "child turn: aborted: request budget exhausted" {
		t.Fatalf("report error = %q", report.Error)
	}
	if !report.Canceled {
		t.Error("budget-aborted child is not marked canceled")
	}
}
