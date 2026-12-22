package loop

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/provider"
	"omp-lite/internal/secrets"
	"omp-lite/internal/session"
	"omp-lite/internal/store"
	"omp-lite/internal/tools"
)

type fakeProvider struct {
	calls int
	run   func(call int, req provider.Request) error
}

func (f *fakeProvider) Stream(_ context.Context, req provider.Request) error {
	f.calls++
	return f.run(f.calls, req)
}

type fakeChain struct {
	models []config.ResolvedModel
	index  int
}

func (c *fakeChain) Current() config.ResolvedModel { return c.models[c.index] }
func (c *fakeChain) Next(err error) (config.ResolvedModel, bool) {
	if c.index+1 >= len(c.models) {
		return config.ResolvedModel{}, false
	}
	if !provider.Classify(err).Retryable {
		return config.ResolvedModel{}, false
	}
	c.index++
	return c.models[c.index], true
}

func (c *fakeChain) Reset() { c.index = 0 }

type fakeTool struct {
	result agent.ToolResult
}

func (t *fakeTool) Tool() agent.Tool {
	return agent.Tool{Name: "probe", Description: "test tool", Schema: `{"type":"object","properties":{},"additionalProperties":false}`, Approval: "read"}
}
func (t *fakeTool) Execute(context.Context, json.RawMessage, *tools.Context) (agent.ToolResult, error) {
	return t.result, nil
}

func newSession(t *testing.T) *session.Session {
	t.Helper()
	root := t.TempDir()
	cwd := t.TempDir()
	t.Setenv("HOME", root)
	sess, err := session.Create(session.Options{Root: root, Cwd: cwd})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess
}

func testModel() config.ResolvedModel {
	return config.ResolvedModel{Key: "acme/test:high", Provider: "acme", Model: "test", API: "openai-completions", Thinking: "high"}
}

func newLoop(t *testing.T, sess *session.Session, p *fakeProvider, chain ModelSwitcher, reg *tools.Registry) *Loop {
	t.Helper()
	if chain == nil {
		chain = &fakeChain{models: []config.ResolvedModel{testModel()}}
	}
	reg = regOrDefault(t, reg)
	loop, err := NewLoop(Deps{
		Config:  &config.Config{Retry: config.RetryConfig{ModelFallback: true, MaxRetries: 1}},
		Model:   chain.Current(),
		Session: sess,
		Tools:   reg,
		Models:  chain,
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) {
			return p, nil
		},
	})
	if err != nil {
		t.Fatalf("new loop: %v", err)
	}
	return loop
}

func regOrDefault(t *testing.T, reg *tools.Registry) *tools.Registry {
	t.Helper()
	if reg != nil {
		return reg
	}
	reg = tools.NewRegistry()
	return reg
}

func TestTurnStreamsAssistantAndStops(t *testing.T) {
	sess := newSession(t)
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		if err := req.Stream(agent.StreamEvent{Type: "text", Delta: "hello"}); err != nil {
			return err
		}
		return req.Stream(agent.StreamEvent{Type: "usage", Usage: &agent.Usage{InputTokens: 7, OutputTokens: 3}})
	}}
	loop := newLoop(t, sess, p, nil, nil)

	if err := loop.Turn(context.Background(), "hi"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	records, err := sess.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	var assistant, usage bool
	for _, record := range records {
		if record.Message != nil && record.Message.Role == agent.RoleAssistant {
			assistant = true
			if got := record.Message.Content[0].Text; got != "hello" {
				t.Fatalf("assistant text = %q", got)
			}
		}
		if record.Event != nil && record.Event.Type == "usage" && record.Event.Usage.OutputTokens == 3 {
			usage = true
		}
	}
	if !assistant || !usage {
		t.Fatalf("transcript missing assistant=%v usage=%v", assistant, usage)
	}
}

func TestTurnExecutesToolAndContinues(t *testing.T) {
	sess := newSession(t)
	reg := tools.NewRegistry()
	if err := reg.Register(&fakeTool{result: agent.ToolResult{Content: "tool output"}}); err != nil {
		t.Fatalf("register: %v", err)
	}
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		if call == 1 {
			return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c1", Name: "probe", Arguments: "{}"}})
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
	}}
	loop := newLoop(t, sess, p, nil, reg)

	if err := loop.Turn(context.Background(), "use a tool"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	if p.calls != 2 {
		t.Fatalf("provider calls = %d, want 2", p.calls)
	}
	records, _ := sess.Snapshot()
	var toolResult, final bool
	for _, record := range records {
		if record.Message != nil && record.Message.Role == agent.RoleTool {
			toolResult = true
		}
		if record.Message != nil && record.Message.Role == agent.RoleAssistant && len(record.Message.Content) > 0 &&
			record.Message.Content[0].Text == "done" {
			final = true
		}
	}
	if !toolResult || !final {
		t.Fatalf("toolResult=%v final=%v", toolResult, final)
	}
}

type snapshotSink struct {
	sess *session.Session
	// resultsAtToolResult is how many tool messages the transcript held when
	// each tool_result event arrived.
	resultsAtToolResult []int
}

func (s *snapshotSink) Emit(name string, _ map[string]any) {
	if name != "tool_result" {
		return
	}
	records, _ := s.sess.Snapshot()
	n := 0
	for _, record := range records {
		if record.Message != nil && record.Message.Role == agent.RoleTool {
			n++
		}
	}
	s.resultsAtToolResult = append(s.resultsAtToolResult, n)
}

// namedSink records "<event>:<callId>" for each tool_call and tool_result.
type namedSink struct{ events []string }

func (s *namedSink) Emit(name string, payload map[string]any) {
	if name == "tool_call" || name == "tool_result" {
		s.events = append(s.events, fmt.Sprintf("%s:%v", name, payload["callId"]))
	}
}

// A call cancelled before it runs still emits tool_call before its cancelled
// tool_result, so subscribers that pair the two see no orphan.
func TestCancelledToolCallEmitsToolCallBeforeToolResult(t *testing.T) {
	sess := newSession(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := &argsTool{name: "first", result: "ok", during: cancel}
	second := &argsTool{name: "second", result: "ok"}
	reg := tools.NewRegistry()
	for _, tool := range []*argsTool{first, second} {
		if err := reg.Register(tool); err != nil {
			t.Fatal(err)
		}
	}
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		for _, call := range []agent.ToolCall{{ID: "c1", Name: "first", Arguments: "{}"}, {ID: "c2", Name: "second", Arguments: "{}"}} {
			if err := req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &call}); err != nil {
				return err
			}
		}
		return nil
	}}
	l := newLoop(t, sess, p, nil, reg)
	sink := &namedSink{}
	l.d.Events = sink
	if err := l.Turn(ctx, "go"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	want := []string{"tool_call:c1", "tool_result:c1", "tool_call:c2", "tool_result:c2"}
	if !reflect.DeepEqual(sink.events, want) {
		t.Fatalf("events = %v, want %v", sink.events, want)
	}
}

func TestToolResultEventFollowsPersistence(t *testing.T) {
	sess := newSession(t)
	reg := tools.NewRegistry()
	if err := reg.Register(&fakeTool{result: agent.ToolResult{Content: "tool output"}}); err != nil {
		t.Fatalf("register: %v", err)
	}
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		if call == 1 {
			return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c1", Name: "probe", Arguments: "{}"}})
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
	}}
	loop := newLoop(t, sess, p, nil, reg)
	sink := &snapshotSink{sess: sess}
	loop.d.Events = sink

	if err := loop.Turn(context.Background(), "use a tool"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	if !reflect.DeepEqual(sink.resultsAtToolResult, []int{1}) {
		t.Fatalf("tool messages persisted at tool_result = %v, want [1]", sink.resultsAtToolResult)
	}
}

func TestTurnStopsOnNonRetryableError(t *testing.T) {
	sess := newSession(t)
	p := &fakeProvider{run: func(int, provider.Request) error {
		return &provider.Error{StatusCode: 401, Kind: "auth", Message: "unauthorized", Retryable: false}
	}}
	loop := newLoop(t, sess, p, nil, nil)

	if err := loop.Turn(context.Background(), "hi"); err == nil {
		t.Fatal("expected an error")
	}
	if p.calls != 1 {
		t.Fatalf("provider calls = %d, want 1", p.calls)
	}
	records, _ := sess.Snapshot()
	for _, record := range records {
		if record.Message != nil && record.Message.Role == agent.RoleAssistant {
			t.Fatal("failed attempt must not be persisted as an assistant message")
		}
	}
}

func TestTurnRetriesThenFallsBack(t *testing.T) {
	sess := newSession(t)
	chain := &fakeChain{models: []config.ResolvedModel{
		{Key: "a/one", Provider: "a", Model: "one", API: "openai-completions"},
		{Key: "b/two", Provider: "b", Model: "two", API: "anthropic-messages"},
	}}
	var served []string
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		served = append(served, req.Model.Key)
		if req.Model.Key == "b/two" {
			return req.Stream(agent.StreamEvent{Type: "text", Delta: "ok"})
		}
		return &provider.Error{StatusCode: 503, Kind: "server", Message: "overloaded", Retryable: true}
	}}
	loop := newLoop(t, sess, p, chain, nil)
	var fallbackModels []string
	loop.SetOut(func(ev agent.StreamEvent) {
		if ev.Type == "text" && ev.Model != "" {
			fallbackModels = append(fallbackModels, ev.Model)
		}
	})

	if err := loop.Turn(context.Background(), "hi"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	if got := strings.Join(served, ","); got != "a/one,a/one,b/two" {
		t.Fatalf("served = %s", got)
	}
	if len(fallbackModels) != 1 || fallbackModels[0] != "b/two" {
		t.Fatalf("fallback delta models = %v, want [b/two]", fallbackModels)
	}
	if got := loop.MaxRetries(); got != 1 {
		t.Fatalf("MaxRetries = %d, want the configured 1", got)
	}
}

// A fallback lasts for the turn that needed it; the next turn starts on the
// primary model again.
func TestTurnStartsOnPrimaryAfterEarlierFallback(t *testing.T) {
	sess := newSession(t)
	chain := &fakeChain{models: []config.ResolvedModel{
		{Key: "a/one", Provider: "a", Model: "one", API: "openai-completions"},
		{Key: "b/two", Provider: "b", Model: "two", API: "anthropic-messages"},
	}}
	primaryFails := true
	var served []string
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		served = append(served, req.Model.Key)
		if req.Model.Key == "a/one" && primaryFails {
			return &provider.Error{StatusCode: 503, Kind: "server", Message: "overloaded", Retryable: true}
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "ok"})
	}}
	loop := newLoop(t, sess, p, chain, nil)
	if err := loop.Turn(context.Background(), "one"); err != nil {
		t.Fatalf("first turn: %v", err)
	}
	primaryFails = false
	served = nil
	if err := loop.Turn(context.Background(), "two"); err != nil {
		t.Fatalf("second turn: %v", err)
	}
	if got := strings.Join(served, ","); got != "a/one" {
		t.Fatalf("second turn served = %s, want a/one", got)
	}
}

// A provider reports its error through the stream callback, whose error wins
// over the transport's; a Retry-After past retryMaxDelay must still skip the
// same-model retry and go to the fallback.
func TestTurnLongRetryAfterFromStreamEventFallsBack(t *testing.T) {
	sess := newSession(t)
	chain := &fakeChain{models: []config.ResolvedModel{
		{Key: "a/one", Provider: "a", Model: "one", API: "openai-completions"},
		{Key: "b/two", Provider: "b", Model: "two", API: "anthropic-messages"},
	}}
	var served []string
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		served = append(served, req.Model.Key)
		if req.Model.Key == "b/two" {
			return req.Stream(agent.StreamEvent{Type: "text", Delta: "ok"})
		}
		return req.Stream(agent.StreamEvent{Type: "error", Error: "slow down", Retryable: true, ErrorKind: "rate_limit", RetryAfter: 10 * time.Minute})
	}}
	loop := newLoop(t, sess, p, chain, nil)
	if err := loop.Turn(context.Background(), "hi"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	if got := strings.Join(served, ","); got != "a/one,b/two" {
		t.Fatalf("served = %s, want a/one,b/two", got)
	}
}

// x-should-retry: false spends the model's retries: the turn goes straight to
// the fallback, or ends when there is none.
func TestTurnNoReplaySkipsRetriesAndFallsBack(t *testing.T) {
	for _, fallback := range []bool{true, false} {
		sess := newSession(t)
		chain := &fakeChain{models: []config.ResolvedModel{{Key: "a/one", Provider: "a", Model: "one", API: "openai-completions"}}}
		want := "a/one"
		if fallback {
			chain.models = append(chain.models, config.ResolvedModel{Key: "b/two", Provider: "b", Model: "two", API: "anthropic-messages"})
			want = "a/one,b/two"
		}
		var served []string
		p := &fakeProvider{run: func(_ int, req provider.Request) error {
			served = append(served, req.Model.Key)
			if req.Model.Key == "b/two" {
				return req.Stream(agent.StreamEvent{Type: "text", Delta: "ok"})
			}
			return req.Stream(agent.StreamEvent{Type: "error", Error: "overloaded", Retryable: true, ErrorKind: "server", NoReplay: true})
		}}
		err := newLoop(t, sess, p, chain, nil).Turn(context.Background(), "hi")
		if (err == nil) != fallback {
			t.Fatalf("fallback %v: turn err = %v", fallback, err)
		}
		if got := strings.Join(served, ","); got != want {
			t.Fatalf("fallback %v: served = %s, want %s", fallback, got, want)
		}
	}
}

// The error event says what the loop does next, so a front end does not guess.
func TestErrorEventCarriesTheRetry(t *testing.T) {
	sess := newSession(t)
	calls := 0
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		calls++
		if calls == 1 {
			return req.Stream(agent.StreamEvent{Type: "error", Error: "slow down", Retryable: true, ErrorKind: "rate_limit", RetryAfter: 600 * time.Millisecond})
		}
		return req.Stream(agent.StreamEvent{Type: "error", Error: "overloaded", Retryable: true, ErrorKind: "server", NoReplay: true})
	}}
	loop := newLoop(t, sess, p, nil, nil)
	var errs []agent.StreamEvent
	loop.SetOut(func(ev agent.StreamEvent) {
		if ev.Type == "error" {
			errs = append(errs, ev)
		}
	})
	if err := loop.Turn(context.Background(), "hi"); err == nil {
		t.Fatal("turn succeeded")
	}
	if len(errs) != 2 || errs[0].RetryAttempt != 1 || errs[0].RetryDelay != 600*time.Millisecond || errs[1].RetryAttempt != 0 {
		t.Fatalf("error events = %+v", errs)
	}
}

func TestRetryDelayBacksOffAndHonoursRetryAfter(t *testing.T) {
	for attempt, want := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second} {
		got := retryDelay(attempt+1, 0)
		if got > want || got < want*3/4 {
			t.Fatalf("attempt %d delay = %v, want within [%v, %v]", attempt+1, got, want*3/4, want)
		}
	}
	if got := retryDelay(1, 30*time.Second); got != 30*time.Second {
		t.Fatalf("delay with Retry-After 30s = %v, want 30s", got)
	}
}

func TestMaxRetriesZeroDisablesSameModelRetries(t *testing.T) {
	sess := newSession(t)
	p := &fakeProvider{run: func(int, provider.Request) error {
		return &provider.Error{StatusCode: 503, Kind: "server", Message: "overloaded", Retryable: true}
	}}
	loop := newLoop(t, sess, p, nil, nil)
	loop.d.Config.Retry.MaxRetries = 0

	if got := loop.MaxRetries(); got != 0 {
		t.Fatalf("MaxRetries = %d, want the configured 0", got)
	}
	if err := loop.Turn(context.Background(), "hi"); err == nil {
		t.Fatal("expected an error")
	}
	if p.calls != 1 {
		t.Fatalf("provider calls = %d, want 1", p.calls)
	}
}

func TestTurnAbortsOnCanceledContext(t *testing.T) {
	sess := newSession(t)
	p := &fakeProvider{run: func(int, provider.Request) error { return errors.New("must not be called") }}
	loop := newLoop(t, sess, p, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := loop.Turn(ctx, "hi")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if p.calls != 0 {
		t.Fatalf("provider calls = %d, want 0", p.calls)
	}
}

func TestTurnRetryDoesNotPersistPartialAttempt(t *testing.T) {
	sess := newSession(t)
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		if call == 1 {
			if err := req.Stream(agent.StreamEvent{Type: "text", Delta: "partial attempt"}); err != nil {
				return err
			}
			return &provider.Error{StatusCode: 503, Kind: "server", Message: "overloaded", Retryable: true}
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "final answer"})
	}}
	loop := newLoop(t, sess, p, nil, nil)
	if err := loop.Turn(context.Background(), "hi"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	records, err := sess.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	var texts []string
	for _, record := range records {
		if record.Message == nil || record.Message.Role != agent.RoleAssistant {
			continue
		}
		for _, part := range record.Message.Content {
			if part.Type == "text" {
				texts = append(texts, part.Text)
			}
		}
	}
	if len(texts) != 1 || texts[0] != "final answer" {
		t.Fatalf("persisted assistant text = %q", texts)
	}
}

type fakeMemory struct {
	block  string
	query  string
	budget int
	calls  int
}

func (m *fakeMemory) PromptContext(_ context.Context, query string, budget int) (string, error) {
	m.calls++
	m.query, m.budget = query, budget
	return m.block, nil
}

func TestTurnInjectsEphemeralMemoryContext(t *testing.T) {
	sess := newSession(t)
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		if len(req.Messages) < 2 || req.Messages[0].Role != agent.RoleSystem || req.Messages[0].Content[0].Text != "remembered fact" {
			t.Fatalf("first provider message = %+v", req.Messages)
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "ok"})
	}}
	mem := &fakeMemory{block: "remembered fact"}
	reg := tools.NewRegistry()
	l, err := NewLoop(Deps{
		Config:       &config.Config{Retry: config.RetryConfig{ModelFallback: true, MaxRetries: 1}},
		Model:        testModel(),
		Session:      sess,
		Tools:        reg,
		Memory:       mem,
		MemoryBudget: 64,
		NewProvider:  func(config.ResolvedModel) (provider.Provider, error) { return p, nil },
	})
	if err != nil {
		t.Fatalf("new loop: %v", err)
	}
	if err := l.Turn(context.Background(), "what did we decide?"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	if mem.calls != 1 || mem.query != "what did we decide?" || mem.budget != 64 {
		t.Fatalf("memory = %+v", mem)
	}
	records, err := sess.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	for _, record := range records {
		if record.Message != nil && record.Message.Role == agent.RoleSystem {
			t.Fatal("ephemeral memory block must not enter the transcript")
		}
	}
}

func TestTurnRecallQueryExcludesMentionedFileContents(t *testing.T) {
	sess := newSession(t)
	if err := os.WriteFile(filepath.Join(sess.Header().Cwd, "big.go"), []byte("package big // file body"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "ok"})
	}}
	mem := &fakeMemory{block: "remembered fact"}
	l, err := NewLoop(Deps{
		Model:        testModel(),
		Session:      sess,
		Tools:        tools.NewRegistry(),
		Memory:       mem,
		MemoryBudget: 64,
		NewProvider:  func(config.ResolvedModel) (provider.Provider, error) { return p, nil },
	})
	if err != nil {
		t.Fatalf("new loop: %v", err)
	}
	if err := l.Turn(context.Background(), "review @big.go"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	if mem.query != "review @big.go" {
		t.Fatalf("recall query = %q, want the raw prompt", mem.query)
	}
}

func TestSummarizeReturnsModelTextOnly(t *testing.T) {
	sess := newSession(t)
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		if !strings.Contains(req.System, "durable memory") {
			t.Fatalf("summary system = %q", req.System)
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: " prefer tabs "})
	}}
	l, err := NewLoop(Deps{
		Model:       testModel(),
		Session:     sess,
		Tools:       tools.NewRegistry(),
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) { return p, nil },
	})
	if err != nil {
		t.Fatalf("new loop: %v", err)
	}
	got, err := l.Summarize(context.Background(), "summarize")
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if got != "prefer tabs" {
		t.Fatalf("summary = %q", got)
	}
}

func TestSummarizeSendsPlainHistoryStartingAtAUserMessage(t *testing.T) {
	sess := newSession(t)
	add := func(role agent.Role, parts ...agent.ContentPart) {
		t.Helper()
		if err := sess.AppendMessage(agent.Message{Role: role, Content: parts}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	text := func(s string) agent.ContentPart { return agent.ContentPart{Type: "text", Text: s} }
	round := func(id string) {
		add(agent.RoleAssistant, text("calling"), agent.ContentPart{Type: "tool_call", ToolCall: &agent.ToolCall{ID: id, Name: "read"}})
		add(agent.RoleTool, agent.ContentPart{Type: "tool_result", ToolResult: &agent.ToolResult{ToolCallID: id, Content: "out"}})
	}
	add(agent.RoleUser, text("start"))
	for i := 0; i < 10; i++ {
		round(fmt.Sprintf("a%d", i))
	}
	add(agent.RoleUser, text("second"))
	round("b0")
	add(agent.RoleAssistant, text("done"))
	var got []agent.Message
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		got = req.Messages
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "ok"})
	}}
	l, err := NewLoop(Deps{
		Model:       testModel(),
		Session:     sess,
		Tools:       tools.NewRegistry(),
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) { return p, nil },
	})
	if err != nil {
		t.Fatalf("new loop: %v", err)
	}
	if _, err := l.Summarize(context.Background(), "summarize"); err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if len(got) == 0 || got[0].Role != agent.RoleUser || got[0].Content[0].Text != "second" {
		t.Fatalf("history must start at the user message: %+v", got)
	}
	for _, msg := range got {
		for _, part := range msg.Content {
			if part.Type == "tool_call" || part.Type == "tool_result" {
				t.Fatalf("tool part left in the summary request: %+v", msg)
			}
		}
	}
}

// lastUser returns the text of the newest user message in a request.
func lastUser(req provider.Request) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		msg := req.Messages[i]
		if msg.Role == agent.RoleUser && len(msg.Content) > 0 {
			return msg.Content[0].Text
		}
	}
	return ""
}

func TestSteerIsDeliveredAfterToolRound(t *testing.T) {
	sess := newSession(t)
	reg := tools.NewRegistry()
	if err := reg.Register(&fakeTool{result: agent.ToolResult{Content: "tool output"}}); err != nil {
		t.Fatal(err)
	}
	var l *Loop
	var second provider.Request
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		if call == 1 {
			l.Steer("use the other file")
			return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c1", Name: "probe", Arguments: "{}"}})
		}
		second = req
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "ok"})
	}}
	l = newLoop(t, sess, p, nil, reg)
	var steered []string
	l.SetOut(func(ev agent.StreamEvent) {
		if ev.Type == "steer" {
			steered = append(steered, ev.Delta)
		}
	})
	if err := l.Turn(context.Background(), "start"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	if p.calls != 2 {
		t.Fatalf("provider calls = %d, want 2", p.calls)
	}
	n := len(second.Messages)
	if n < 2 || second.Messages[n-2].Role != agent.RoleTool || lastUser(second) != "use the other file" {
		t.Fatalf("steer not after the tool result: %#v", second.Messages)
	}
	if len(steered) != 1 || steered[0] != "use the other file" {
		t.Fatalf("steer events = %q", steered)
	}
	if left := l.TakeSteers(); len(left) != 0 {
		t.Fatalf("undelivered steers: %q", left)
	}
}

// A user steer expands @-mentions; the loop's own redirect text, built from
// tool arguments and results, must not pull files into the transcript.
func TestLoopGeneratedSteerDoesNotExpandMentions(t *testing.T) {
	sess := newSession(t)
	if err := os.WriteFile(filepath.Join(sess.Header().Cwd, "a.txt"), []byte("file body"), 0o600); err != nil {
		t.Fatal(err)
	}
	var l *Loop
	var second provider.Request
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		if call == 1 {
			l.queueSteer("redirect @a.txt")
			l.Steer("user @a.txt")
		} else {
			second = req
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "ok"})
	}}
	l = newLoop(t, sess, p, nil, nil)
	if err := l.Turn(context.Background(), "start"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	var users []string
	for _, msg := range second.Messages {
		if msg.Role == agent.RoleUser {
			users = append(users, msg.Content[0].Text)
		}
	}
	if len(users) != 3 || users[1] != "redirect @a.txt" || !strings.Contains(users[2], "file body") {
		t.Fatalf("user messages = %q", users)
	}
}

func TestCancelSkipsRemainingToolCallsOfTheRound(t *testing.T) {
	sess := newSession(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := &argsTool{name: "first", result: "ok", during: cancel}
	second := &argsTool{name: "second", result: "ok"}
	reg := tools.NewRegistry()
	for _, tool := range []*argsTool{first, second} {
		if err := reg.Register(tool); err != nil {
			t.Fatal(err)
		}
	}
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		for _, call := range []agent.ToolCall{{ID: "c1", Name: "first", Arguments: "{}"}, {ID: "c2", Name: "second", Arguments: "{}"}} {
			if err := req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &call}); err != nil {
				return err
			}
		}
		return nil
	}}
	l := newLoop(t, sess, p, nil, reg)
	if err := l.Turn(ctx, "go"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(second.got) != 0 {
		t.Fatalf("the second call ran after the cancel: %v", second.got)
	}
	records, _ := sess.Snapshot()
	var results []string
	for _, record := range records {
		if record.Message != nil && record.Message.Role == agent.RoleTool {
			results = append(results, record.Message.Content[0].ToolResult.ToolCallID)
		}
	}
	if !reflect.DeepEqual(results, []string{"c1", "c2"}) {
		t.Fatalf("tool results = %v, want c1 and c2 paired", results)
	}
}

// A child agent's registry is sandboxed; its task prompt must not embed files
// from outside that root.
func TestTurnMentionsStayInsideTheRegistryRoot(t *testing.T) {
	sess := newSession(t)
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("outside body"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	reg.SetRoot(sess.Header().Cwd)
	var first provider.Request
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		first = req
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "ok"})
	}}
	l := newLoop(t, sess, p, nil, reg)
	if err := l.Turn(context.Background(), "read @"+secret); err != nil {
		t.Fatalf("turn: %v", err)
	}
	if got := lastUser(first); strings.Contains(got, "outside body") || !strings.Contains(got, "outside-root />") {
		t.Fatalf("prompt sent = %q", got)
	}
}

func TestSteerDuringFinalAnswerAddsRound(t *testing.T) {
	sess := newSession(t)
	var l *Loop
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		if call == 1 {
			l.Steer("also add tests")
			return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
		}
		if got := lastUser(req); got != "also add tests" {
			t.Errorf("round 2 last user = %q", got)
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "tests added"})
	}}
	l = newLoop(t, sess, p, nil, nil)
	if err := l.Turn(context.Background(), "start"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	if p.calls != 2 {
		t.Fatalf("provider calls = %d, want 2", p.calls)
	}
}

func TestSteerInLastRoundIsAnsweredNotPaused(t *testing.T) {
	var l *Loop
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		if call == 1 {
			l.Steer("also add tests")
			return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "tests added"})
	}}
	l = newLoop(t, newSession(t), p, nil, nil)
	l.d.Config.MaxToolRounds = 1
	if err := l.Turn(context.Background(), "start"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	if p.calls != 2 {
		t.Fatalf("provider calls = %d, want 2", p.calls)
	}
}

func TestTurnRoundLimit(t *testing.T) {
	distinct := func(stopAfter int) *fakeProvider {
		return &fakeProvider{run: func(call int, req provider.Request) error {
			if stopAfter > 0 && call > stopAfter {
				return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
			}
			args := fmt.Sprintf(`{"n":%d}`, call)
			return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: fmt.Sprintf("c%d", call), Name: "probe", Arguments: args}})
		}}
	}
	newReg := func() *tools.Registry {
		reg := tools.NewRegistry()
		if err := reg.Register(&fakeTool{result: agent.ToolResult{Content: "ok"}}); err != nil {
			t.Fatalf("register: %v", err)
		}
		return reg
	}

	t.Run("default allows more than 32 rounds", func(t *testing.T) {
		loop := newLoop(t, newSession(t), distinct(40), nil, newReg())
		if err := loop.Turn(context.Background(), "go"); err != nil {
			t.Fatalf("turn: %v", err)
		}
	})

	t.Run("configured limit pauses", func(t *testing.T) {
		p := distinct(0)
		loop := newLoop(t, newSession(t), p, nil, newReg())
		loop.d.Config.MaxToolRounds = 3
		var limit *RoundLimitError
		if err := loop.Turn(context.Background(), "go"); !errors.As(err, &limit) || limit.Rounds != 3 {
			t.Fatalf("err = %v, want 3-round limit", err)
		}
		if p.calls != 3 {
			t.Fatalf("provider calls = %d, want 3", p.calls)
		}
	})

	t.Run("identical calls get a corrective message", func(t *testing.T) {
		var redirected []int
		p := &fakeProvider{run: func(call int, req provider.Request) error {
			last := req.Messages[len(req.Messages)-1]
			if last.Role == agent.RoleUser && strings.Contains(last.Content[0].Text, `reason="tool_call_loop_detected"`) {
				redirected = append(redirected, call)
			}
			if call >= repeatRoundLimit+3 {
				return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
			}
			return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: fmt.Sprintf("c%d", call), Name: "probe", Arguments: "{}"}})
		}}
		loop := newLoop(t, newSession(t), p, nil, newReg())
		if err := loop.Turn(context.Background(), "go"); err != nil {
			t.Fatalf("turn: %v", err)
		}
		if fmt.Sprint(redirected) != fmt.Sprint([]int{repeatRoundLimit + 1, repeatRoundLimit + 2, repeatRoundLimit + 3}) {
			t.Fatalf("redirect seen by calls %v, want %d..%d", redirected, repeatRoundLimit+1, repeatRoundLimit+3)
		}
	})
}

// argsTool records the arguments each call receives.
type argsTool struct {
	name   string
	result string
	got    []string
	during func()
}

func (t *argsTool) Tool() agent.Tool {
	return agent.Tool{Name: t.name, Description: "records arguments", Schema: `{"type":"object"}`, Approval: "read"}
}
func (t *argsTool) Execute(_ context.Context, args json.RawMessage, _ *tools.Context) (agent.ToolResult, error) {
	t.got = append(t.got, string(args))
	if t.during != nil {
		t.during()
	}
	return agent.ToolResult{Content: t.result}, nil
}

func newSecretLoop(t *testing.T, mode string, p *fakeProvider, reg *tools.Registry) (*Loop, *session.Session) {
	t.Helper()
	obf, _, warnings := secrets.Load(secrets.Options{Mode: mode, AgentDir: t.TempDir(), LiteDir: t.TempDir(), Cwd: t.TempDir()})
	if len(warnings) != 0 {
		t.Fatalf("secrets warnings: %v", warnings)
	}
	sess := newSession(t)
	chain := &fakeChain{models: []config.ResolvedModel{testModel()}}
	l, err := NewLoop(Deps{
		Config:  &config.Config{Retry: config.RetryConfig{MaxRetries: 1}},
		Model:   chain.Current(),
		Session: sess,
		Tools:   reg,
		Models:  chain,
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) {
			return p, nil
		},
		Secrets: obf,
	})
	if err != nil {
		t.Fatal(err)
	}
	return l, sess
}

// requestText is every string of a request a provider could read.
func requestText(req provider.Request) string {
	var b strings.Builder
	b.WriteString(req.System + "\n")
	for _, m := range req.Messages {
		for _, part := range m.Content {
			b.WriteString(part.Text + "\n")
			if part.ToolCall != nil {
				b.WriteString(part.ToolCall.Arguments + "\n")
			}
			if part.ToolResult != nil {
				b.WriteString(part.ToolResult.Content + "\n")
			}
		}
	}
	return b.String()
}

var placeholderRe = regexp.MustCompile(`\$\$[A-Z0-9_]+:[ULCM]\$\$`)

func storedMessages(t *testing.T, sess *session.Session) []agent.Message {
	t.Helper()
	records, err := sess.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	return messages(records)
}

const awsKey = "AKIAIOSFODNN7EXAMPLE"

func TestLoopObfuscatesSecrets(t *testing.T) {
	reg := tools.NewRegistry()
	probe := &argsTool{name: "probe", result: "credentials: " + awsKey}
	task := &argsTool{name: "task", result: "child done"}
	for _, tool := range []tools.Handler{probe, task} {
		if err := reg.Register(tool); err != nil {
			t.Fatal(err)
		}
	}
	var requests []provider.Request
	var placeholder string
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		requests = append(requests, req)
		switch call {
		case 1:
			return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c1", Name: "probe", Arguments: "{}"}})
		case 2:
			placeholder = placeholderRe.FindString(requestText(req))
			return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c2", Name: "probe", Arguments: `{"key":"` + placeholder + `"}`}})
		case 3:
			return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c3", Name: "task", Arguments: `{"key":"` + placeholder + `"}`}})
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
	}}
	l, sess := newSecretLoop(t, "on", p, reg)
	var events []string
	l.SetOut(func(ev agent.StreamEvent) {
		if ev.Type == "tool_result" {
			events = append(events, ev.Delta)
		}
	})
	if err := l.Turn(context.Background(), "look at the credentials"); err != nil {
		t.Fatal(err)
	}
	for i, req := range requests {
		if strings.Contains(requestText(req), awsKey) {
			t.Errorf("request %d holds the real key:\n%s", i+1, requestText(req))
		}
	}
	if !strings.HasPrefix(placeholder, "$$AWSACCESSKEY_") || !strings.HasSuffix(placeholder, ":U$$") {
		t.Fatalf("placeholder = %q", placeholder)
	}
	if len(probe.got) != 2 || probe.got[1] != `{"key":"`+awsKey+`"}` {
		t.Fatalf("probe received %q, want the real key in its arguments", probe.got)
	}
	if len(task.got) != 1 || task.got[0] != `{"key":"`+placeholder+`"}` {
		t.Fatalf("task received %q, want the placeholder", task.got)
	}
	var results, calls []string
	for _, m := range storedMessages(t, sess) {
		for _, part := range m.Content {
			if part.ToolResult != nil {
				results = append(results, part.ToolResult.Content)
			}
			if part.ToolCall != nil {
				calls = append(calls, part.ToolCall.Arguments)
			}
		}
	}
	if len(results) == 0 || results[0] != "credentials: "+placeholder {
		t.Fatalf("stored tool results = %q", results)
	}
	if len(events) == 0 || events[0] != "credentials: "+placeholder {
		t.Fatalf("tool_result events = %q", events)
	}
	if len(calls) < 2 || calls[1] != `{"key":"`+placeholder+`"}` {
		t.Fatalf("stored tool calls = %q, want the placeholder", calls)
	}
}

func TestLoopWithoutSecretsLeavesRequestsAlone(t *testing.T) {
	reg := tools.NewRegistry()
	if err := reg.Register(&argsTool{name: "probe", result: "credentials: " + awsKey}); err != nil {
		t.Fatal(err)
	}
	var last provider.Request
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		last = req
		if call == 1 {
			return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c1", Name: "probe", Arguments: "{}"}})
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
	}}
	l := newLoop(t, newSession(t), p, nil, reg)
	if err := l.Turn(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if text := requestText(last); !strings.Contains(text, "credentials: "+awsKey) || strings.Contains(text, "$$") {
		t.Fatalf("request changed without secrets:\n%s", text)
	}
}

func TestLoopAutoProtectsPrompt(t *testing.T) {
	const otherKey = "AKIAI44QH8DHBEXAMPLE"
	const steerKey = "AKIAZZZZZZZZZZZZZZZZ"
	reg := tools.NewRegistry()
	var l *Loop
	probe := &argsTool{name: "probe", result: "same " + awsKey + " other " + otherKey, during: func() { l.Steer("rotate " + steerKey) }}
	if err := reg.Register(probe); err != nil {
		t.Fatal(err)
	}
	var requests []provider.Request
	var placeholder string
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		requests = append(requests, req)
		if call == 1 {
			placeholder = placeholderRe.FindString(requestText(req))
			return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c1", Name: "probe", Arguments: `{"key":"` + placeholder + `"}`}})
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
	}}
	var sess *session.Session
	l, sess = newSecretLoop(t, "auto", p, reg)
	var steered []string
	l.SetOut(func(ev agent.StreamEvent) {
		if ev.Type == "steer" {
			steered = append(steered, ev.Delta)
		}
	})
	if err := l.Turn(context.Background(), "deploy with "+awsKey); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(placeholder, "$$SECRET1_") || !strings.HasSuffix(placeholder, ":U$$") {
		t.Fatalf("placeholder = %q", placeholder)
	}
	stored := storedMessages(t, sess)
	if got := stored[0].Content[0].Text; got != "deploy with "+placeholder {
		t.Fatalf("stored user message = %q", got)
	}
	for i, req := range requests {
		text := requestText(req)
		if strings.Contains(text, awsKey) || strings.Contains(text, steerKey) {
			t.Errorf("request %d holds a prompt secret:\n%s", i+1, text)
		}
	}
	if len(probe.got) != 1 || probe.got[0] != `{"key":"`+awsKey+`"}` {
		t.Fatalf("tool received %q, want the real key", probe.got)
	}
	var result string
	for _, m := range stored {
		for _, part := range m.Content {
			if part.ToolResult != nil {
				result = part.ToolResult.Content
			}
		}
	}
	if result != "same "+placeholder+" other "+otherKey {
		t.Fatalf("stored tool result = %q", result)
	}
	if text := requestText(requests[1]); !strings.Contains(text, otherKey) || !strings.Contains(text, "rotate $$SECRET2_") {
		t.Fatalf("round 2 request:\n%s", text)
	}
	if len(steered) != 1 || steered[0] != "rotate "+steerKey {
		t.Fatalf("steer events = %q (the event keeps the typed text)", steered)
	}
}

func TestLoopRedirectIsNotScanned(t *testing.T) {
	p := &fakeProvider{run: func(int, provider.Request) error { return nil }}
	for text, queue := range map[string]func(*Loop){
		"redirect " + awsKey:  func(l *Loop) { l.queueSteer("redirect " + awsKey) },
		"redirect $$SECRET1_": func(l *Loop) { l.Steer("redirect " + awsKey) },
	} {
		l, sess := newSecretLoop(t, "auto", p, tools.NewRegistry())
		queue(l)
		if _, _, err := l.deliverSteers(nil); err != nil {
			t.Fatal(err)
		}
		if got := storedMessages(t, sess)[0].Content[0].Text; !strings.HasPrefix(got, text) {
			t.Errorf("stored %q, want prefix %q", got, text)
		}
	}
}

// perfStore opens a store whose agent.db has the model_perf table.
func perfStore(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	paths := store.Paths{Agent: filepath.Join(dir, "agent.db"), History: filepath.Join(dir, "history.db")}
	for path, ddl := range map[string]string{
		paths.Agent: `CREATE TABLE schema_version (version INTEGER PRIMARY KEY); INSERT INTO schema_version VALUES (6);
			CREATE TABLE model_usage (model_key TEXT PRIMARY KEY, last_used_at INTEGER NOT NULL DEFAULT 0);
			CREATE TABLE model_perf (model_key TEXT PRIMARY KEY, samples REAL NOT NULL DEFAULT 0, output_tokens REAL NOT NULL DEFAULT 0,
				gen_ms REAL NOT NULL DEFAULT 0, ttft_samples REAL NOT NULL DEFAULT 0, ttft_ms REAL NOT NULL DEFAULT 0,
				updated_at INTEGER NOT NULL DEFAULT 0);`,
		paths.History: `CREATE TABLE history (id INTEGER PRIMARY KEY, prompt TEXT); PRAGMA user_version = 1;`,
	} {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatalf("open %s: %v", path, err)
		}
		if _, err := db.Exec(ddl); err != nil {
			t.Fatalf("create %s: %v", path, err)
		}
		db.Close()
	}
	st, err := store.Open(paths)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestTurnRecordsModelPerf(t *testing.T) {
	st := perfStore(t)

	sess := newSession(t)
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		time.Sleep(40 * time.Millisecond)
		if err := req.Stream(agent.StreamEvent{Type: "text", Delta: "hello"}); err != nil {
			return err
		}
		time.Sleep(40 * time.Millisecond)
		return req.Stream(agent.StreamEvent{Type: "usage", Usage: &agent.Usage{InputTokens: 10, OutputTokens: 50}})
	}}
	chain := &fakeChain{models: []config.ResolvedModel{testModel()}}
	l, err := NewLoop(Deps{
		Config: &config.Config{}, Model: chain.Current(), Session: sess, Tools: tools.NewRegistry(), Models: chain, Store: st,
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) { return p, nil },
	})
	if err != nil {
		t.Fatalf("new loop: %v", err)
	}
	if err := l.Turn(context.Background(), "hi"); err != nil {
		t.Fatalf("turn: %v", err)
	}

	perf, err := st.ModelPerf(context.Background())
	if err != nil {
		t.Fatalf("ModelPerf: %v", err)
	}
	got, ok := perf["acme/test"]
	if !ok || got.Samples != 1 {
		t.Fatalf("model_perf = %+v, want one sample for acme/test", perf)
	}
	// 50 tokens over at least 80 ms is at most 625 t/s; the first delta came after 40 ms.
	if got.TPS <= 0 || got.TPS > 625 || got.TTFTMs < 35 || got.TTFTMs > 1000 {
		t.Fatalf("model_perf = %+v, want tps in (0, 625] and ttft near 40 ms", got)
	}
}

func TestToolOnlyRoundRecordsNoTTFT(t *testing.T) {
	st := perfStore(t)
	sess := newSession(t)
	reg := tools.NewRegistry()
	if err := reg.Register(&fakeTool{result: agent.ToolResult{Content: "ok"}}); err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		time.Sleep(20 * time.Millisecond)
		if call == 1 {
			// Providers emit a tool call only once it is fully assembled, so it
			// marks the end of the stream, not the first token.
			if err := req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c1", Name: "probe", Arguments: "{}"}}); err != nil {
				return err
			}
			return req.Stream(agent.StreamEvent{Type: "usage", Usage: &agent.Usage{OutputTokens: 30}})
		}
		if err := req.Stream(agent.StreamEvent{Type: "text", Delta: "done"}); err != nil {
			return err
		}
		return req.Stream(agent.StreamEvent{Type: "usage", Usage: &agent.Usage{OutputTokens: 5}})
	}}
	chain := &fakeChain{models: []config.ResolvedModel{testModel()}}
	l, err := NewLoop(Deps{
		Config: &config.Config{}, Model: chain.Current(), Session: sess, Tools: reg, Models: chain, Store: st,
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) { return p, nil },
	})
	if err != nil {
		t.Fatalf("new loop: %v", err)
	}
	if err := l.Turn(context.Background(), "use a tool"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	var samples, ttftSamples float64
	if err := st.Agent().QueryRow("SELECT samples, ttft_samples FROM model_perf WHERE model_key = 'acme/test'").Scan(&samples, &ttftSamples); err != nil {
		t.Fatalf("model_perf row: %v", err)
	}
	// Both rounds measure throughput; only the text round has a first token.
	if samples != 2 || ttftSamples != 1 {
		t.Fatalf("samples = %v, ttft_samples = %v, want 2 and 1", samples, ttftSamples)
	}
}

type idTool struct {
	got     string
	updates bool // report one chunk and one snapshot
}

func (t *idTool) Tool() agent.Tool {
	return agent.Tool{Name: "probe", Description: "test tool", Schema: `{"type":"object","properties":{},"additionalProperties":false}`, Approval: "read"}
}
func (t *idTool) Execute(_ context.Context, _ json.RawMessage, tc *tools.Context) (agent.ToolResult, error) {
	t.got = tc.ToolCallID
	if t.updates {
		tc.Progress("chunk")
		tc.Snapshot("whole")
	}
	return agent.ToolResult{Content: "ok"}, nil
}

func TestToolReceivesItsCallID(t *testing.T) {
	probe := &idTool{}
	reg := tools.NewRegistry()
	if err := reg.Register(probe); err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		if call == 1 {
			return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c1", Name: "probe", Arguments: "{}"}})
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
	}}
	if err := newLoop(t, newSession(t), p, nil, reg).Turn(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if probe.got != "c1" {
		t.Fatalf("ToolCallID = %q, want c1", probe.got)
	}
}

func TestSnapshotUpdatesReplaceAndProgressAppends(t *testing.T) {
	reg := tools.NewRegistry()
	if err := reg.Register(&idTool{updates: true}); err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		if call == 1 {
			return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c1", Name: "probe", Arguments: "{}"}})
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
	}}
	l := newLoop(t, newSession(t), p, nil, reg)
	var got []string
	l.SetOut(func(ev agent.StreamEvent) {
		if ev.Type == "tool_update" {
			got = append(got, fmt.Sprintf("%s:%v", ev.Delta, ev.Replace))
		}
	})
	if err := l.Turn(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"chunk:false", "whole:true"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tool_update events = %v, want %v", got, want)
	}
}

// A key the provider refuses as unauthorized is reported and the request is
// retried with the next key, each key once, as omp rotates stored credentials.
// The real OpenAI transport talks to a local server, so the 401 reaches the
// loop the way a provider reports it: as a stream error event.
func TestTurnRetriesWithNextKeyAfterAuthFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		good    string
		wantErr bool
		want    []string
	}{
		{"third key works", "k3", false, []string{"k1", "k2", "k3"}},
		{"no key works", "", true, []string{"k1", "k2", "k3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				sent = append(sent, key)
				if key != tc.good {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"error":{"message":"Invalid 'Authorization' header or token"}}`))
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
			}))
			defer srv.Close()
			model := testModel()
			model.BaseURL = srv.URL
			rejected := map[string]bool{}
			keys := []string{"k1", "k2", "k3"}
			l, err := NewLoop(Deps{
				Config:  &config.Config{},
				Model:   model,
				Session: newSession(t),
				Tools:   tools.NewRegistry(),
				KeyFor: func(context.Context, string) (string, error) {
					for _, k := range keys {
						if !rejected[k] {
							return k, nil
						}
					}
					return keys[0], nil
				},
				KeyRejected: func(_, key string) { rejected[key] = true },
			})
			if err != nil {
				t.Fatal(err)
			}
			err = l.Turn(context.Background(), "hi")
			if (err != nil) != tc.wantErr {
				t.Fatalf("turn error = %v, want error %t", err, tc.wantErr)
			}
			if strings.Join(sent, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("keys sent = %v, want %v", sent, tc.want)
			}
		})
	}
}

func TestTurnKeepsThinkingSignature(t *testing.T) {
	sess := newSession(t)
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		if err := req.Stream(agent.StreamEvent{Type: "thinking", Delta: "plan"}); err != nil {
			return err
		}
		if err := req.Stream(agent.StreamEvent{Type: "signature", Delta: "sig-abc"}); err != nil {
			return err
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "hello"})
	}}
	loop := newLoop(t, sess, p, nil, nil)
	if err := loop.Turn(context.Background(), "hi"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	records, _ := sess.Snapshot()
	for _, record := range records {
		if record.Message != nil && record.Message.Role == agent.RoleAssistant {
			part := record.Message.Content[0]
			if part.Type != "thinking" || part.Text != "plan" || part.Signature != "sig-abc" {
				t.Fatalf("thinking part = %+v", part)
			}
			return
		}
	}
	t.Fatal("no assistant message recorded")
}

func TestTurnKeepsRedactedThinking(t *testing.T) {
	sess := newSession(t)
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		for _, data := range []string{"opaque-1", "opaque-2"} {
			if err := req.Stream(agent.StreamEvent{Type: "redacted_thinking", Delta: data}); err != nil {
				return err
			}
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "hello"})
	}}
	loop := newLoop(t, sess, p, nil, nil)
	if err := loop.Turn(context.Background(), "hi"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	records, _ := sess.Snapshot()
	for _, record := range records {
		if record.Message != nil && record.Message.Role == agent.RoleAssistant {
			var got []string
			for _, part := range record.Message.Content {
				got = append(got, part.Type+":"+part.Data)
			}
			if want := "redacted_thinking:opaque-1,redacted_thinking:opaque-2,text:"; strings.Join(got, ",") != want {
				t.Fatalf("parts = %v, want %s", got, want)
			}
			return
		}
	}
	t.Fatal("no assistant message recorded")
}

func TestTurnKeepsRedactedThinkingInArrivalOrder(t *testing.T) {
	cases := []struct {
		name   string
		events []agent.StreamEvent
		want   string
	}{
		{"redacted after signature", []agent.StreamEvent{
			{Type: "thinking", Delta: "plan"}, {Type: "signature", Delta: "sig"}, {Type: "redacted_thinking", Delta: "opaque"},
		}, "thinking:plan,redacted_thinking:opaque,text:hello"},
		{"redacted before thinking", []agent.StreamEvent{
			{Type: "redacted_thinking", Delta: "opaque"}, {Type: "thinking", Delta: "plan"}, {Type: "signature", Delta: "sig"},
		}, "redacted_thinking:opaque,thinking:plan,text:hello"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := newSession(t)
			p := &fakeProvider{run: func(_ int, req provider.Request) error {
				for _, ev := range tc.events {
					if err := req.Stream(ev); err != nil {
						return err
					}
				}
				return req.Stream(agent.StreamEvent{Type: "text", Delta: "hello"})
			}}
			loop := newLoop(t, sess, p, nil, nil)
			if err := loop.Turn(context.Background(), "hi"); err != nil {
				t.Fatalf("turn: %v", err)
			}
			records, _ := sess.Snapshot()
			for _, record := range records {
				if record.Message != nil && record.Message.Role == agent.RoleAssistant {
					var got []string
					for _, part := range record.Message.Content {
						data := part.Text
						if part.Type == "redacted_thinking" {
							data = part.Data
						}
						got = append(got, part.Type+":"+data)
					}
					if strings.Join(got, ",") != tc.want {
						t.Fatalf("parts = %v, want %s", got, tc.want)
					}
					return
				}
			}
			t.Fatal("no assistant message recorded")
		})
	}
}

// Each signed block keeps its own text, signature and place: a signature covers
// only the block it closed.
func TestTurnKeepsEachSignedThinkingBlock(t *testing.T) {
	sess := newSession(t)
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		for _, ev := range []agent.StreamEvent{
			{Type: "thinking", Delta: "first "}, {Type: "thinking", Delta: "plan"}, {Type: "signature", Delta: "sig-a"},
			{Type: "text", Delta: "be"}, {Type: "text", Delta: "tween"},
			{Type: "thinking", Delta: "second"}, {Type: "signature", Delta: "sig-b"},
			{Type: "signature", Delta: "sig-empty"},
		} {
			if err := req.Stream(ev); err != nil {
				return err
			}
		}
		return nil
	}}
	loop := newLoop(t, sess, p, nil, nil)
	if err := loop.Turn(context.Background(), "hi"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	var got []string
	for _, msg := range storedMessages(t, sess) {
		if msg.Role == agent.RoleAssistant {
			for _, part := range msg.Content {
				got = append(got, part.Type+":"+part.Text+":"+part.Signature)
			}
		}
	}
	want := "thinking:first plan:sig-a,text:between:,thinking:second:sig-b,thinking::sig-empty"
	if strings.Join(got, ",") != want {
		t.Fatalf("parts = %v, want %s", got, want)
	}
}

// Reasoning state records the model that made it, so it is not replayed to
// another one.
func TestTurnRecordsTheOriginOfReasoning(t *testing.T) {
	sess := newSession(t)
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		for _, ev := range []agent.StreamEvent{
			{Type: "redacted_thinking", Delta: "opaque"}, {Type: "thinking", Delta: "plan"}, {Type: "text", Delta: "hello"},
		} {
			if err := req.Stream(ev); err != nil {
				return err
			}
		}
		return nil
	}}
	loop := newLoop(t, sess, p, nil, nil)
	if err := loop.Turn(context.Background(), "hi"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	var got []string
	for _, msg := range storedMessages(t, sess) {
		if msg.Role == agent.RoleAssistant {
			for _, part := range msg.Content {
				got = append(got, part.Type+":"+part.Provider+"/"+part.Model)
			}
		}
	}
	if want := "redacted_thinking:acme/test,thinking:acme/test,text:/"; strings.Join(got, ",") != want {
		t.Fatalf("parts = %v, want %s", got, want)
	}
}

func TestTurnKeepsReasoningItems(t *testing.T) {
	sess := newSession(t)
	items := `[{"id":"rs_1","type":"reasoning","encrypted_content":"ENC","summary":[]}]`
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		if err := req.Stream(agent.StreamEvent{Type: "text", Delta: "hello"}); err != nil {
			return err
		}
		return req.Stream(agent.StreamEvent{Type: "reasoning", Delta: items})
	}}
	loop := newLoop(t, sess, p, nil, nil)
	if err := loop.Turn(context.Background(), "hi"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	records, _ := sess.Snapshot()
	for _, record := range records {
		if record.Message != nil && record.Message.Role == agent.RoleAssistant {
			part := record.Message.Content[0]
			if part.Type != "thinking" || part.Text != "" || string(part.Reasoning) != items {
				t.Fatalf("thinking part = %+v", part)
			}
			return
		}
	}
	t.Fatal("no assistant message recorded")
}

// A response cut at the output token limit leaves its last call without whole
// arguments: the model is told so instead of getting a JSON error, and the
// calls that did arrive whole still run.
func TestTurnReportsCutOffToolCall(t *testing.T) {
	sess := newSession(t)
	reg := tools.NewRegistry()
	probe := &argsTool{name: "probe", result: "ran"}
	if err := reg.Register(probe); err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		if call > 1 {
			return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
		}
		for _, ev := range []agent.StreamEvent{
			{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "whole", Name: "probe", Arguments: `{}`}},
			{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "half", Name: "probe", Arguments: `{"a":"b`}},
			{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "none", Name: "probe"}},
			{Type: "done", StopReason: "length"},
		} {
			if err := req.Stream(ev); err != nil {
				return err
			}
		}
		return nil
	}}
	loop := newLoop(t, sess, p, nil, reg)
	if err := loop.Turn(context.Background(), "hi"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	var got []string
	for _, msg := range storedMessages(t, sess) {
		if msg.Role == agent.RoleTool {
			result := msg.Content[0].ToolResult
			content := result.Content
			if content == cutOffResult {
				content = "cut off"
			}
			got = append(got, fmt.Sprintf("%s:%s:%t", result.ToolCallID, content, result.IsError))
		}
	}
	if want := "whole:ran:false,half:cut off:true,none:cut off:true"; strings.Join(got, ",") != want {
		t.Fatalf("results = %v, want %s", got, want)
	}
}

// The user saw the text that streamed before a cancel, so the model and a
// resumed session keep it, with the reasoning that was signed in full.
func TestTurnKeepsTextStreamedBeforeCancel(t *testing.T) {
	sess := newSession(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		for _, ev := range []agent.StreamEvent{
			{Type: "thinking", Delta: "signed"}, {Type: "signature", Delta: "sig"},
			{Type: "text", Delta: "step one, "}, {Type: "text", Delta: "step"},
			{Type: "thinking", Delta: "half a tho"},
		} {
			if err := req.Stream(ev); err != nil {
				return err
			}
		}
		cancel()
		return ctx.Err()
	}}
	loop := newLoop(t, sess, p, nil, nil)
	if err := loop.Turn(ctx, "hi"); !errors.Is(err, context.Canceled) {
		t.Fatalf("turn: %v", err)
	}
	records, err := sess.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, rec := range records {
		if rec.Message != nil && rec.Message.Role == agent.RoleAssistant {
			for _, part := range rec.Message.Content {
				got = append(got, part.Type+":"+part.Text)
			}
		}
		if rec.Event != nil {
			got = append(got, rec.Event.Type+":"+rec.Event.Error)
		}
	}
	if want := "thinking:signed,text:step one, step,error:aborted"; strings.Join(got, ",") != want {
		t.Fatalf("records = %q, want %q", strings.Join(got, ","), want)
	}
}

// Whitespace alone is no answer: a provider refuses a message of it.
func TestTurnDropsBlankTextStreamedBeforeCancel(t *testing.T) {
	sess := newSession(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &fakeProvider{run: func(_ int, req provider.Request) error {
		if err := req.Stream(agent.StreamEvent{Type: "text", Delta: "\n\n"}); err != nil {
			return err
		}
		cancel()
		return ctx.Err()
	}}
	if err := newLoop(t, sess, p, nil, nil).Turn(ctx, "hi"); !errors.Is(err, context.Canceled) {
		t.Fatalf("turn: %v", err)
	}
	for _, m := range storedMessages(t, sess) {
		if m.Role == agent.RoleAssistant {
			t.Fatalf("stored %+v", m)
		}
	}
}

// An image a tool read is stored as an image part behind its result, a shape
// older transcript readers already know.
func TestTurnStoresToolImage(t *testing.T) {
	sess := newSession(t)
	reg := tools.NewRegistry()
	picture := agent.ContentPart{Type: "image", MediaType: "image/png", Data: "BBBB"}
	if err := reg.Register(&fakeTool{result: agent.ToolResult{Content: "[image a.png]", Image: &picture}}); err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		if call > 1 {
			return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
		}
		return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c1", Name: "probe", Arguments: "{}"}})
	}}
	loop := newLoop(t, sess, p, nil, reg)
	if err := loop.Turn(context.Background(), "hi"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	for _, msg := range storedMessages(t, sess) {
		if msg.Role == agent.RoleTool {
			if len(msg.Content) != 2 || !reflect.DeepEqual(msg.Content[1], picture) {
				t.Fatalf("tool message = %+v", msg.Content)
			}
			return
		}
	}
	t.Fatal("no tool message recorded")
}

// A model picked while the current one is failing serves the next attempt,
// whether that is a retry or what would have been a fallback.
func TestTurnUsesModelPickedDuringRetries(t *testing.T) {
	picked := testModel()
	picked.Key, picked.Model = "acme/picked", "picked"
	for name, pickOn := range map[string]int{"before a retry": 1, "after the last retry": 2} {
		t.Run(name, func(t *testing.T) {
			sess := newSession(t)
			var served []string
			var loop *Loop
			p := &fakeProvider{run: func(call int, req provider.Request) error {
				served = append(served, req.Model.Key)
				if call == pickOn {
					loop.SetModels(&fakeChain{models: []config.ResolvedModel{picked}})
				}
				if req.Model.Key != picked.Key {
					return &provider.Error{StatusCode: 503, Kind: "server", Message: "overloaded", Retryable: true}
				}
				return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
			}}
			loop = newLoop(t, sess, p, nil, nil)
			if err := loop.Turn(context.Background(), "hi"); err != nil {
				t.Fatalf("turn: %v", err)
			}
			want := append(slices.Repeat([]string{testModel().Key}, pickOn), picked.Key)
			if !slices.Equal(served, want) {
				t.Fatalf("served = %v, want %v", served, want)
			}
		})
	}
}

// A tool can redact a text it cuts itself, before the loop sees the result.
func TestToolsGetTheRedactor(t *testing.T) {
	const key = "sk-ant-api03-aB3dE6gHaB3dE6gHaB3dE6gHaB3dE6gHaB3dE6gH"
	probe := &redactTool{text: "key " + key}
	reg := tools.NewRegistry()
	if err := reg.Register(probe); err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{run: func(call int, req provider.Request) error {
		if call == 1 {
			return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c1", Name: "probe", Arguments: "{}"}})
		}
		return req.Stream(agent.StreamEvent{Type: "text", Delta: "ok"})
	}}
	l, _ := newSecretLoop(t, "on", p, reg)
	if err := l.Turn(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if probe.got == "" || strings.Contains(probe.got, key) {
		t.Fatalf("redacted = %q", probe.got)
	}
}

type redactTool struct{ text, got string }

func (r *redactTool) Tool() agent.Tool {
	return agent.Tool{Name: "probe", Description: "redacts", Schema: `{"type":"object"}`, Approval: "read"}
}

func (r *redactTool) Execute(_ context.Context, _ json.RawMessage, tc *tools.Context) (agent.ToolResult, error) {
	if tc.Redact != nil {
		r.got = tc.Redact(r.text)
	}
	return agent.ToolResult{Content: "done"}, nil
}
