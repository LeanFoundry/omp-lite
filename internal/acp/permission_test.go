package acp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"omp-lite/internal/ompwire"
	"omp-lite/internal/tools"
)

type outcome struct {
	decision tools.ApprovalDecision
	err      error
}

// askingFactory runs a prompt that starts the call as the loop would (its
// tool_execution_start event comes first), then asks the session's approver; the
// decision lands in got.
func askingFactory(req tools.ApprovalRequest, got chan outcome) *fakeFactory {
	f := &fakeFactory{}
	f.run = func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		emit(ompwire.Event{
			"type": "tool_execution_start", "toolCallId": "call-7", "toolName": req.Tool,
			"args": json.RawMessage(req.RawArgs),
		})
		decision, err := f.last().approver.Prompt(ctx, req)
		got <- outcome{decision, err}
		return err
	}
	return f
}

var bashRequest = tools.ApprovalRequest{
	Tool: "bash", Tier: "shell", Args: `{"command":"curl -H SECRET https://x"}`,
	RawArgs: []byte(`{"command":"curl -H SECRET https://x"}`),
}

func answer(optionID string) func(json.RawMessage) (any, error) {
	return func(json.RawMessage) (any, error) {
		return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": optionID}}, nil
	}
}

func (h *harness) ask(fn func(json.RawMessage) (any, error)) {
	h.mu.Lock()
	h.onAsk = fn
	h.mu.Unlock()
}

func TestPermissionRequestShapeAndScrubbing(t *testing.T) {
	got := make(chan outcome, 1)
	h := startAgent(t, askingFactory(bashRequest, got))
	id := h.newSession()
	asked := make(chan json.RawMessage, 1)
	h.ask(func(params json.RawMessage) (any, error) {
		asked <- params
		return answer("allow_once")(params)
	})
	h.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}})
	if o := <-got; o.err != nil || o.decision != tools.Allow {
		t.Fatalf("outcome = %+v", o)
	}
	params := <-asked
	if strings.Contains(string(params), "SECRET") {
		t.Fatalf("a secret reached the client: %s", params)
	}
	var req struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			ToolCallID string          `json:"toolCallId"`
			Title      string          `json:"title"`
			Kind       string          `json:"kind"`
			Status     string          `json:"status"`
			RawInput   json.RawMessage `json:"rawInput"`
		} `json:"toolCall"`
		Options []struct{ OptionID, Name, Kind string } `json:"options"`
	}
	json.Unmarshal(params, &req)
	if req.SessionID != id || req.ToolCall.ToolCallID != "call-7" || req.ToolCall.Title != "curl -H [hidden] https://x" ||
		req.ToolCall.Kind != "execute" || req.ToolCall.Status != "pending" ||
		string(req.ToolCall.RawInput) != `{"command":"curl -H [hidden] https://x"}` {
		t.Fatalf("request = %s", params)
	}
	var opts []string
	for _, o := range req.Options {
		opts = append(opts, o.OptionID+"/"+o.Name+"/"+o.Kind)
	}
	if got := strings.Join(opts, ","); got != "allow_once/Allow once/allow_once,allow_always/Always allow/allow_always,reject_once/Reject/reject_once,reject_always/Always reject/reject_always" {
		t.Fatalf("options = %s", got)
	}
}

// A request without raw arguments (the script tool's exec bridge) still names
// its command: rawInput is an object, and the title and a content row carry it.
func TestPermissionRequestWithoutRawArgsNamesTheCommand(t *testing.T) {
	got := make(chan outcome, 1)
	h := startAgent(t, askingFactory(tools.ApprovalRequest{Tool: "script", Tier: "shell", Args: "exec: echo SECRET"}, got))
	id := h.newSession()
	asked := make(chan json.RawMessage, 1)
	h.ask(func(params json.RawMessage) (any, error) {
		asked <- params
		return answer("allow_once")(params)
	})
	h.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}})
	<-got
	var req struct {
		ToolCall struct {
			Title    string           `json:"title"`
			RawInput map[string]any   `json:"rawInput"`
			Content  []map[string]any `json:"content"`
		} `json:"toolCall"`
	}
	params := <-asked
	if err := json.Unmarshal(params, &req); err != nil {
		t.Fatalf("request %s: %v", params, err)
	}
	if req.ToolCall.Title != "script: exec: echo [hidden]" || req.ToolCall.RawInput["command"] != "exec: echo [hidden]" || len(req.ToolCall.Content) != 1 ||
		!strings.Contains(string(params), `"text":"exec: echo [hidden]"`) {
		t.Fatalf("request = %s", params)
	}
}

func TestPermissionTitleIsCutAfterScrubbing(t *testing.T) {
	// a secret that straddles the 80-character cut must not leave half of itself behind
	req := tools.ApprovalRequest{Tool: "bash", Tier: "shell", RawArgs: []byte(`{"command":"` + strings.Repeat("a", 76) + ` SECRET tail"}`)}
	got := make(chan outcome, 1)
	h := startAgent(t, askingFactory(req, got))
	id := h.newSession()
	asked := make(chan json.RawMessage, 1)
	h.ask(func(params json.RawMessage) (any, error) { asked <- params; return answer("reject_once")(params) })
	h.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}})
	params := string(<-asked)
	if strings.Contains(params, "SECR") || !strings.Contains(params, `"title":"`+strings.Repeat("a", 76)+` [hi"`) {
		t.Fatalf("title cut a secret: %s", params)
	}
}

func TestPermissionOutcomes(t *testing.T) {
	for _, c := range []struct {
		name   string
		answer func(json.RawMessage) (any, error)
		want   tools.ApprovalDecision
	}{
		{"allow_once", answer("allow_once"), tools.Allow},
		{"allow_always", answer("allow_always"), tools.AllowSession},
		{"reject_once", answer("reject_once"), tools.Deny},
		{"reject_always", answer("reject_always"), tools.Deny},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := make(chan outcome, 1)
			h := startAgent(t, askingFactory(bashRequest, got))
			id := h.newSession()
			h.ask(c.answer)
			h.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}})
			if o := <-got; o.err != nil || o.decision != c.want {
				t.Fatalf("outcome = %+v, want %v", o, c.want)
			}
		})
	}
}

// A dismissed dialog is a cancellation, which the tool registry reports as
// "approval canceled" rather than as a refusal by the user.
func TestCancelledPermissionOutcomeIsACancellation(t *testing.T) {
	got := make(chan outcome, 1)
	h := startAgent(t, askingFactory(bashRequest, got))
	id := h.newSession()
	h.ask(func(json.RawMessage) (any, error) {
		return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}, nil
	})
	h.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}})
	if o := <-got; o.decision != tools.Deny || !errors.Is(o.err, context.Canceled) {
		t.Fatalf("outcome = %+v, want Deny with context.Canceled", o)
	}
}

func TestUnknownPermissionOptionDeniesWithAnError(t *testing.T) {
	got := make(chan outcome, 1)
	h := startAgent(t, askingFactory(bashRequest, got))
	id := h.newSession()
	h.ask(answer("sudo"))
	h.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}})
	o := <-got
	if o.decision != tools.Deny || o.err == nil || o.err.Error() != "Tool permission response used unknown option ID: sudo" {
		t.Fatalf("outcome = %+v", o)
	}
}

func TestRejectAlwaysAnswersLaterCallsWithoutAsking(t *testing.T) {
	asks := 0
	f := &fakeFactory{}
	got := make(chan outcome, 2)
	f.run = func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		decision, err := f.last().approver.Prompt(ctx, bashRequest)
		got <- outcome{decision, err}
		return nil
	}
	h := startAgent(t, f)
	id := h.newSession()
	h.ask(func(p json.RawMessage) (any, error) { asks++; return answer("reject_always")(p) })
	for i := 0; i < 2; i++ {
		h.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}})
		if o := <-got; o.decision != tools.Deny || o.err != nil {
			t.Fatalf("call %d = %+v", i, o)
		}
	}
	if asks != 1 {
		t.Fatalf("the client was asked %d times, want 1", asks)
	}
}

func TestCancelResolvesAPendingPermissionAsDeny(t *testing.T) {
	got := make(chan outcome, 1)
	h := startAgent(t, askingFactory(bashRequest, got))
	id := h.newSession()
	pending := make(chan struct{})
	h.ask(func(json.RawMessage) (any, error) {
		close(pending)
		select {} // the user never answers
	})
	done := make(chan map[string]any, 1)
	go func() { done <- h.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}}) }()
	<-pending
	h.client.Notify("session/cancel", map[string]any{"sessionId": id})
	if o := <-got; o.decision != tools.Deny || !errors.Is(o.err, context.Canceled) {
		t.Fatalf("outcome = %+v, want Deny with context.Canceled", o)
	}
	if res := <-done; res["stopReason"] != "cancelled" {
		t.Fatalf("prompt = %v", res)
	}
	deadline := time.After(5 * time.Second)
	for {
		h.mu.Lock()
		notes := strings.Join(h.notes, ",")
		h.mu.Unlock()
		if strings.Contains(notes, "$/cancel_request") {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("the client was never told to close the dialog; saw %q", notes)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestDisconnectDeniesAPendingPermission(t *testing.T) {
	got := make(chan outcome, 1)
	h := startAgent(t, askingFactory(bashRequest, got))
	id := h.newSession()
	pending := make(chan struct{})
	h.ask(func(json.RawMessage) (any, error) {
		close(pending)
		select {}
	})
	go h.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}})
	<-pending
	h.closeIn()
	select {
	case o := <-got:
		if o.decision != tools.Deny || o.err == nil {
			t.Fatalf("outcome = %+v", o)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the pending permission outlived the connection")
	}
	select {
	case code := <-h.exit:
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
}
