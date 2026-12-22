package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type fakeAsker struct {
	answer AskAnswer
	err    error
	seen   AskRequest
}

func (f *fakeAsker) Ask(ctx context.Context, req AskRequest) (AskAnswer, error) {
	f.seen = req
	if f.err != nil {
		return AskAnswer{}, f.err
	}
	return f.answer, nil
}

func TestAskTextAndChoices(t *testing.T) {
	r := newRegistry(t)
	asker := &fakeAsker{answer: AskAnswer{Text: "blue"}}
	r.SetAsker(asker)
	tc := testContext(t)
	result := callTool(t, r, "ask", map[string]any{"question": "Favourite colour?"}, tc)
	if result.IsError || !strings.Contains(result.Content, "blue") {
		t.Fatalf("text answer = %+v", result)
	}

	asker.answer = AskAnswer{Selected: []string{"a", "c"}}
	result = callTool(t, r, "ask", map[string]any{
		"question": "Pick", "options": []string{"a", "b", "c"}, "multi": true, "recommended": 1,
	}, tc)
	if result.IsError || !strings.Contains(result.Content, "a, c") {
		t.Fatalf("multi answer = %+v", result)
	}
	if !asker.seen.Multi || asker.seen.Recommended != 1 || len(asker.seen.Options) != 3 {
		t.Fatalf("request = %+v", asker.seen)
	}
}

func TestAskCancelTimeoutAndSkip(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	asker := &fakeAsker{answer: AskAnswer{Canceled: true}}
	r.SetAsker(asker)
	result := callTool(t, r, "ask", map[string]any{"question": "q"}, tc)
	if !result.IsError || !strings.Contains(result.Content, "canceled") {
		t.Fatalf("cancel = %+v", result)
	}
	asker.answer = AskAnswer{TimedOut: true}
	result = callTool(t, r, "ask", map[string]any{"question": "q", "options": []string{"yes", "no"}, "recommended": 0}, tc)
	if result.IsError || !strings.Contains(result.Content, "recommended option") || !strings.Contains(result.Content, "yes") {
		t.Fatalf("timeout fallback = %+v", result)
	}
	asker.answer = AskAnswer{Skipped: true}
	result = callTool(t, r, "ask", map[string]any{"question": "q"}, tc)
	if !result.IsError || !strings.Contains(result.Content, "skipped") {
		t.Fatalf("skip = %+v", result)
	}
	asker.err = errors.New("ui crashed")
	result = callTool(t, r, "ask", map[string]any{"question": "q"}, tc)
	if !result.IsError || !strings.Contains(result.Content, "ui crashed") {
		t.Fatalf("error = %+v", result)
	}
}

func TestAskTimeoutViaContext(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	r.SetAsker(blockingAsker{})
	start := time.Now()
	result := callTool(t, r, "ask", map[string]any{"question": "q", "timeout": 0.15}, tc)
	if !result.IsError || !strings.Contains(result.Content, "timed out") {
		t.Fatalf("context timeout = %+v", result)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("ask timeout did not interrupt the question")
	}
}

type blockingAsker struct{}

func (blockingAsker) Ask(ctx context.Context, _ AskRequest) (AskAnswer, error) {
	<-ctx.Done()
	return AskAnswer{}, ctx.Err()
}

func TestAskNonInteractive(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	result := callTool(t, r, "ask", map[string]any{"question": "q", "default": "fallback"}, tc)
	if result.IsError || !strings.Contains(result.Content, "non-interactive") || !strings.Contains(result.Content, "fallback") {
		t.Fatalf("non-interactive default = %+v", result)
	}
	result = callTool(t, r, "ask", map[string]any{"question": "q", "options": []string{"a", "b"}, "recommended": 1}, tc)
	if result.IsError || !strings.Contains(result.Content, "recommended option: b") {
		t.Fatalf("non-interactive recommended = %+v", result)
	}
	result = callTool(t, r, "ask", map[string]any{"question": "q"}, tc)
	if !result.IsError || !strings.Contains(result.Content, "no answer available") {
		t.Fatalf("non-interactive no answer = %+v", result)
	}
	result = callTool(t, r, "ask", map[string]any{"question": "q", "recommended": 5, "options": []string{"a"}}, tc)
	if !result.IsError || !strings.Contains(result.Content, "out of range") {
		t.Fatalf("bad recommended = %+v", result)
	}
}
