package rpc

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"omp-lite/internal/ompwire"
	"omp-lite/internal/tools"
)

// fakeBackend is a scripted Backend: run decides what a prompt does.
type fakeBackend struct {
	mu       sync.Mutex
	run      func(ctx context.Context, prompt string, emit func(ompwire.Event))
	steered  []string
	queue    []string // steering the live run has not taken
	dropped  int
	bash     func(ctx context.Context, command string) (BashResult, error)
	messages []ompwire.Message
	session  SessionInfo
	models   []ModelInfo
	subs     []Subagent
	compacts int
	compFail error // what Compact returns
	hosts    []tools.Handler
	opened   []string
	findErr  error // what FindSession returns
	newCount int
}

func newFake() *fakeBackend {
	return &fakeBackend{session: SessionInfo{ID: "s1", File: "/tmp/s1", LeafID: "r1"}}
}

func (f *fakeBackend) Run(ctx context.Context, prompt string, emit func(ompwire.Event)) {
	f.mu.Lock()
	run := f.run
	f.mu.Unlock()
	if run == nil {
		run = func(ctx context.Context, prompt string, emit func(ompwire.Event)) {
			emit(ompwire.Event{"type": "agent_start"})
			emit(ompwire.Event{"type": "agent_end", "messages": []ompwire.Message{assistant("completed", "")}, "isTerminal": true, "yielded": true})
		}
	}
	run(ctx, prompt, emit)
}

func assistant(stop, errText string) ompwire.AssistantMessage {
	return ompwire.AssistantMessage{Role: "assistant", Content: []any{ompwire.TextContent{Type: "text", Text: " hi "}},
		Provider: "p", Model: "m", StopReason: stop, ErrorMessage: errText}
}

func (f *fakeBackend) Steer(text string) {
	f.mu.Lock()
	f.steered = append(f.steered, text)
	f.queue = append(f.queue, text)
	f.mu.Unlock()
}

func (f *fakeBackend) DropSteers() {
	f.mu.Lock()
	f.queue = nil
	f.dropped++
	f.mu.Unlock()
}
func (f *fakeBackend) Compact(ctx context.Context) (Compaction, error) {
	f.mu.Lock()
	f.compacts++
	f.mu.Unlock()
	return Compaction{Summary: "sum"}, f.compFail
}
func (f *fakeBackend) Session() SessionInfo { return f.session }
func (f *fakeBackend) Messages() ([]ompwire.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ompwire.Message(nil), f.messages...), nil
}
func (f *fakeBackend) Entries(since string, hasSince bool) (Entries, error) {
	if hasSince && since != "r1" {
		return Entries{}, &UnknownSinceError{Since: since}
	}
	leaf := "r1"
	return Entries{Entries: []json.RawMessage{}, LeafID: &leaf}, nil
}
func (f *fakeBackend) Usage() (Usage, error) { return Usage{Input: 3, Output: 4}, nil }
func (f *fakeBackend) NewSession() error {
	f.mu.Lock()
	f.newCount++
	f.mu.Unlock()
	return nil
}
func (f *fakeBackend) OpenSession(dir, id string) (bool, error) {
	f.mu.Lock()
	f.opened = append(f.opened, dir+"|"+id)
	f.mu.Unlock()
	return id != "", nil
}
func (f *fakeBackend) FindSession(string) error {
	return f.findErr
}
func (f *fakeBackend) Models() []ModelInfo { return f.models }
func (f *fakeBackend) SetModel(provider, id string) (ModelInfo, error) {
	for _, m := range f.models {
		if m.Provider == provider && m.ID == id {
			return m, nil
		}
	}
	return ModelInfo{}, fmt.Errorf("no such model")
}
func (f *fakeBackend) Bash(ctx context.Context, command string, exclude bool) (BashResult, error) {
	if f.bash != nil {
		return f.bash(ctx, command)
	}
	return BashResult{Output: "out:" + command, TotalLines: 1, TotalBytes: 4, OutputLines: 1, OutputBytes: 4}, nil
}
func (f *fakeBackend) Subagents() []Subagent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.subs
}
func (f *fakeBackend) setSubagents(subs []Subagent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subs = subs
}
func (f *fakeBackend) SetHostTools(h []tools.Handler, hidden []string) error {
	f.mu.Lock()
	f.hosts = h
	f.mu.Unlock()
	return nil
}

// jsonSecret holds a newline, a quote and a backslash: JSON escapes all three.
const jsonSecret = "pa\nss\"w\\d"

func (f *fakeBackend) Scrub(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "SECRET", "<redacted>"), jsonSecret, "<redacted>")
}

func (f *fakeBackend) ScrubJSON(raw string) string {
	var v any
	if json.Unmarshal([]byte(raw), &v) != nil {
		return f.Scrub(raw)
	}
	var walk func(any) any
	walk = func(v any) any {
		switch v := v.(type) {
		case string:
			return f.Scrub(v)
		case []any:
			for i := range v {
				v[i] = walk(v[i])
			}
		case map[string]any:
			for k := range v {
				v[k] = walk(v[k])
			}
		}
		return v
	}
	out, _ := json.Marshal(walk(v))
	return string(out)
}

// harness runs Serve over in-memory pipes.
type harness struct {
	t    *testing.T
	in   *io.PipeWriter
	out  *bufio.Reader
	exit chan int
	b    *fakeBackend
}

func start(t *testing.T, b *fakeBackend) *harness {
	t.Helper()
	return startOpts(t, b, Options{})
}

func startOpts(t *testing.T, b *fakeBackend, o Options) *harness {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	h := &harness{t: t, in: inW, out: bufio.NewReaderSize(outR, 1<<22), exit: make(chan int, 1), b: b}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		code := Serve(ctx, inR, outW, b, o)
		outW.Close()
		h.exit <- code
	}()
	t.Cleanup(func() { cancel(); inW.Close(); outR.Close() })
	return h
}

func (h *harness) send(line string) {
	h.t.Helper()
	if _, err := io.WriteString(h.in, line+"\n"); err != nil {
		h.t.Fatalf("send: %v", err)
	}
}

// line reads the next raw frame line, failing after two seconds.
func (h *harness) line() string {
	h.t.Helper()
	got := make(chan string, 1)
	go func() {
		s, _ := h.out.ReadString('\n')
		got <- s
	}()
	select {
	case s := <-got:
		if s == "" {
			h.t.Fatal("output ended")
		}
		return strings.TrimSuffix(s, "\n")
	case <-time.After(2 * time.Second):
		h.t.Fatal("timed out waiting for a frame")
		return ""
	}
}

func (h *harness) frame() map[string]any {
	h.t.Helper()
	var m map[string]any
	line := h.line()
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		h.t.Fatalf("bad frame %q: %v", line, err)
	}
	return m
}

// until reads frames up to and including the first one of the given type.
func (h *harness) until(kind string) []map[string]any {
	h.t.Helper()
	var all []map[string]any
	for {
		f := h.frame()
		all = append(all, f)
		if f["type"] == kind {
			return all
		}
	}
}

// startup consumes the ready and available_commands_update frames.
func (h *harness) startup() {
	h.t.Helper()
	h.until("available_commands_update")
}

// call sends a command and returns its response, skipping other frames.
func (h *harness) call(line string) map[string]any {
	h.t.Helper()
	h.send(line)
	for {
		f := h.frame()
		if f["type"] == "response" {
			return f
		}
	}
}

func types(frames []map[string]any) []string {
	out := make([]string, len(frames))
	for i, f := range frames {
		out[i], _ = f["type"].(string)
	}
	return out
}

func (h *harness) finish() int {
	h.t.Helper()
	h.in.Close()
	select {
	case code := <-h.exit:
		return code
	case <-time.After(3 * time.Second):
		h.t.Fatal("serve did not return")
		return -1
	}
}
