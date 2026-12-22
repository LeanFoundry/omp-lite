package ompwire

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/loop"
)

var testMeta = Meta{Key: "acme/plain", Provider: "acme", Model: "plain", API: "openai-completions", MaxRetries: 1}

type script struct {
	t      *testing.T
	events []Event
	a      *Adapter
}

func newScript(t *testing.T) *script {
	s := &script{t: t}
	s.a = NewAdapter(func() Meta { return testMeta }, func(ev Event) { s.events = append(s.events, ev) })
	return s
}

func (s *script) feed(evs ...agent.StreamEvent) {
	for _, ev := range evs {
		s.a.Handle(ev)
	}
}

// labels names each event by type plus its message role or stream sub-type.
func (s *script) labels() []string {
	out := make([]string, 0, len(s.events))
	for _, ev := range s.events {
		label, _ := ev["type"].(string)
		switch label {
		case "message_start", "message_end":
			label += ":" + ev["message"].(Message).role()
		case "message_update":
			label += ":" + ev["assistantMessageEvent"].(Event)["type"].(string)
		case "tool_execution_start", "tool_execution_end", "tool_execution_update":
			label += ":" + ev["toolCallId"].(string)
		}
		out = append(out, label)
	}
	return out
}

func (s *script) expect(want ...string) {
	s.t.Helper()
	if got := s.labels(); !reflect.DeepEqual(got, want) {
		s.t.Fatalf("events:\n got  %s\n want %s", strings.Join(got, " "), strings.Join(want, " "))
	}
}

func (s *script) find(typ string, nth int) Event {
	s.t.Helper()
	for _, ev := range s.events {
		if ev["type"] == typ {
			if nth == 0 {
				return ev
			}
			nth--
		}
	}
	s.t.Fatalf("no %s event #%d in %v", typ, nth, s.labels())
	return nil
}

// retried is a failure the loop retries on the same model.
func retried(errText string, attempt int, delay time.Duration) agent.StreamEvent {
	return agent.StreamEvent{Type: "error", Error: errText, Retryable: true, RetryAttempt: attempt, RetryDelay: delay}
}

func text(d string) agent.StreamEvent { return agent.StreamEvent{Type: "text", Delta: d} }
func call(id, name, args string) agent.StreamEvent {
	return agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: id, Name: name, Arguments: args}}
}
func result(id, name, out string, isErr bool) agent.StreamEvent {
	return agent.StreamEvent{Type: "tool_result", Delta: out, IsError: isErr, ToolCall: &agent.ToolCall{ID: id, Name: name, Arguments: "{}"}}
}

func TestAdapterPlainAnswer(t *testing.T) {
	s := newScript(t)
	s.a.Begin("hi")
	s.feed(text("he"), text("llo"),
		agent.StreamEvent{Type: "usage", Usage: &agent.Usage{InputTokens: 3, OutputTokens: 2}},
		agent.StreamEvent{Type: "done"})
	s.a.End(nil)
	s.expect(
		"agent_start", "turn_start", "message_start:user", "message_end:user",
		"message_start:assistant", "message_update:text_start", "message_update:text_delta", "message_update:text_delta",
		"message_update:text_end", "message_end:assistant", "turn_end", "agent_end",
	)
	end := s.find("message_end", 1)["message"].(AssistantMessage)
	if end.StopReason != "stop" || end.Usage.TotalTokens != 5 || end.Usage.Input != 3 {
		t.Fatalf("assistant message_end = %+v", end)
	}
	if got := end.Content[0].(TextContent).Text; got != "hello" {
		t.Fatalf("text = %q", got)
	}
	agentEnd := s.find("agent_end", 0)
	if agentEnd["isTerminal"] != true || agentEnd["yielded"] != true {
		t.Fatalf("agent_end flags = %v", agentEnd)
	}
	if msgs := agentEnd["messages"].([]Message); len(msgs) != 2 {
		t.Fatalf("agent_end messages = %d, want user+assistant", len(msgs))
	}
	if delta := s.find("message_update", 1)["assistantMessageEvent"].(Event); delta["delta"] != "he" || delta["contentIndex"] != 0 {
		t.Fatalf("first delta = %v", delta)
	}
}

func TestAdapterToolRounds(t *testing.T) {
	s := newScript(t)
	s.a.Begin("go")
	s.feed(text("ok"), call("c1", "bash", `{"command":"ls"}`), call("c2", "read", `{"path":"a"}`),
		agent.StreamEvent{Type: "done"},
		agent.StreamEvent{Type: "tool_update", Delta: "partial", ToolCall: &agent.ToolCall{ID: "c1", Name: "bash", Arguments: `{"command":"ls"}`}},
		result("c1", "bash", "a.txt", false), result("c2", "read", "boom", true),
		text("fin"), agent.StreamEvent{Type: "done"})
	s.a.End(nil)
	s.expect(
		"agent_start", "turn_start", "message_start:user", "message_end:user",
		"message_start:assistant", "message_update:text_start", "message_update:text_delta", "message_update:text_end",
		"message_update:toolcall_end", "message_update:toolcall_end", "message_end:assistant",
		"tool_execution_start:c1", "tool_execution_update:c1", "tool_execution_end:c1",
		"message_start:toolResult", "message_end:toolResult", "tool_execution_start:c2",
		"tool_execution_end:c2", "message_start:toolResult", "message_end:toolResult", "turn_end",
		"turn_start", "message_start:assistant", "message_update:text_start", "message_update:text_delta",
		"message_update:text_end", "message_end:assistant", "turn_end", "agent_end",
	)
	first := s.find("message_end", 1)["message"].(AssistantMessage)
	if first.StopReason != "toolUse" {
		t.Fatalf("first stopReason = %q, want toolUse", first.StopReason)
	}
	start := s.find("tool_execution_start", 0)
	if start["toolName"] != "bash" || string(start["args"].(json.RawMessage)) != `{"command":"ls"}` {
		t.Fatalf("tool_execution_start = %v", start)
	}
	if end := s.find("tool_execution_end", 1); end["isError"] != true || end["toolName"] != "read" {
		t.Fatalf("second tool_execution_end = %v", end)
	}
	turnEnd := s.find("turn_end", 0)
	if turnEnd["message"].(AssistantMessage).StopReason != "toolUse" || len(turnEnd["toolResults"].([]Message)) != 2 {
		t.Fatalf("turn_end = %v", turnEnd)
	}
	if msgs := s.find("agent_end", 0)["messages"].([]Message); len(msgs) != 5 {
		t.Fatalf("agent_end messages = %d, want user, assistant, 2 results, assistant", len(msgs))
	}
}

func TestAdapterRetryThenSuccess(t *testing.T) {
	s := newScript(t)
	s.a.Begin("hi")
	s.feed(text("par"), retried("overloaded", 1, time.Minute),
		text("ok"), agent.StreamEvent{Type: "done"})
	s.a.End(nil)
	s.expect(
		"agent_start", "turn_start", "message_start:user", "message_end:user",
		"message_start:assistant", "message_update:text_start", "message_update:text_delta", "message_update:text_end", "message_end:assistant",
		"turn_end", "auto_retry_start", "agent_end",
		"agent_start", "turn_start",
		"message_start:assistant", "message_update:text_start", "message_update:text_delta", "message_update:text_end", "message_end:assistant",
		"auto_retry_end", "turn_end", "agent_end",
	)
	failed := s.find("message_end", 1)["message"].(AssistantMessage)
	if failed.StopReason != "error" || failed.ErrorMessage != "overloaded" {
		t.Fatalf("failed attempt = %+v", failed)
	}
	if turnEnd := s.find("turn_end", 0); turnEnd["message"].(AssistantMessage).StopReason != "error" {
		t.Fatalf("the failed attempt's turn_end carries %+v", turnEnd["message"])
	}
	retry := s.find("auto_retry_start", 0)
	if retry["attempt"] != 1 || retry["maxAttempts"] != 1 || retry["delayMs"] != 60000 || retry["errorMessage"] != "overloaded" {
		t.Fatalf("auto_retry_start = %v", retry)
	}
	pause := s.find("agent_end", 0)
	if pause["isTerminal"] != false || pause["yielded"] != false || len(pause["messages"].([]Message)) != 2 {
		t.Fatalf("the failed attempt's agent_end = %v", pause)
	}
	if end := s.find("auto_retry_end", 0); end["success"] != true || end["attempt"] != 1 {
		t.Fatalf("auto_retry_end = %v", end)
	}
	last := s.find("agent_end", 1)
	if last["isTerminal"] != true || last["yielded"] != true || len(last["messages"].([]Message)) != 2 {
		t.Fatalf("final agent_end = %v (the failed attempt must not stay in its messages)", last)
	}
}

func TestAdapterRetryExhaustedFallsBack(t *testing.T) {
	s := newScript(t)
	s.a.Begin("hi")
	s.feed(
		retried("down", 1, time.Second),
		agent.StreamEvent{Type: "error", Error: "down", Retryable: true},
		agent.StreamEvent{Type: "text", Delta: "\n[fallback: b/two]\n", Model: "b/two"},
		text("ok"), agent.StreamEvent{Type: "done"})
	s.a.End(nil)
	s.expect(
		"agent_start", "turn_start", "message_start:user", "message_end:user",
		"message_start:assistant", "message_end:assistant", "turn_end", "auto_retry_start", "agent_end",
		"agent_start", "turn_start", "message_start:assistant", "message_end:assistant", "turn_end",
		"retry_fallback_applied", "auto_retry_start", "agent_end",
		"agent_start", "turn_start",
		"message_start:assistant", "message_update:text_start", "message_update:text_delta", "message_update:text_end", "message_end:assistant",
		"auto_retry_end", "turn_end", "agent_end",
	)
	fb := s.find("retry_fallback_applied", 0)
	if fb["from"] != "acme/plain" || fb["to"] != "b/two" || fb["role"] != "default" {
		t.Fatalf("retry_fallback_applied = %v", fb)
	}
	start := s.find("auto_retry_start", 1)
	if start["attempt"] != 1 || start["delayMs"] != 0 || start["errorMessage"] != "down" {
		t.Fatalf("the fallback's auto_retry_start = %v", start)
	}
	if end := s.find("auto_retry_end", 0); end["success"] != true || end["attempt"] != 1 {
		t.Fatalf("auto_retry_end = %v", end)
	}
	if n := strings.Count(strings.Join(s.labels(), " "), "auto_retry_end"); n != 1 {
		t.Fatalf("%d auto_retry_end events, want 1 (a spent budget is not a failure when a fallback follows)", n)
	}
	final := s.find("message_end", 3)["message"].(AssistantMessage)
	if got := final.Content[0].(TextContent).Text; got != "ok" {
		t.Fatalf("the fallback notice must stay out of the message, got %q", got)
	}
}

func TestAdapterRetryBudgetExhausted(t *testing.T) {
	s := newScript(t)
	s.a.Begin("hi")
	s.feed(
		retried("down", 1, time.Second),
		agent.StreamEvent{Type: "error", Error: "down", Retryable: true})
	s.a.End(errors.New("down"))
	s.expect(
		"agent_start", "turn_start", "message_start:user", "message_end:user",
		"message_start:assistant", "message_end:assistant", "turn_end", "auto_retry_start", "agent_end",
		"agent_start", "turn_start", "message_start:assistant", "message_end:assistant", "turn_end",
		"auto_retry_end", "agent_end",
	)
	end := s.find("auto_retry_end", 0)
	if end["success"] != false || end["attempt"] != 1 || end["finalError"] != "down" {
		t.Fatalf("auto_retry_end = %v", end)
	}
	msgs := s.find("agent_end", 1)["messages"].([]Message)
	last := msgs[len(msgs)-1].(AssistantMessage)
	if len(msgs) != 2 || last.StopReason != "error" || last.ErrorMessage != "Retry budget exhausted after 1 retry: down" {
		t.Fatalf("final messages = %+v", msgs)
	}
}

func TestAdapterRetryCancelledDuringBackoff(t *testing.T) {
	s := newScript(t)
	s.a.Begin("hi")
	s.feed(retried("overloaded", 1, time.Second))
	s.a.End(context.Canceled)
	s.expect(
		"agent_start", "turn_start", "message_start:user", "message_end:user",
		"message_start:assistant", "message_end:assistant", "turn_end", "auto_retry_start", "agent_end",
		"auto_retry_end", "agent_end",
	)
	end := s.find("auto_retry_end", 0)
	if end["success"] != false || end["attempt"] != 1 || end["finalError"] != "Retry cancelled" {
		t.Fatalf("auto_retry_end = %v", end)
	}
	if last := s.find("agent_end", 1); last["isTerminal"] != true {
		t.Fatalf("final agent_end = %v", last)
	}
}

// A retryable failure the loop does not retry (x-should-retry: false, a long
// Retry-After) announces no retry, and keeps the provider's message.
func TestAdapterAnnouncesNoRetryTheLoopSkips(t *testing.T) {
	s := newScript(t)
	s.a.Begin("hi")
	s.feed(agent.StreamEvent{Type: "error", Error: "down", Retryable: true})
	s.a.End(errors.New("down"))
	s.expect(
		"agent_start", "turn_start", "message_start:user", "message_end:user",
		"message_start:assistant", "message_end:assistant", "turn_end", "agent_end",
	)
	msgs := s.find("agent_end", 0)["messages"].([]Message)
	if last := msgs[len(msgs)-1].(AssistantMessage); last.ErrorMessage != "down" {
		t.Fatalf("errorMessage = %q", last.ErrorMessage)
	}
}

func TestAdapterToolUpdateIsObfuscated(t *testing.T) {
	const secret = "sk-live-0123456789abcdef"
	s := newScript(t)
	s.a.SetScrub(func(text string) string { return strings.ReplaceAll(text, secret, "$$SECRET1$$") })
	s.a.Begin("go")
	owner := &agent.ToolCall{ID: "c1", Name: "bash", Arguments: `{"command":"x"}`}
	s.feed(call("c1", "bash", `{"command":"x"}`), agent.StreamEvent{Type: "done"},
		// the secret is split across two chunks
		agent.StreamEvent{Type: "tool_update", Delta: "token sk-live-01234", ToolCall: owner},
		agent.StreamEvent{Type: "tool_update", Delta: "56789abcdef end", ToolCall: owner},
		result("c1", "bash", "token $$SECRET1$$ end", false))
	s.a.End(nil)
	raw, err := json.Marshal(s.events)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("a raw secret reached the events: %s", raw)
	}
	last := s.find("tool_execution_update", 1)["partialResult"].(Event)["content"].([]any)[0].(TextContent).Text
	if last != "token $$SECRET1$$ " { // "end" waits for the next chunk
		t.Fatalf("second partialResult = %q", last)
	}
}

// The 50 KiB tail is cut from the scrubbed text: cutting the raw output first
// leaves the end of a secret that straddles the cut unrecognizable, and it
// would go out as it is.
// No live update shows the start of a secret whose rest has not arrived: the
// trailing word is held back, and so is the start of a multi-line secret.
func TestAdapterLiveUpdatesHoldBackAPartialSecret(t *testing.T) {
	const token = "sk-live-0123456789abcdef"
	const pem = "-----BEGIN KEY-----\nzzSECRETzzLINE2zzQQ\n-----END KEY-----"
	s := newScript(t)
	s.a.SetScrub(func(text string) string {
		return strings.ReplaceAll(strings.ReplaceAll(text, token, "$$SECRET1$$"), pem, "$$SECRET2$$")
	})
	s.a.SetHold(func(text string) int {
		for n := min(len(text), len(pem)-1); n > 0; n-- {
			if strings.HasPrefix(pem, text[len(text)-n:]) {
				return n
			}
		}
		return 0
	})
	s.a.Begin("go")
	owner := &agent.ToolCall{ID: "c1", Name: "bash", Arguments: `{"command":"x"}`}
	s.feed(call("c1", "bash", `{"command":"x"}`), agent.StreamEvent{Type: "done"},
		agent.StreamEvent{Type: "tool_update", Delta: "token sk-live-01234", ToolCall: owner},
		agent.StreamEvent{Type: "tool_update", Delta: "56789abcdef ok\nkey\n" + pem[:25], ToolCall: owner},
		agent.StreamEvent{Type: "tool_update", Delta: pem[25:] + "\ndone\n", ToolCall: owner})
	got := partialTexts(s)
	want := []string{"token ", "token $$SECRET1$$ ok\nkey\n", "token $$SECRET1$$ ok\nkey\n$$SECRET2$$\ndone\n"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("updates = %q, want %q", got, want)
	}
}

func TestAdapterLiveTailIsCutAfterScrubbing(t *testing.T) {
	const secret = "sk-live-0123456789abcdef"
	s := newScript(t)
	s.a.SetScrub(func(text string) string { return strings.ReplaceAll(text, secret, "$$SECRET1$$") })
	s.a.Begin("go")
	owner := &agent.ToolCall{ID: "c1", Name: "bash", Arguments: `{"command":"x"}`}
	s.feed(call("c1", "bash", `{"command":"x"}`), agent.StreamEvent{Type: "done"},
		agent.StreamEvent{Type: "tool_update", Delta: secret, ToolCall: owner},
		agent.StreamEvent{Type: "tool_update", Delta: strings.Repeat("a", liveOutTail-11) + "\n", ToolCall: owner})
	got := partialTexts(s)
	last := got[len(got)-1]
	if len(last) > liveOutTail || strings.Contains(last, "6789abcdef") || !strings.HasSuffix(last, "SECRET1$$"+strings.Repeat("a", liveOutTail-11)+"\n") {
		t.Fatalf("tail = %d bytes, starts %q", len(last), last[:min(len(last), 40)])
	}
}

// The raw buffer stays bounded, and a secret cut by that bound never reaches
// the tail that is sent.
func TestAdapterLiveBufferIsBounded(t *testing.T) {
	const secret = "sk-live-0123456789abcdef"
	s := newScript(t)
	s.a.SetScrub(func(text string) string { return strings.ReplaceAll(text, secret, "$$SECRET1$$") })
	s.a.Begin("go")
	owner := &agent.ToolCall{ID: "c1", Name: "bash", Arguments: `{"command":"x"}`}
	keep := liveOutTail + liveScrubMargin
	s.feed(call("c1", "bash", `{"command":"x"}`), agent.StreamEvent{Type: "done"},
		agent.StreamEvent{Type: "tool_update", Delta: secret, ToolCall: owner},
		// the raw bound cuts the secret in half
		agent.StreamEvent{Type: "tool_update", Delta: strings.Repeat("a", keep-len(secret)/2), ToolCall: owner})
	if n := len(s.a.liveOut["c1"]); n != keep {
		t.Fatalf("raw buffer = %d bytes, want %d", n, keep)
	}
	for _, text := range partialTexts(s) {
		if len(text) > liveOutTail || strings.Contains(text, "6789abcdef") {
			t.Fatalf("update of %d bytes leaks the secret's tail", len(text))
		}
	}
}

func TestAdapterMergesToolCallsByID(t *testing.T) {
	s := newScript(t)
	s.a.Begin("go")
	s.feed(call("c1", "bash", `{"comm`), call("c1", "", `and":"ls"}`), call("c2", "read", `{"path":"a"}`),
		agent.StreamEvent{Type: "done"}, result("c1", "bash", "x", false), result("c2", "read", "y", false))
	s.a.End(nil)
	assistant := s.find("message_end", 1)["message"].(AssistantMessage)
	if len(assistant.Content) != 2 {
		t.Fatalf("content = %+v, want one block per call id", assistant.Content)
	}
	merged := assistant.Content[0].(ToolCall)
	if merged.ID != "c1" || merged.Name != "bash" || string(merged.Arguments) != `{"command":"ls"}` {
		t.Fatalf("merged call = %+v", merged)
	}
	if n := strings.Count(strings.Join(s.labels(), " "), "message_update:toolcall_end"); n != 2 {
		t.Fatalf("%d toolcall_end events, want 2: %v", n, s.labels())
	}
	if start := s.find("tool_execution_start", 0); string(start["args"].(json.RawMessage)) != `{"command":"ls"}` {
		t.Fatalf("tool_execution_start = %v", start)
	}
}

func TestAdapterAbort(t *testing.T) {
	s := newScript(t)
	s.a.Begin("hi")
	s.feed(text("par"), agent.StreamEvent{Type: "error", Error: "aborted"})
	s.a.End(context.Canceled)
	s.expect(
		"agent_start", "turn_start", "message_start:user", "message_end:user",
		"message_start:assistant", "message_update:text_start", "message_update:text_delta", "message_update:text_end", "message_end:assistant",
		"turn_end", "agent_end",
	)
	msg := s.find("message_end", 1)["message"].(AssistantMessage)
	if msg.StopReason != "aborted" || msg.ErrorMessage != "Request was aborted" {
		t.Fatalf("aborted message = %+v", msg)
	}
	if end := s.find("agent_end", 0); end["isTerminal"] != true || len(end["messages"].([]Message)) != 2 {
		t.Fatalf("agent_end = %v", end)
	}
}

func TestAdapterFinalErrors(t *testing.T) {
	t.Run("error event", func(t *testing.T) {
		s := newScript(t)
		s.a.Begin("hi")
		s.feed(agent.StreamEvent{Type: "error", Error: "bad key"})
		s.a.End(errors.New("bad key"))
		msg := s.find("message_end", 1)["message"].(AssistantMessage)
		if msg.StopReason != "error" || msg.ErrorMessage != "bad key" {
			t.Fatalf("message = %+v", msg)
		}
		if n := strings.Count(strings.Join(s.labels(), " "), "message_end:assistant"); n != 1 {
			t.Fatalf("%d assistant message_end events, want 1", n)
		}
	})
	t.Run("no error event", func(t *testing.T) {
		s := newScript(t)
		s.a.Begin("hi")
		s.a.End(errors.New("provider openai: no key"))
		s.expect(
			"agent_start", "turn_start", "message_start:user", "message_end:user",
			"message_start:assistant", "message_end:assistant", "turn_end", "agent_end",
		)
		msg := s.find("message_end", 1)["message"].(AssistantMessage)
		if msg.StopReason != "error" || msg.ErrorMessage != "provider openai: no key" {
			t.Fatalf("message = %+v", msg)
		}
	})
	t.Run("retries exhausted without fallback", func(t *testing.T) {
		s := newScript(t)
		s.a.Begin("hi")
		s.feed(retried("down", 1, time.Second), agent.StreamEvent{Type: "error", Error: "down", Retryable: true})
		s.a.End(errors.New("down"))
		agentEnd := s.find("agent_end", 0)
		msgs := agentEnd["messages"].([]Message)
		last := msgs[len(msgs)-1].(AssistantMessage)
		if last.StopReason != "error" || len(msgs) != 2 {
			t.Fatalf("agent_end messages = %+v", msgs)
		}
		if end := s.find("auto_retry_end", 0); end["success"] != false {
			t.Fatalf("auto_retry_end = %v", end)
		}
	})
}

func TestAdapterEndReportsTheLoopFailureAfterExhaustedRetries(t *testing.T) {
	s := newScript(t)
	s.a.Begin("hi")
	s.feed(retried("down", 1, time.Second), agent.StreamEvent{Type: "error", Error: "down", Retryable: true})
	s.a.End(errors.New("fallback provider openai: no key"))
	msgs := s.find("agent_end", 1)["messages"].([]Message)
	last := msgs[len(msgs)-1].(AssistantMessage)
	if last.StopReason != "error" || last.ErrorMessage != "fallback provider openai: no key" {
		t.Fatalf("last message = %+v, want the loop's own failure", last)
	}
}

func TestAdapterRoundLimitIsNotAnError(t *testing.T) {
	s := newScript(t)
	s.a.Begin("go")
	s.feed(call("c1", "bash", `{}`), agent.StreamEvent{Type: "done"}, result("c1", "bash", "x", false))
	s.a.End(&loop.RoundLimitError{Rounds: 1})
	if n := strings.Count(strings.Join(s.labels(), " "), "message_start:assistant"); n != 1 {
		t.Fatalf("%d assistant messages, want 1 (no synthetic error message): %v", n, s.labels())
	}
	if last := s.events[len(s.events)-1]; last["type"] != "agent_end" {
		t.Fatalf("last event = %v", last["type"])
	}
	for _, ev := range s.events {
		if m, ok := ev["message"].(AssistantMessage); ok && m.StopReason == "error" {
			t.Fatalf("round limit produced an error message: %+v", m)
		}
	}
}

func TestAdapterSteer(t *testing.T) {
	s := newScript(t)
	s.a.Begin("hi")
	s.feed(text("one"), agent.StreamEvent{Type: "done"},
		agent.StreamEvent{Type: "steer", Delta: "also"},
		text("two"), agent.StreamEvent{Type: "done"})
	s.a.End(nil)
	s.expect(
		"agent_start", "turn_start", "message_start:user", "message_end:user",
		"message_start:assistant", "message_update:text_start", "message_update:text_delta", "message_update:text_end", "message_end:assistant",
		"turn_end", "turn_start", "message_start:user", "message_end:user",
		"message_start:assistant", "message_update:text_start", "message_update:text_delta", "message_update:text_end", "message_end:assistant",
		"turn_end", "agent_end",
	)
	user := s.find("message_start", 2)["message"].(UserMessage)
	if !user.Steering || user.Content[0].(TextContent).Text != "also" {
		t.Fatalf("steer message = %+v", user)
	}
}

func TestAdapterThinkingThenText(t *testing.T) {
	s := newScript(t)
	s.a.Begin("hi")
	s.feed(agent.StreamEvent{Type: "thinking", Delta: "hm"}, text("a"), agent.StreamEvent{Type: "done"})
	s.a.End(nil)
	want := []string{
		"message_start:assistant", "message_update:thinking_start", "message_update:thinking_delta", "message_update:thinking_end",
		"message_update:text_start", "message_update:text_delta", "message_update:text_end", "message_end:assistant",
	}
	if got := strings.Join(s.labels()[4:12], " "); got != strings.Join(want, " ") {
		t.Fatalf("got %s", got)
	}
	msg := s.find("message_end", 1)["message"].(AssistantMessage)
	if msg.Content[0].(ThinkingContent).Thinking != "hm" || msg.Content[1].(TextContent).Text != "a" {
		t.Fatalf("content = %+v", msg.Content)
	}
	if idx := s.find("message_update", 3)["assistantMessageEvent"].(Event)["contentIndex"]; idx != 1 {
		t.Fatalf("text contentIndex = %v, want 1", idx)
	}
}

func TestPrintableTrimsSnapshots(t *testing.T) {
	s := newScript(t)
	s.a.Begin("hi")
	s.feed(text("a"), agent.StreamEvent{Type: "done"})
	s.a.End(nil)
	update := Printable(s.find("message_update", 0))
	raw, _ := json.Marshal(update)
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["message"]; ok {
		t.Errorf("message_update keeps message: %s", raw)
	}
	if inner := got["assistantMessageEvent"].(map[string]any); inner["partial"] != nil || inner["type"] != "text_start" {
		t.Errorf("assistantMessageEvent = %v", inner)
	}
	if end := Printable(s.find("message_end", 1)); end["message"] == nil {
		t.Errorf("message_end must keep its message")
	}
	stream := Printable(Event{"type": "tool_stream_update", "toolCallId": "c", "toolName": "t", "update": "big"})
	if !reflect.DeepEqual(stream, Event{"type": "tool_stream_update", "toolCallId": "c", "toolName": "t"}) {
		t.Errorf("tool_stream_update = %v", stream)
	}
	done := Printable(Event{"type": "message_update", "message": 1, "assistantMessageEvent": Event{"type": "done", "reason": "stop", "message": 2}})
	if !reflect.DeepEqual(done, Event{"type": "message_update", "assistantMessageEvent": Event{"type": "done", "reason": "stop"}}) {
		t.Errorf("done update = %v", done)
	}
}

// partialTexts are the partialResult texts of every tool_execution_update.
func partialTexts(s *script) []string {
	var out []string
	for _, ev := range s.events {
		if ev["type"] == "tool_execution_update" {
			out = append(out, ev["partialResult"].(Event)["content"].([]any)[0].(TextContent).Text)
		}
	}
	return out
}

func TestAdapterSnapshotUpdatesReplaceTheLiveText(t *testing.T) {
	s := newScript(t)
	s.a.SetScrub(func(text string) string { return text })
	s.a.Begin("go")
	call := &agent.ToolCall{ID: "c1", Name: "echo_host", Arguments: "{}"}
	for _, snap := range []string{"step 1", "step 1\nstep 2"} {
		s.feed(agent.StreamEvent{Type: "tool_update", Delta: snap, ToolCall: call, Replace: true})
	}
	// a bash tool in the same run still appends its chunks
	bash := &agent.ToolCall{ID: "c2", Name: "bash", Arguments: "{}"}
	s.feed(agent.StreamEvent{Type: "tool_update", Delta: "a\n", ToolCall: bash}, agent.StreamEvent{Type: "tool_update", Delta: "b\n", ToolCall: bash})
	want := []string{"step 1", "step 1\nstep 2", "a\n", "a\nb\n"}
	if got := partialTexts(s); !reflect.DeepEqual(got, want) {
		t.Fatalf("partialResult texts = %q, want %q", got, want)
	}
}

func TestAdapterSnapshotUpdatesAreScrubbedWhole(t *testing.T) {
	const secret = "sk-live-0123456789abcdef"
	s := newScript(t)
	s.a.SetScrub(func(text string) string { return strings.ReplaceAll(text, secret, "$$SECRET1$$") })
	s.a.Begin("go")
	call := &agent.ToolCall{ID: "c1", Name: "echo_host", Arguments: "{}"}
	s.feed(agent.StreamEvent{Type: "tool_update", Delta: "key " + secret, ToolCall: call, Replace: true})
	if got := partialTexts(s); len(got) != 1 || got[0] != "key $$SECRET1$$" {
		t.Fatalf("partialResult texts = %q", got)
	}
}

func TestAdapterSteerMessageIsObfuscated(t *testing.T) {
	const secret = "sk-live-0123456789abcdef"
	s := newScript(t)
	s.a.SetScrub(func(text string) string { return strings.ReplaceAll(text, secret, "$$SECRET1$$") })
	s.a.Begin("go")
	s.feed(agent.StreamEvent{Type: "steer", Delta: "use " + secret})
	raw, err := json.Marshal(s.events)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) || !strings.Contains(string(raw), "use $$SECRET1$$") {
		t.Fatalf("steer message not obfuscated: %s", raw)
	}
}

// A cut-off answer is reported as omp does, with or without tool calls.
func TestAdapterReportsLengthStopReason(t *testing.T) {
	for _, calls := range [][]agent.StreamEvent{nil, {call("c1", "read", `{"path":"a`)}} {
		s := newScript(t)
		s.feed(text("part"))
		s.feed(calls...)
		s.feed(agent.StreamEvent{Type: "done", StopReason: "length"})
		msg := s.find("message_end", 0)["message"].(AssistantMessage)
		if msg.StopReason != "length" {
			t.Errorf("stopReason = %q with %d calls", msg.StopReason, len(calls))
		}
	}
}

// The history of a resumed session marks the answer a cancel cut short.
func TestMessagesMarkAnAbortedAnswer(t *testing.T) {
	msg := agent.Message{Role: agent.RoleAssistant, Content: []agent.ContentPart{{Type: "text", Text: "half"}}}
	got := Messages([]agent.TranscriptRecord{
		{Type: "message", Message: &msg},
		{Type: "message", Message: &msg},
		{Type: "event", Event: &agent.StreamEvent{Type: "error", Error: "aborted"}},
	}, testMeta)
	for i, want := range []string{"stop", "aborted"} {
		if asst := got[i].(AssistantMessage); asst.StopReason != want {
			t.Errorf("message %d stopReason = %q, want %q", i, asst.StopReason, want)
		}
	}
}
