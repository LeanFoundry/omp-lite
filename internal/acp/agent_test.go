package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"omp-lite/internal/loop"
	"omp-lite/internal/ompwire"
	"omp-lite/internal/provider"
	"omp-lite/internal/tools"
)

type fakeSession struct {
	id, cwd  string
	model    string
	run      func(ctx context.Context, prompt string, emit func(ompwire.Event)) error
	history  []ompwire.Message
	approver tools.Prompter

	mu     sync.Mutex
	closed bool
	prompt string
	mcp    []MCPServer
}

func (s *fakeSession) ID() string  { return s.id }
func (s *fakeSession) Cwd() string { return s.cwd }
func (s *fakeSession) Run(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
	s.mu.Lock()
	s.prompt = prompt
	s.mu.Unlock()
	if s.run == nil {
		return nil
	}
	return s.run(ctx, prompt, emit)
}
func (s *fakeSession) History() ([]ompwire.Message, error) { return s.history, nil }
func (s *fakeSession) Model() string                       { return s.model }
func (s *fakeSession) Models() []Model {
	return []Model{{ID: "acme/fast", Name: "Fast"}, {ID: "acme/slow", Name: "Slow"}}
}
func (s *fakeSession) SetModel(id string) error {
	if id != "acme/fast" && id != "acme/slow" {
		return fmt.Errorf("model %q is not available", id)
	}
	s.model = id
	return nil
}
func (s *fakeSession) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}
func (s *fakeSession) SetMCPServers(servers []MCPServer) {
	s.mu.Lock()
	s.mcp = servers
	s.mu.Unlock()
}
func (s *fakeSession) mcpServers() []MCPServer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mcp
}
func (s *fakeSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

type fakeFactory struct {
	mu       sync.Mutex
	sessions map[string]*fakeSession
	order    []*fakeSession
	run      func(ctx context.Context, prompt string, emit func(ompwire.Event)) error
	history  []ompwire.Message
	listing  []SessionInfo
	opens    atomic.Int32 // Open calls
	// inOpen, when set, runs inside Open before it answers.
	inOpen func()
	// storedCwd, when set, is the directory of the stored session.
	storedCwd string
}

func (f *fakeFactory) New(cwd string, approver tools.Prompter) (Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessions == nil {
		f.sessions = map[string]*fakeSession{}
	}
	s := &fakeSession{id: fmt.Sprintf("s%d", len(f.sessions)+1), cwd: cwd, model: "acme/fast", run: f.run, approver: approver}
	f.sessions[s.id] = s
	f.order = append(f.order, s)
	return s, nil
}

func (f *fakeFactory) Open(id, cwd string, approver tools.Prompter) (Session, error) {
	f.opens.Add(1)
	if f.inOpen != nil {
		f.inOpen()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if id == "sto" { // an id prefix, as the real factory accepts
		id = "stored"
	}
	if id != "stored" {
		return nil, errors.New("session " + id + " not found")
	}
	if f.storedCwd != "" {
		cwd = f.storedCwd
	}
	s := &fakeSession{id: id, cwd: cwd, model: "acme/slow", run: f.run, history: f.history, approver: approver}
	f.order = append(f.order, s)
	return s, nil
}

func (f *fakeFactory) List() ([]SessionInfo, error) { return f.listing, nil }

func (f *fakeFactory) last() *fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.order[len(f.order)-1]
}

// harness is an ACP client wired to an agent over pipes. The client is a Conn
// too, so the exchange covers both directions of the transport.
type harness struct {
	t       *testing.T
	client  *Conn
	factory *fakeFactory
	updates chan json.RawMessage
	exit    chan int
	closeIn func()

	mu      sync.Mutex
	onAsk   func(params json.RawMessage) (any, error)
	notes   []string // notification methods the agent sent besides updates
	scrubFn func(string) string
}

func startAgent(t *testing.T, f *fakeFactory) *harness {
	t.Helper()
	c2aR, c2aW := io.Pipe()
	a2cR, a2cW := io.Pipe()
	h := &harness{t: t, factory: f, updates: make(chan json.RawMessage, 256), exit: make(chan int, 1)}
	h.client = NewConn(a2cR, c2aW)
	go func() {
		h.exit <- Serve(context.Background(), c2aR, a2cW, Options{
			Factory: f, Version: "9.9.9",
			Scrub:     func(s string) string { return strings.ReplaceAll(s, "SECRET", "[hidden]") },
			ScrubJSON: func(s string) string { return strings.ReplaceAll(s, "SECRET", "[hidden]") },
		})
		a2cW.Close()
	}()
	go h.client.Serve(context.Background(), func(ctx context.Context, method string, params json.RawMessage, notification bool) (any, error) {
		switch method {
		case "session/update":
			h.updates <- params
			return nil, nil
		case "session/request_permission":
			h.mu.Lock()
			ask := h.onAsk
			h.mu.Unlock()
			if ask == nil {
				return nil, errors.New("no permission handler")
			}
			return ask(params)
		}
		h.mu.Lock()
		h.notes = append(h.notes, method)
		h.mu.Unlock()
		return nil, nil
	})
	h.closeIn = func() { c2aW.Close() }
	t.Cleanup(func() { c2aW.Close(); a2cR.Close() })
	return h
}

func (h *harness) call(method string, params any) (map[string]any, error) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw, err := h.client.Call(ctx, method, params)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		h.t.Fatalf("%s result %s: %v", method, raw, err)
	}
	return out, nil
}

// callResult is the outcome of a request sent with send.
type callResult struct {
	result map[string]any
	err    error
}

// send writes a request and returns at once, so a test fixes the order in which
// the agent receives requests; the answer arrives on the channel.
func (h *harness) send(method string, params any) <-chan callResult {
	h.t.Helper()
	c := h.client
	ch := make(chan reply, 1)
	c.mu.Lock()
	id := c.nextID
	c.nextID++
	c.pending[id] = ch
	c.mu.Unlock()
	err := c.write(struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{"2.0", id, method, params})
	if err != nil {
		h.t.Fatal(err)
	}
	out := make(chan callResult, 1)
	go func() {
		r := <-ch
		var a callResult
		if r.err != nil {
			a.err = r.err
		} else {
			json.Unmarshal(r.result, &a.result)
		}
		out <- a
	}()
	return out
}

func (h *harness) sendPrompt(id, text string) <-chan callResult {
	h.t.Helper()
	return h.send("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]any{"type": "text", "text": text}}})
}

// stopReason waits for a prompt's answer and returns its stop reason.
func (h *harness) stopReason(ch <-chan callResult) string {
	h.t.Helper()
	select {
	case a := <-ch:
		if a.err != nil {
			h.t.Fatalf("prompt: %v", a.err)
		}
		reason, _ := a.result["stopReason"].(string)
		return reason
	case <-time.After(10 * time.Second):
		h.t.Fatal("timed out waiting for a prompt's answer")
		return ""
	}
}

func (h *harness) mustCall(method string, params any) map[string]any {
	h.t.Helper()
	out, err := h.call(method, params)
	if err != nil {
		h.t.Fatalf("%s: %v", method, err)
	}
	return out
}

func (h *harness) newSession() string {
	h.t.Helper()
	return h.mustCall("session/new", map[string]any{"cwd": "/work", "mcpServers": []any{}})["sessionId"].(string)
}

// update waits for the next session/update and returns its update body.
func (h *harness) update() map[string]any {
	h.t.Helper()
	select {
	case raw := <-h.updates:
		var p struct {
			SessionID string         `json:"sessionId"`
			Update    map[string]any `json:"update"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			h.t.Fatal(err)
		}
		return p.Update
	case <-time.After(5 * time.Second):
		h.t.Fatal("no session/update within 5s")
		return nil
	}
}

func rpcCode(err error) int {
	var e *RequestError
	if errors.As(err, &e) {
		return e.Code
	}
	return 0
}

func rpcErr(t *testing.T, err error) *RequestError {
	t.Helper()
	var e *RequestError
	if !errors.As(err, &e) {
		t.Fatalf("error %v is not a RequestError", err)
	}
	return e
}

func details(e *RequestError) string {
	m, _ := e.Data.(map[string]any)
	s, _ := m["details"].(string)
	return s
}

// TestInitializeConformance ports acp-initialize-conformance.test.ts, adjusted
// for what omp-lite does not offer: no fork, no MCP transports, no images, no
// terminal setup, no _meta.
func TestInitializeConformance(t *testing.T) {
	h := startAgent(t, &fakeFactory{})
	got := h.mustCall("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	raw, _ := json.Marshal(got)
	want := `{"agentCapabilities":{"loadSession":true,"mcpCapabilities":{"http":false,"sse":false},"promptCapabilities":{"embeddedContext":true,"image":false},"sessionCapabilities":{"close":{},"list":{},"resume":{}}},` +
		`"agentInfo":{"name":"omp-lite","title":"omp-lite","version":"9.9.9"},` +
		`"authMethods":[{"description":"Authenticate via the provider keys/OAuth state already configured under ~/.omp.","id":"agent","name":"Use existing local credentials"}],"protocolVersion":1}`
	if string(raw) != want {
		t.Fatalf("initialize =\n%s\nwant\n%s", raw, want)
	}
	// a client that offers terminal auth gets no terminal method: omp-lite has no setup TUI to launch
	got = h.mustCall("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{"auth": map[string]any{"terminal": true}}})
	if methods := got["authMethods"].([]any); len(methods) != 1 {
		t.Fatalf("authMethods = %v", methods)
	}
}

func TestAuthenticate(t *testing.T) {
	h := startAgent(t, &fakeFactory{})
	h.mustCall("authenticate", map[string]any{"methodId": "agent"})
	_, err := h.call("authenticate", map[string]any{"methodId": "magic"})
	if e := rpcErr(t, err); e.Code != -32603 || details(e) != "Unknown ACP auth method: magic" {
		t.Fatalf("error = %+v", e)
	}
}

func TestNewSession(t *testing.T) {
	f := &fakeFactory{}
	h := startAgent(t, f)
	_, err := h.call("session/new", map[string]any{"cwd": "rel/dir"})
	if e := rpcErr(t, err); e.Code != -32603 || details(e) != "ACP cwd must be absolute: rel/dir" {
		t.Fatalf("relative cwd error = %+v", e)
	}
	got := h.mustCall("session/new", map[string]any{"cwd": "/work"})
	raw, _ := json.Marshal(got)
	want := `{"configOptions":[` +
		`{"category":"mode","currentValue":"default","id":"mode","name":"Mode","options":[{"description":"Standard ACP headless mode","name":"Default","value":"default"}],"type":"select"},` +
		`{"category":"model","currentValue":"acme/fast","id":"model","name":"Model","options":[{"description":"acme/fast","name":"Fast","value":"acme/fast"},{"description":"acme/slow","name":"Slow","value":"acme/slow"}],"type":"select"}],` +
		`"modes":{"availableModes":[{"description":"Standard ACP headless mode","id":"default","name":"Default"}],"currentModeId":"default"},"sessionId":"s1"}`
	if string(raw) != want {
		t.Fatalf("session/new =\n%s\nwant\n%s", raw, want)
	}
	if f.last().cwd != "/work" {
		t.Fatalf("session cwd = %q", f.last().cwd)
	}
}

func textDelta(text string) ompwire.Event {
	return ompwire.Event{"type": "message_update", "assistantMessageEvent": ompwire.Event{"type": "text_delta", "delta": text}}
}

func TestPromptStreamsUpdatesThenEndsTheTurn(t *testing.T) {
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		emit(ompwire.Event{"type": "agent_start"})
		emit(textDelta("hello "))
		emit(textDelta("the SECRET world"))
		return nil
	}}
	h := startAgent(t, f)
	id := h.newSession()
	got := h.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{
		map[string]any{"type": "text", "text": "hi"},
		map[string]any{"type": "resource_link", "uri": "file:///a.go", "name": "a.go"},
		map[string]any{"type": "resource", "resource": map[string]any{"uri": "file:///b", "text": "body"}},
		map[string]any{"type": "resource", "resource": map[string]any{"uri": "file:///c", "blob": "AAAA", "mimeType": "application/pdf"}},
		map[string]any{"type": "audio", "data": "x", "mimeType": "audio/wav"},
	}})
	if got["stopReason"] != "end_turn" {
		t.Fatalf("result = %v", got)
	}
	if want := "hi\n\na.go\n\nbody\n\n[embedded resource: file:///c]\n\n[audio omitted]"; f.last().prompt != want {
		t.Fatalf("prompt = %q, want %q", f.last().prompt, want)
	}
	first, second := h.update(), h.update()
	if first["sessionUpdate"] != "agent_message_chunk" || first["content"].(map[string]any)["text"] != "hello " {
		t.Fatalf("first update = %v", first)
	}
	if text := second["content"].(map[string]any)["text"]; text != "the [hidden] world" {
		t.Fatalf("a secret reached the client: %v", text)
	}
}

func TestTurnEndingMidToolCallFailsTheCall(t *testing.T) {
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		emit(ompwire.Event{"type": "tool_execution_start", "toolCallId": "c1", "toolName": "read", "args": json.RawMessage(`{"path":"a"}`)})
		return errors.New("append tool result: disk full")
	}}
	h := startAgent(t, f)
	id := h.newSession()
	h.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}})
	if u := h.update(); u["sessionUpdate"] != "tool_call" {
		t.Fatalf("first update = %v", u)
	}
	if u := h.update(); u["sessionUpdate"] != "tool_call_update" || u["toolCallId"] != "c1" || u["status"] != "failed" {
		t.Fatalf("closing update = %v", u)
	}
}

// A prompt on a running session cancels the running turn, waits for it to
// unwind and then runs (acp-agent.ts:1271-1306); the cancelled prompt answers
// cancelled.
func TestPromptOnABusySessionCancelsTheRunningTurn(t *testing.T) {
	started := make(chan string, 4)
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		started <- prompt
		if prompt == "first" {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}}
	h := startAgent(t, f)
	id := h.newSession()
	first := h.sendPrompt(id, "first")
	if got := <-started; got != "first" {
		t.Fatalf("started %q", got)
	}
	second := h.sendPrompt(id, "second")
	if got := h.stopReason(first); got != "cancelled" {
		t.Fatalf("first prompt = %q", got)
	}
	if got := h.stopReason(second); got != "end_turn" {
		t.Fatalf("second prompt = %q", got)
	}
	if got := <-started; got != "second" {
		t.Fatalf("then started %q", got)
	}
}

// A session opened by an id prefix answers to the prefix the client used.
func TestSessionOpenedByAliasIsReachableByTheAlias(t *testing.T) {
	started := make(chan struct{}, 1)
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}}
	h := startAgent(t, f)
	h.mustCall("session/load", map[string]any{"sessionId": "sto", "cwd": "/work"})
	turn := h.sendPrompt("sto", "go")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("the prompt by the alias did not start")
	}
	h.mustCall("session/cancel", map[string]any{"sessionId": "sto"})
	if got := h.stopReason(turn); got != "cancelled" {
		t.Fatalf("prompt = %q, want cancelled", got)
	}
	h.mustCall("session/close", map[string]any{"sessionId": "sto"})
	if !f.last().isClosed() {
		t.Fatal("the session was not closed")
	}
	_, err := h.call("session/prompt", map[string]any{"sessionId": "sto", "prompt": []any{}})
	if rpcCode(err) != -32002 {
		t.Fatalf("prompt after close = %v", err)
	}
	_, err = h.call("session/prompt", map[string]any{"sessionId": "stored", "prompt": []any{}})
	if rpcCode(err) != -32002 {
		t.Fatalf("prompt by the real id after close = %v", err)
	}
}

// A session whose open finishes after the connection ended is closed, not
// registered where nothing will close it.
func TestSessionOpenedAfterDisposeIsClosed(t *testing.T) {
	f := &fakeFactory{}
	a := &Agent{conn: NewConn(nil, io.Discard), o: Options{Factory: f}, sessions: map[string]*record{}, disposeWait: time.Second}
	a.dispose()
	if _, err := a.newSession(json.RawMessage(`{"cwd":"/w"}`)); err == nil {
		t.Fatal("a session was opened after dispose")
	}
	if !f.last().isClosed() {
		t.Fatal("the late session was not closed")
	}
	if len(a.sessions) != 0 {
		t.Fatalf("%d sessions registered after dispose", len(a.sessions))
	}
}

// A malformed prompt is rejected before it cancels the turn that is running.
func TestMalformedPromptDoesNotCancelTheRunningTurn(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		started <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	h := startAgent(t, f)
	id := h.newSession()
	first := h.sendPrompt(id, "first")
	<-started
	bad := <-h.send("session/prompt", map[string]any{"sessionId": id, "prompt": "not an array"})
	if rpcCode(bad.err) != -32602 {
		t.Fatalf("malformed prompt = %v", bad.err)
	}
	close(release)
	if got := h.stopReason(first); got != "end_turn" {
		t.Fatalf("first prompt = %q, want end_turn", got)
	}
}

// A prompt cancels whichever turn is running when it arrives, and prompts that
// arrive while that turn unwinds queue in order without cancelling each other.
func TestPromptsQueueInArrivalOrder(t *testing.T) {
	unwind := make(chan struct{})
	started := make(chan string, 8)
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		started <- prompt
		if prompt == "p1" {
			<-ctx.Done()
			<-unwind
			return ctx.Err()
		}
		return nil
	}}
	h := startAgent(t, f)
	id := h.newSession()
	p1 := h.sendPrompt(id, "p1")
	<-started
	p2 := h.sendPrompt(id, "p2")
	p3 := h.sendPrompt(id, "p3")
	close(unwind)
	if a, b, c := h.stopReason(p1), h.stopReason(p2), h.stopReason(p3); a != "cancelled" || b != "end_turn" || c != "end_turn" {
		t.Fatalf("stop reasons %q %q %q", a, b, c)
	}
	if a, b := <-started, <-started; a != "p2" || b != "p3" {
		t.Fatalf("run order p1, %q, %q", a, b)
	}
}

// A prompt that arrives while another turn of the session is running and
// streaming cancels that one, third prompt included.
func TestAThirdPromptCancelsTheRunningSecond(t *testing.T) {
	started := make(chan string, 8)
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		started <- prompt
		if prompt != "p3" {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}}
	h := startAgent(t, f)
	id := h.newSession()
	p1 := h.sendPrompt(id, "p1")
	<-started
	p2 := h.sendPrompt(id, "p2")
	<-started // p2 runs once p1 has unwound
	p3 := h.sendPrompt(id, "p3")
	if a, b, c := h.stopReason(p1), h.stopReason(p2), h.stopReason(p3); a != "cancelled" || b != "cancelled" || c != "end_turn" {
		t.Fatalf("stop reasons %q %q %q", a, b, c)
	}
}

// session/cancel stops every prompt the session accepted: the running turn and
// the ones queued behind it, which never run (acp-agent.ts:1575).
func TestCancelStopsQueuedPromptsToo(t *testing.T) {
	unwind := make(chan struct{})
	var runs atomic.Int32
	started := make(chan struct{}, 4)
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		runs.Add(1)
		started <- struct{}{}
		<-ctx.Done()
		<-unwind
		return ctx.Err()
	}}
	h := startAgent(t, f)
	id := h.newSession()
	p1 := h.sendPrompt(id, "p1")
	<-started
	p2 := h.sendPrompt(id, "p2")
	h.client.Notify("session/cancel", map[string]any{"sessionId": id})
	h.mustCall("initialize", map[string]any{"protocolVersion": 1}) // the agent has read the cancel once it answers this
	close(unwind)
	if a, b := h.stopReason(p1), h.stopReason(p2); a != "cancelled" || b != "cancelled" {
		t.Fatalf("stop reasons %q %q", a, b)
	}
	if runs.Load() != 1 {
		t.Fatalf("%d turns ran, want only the first", runs.Load())
	}
}

// A cancel that the reader sees after a prompt but before the prompt's handler
// has started the turn still stops it (acp-agent.ts pendingPromptDispatches).
func TestCancelBeforeTheTurnStartsIsNotLost(t *testing.T) {
	var runs atomic.Int32
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		runs.Add(1)
		return nil
	}}
	a := &Agent{conn: NewConn(nil, io.Discard), o: Options{Factory: f}, sessions: map[string]*record{}, disposeWait: time.Second}
	if _, err := a.newSession(json.RawMessage(`{"cwd":"/w"}`)); err != nil {
		t.Fatal(err)
	}
	prompt := json.RawMessage(`{"sessionId":"s1","prompt":[{"type":"text","text":"go"}]}`)
	ctx := a.admit(context.Background(), "session/prompt", prompt)                         // the reader accepts the prompt...
	a.admit(context.Background(), "session/cancel", json.RawMessage(`{"sessionId":"s1"}`)) // ...then reads the cancel
	got, err := a.prompt(ctx, prompt)                                                      // ...before the handler runs
	if err != nil || got.(map[string]any)["stopReason"] != "cancelled" || runs.Load() != 0 {
		t.Fatalf("prompt = %v, %v; %d turns ran", got, err, runs.Load())
	}
	if got, err := a.prompt(a.admit(context.Background(), "session/prompt", prompt), prompt); err != nil || got.(map[string]any)["stopReason"] != "end_turn" {
		t.Fatalf("the next prompt = %v, %v", got, err)
	}
}

// session/close while a prompt is starting must not run the prompt on a closed
// session.
func TestPromptNeverRunsOnAClosedSession(t *testing.T) {
	var hits atomic.Int32
	for i := 0; i < 20000; i++ {
		f := &fakeFactory{}
		var sess *fakeSession
		f.run = func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
			if sess.isClosed() {
				hits.Add(1)
			}
			return nil
		}
		a := &Agent{conn: NewConn(nil, io.Discard), o: Options{Factory: f}, sessions: map[string]*record{}, disposeWait: time.Second}
		if _, err := a.newSession(json.RawMessage(`{"cwd":"/w"}`)); err != nil {
			t.Fatal(err)
		}
		sess = f.last()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			a.prompt(context.Background(), json.RawMessage(`{"sessionId":"s1","prompt":[{"type":"text","text":"hi"}]}`))
		}()
		go func() { defer wg.Done(); a.closeSession(json.RawMessage(`{"sessionId":"s1"}`)) }()
		wg.Wait()
	}
	if hits.Load() > 0 {
		t.Fatalf("a prompt ran on a closed session %d times", hits.Load())
	}
}

// Two session/load calls for one id open the session once and answer both.
func TestConcurrentLoadsOpenTheSessionOnce(t *testing.T) {
	var entered atomic.Int32
	f := &fakeFactory{}
	f.inOpen = func() {
		entered.Add(1)
		for i := 0; i < 40 && entered.Load() < 2; i++ { // give a second open the chance to start
			time.Sleep(5 * time.Millisecond)
		}
	}
	h := startAgent(t, f)
	params := map[string]any{"sessionId": "stored", "cwd": "/work"}
	a, b := h.send("session/load", params), h.send("session/load", params)
	for _, ch := range []<-chan callResult{a, b} {
		if got := <-ch; got.err != nil {
			t.Fatalf("load: %v", got.err)
		}
	}
	if f.opens.Load() != 1 {
		t.Fatalf("Open ran %d times, want 1", f.opens.Load())
	}
}

// At EOF the agent exits even when a turn ignores its context.
func TestDisconnectDoesNotWaitForeverOnAStuckTurn(t *testing.T) {
	oldDrain, oldDispose := drainTimeout, disposeWait
	drainTimeout, disposeWait = 100*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { drainTimeout, disposeWait = oldDrain, oldDispose })
	stuck := make(chan struct{})
	started := make(chan struct{}, 1)
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		started <- struct{}{}
		<-stuck
		return nil
	}}
	t.Cleanup(func() { close(stuck) })
	h := startAgent(t, f)
	id := h.newSession()
	h.sendPrompt(id, "go")
	<-started
	h.closeIn()
	select {
	case code := <-h.exit:
		if code != 0 {
			t.Fatalf("exit code %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return with a stuck turn")
	}
}

// A client that pipelines prompts behind a turn that ignores cancellation is
// refused once the session holds maxQueuedPrompts.
func TestPromptQueueIsBounded(t *testing.T) {
	stuck := make(chan struct{})
	started := make(chan struct{}, 1)
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		started <- struct{}{}
		<-stuck
		return nil
	}}
	t.Cleanup(func() { close(stuck) })
	h := startAgent(t, f)
	id := h.newSession()
	h.sendPrompt(id, "go")
	<-started
	for i := 1; i < maxQueuedPrompts; i++ {
		h.sendPrompt(id, "queued")
	}
	select {
	case got := <-h.sendPrompt(id, "one too many"):
		if e := rpcErr(t, got.err); e.Code != -32603 || !strings.Contains(details(e), "too many prompts") {
			t.Fatalf("over the cap = %+v", e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the prompt over the cap was not refused")
	}
}

// A stuck turn does not keep the idle sessions from being closed.
func TestDisconnectClosesIdleSessionsBesideAStuckTurn(t *testing.T) {
	oldDrain, oldDispose := drainTimeout, disposeWait
	drainTimeout, disposeWait = 100*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { drainTimeout, disposeWait = oldDrain, oldDispose })
	stuck := make(chan struct{})
	started := make(chan struct{}, 1)
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		started <- struct{}{}
		<-stuck
		return nil
	}}
	t.Cleanup(func() { close(stuck) })
	h := startAgent(t, f)
	for i := 0; i < 10; i++ { // dispose walks the sessions in map order
		h.newSession()
	}
	h.sendPrompt(h.newSession(), "go")
	<-started
	h.closeIn()
	select {
	case <-h.exit:
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return with a stuck turn")
	}
	closed := 0
	for _, s := range f.order {
		if s.isClosed() {
			closed++
		}
	}
	if closed != 10 {
		t.Fatalf("%d sessions closed, want the 10 idle ones", closed)
	}
}

// session/close answers even when the turn ignores its context, and closes the
// session anyway.
func TestCloseDoesNotWaitForeverOnAStuckTurn(t *testing.T) {
	oldDispose := disposeWait
	disposeWait = 100 * time.Millisecond
	t.Cleanup(func() { disposeWait = oldDispose })
	stuck := make(chan struct{})
	started := make(chan struct{}, 1)
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		started <- struct{}{}
		<-stuck
		return nil
	}}
	t.Cleanup(func() { close(stuck) })
	h := startAgent(t, f)
	id := h.newSession()
	h.sendPrompt(id, "go")
	<-started
	select {
	case a := <-h.send("session/close", map[string]any{"sessionId": id}):
		if a.err != nil {
			t.Fatalf("close: %v", a.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("session/close did not answer with a stuck turn")
	}
	if !f.last().isClosed() {
		t.Fatal("the session was not closed")
	}
}

// Error details are scrubbed like every other outgoing text.
func TestErrorDetailsAreScrubbed(t *testing.T) {
	h := startAgent(t, &fakeFactory{})
	_, err := h.call("session/load", map[string]any{"sessionId": "SECRETid", "cwd": "/work"})
	if e := rpcErr(t, err); details(e) != "session [hidden]id not found" {
		t.Fatalf("error = %+v", e)
	}
}

func TestCancelEndsTheTurnAsCancelled(t *testing.T) {
	started := make(chan struct{}, 1)
	var runs atomic.Int32
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		if runs.Add(1) > 1 {
			return nil // the turn after the cancel
		}
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}}
	h := startAgent(t, f)
	id := h.newSession()
	done := make(chan map[string]any, 1)
	go func() { done <- h.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}}) }()
	<-started
	if err := h.client.Notify("session/cancel", map[string]any{"sessionId": id}); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got["stopReason"] != "cancelled" {
		t.Fatalf("result = %v", got)
	}
	// a cancel with nothing running, and for a session nobody knows, does nothing
	h.client.Notify("session/cancel", map[string]any{"sessionId": id})
	h.client.Notify("session/cancel", map[string]any{"sessionId": "nope"})
	h.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}})
}

func TestTurnFailuresMapToStopReasonsAndErrors(t *testing.T) {
	var failure error
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error { return failure }}
	h := startAgent(t, f)
	id := h.newSession()

	failure = &loop.RoundLimitError{Rounds: 8}
	if got := h.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}}); got["stopReason"] != "max_turn_requests" {
		t.Fatalf("round limit = %v", got)
	}
	failure = &provider.Error{StatusCode: 503, Kind: "server", Message: "503 from provider SECRET", Retryable: true}
	_, err := h.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}})
	e := rpcErr(t, err)
	if e.Code != -32603 || e.Message != "Internal error: Provider request failed: 503 from provider [hidden]" {
		t.Fatalf("provider failure = %+v", e)
	}
	if raw, _ := json.Marshal(e.Data); string(raw) != `{"model":"fast","provider":"acme"}` {
		t.Fatalf("data = %s", raw)
	}
	failure = errors.New("append tool result: disk full")
	_, err = h.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}})
	e = rpcErr(t, err)
	if e.Code != -32603 || e.Message != "Internal error" || !strings.Contains(details(e), "disk full") {
		t.Fatalf("local failure = %+v", e)
	}
}

func TestUnknownSession(t *testing.T) {
	h := startAgent(t, &fakeFactory{})
	for _, method := range []string{"session/prompt", "session/set_mode", "session/set_config_option"} {
		_, err := h.call(method, map[string]any{"sessionId": "ghost", "modeId": "default", "configId": "mode", "value": "default"})
		if e := rpcErr(t, err); e.Code != -32002 || e.Message != "Resource not found: ghost" {
			t.Errorf("%s: %+v", method, e)
		}
	}
	// closing an unknown session succeeds
	h.mustCall("session/close", map[string]any{"sessionId": "ghost"})
}

func TestModesAndConfigOptions(t *testing.T) {
	h := startAgent(t, &fakeFactory{})
	id := h.newSession()

	h.mustCall("session/set_mode", map[string]any{"sessionId": id, "modeId": "default"})
	if u := h.update(); u["sessionUpdate"] != "current_mode_update" || u["currentModeId"] != "default" {
		t.Fatalf("mode update = %v", u)
	}
	if u := h.update(); u["sessionUpdate"] != "config_option_update" {
		t.Fatalf("config update = %v", u)
	}
	_, err := h.call("session/set_mode", map[string]any{"sessionId": id, "modeId": "plan"})
	if e := rpcErr(t, err); details(e) != "Unsupported ACP mode: plan" {
		t.Fatalf("mode error = %+v", e)
	}

	got := h.mustCall("session/set_config_option", map[string]any{"sessionId": id, "configId": "model", "value": "acme/slow"})
	options := got["configOptions"].([]any)
	if cur := options[1].(map[string]any)["currentValue"]; cur != "acme/slow" {
		t.Fatalf("model after set = %v", cur)
	}
	if u := h.update(); u["sessionUpdate"] != "config_option_update" {
		t.Fatalf("update after model = %v", u)
	}
	for _, c := range []struct {
		params map[string]any
		want   string
	}{
		{map[string]any{"configId": "thinking", "value": "high"}, "Unknown ACP config option: thinking"},
		{map[string]any{"configId": "model", "value": "acme/none"}, "Unknown ACP model: acme/none"},
		{map[string]any{"configId": "mode", "value": true}, "Unsupported boolean ACP config option: mode"},
	} {
		c.params["sessionId"] = id
		_, err := h.call("session/set_config_option", c.params)
		if e := rpcErr(t, err); e.Code != -32603 || details(e) != c.want {
			t.Errorf("%v: %+v, want details %q", c.params, e, c.want)
		}
	}
}

func TestLoadReplaysTheHistoryThenAnswers(t *testing.T) {
	f := &fakeFactory{history: []ompwire.Message{
		ompwire.UserMessage{Role: "user", Content: []any{ompwire.TextContent{Type: "text", Text: "earlier"}}},
		ompwire.AssistantMessage{Role: "assistant", Content: []any{ompwire.TextContent{Type: "text", Text: "reply"}}},
	}}
	h := startAgent(t, f)
	got := h.mustCall("session/load", map[string]any{"sessionId": "stored", "cwd": "/work", "mcpServers": []any{}})
	if _, ok := got["sessionId"]; ok || got["configOptions"] == nil || got["modes"] == nil {
		t.Fatalf("load result = %v", got)
	}
	if u := h.update(); u["sessionUpdate"] != "user_message_chunk" {
		t.Fatalf("first replayed = %v", u)
	}
	if u := h.update(); u["sessionUpdate"] != "agent_message_chunk" {
		t.Fatalf("second replayed = %v", u)
	}
	// the loaded session takes prompts under the id the client used
	h.mustCall("session/prompt", map[string]any{"sessionId": "stored", "prompt": []any{}})

	// resume opens without replaying
	h2 := startAgent(t, f)
	h2.mustCall("session/resume", map[string]any{"sessionId": "stored", "cwd": "/work"})
	select {
	case u := <-h2.updates:
		t.Fatalf("resume replayed %s", u)
	case <-time.After(50 * time.Millisecond):
	}
	_, err := h2.call("session/load", map[string]any{"sessionId": "missing", "cwd": "/work"})
	if e := rpcErr(t, err); e.Code != -32603 || !strings.Contains(details(e), "missing") {
		t.Fatalf("load of an unknown session = %+v", e)
	}
}

func TestCutOffTurnStopsWithMaxTokens(t *testing.T) {
	stops := []string{"length"}
	f := &fakeFactory{run: func(_ context.Context, _ string, emit func(ompwire.Event)) error {
		for _, stop := range stops {
			emit(ompwire.Event{"type": "message_end", "message": ompwire.AssistantMessage{Role: "assistant", Content: []any{}, StopReason: stop}})
		}
		return nil
	}}
	h := startAgent(t, f)
	id := h.newSession()
	if got := h.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}}); got["stopReason"] != "max_tokens" {
		t.Fatalf("cut answer = %v", got)
	}
	stops = []string{"length", "stop"} // only the last response counts
	if got := h.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}}); got["stopReason"] != "end_turn" {
		t.Fatalf("complete answer = %v", got)
	}
}

func TestLoadOfASessionWithARunningPromptIsRefused(t *testing.T) {
	started := make(chan struct{}, 1)
	f := &fakeFactory{history: []ompwire.Message{
		ompwire.UserMessage{Role: "user", Content: []any{ompwire.TextContent{Type: "text", Text: "earlier"}}},
	}, run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}}
	h := startAgent(t, f)
	h.mustCall("session/resume", map[string]any{"sessionId": "stored", "cwd": "/work"})
	running := h.sendPrompt("stored", "go")
	<-started
	for _, method := range []string{"session/load", "session/resume"} { // resume would restart the turn's MCP servers
		_, err := h.call(method, map[string]any{"sessionId": "stored", "cwd": "/work"})
		if e := rpcErr(t, err); e.Code != -32602 {
			t.Fatalf("%s during a prompt = %+v", method, e)
		}
	}
	select {
	case u := <-h.updates:
		t.Fatalf("history replayed during the prompt: %s", u)
	case <-time.After(50 * time.Millisecond):
	}
	h.client.Notify("session/cancel", map[string]any{"sessionId": "stored"})
	if got := h.stopReason(running); got != "cancelled" {
		t.Fatalf("prompt = %q", got)
	}
}

func TestListPagesWithACursor(t *testing.T) {
	f := &fakeFactory{}
	for i := 0; i < 120; i++ {
		cwd := "/a"
		if i%2 == 1 {
			cwd = "/b"
		}
		f.listing = append(f.listing, SessionInfo{ID: fmt.Sprintf("id%03d", i), Cwd: cwd, Updated: time.Unix(1700000000+int64(i), 0).UTC(), Size: 10})
	}
	h := startAgent(t, f)
	first := h.mustCall("session/list", map[string]any{})
	sessions := first["sessions"].([]any)
	if len(sessions) != 50 || first["nextCursor"] != "50" {
		t.Fatalf("first page: %d sessions, cursor %v", len(sessions), first["nextCursor"])
	}
	raw, _ := json.Marshal(sessions[0])
	if string(raw) != `{"_meta":{"size":10},"cwd":"/a","sessionId":"id000","updatedAt":"2023-11-14T22:13:20.000Z"}` {
		t.Fatalf("session info = %s", raw)
	}
	last := h.mustCall("session/list", map[string]any{"cursor": "100"})
	if len(last["sessions"].([]any)) != 20 || last["nextCursor"] != nil {
		t.Fatalf("last page = %v", last)
	}
	filtered := h.mustCall("session/list", map[string]any{"cwd": "/b"})
	if len(filtered["sessions"].([]any)) != 50 || filtered["nextCursor"] != "50" {
		t.Fatalf("filtered = %d sessions, cursor %v", len(filtered["sessions"].([]any)), filtered["nextCursor"])
	}
	rest := h.mustCall("session/list", map[string]any{"cwd": "/b", "cursor": "50"})
	if len(rest["sessions"].([]any)) != 10 || rest["nextCursor"] != nil {
		t.Fatalf("rest of filtered = %v", rest)
	}
	_, err := h.call("session/list", map[string]any{"cursor": "x"})
	if e := rpcErr(t, err); details(e) != "Invalid ACP session cursor: x" {
		t.Fatalf("bad cursor = %+v", e)
	}
	_, err = h.call("session/list", map[string]any{"cwd": "rel"})
	if e := rpcErr(t, err); details(e) != "ACP cwd must be absolute: rel" {
		t.Fatalf("relative cwd = %+v", e)
	}
}

func TestCloseDropsTheSessionAndStopsItsTurn(t *testing.T) {
	started := make(chan struct{}, 1)
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}}
	h := startAgent(t, f)
	id := h.newSession()
	done := make(chan map[string]any, 1)
	go func() { done <- h.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}}) }()
	<-started
	h.mustCall("session/close", map[string]any{"sessionId": id})
	if got := <-done; got["stopReason"] != "cancelled" {
		t.Fatalf("prompt = %v", got)
	}
	if !f.last().isClosed() {
		t.Fatal("the session was not closed")
	}
	_, err := h.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}})
	if rpcCode(err) != -32002 {
		t.Fatalf("prompt after close = %v", err)
	}
}

func TestUnknownMethods(t *testing.T) {
	h := startAgent(t, &fakeFactory{})
	_, err := h.call("session/fork", map[string]any{"sessionId": "x", "cwd": "/w"})
	if e := rpcErr(t, err); e.Code != -32601 || e.Message != `"Method not found": session/fork` {
		t.Fatalf("fork = %+v", e)
	}
	for _, method := range []string{"_omp/sessions/listAll", "_session/steering", "speech.models.list"} {
		_, err := h.call(method, map[string]any{})
		if e := rpcErr(t, err); e.Code != -32603 || details(e) != "Unknown ACP ext method: "+method {
			t.Errorf("%s: %+v", method, e)
		}
	}
	h.client.Notify("_omp/whatever", nil) // notifications to unknown methods are dropped
	h.client.Notify("$/cancel_request", map[string]any{"requestId": 1})
	h.mustCall("initialize", map[string]any{"protocolVersion": 1})
}

func TestDisconnectStopsRunningTurnsAndClosesSessions(t *testing.T) {
	started := make(chan struct{}, 1)
	f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}}
	h := startAgent(t, f)
	id := h.newSession()
	go h.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{}})
	<-started
	h.closeIn()
	select {
	case code := <-h.exit:
		if code != 0 {
			t.Fatalf("exit code %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the client disconnected")
	}
	if !f.last().isClosed() {
		t.Fatal("the session was left open")
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestAReadErrorFromTheClientExitsWithOne(t *testing.T) {
	code := Serve(context.Background(), failingReader{}, io.Discard, Options{Factory: &fakeFactory{}})
	if code != 1 {
		t.Fatalf("exit code %d, want 1", code)
	}
}

func TestPromptTextMarksImagesAndAudioAsOmitted(t *testing.T) {
	got := promptText([]promptBlock{{Type: "text", Text: "look"}, {Type: "image"}, {Type: "audio"}})
	if want := "look\n\n[image omitted]\n\n[audio omitted]"; got != want {
		t.Fatalf("promptText = %q, want %q", got, want)
	}
}

// A session works in the directory it was created in: session/load and
// session/resume with another cwd are refused, stored or already loaded, so no
// tool runs in a tree the client did not name. A symlink spelling is the same
// directory.
func TestLoadWithAnotherCwdIsRefused(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Skip(err)
	}
	for _, method := range []string{"session/load", "session/resume"} {
		f := &fakeFactory{storedCwd: dir}
		h := startAgent(t, f)
		_, err := h.call(method, map[string]any{"sessionId": "stored", "cwd": other})
		want := "ACP session stored is for " + dir + ", not " + other
		if e := rpcErr(t, err); details(e) != want {
			t.Fatalf("%s of a stored session = %+v, want %q", method, e, want)
		}
		if !f.last().isClosed() {
			t.Fatalf("%s left the refused session open", method)
		}
		_, err = h.call("session/prompt", map[string]any{"sessionId": "stored", "prompt": []any{}})
		if rpcCode(err) != -32002 {
			t.Fatalf("prompt on the refused session = %v", err)
		}
		h.mustCall(method, map[string]any{"sessionId": "stored", "cwd": link})
		_, err = h.call(method, map[string]any{"sessionId": "stored", "cwd": other})
		if e := rpcErr(t, err); details(e) != want {
			t.Fatalf("%s of a loaded session = %+v, want %q", method, e, want)
		}
	}
}

// session/new, load and resume hand the session the client's stdio MCP servers;
// a transport that is not advertised is refused before the session opens.
func TestMCPServersReachTheSession(t *testing.T) {
	f := &fakeFactory{}
	h := startAgent(t, f)
	stdio := []any{map[string]any{"name": "tool", "command": "/bin/tool", "args": []any{"-x"},
		"env": []any{map[string]any{"name": "K", "value": "v"}}}}
	want := []MCPServer{{Name: "tool", Command: "/bin/tool", Args: []string{"-x"}, Env: map[string]string{"K": "v"}}}
	for _, method := range []string{"session/new", "session/load"} {
		h.mustCall(method, map[string]any{"sessionId": "stored", "cwd": "/work", "mcpServers": stdio})
		if got := f.last().mcpServers(); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s gave the session %+v, want %+v", method, got, want)
		}
	}
	h.mustCall("session/resume", map[string]any{"sessionId": "stored", "cwd": "/work"}) // already loaded, no servers now
	if got := f.last().mcpServers(); got != nil {
		t.Fatalf("resume without servers left %+v", got)
	}
	opened := len(f.order)
	for _, c := range []struct {
		entry map[string]any
		want  string
	}{
		{map[string]any{"type": "http", "name": "web", "url": "http://x", "headers": []any{}}, `"web": http servers are not supported, only stdio`},
		{map[string]any{"type": "sse", "name": "events", "url": "http://x", "headers": []any{}}, `"events": sse servers are not supported`},
		{map[string]any{"name": "empty"}, `"empty" has no command`},
	} {
		for _, method := range []string{"session/new", "session/load"} {
			_, err := h.call(method, map[string]any{"sessionId": "other", "cwd": "/work", "mcpServers": []any{c.entry}})
			if e := rpcErr(t, err); e.Code != -32602 || !strings.Contains(e.Message, c.want) {
				t.Fatalf("%s with %v = %+v", method, c.entry, e)
			}
		}
	}
	if len(f.order) != opened {
		t.Fatalf("%d sessions opened for refused servers", len(f.order)-opened)
	}
}

// An empty session id is an error: a factory reads it as "create a session".
func TestLoadWithoutASessionIDIsRefused(t *testing.T) {
	f := &fakeFactory{}
	h := startAgent(t, f)
	for _, method := range []string{"session/load", "session/resume"} {
		_, err := h.call(method, map[string]any{"cwd": "/work"})
		if e := rpcErr(t, err); e.Code != -32602 || !strings.Contains(e.Message, "sessionId") {
			t.Fatalf("%s without an id = %+v", method, e)
		}
	}
	if f.opens.Load() != 0 {
		t.Fatalf("Open ran %d times", f.opens.Load())
	}
}
