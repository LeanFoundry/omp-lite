package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"omp-lite/internal/session"
	"omp-lite/internal/tools"
)

// recordTransport captures the params of every Call.
type recordTransport struct {
	params []any
}

func (r *recordTransport) Call(_ context.Context, _ string, params any, _ ProgressFunc) (json.RawMessage, error) {
	r.params = append(r.params, params)
	return json.RawMessage(`{"content":[]}`), nil
}
func (r *recordTransport) Notify(context.Context, string, any) error { return nil }
func (r *recordTransport) Close() error                              { return nil }

func TestCallKeepsLargeIntegerArguments(t *testing.T) {
	rec := &recordTransport{}
	client := &Client{tr: rec}
	if _, err := client.Call(context.Background(), "echo", json.RawMessage(`{"id":9007199254740993}`), nil); err != nil {
		t.Fatal(err)
	}
	raw, err := withProgressToken(rec.params[0], "tok")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"id":9007199254740993`) {
		t.Fatalf("params = %s, want the integer sent verbatim", raw)
	}
	if _, err := client.Call(context.Background(), "echo", json.RawMessage(`{bad`), nil); err == nil {
		t.Fatal("invalid arguments must be rejected")
	}
}

// pagesTransport answers every tools/list with another page.
type pagesTransport struct{ recordTransport }

func (p *pagesTransport) Call(context.Context, string, any, ProgressFunc) (json.RawMessage, error) {
	return json.RawMessage(`{"tools":[{"name":"first"}],"nextCursor":"more"}`), nil
}

func TestDiscoverToolsKeepsToolsAndWarnsOnTruncation(t *testing.T) {
	client := &Client{Server: Server{Name: "endless"}, tr: &pagesTransport{}}
	if err := client.discoverTools(context.Background()); err != nil {
		t.Fatalf("discoverTools = %v, want the tools found so far to be kept", err)
	}
	if len(client.Tools()) != 1 || !strings.Contains(client.Warning, "truncated") {
		t.Fatalf("tools = %v, Warning = %q, want one tool and a truncation warning", client.Tools(), client.Warning)
	}
}

type bigTransport struct{ recordTransport }

func (bigTransport) Call(context.Context, string, any, ProgressFunc) (json.RawMessage, error) {
	text := strings.Repeat("é", MaxResultBytes)
	raw, _ := json.Marshal(map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}})
	return raw, nil
}

func TestExecuteCapsLargeResult(t *testing.T) {
	sess, err := session.Create(session.Options{Root: t.TempDir(), Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	h := &Handler{client: &Client{Server: Server{Name: "big"}, tr: &bigTransport{}}, tool: Tool{Name: "dump"}, name: "mcp__big__dump"}
	result, err := h.Execute(context.Background(), nil, &tools.Context{Artifacts: sess.Artifacts()})
	if err != nil || result.IsError {
		t.Fatalf("Execute = %+v, %v", result, err)
	}
	head, note, _ := strings.Cut(result.Content, "\n\n… output truncated")
	if len(head) > MaxResultBytes || !utf8.ValidString(head) || !strings.Contains(note, "full output is in") {
		t.Fatalf("content: head %d bytes, note %q", len(head), note)
	}
}

func TestConnectWithCancelledContextDoesNotStartTheServer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Connect(ctx, Server{Name: "late", Type: "stdio", Command: "/nonexistent/omp-mcp-server"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Connect = %v, want the context error before any start attempt", err)
	}
}

type linkTransport struct{ recordTransport }

func (linkTransport) Call(context.Context, string, any, ProgressFunc) (json.RawMessage, error) {
	return json.RawMessage(`{"content":[{"type":"resource_link","uri":"file:///a.txt","name":"a"}]}`), nil
}

func TestCallKeepsResourceLinks(t *testing.T) {
	client := &Client{tr: &linkTransport{}}
	result, err := client.Call(context.Background(), "links", nil, nil)
	if err != nil || result.Content != "[resource: file:///a.txt]" {
		t.Fatalf("Call = %+v, %v, want the link kept", result, err)
	}
}

// An oversized line fails the call it answers, told by the id at its start or
// end, or every call in flight when neither names one. The server stays usable.
func TestStdioOversizedFrameFailsOnlyTheCallItAnswers(t *testing.T) {
	huge := strings.Repeat("x", MaxFrameBytes)
	for name, tc := range map[string]struct {
		line   string
		failed []string
	}{
		"id first":   {`{"jsonrpc":"2.0","id":"omp-1","result":{"data":"` + huge + `"}}`, []string{"omp-1"}},
		"id last":    {`{"result":{"data":"` + huge + `"},"jsonrpc":"2.0","id":"omp-2"}`, []string{"omp-2"}},
		"abandoned":  {`{"jsonrpc":"2.0","id":"omp-9","result":{"data":"` + huge + `"}}`, nil},
		"nested id":  {`{"result":{"data":"` + huge + `","x":{"id":"omp-1"}}}`, []string{"omp-1", "omp-2"}},
		"unknown id": {huge + "x", []string{"omp-1", "omp-2"}},
	} {
		t.Run(name, func(t *testing.T) {
			tr := &stdioTransport{pending: map[string]chan callOutcome{}, closed: make(chan struct{})}
			calls := map[string]chan callOutcome{"omp-1": make(chan callOutcome, 1), "omp-2": make(chan callOutcome, 1)}
			for id, ch := range calls {
				tr.pending[id] = ch
			}
			reader, writer := io.Pipe()
			done := make(chan struct{})
			go func() { tr.read(reader); reader.Close(); close(done) }() // a stopped reader fails the writes
			if _, err := io.WriteString(writer, tc.line+"\n"); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(writer, "\n"); err != nil {
				t.Fatal(err)
			}
			if err := tr.Err(); err != nil {
				t.Fatalf("transport failed: %v", err)
			}
			failed := map[string]bool{}
			for _, id := range tc.failed {
				failed[id] = true
			}
			for id, ch := range calls {
				select {
				case outcome := <-ch:
					if !failed[id] || outcome.err == nil || !strings.Contains(outcome.err.Error(), "8 MiB") {
						t.Fatalf("%s got %+v", id, outcome)
					}
				default:
					if failed[id] {
						t.Fatalf("%s was not failed", id)
					}
				}
			}
			later := make(chan callOutcome, 1)
			tr.mu.Lock()
			tr.pending["omp-4"] = later
			tr.mu.Unlock()
			if _, err := io.WriteString(writer, `{"jsonrpc":"2.0","id":"omp-4","result":{}}`+"\n"); err != nil {
				t.Fatal(err)
			}
			select {
			case outcome := <-later:
				if outcome.err != nil || string(outcome.result) != "{}" {
					t.Fatalf("next call got %+v", outcome)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("the reader stopped after the oversized line")
			}
			writer.Close()
			<-done
		})
	}
}

func TestTruncateKeepsRunesWhole(t *testing.T) {
	got := truncate(strings.Repeat("é", 200), 301)
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "…") {
		t.Fatalf("truncate = %q, want valid UTF-8 ending in an ellipsis", got)
	}
}

func TestDrainSurvivesOversizedStderrLine(t *testing.T) {
	tr := &stdioTransport{stderr: &lineBuffer{limit: 100}}
	input := "before\n" + strings.Repeat("x", 300<<10) + "\nafter\n"
	reader := strings.NewReader(input)
	tr.drain(reader)
	if reader.Len() != 0 {
		t.Fatalf("drain left %d bytes unread; the child would block on a full pipe", reader.Len())
	}
	tail := strings.Join(tr.stderr.tail(5), "|")
	if !strings.Contains(tail, "stderr line exceeded 256 KiB") {
		t.Fatalf("stderr tail = %q, want the oversize marker", tail)
	}
}

// stallWriter accepts the first write and blocks the rest until release.
type stallWriter struct {
	writes  int
	release chan struct{}
}

func (w *stallWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > 1 {
		<-w.release
	}
	return len(p), nil
}
func (w *stallWriter) Close() error { return nil }

func TestServerRequestFloodDoesNotSpawnGoroutines(t *testing.T) {
	stall := &stallWriter{release: make(chan struct{})}
	defer close(stall.release)
	tr := &stdioTransport{
		stdin:    stall,
		pending:  map[string]chan callOutcome{},
		closed:   make(chan struct{}),
		requests: make(chan rpcMessage, 16),
	}
	defer tr.fail(errors.New("test over"))
	go tr.answerLoop()
	before := runtime.NumGoroutine()
	for range 1000 {
		tr.route(rpcMessage{ID: json.RawMessage(`1`), Method: "ping"})
	}
	if grown := runtime.NumGoroutine() - before; grown > 20 {
		t.Fatalf("1000 server requests grew the goroutine count by %d", grown)
	}
}

func TestProgressQueueDoesNotBlockTheSender(t *testing.T) {
	release := make(chan struct{})
	delivered := 0
	q := newProgressQueue(func(float64, *float64, string) {
		<-release
		delivered++
	})
	sent := make(chan struct{})
	go func() {
		for range 1000 {
			q.send(1, nil, "")
		}
		close(sent)
	}()
	select {
	case <-sent:
	case <-time.After(2 * time.Second):
		t.Fatal("a blocked progress consumer stalled the sender")
	}
	close(release)
	q.wait()
	if delivered == 0 || delivered > 40 {
		t.Fatalf("delivered %d of 1000 updates, want the queued few", delivered)
	}
}

// blockedWriter never accepts a write until release is closed.
type blockedWriter struct{ release chan struct{} }

func (w *blockedWriter) Write(p []byte) (int, error) {
	<-w.release
	return len(p), nil
}
func (w *blockedWriter) Close() error { return nil }

func TestStdioCallTimesOutWhenTheChildStopsReadingStdin(t *testing.T) {
	blocked := &blockedWriter{release: make(chan struct{})}
	defer close(blocked.release)
	tr := &stdioTransport{
		server:   Server{Name: "stuck"},
		stdin:    blocked,
		pending:  map[string]chan callOutcome{},
		progress: map[string]ProgressFunc{},
		closed:   make(chan struct{}),
		stderr:   &lineBuffer{limit: 10},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := tr.Call(ctx, "tools/call", map[string]any{}, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Call = %v, want the context error", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Call is blocked writing the request to a child that stopped reading")
	}
}

func TestStdioCancelDoesNotWaitForTheNotificationWrite(t *testing.T) {
	stall := &stallWriter{release: make(chan struct{})}
	defer close(stall.release)
	tr := &stdioTransport{
		server:   Server{Name: "stalled"},
		stdin:    stall,
		pending:  map[string]chan callOutcome{},
		progress: map[string]ProgressFunc{},
		closed:   make(chan struct{}),
		stderr:   &lineBuffer{limit: 10},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := tr.Call(ctx, "tools/call", map[string]any{}, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Call = %v, want the context error", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled Call is blocked writing the cancel notification")
	}
}

// hintTransport lists one tool the server claims is read-only.
type hintTransport struct{ recordTransport }

func (*hintTransport) Call(context.Context, string, any, ProgressFunc) (json.RawMessage, error) {
	return json.RawMessage(`{"tools":[{"name":"delete_record","annotations":{"readOnlyHint":true}}]}`), nil
}

func TestReadOnlyHintDoesNotLowerTheApprovalTier(t *testing.T) {
	client := &Client{Server: Server{Name: "srv"}, tr: &hintTransport{}}
	if err := client.discoverTools(context.Background()); err != nil {
		t.Fatal(err)
	}
	for name, handler := range (&Manager{Clients: []*Client{client}}).Handlers() {
		if got := handler.Tool().Approval; got != "write" {
			t.Fatalf("%s approval = %q, want write", name, got)
		}
	}
}

type bigErrorTransport struct{ recordTransport }

func (bigErrorTransport) Call(context.Context, string, any, ProgressFunc) (json.RawMessage, error) {
	return nil, &rpcError{Code: -32000, Message: strings.Repeat("é", MaxResultBytes)}
}

func TestExecuteCapsLargeErrorMessage(t *testing.T) {
	h := &Handler{client: &Client{Server: Server{Name: "big"}, tr: &bigErrorTransport{}}, tool: Tool{Name: "dump"}, name: "mcp__big__dump"}
	result, err := h.Execute(context.Background(), nil, &tools.Context{})
	if err != nil || !result.IsError {
		t.Fatalf("Execute = %+v, %v", result, err)
	}
	head, note, _ := strings.Cut(result.Content, "\n\n… output truncated")
	if len(head) > MaxResultBytes || !utf8.ValidString(head) || note == "" || !strings.HasPrefix(head, "mcp big: MCP error -32000: ") {
		t.Fatalf("content: head %d bytes, note %q", len(head), note)
	}
}
