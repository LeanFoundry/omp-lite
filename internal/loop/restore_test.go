package loop

import (
	"context"
	"strings"
	"testing"

	"omp-lite/internal/agent"
	"omp-lite/internal/provider"
	"omp-lite/internal/tools"
)

// A placeholder a resumed session cannot restore must not reach a tool, which
// would write it to disk or run it in place of the secret.
func TestLoopRefusesAPlaceholderItCannotRestore(t *testing.T) {
	reg := tools.NewRegistry()
	probe := &argsTool{name: "probe", result: "ran"}
	task := &argsTool{name: "task", result: "child done"}
	for _, tool := range []tools.Handler{probe, task} {
		if err := reg.Register(tool); err != nil {
			t.Fatal(err)
		}
	}
	args := `{"key":"$$KEYASSIGNMENT_ABCDEFGHIJKL:M$$"}`
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		switch call {
		case 1:
			return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c1", Name: "probe", Arguments: args}})
		case 2:
			return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c2", Name: "task", Arguments: args}})
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
	}}
	l, sess := newSecretLoop(t, "on", p, reg)
	if err := l.Turn(context.Background(), "write it back"); err != nil {
		t.Fatal(err)
	}
	if len(probe.got) != 0 {
		t.Fatalf("probe ran with %q", probe.got)
	}
	if len(task.got) != 1 || task.got[0] != args {
		t.Fatalf("task received %q, want the placeholder as before", task.got)
	}
	for _, m := range storedMessages(t, sess) {
		for _, part := range m.Content {
			if r := part.ToolResult; r != nil && r.ToolCallID == "c1" {
				if !r.IsError || !strings.Contains(r.Content, "read it again") {
					t.Fatalf("result = %+v, want an error that says to read the value again", r)
				}
				return
			}
		}
	}
	t.Fatal("no result for the refused call")
}
