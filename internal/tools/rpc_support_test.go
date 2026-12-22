package tools

import (
	"context"
	"strings"
	"testing"

	"omp-lite/internal/agent"
)

type unavailableApprover struct{}

func (unavailableApprover) Prompt(context.Context, ApprovalRequest) (ApprovalDecision, error) {
	return Deny, ErrApprovalUnavailable
}

// omp's text when a tool needs approval and the host has no UI to ask
// (extensibility/extensions/wrapper.ts:571-590).
func TestApprovalUnavailableReportsOmpsText(t *testing.T) {
	r := NewRegistry()
	r.SetApprovalPolicy("always-ask", nil)
	write := &stubHandler{tool: agent.Tool{Name: "mutate", Schema: `{"type":"object"}`, Approval: "write"}}
	if err := r.Register(write); err != nil {
		t.Fatal(err)
	}
	tc := testContext(t)
	tc.Approver = unavailableApprover{}
	result := callTool(t, r, "mutate", map[string]any{}, tc)
	want := "Tool \"mutate\" requires approval but no interactive UI available.\n" +
		"Options:\n" +
		"  1. Set tools.approvalMode: yolo in /settings\n" +
		"  2. Add tools.approval.mutate: allow to config\n" +
		"  3. Use an interactive UI to approve the tool call"
	if !result.IsError || write.ran || result.Content != want {
		t.Fatalf("got %+v ran=%v\nwant %q", result, write.ran, want)
	}
}

func stub(name string) *stubHandler {
	return &stubHandler{tool: agent.Tool{Name: name, Schema: `{"type":"object"}`, Approval: "read"}}
}

func names(r *Registry) string {
	var out []string
	for _, tool := range r.Tools() {
		out = append(out, tool.Name)
	}
	return strings.Join(out, ",")
}

func TestReplaceSwapsTheNamedHandlers(t *testing.T) {
	r := NewRegistry()
	for _, h := range []Handler{stub("builtin"), stub("old1"), stub("old2")} {
		if err := r.Register(h); err != nil {
			t.Fatal(err)
		}
	}
	r.SetDeniedTools("old1")
	// old2 comes back under the same name: the replaced set frees it first
	if err := r.Replace([]string{"old1", "old2"}, []Handler{stub("old2"), stub("new")}); err != nil {
		t.Fatal(err)
	}
	if got := names(r); got != "builtin,old2,new" || r.ToolDenied("old1") {
		t.Fatalf("tools = %s, old1 denied = %v", got, r.ToolDenied("old1"))
	}
}

func TestReplaceLeavesTheRegistryAloneOnAClash(t *testing.T) {
	for name, set := range map[string][]Handler{
		"a built-in":    {stub("new"), stub("builtin")},
		"a twin":        {stub("new"), stub("new")},
		"a bad handler": {stub("new"), &stubHandler{tool: agent.Tool{Name: "bad", Schema: `[]`}}},
	} {
		r := NewRegistry()
		for _, h := range []Handler{stub("builtin"), stub("old")} {
			if err := r.Register(h); err != nil {
				t.Fatal(err)
			}
		}
		if err := r.Replace([]string{"old"}, set); err == nil {
			t.Fatalf("%s: no error", name)
		}
		if got := names(r); got != "builtin,old" {
			t.Fatalf("%s: tools = %s, want the previous set kept", name, got)
		}
	}
}

func TestRunShellReportsTheStructuredOutcome(t *testing.T) {
	res, err := RunShell(context.Background(), "printf 'a\\nb\\n'; exit 3", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "a\nb\n" || res.ExitCode != 3 || res.Canceled || res.TimedOut || res.Truncated || res.TotalBytes != 4 {
		t.Fatalf("got %+v", res)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err = RunShell(ctx, "sleep 5", t.TempDir())
	if err != nil || !res.Canceled {
		t.Fatalf("canceled run = %+v, %v", res, err)
	}
	if _, err := RunShell(context.Background(), "  ", ""); err == nil || !strings.Contains(err.Error(), "empty command") {
		t.Fatalf("blank command error = %v", err)
	}
}

func TestRunShellCountsLinesPastTheRetainedCap(t *testing.T) {
	res, err := RunShell(context.Background(), "yes abcdefghijklmnopqrstuvwxyz | head -n 20000", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || res.TotalLines != 20000 || strings.Count(res.Output, "\n") >= 20000 {
		t.Fatalf("truncated = %v, total lines = %d, retained lines = %d", res.Truncated, res.TotalLines, strings.Count(res.Output, "\n"))
	}
	res, err = RunShell(context.Background(), "printf 'a\\nb'", t.TempDir())
	if err != nil || res.TotalLines != 2 {
		t.Fatalf("unterminated last line: total lines = %d, err = %v", res.TotalLines, err)
	}
}
