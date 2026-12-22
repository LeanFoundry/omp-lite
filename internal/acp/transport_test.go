package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// peer is the client end of a Conn under test: it writes frames to the
// connection and reads what the connection wrote.
type peer struct {
	t     *testing.T
	in    *io.PipeWriter
	out   *bufio.Scanner
	done  chan error
	conn  *Conn
	close func()
}

func startConn(t *testing.T, h Handler) *peer {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	conn := NewConn(inR, outW)
	p := &peer{t: t, in: inW, out: bufio.NewScanner(outR), done: make(chan error, 1), conn: conn}
	p.out.Buffer(nil, 1<<20)
	go func() {
		err := conn.Serve(context.Background(), h)
		outW.Close()
		p.done <- err
	}()
	t.Cleanup(func() { inW.Close(); outR.Close() })
	return p
}

func (p *peer) send(line string) {
	p.t.Helper()
	go func() { io.WriteString(p.in, line+"\n") }()
}

func (p *peer) read() map[string]json.RawMessage {
	p.t.Helper()
	got := make(chan map[string]json.RawMessage, 1)
	go func() {
		if !p.out.Scan() {
			got <- nil
			return
		}
		var frame map[string]json.RawMessage
		if err := json.Unmarshal(p.out.Bytes(), &frame); err != nil {
			p.t.Errorf("not JSON: %s", p.out.Text())
		}
		got <- frame
	}()
	select {
	case frame := <-got:
		if frame == nil {
			p.t.Fatal("connection closed before a frame arrived")
		}
		return frame
	case <-time.After(5 * time.Second):
		p.t.Fatal("no frame within 5s")
		return nil
	}
}

func errorOf(t *testing.T, frame map[string]json.RawMessage) RequestError {
	t.Helper()
	var e RequestError
	if err := json.Unmarshal(frame["error"], &e); err != nil {
		t.Fatalf("no error in %v", frame)
	}
	return e
}

func echo(ctx context.Context, method string, params json.RawMessage, notification bool) (any, error) {
	if method == "echo" {
		return map[string]any{"got": params}, nil
	}
	return nil, MethodNotFound(method)
}

func TestParseErrorKeepsServing(t *testing.T) {
	p := startConn(t, echo)
	p.send("{not json")
	frame := p.read()
	e := errorOf(t, frame)
	if e.Code != -32700 || e.Message != "Parse error" || string(frame["id"]) != "null" || string(frame["jsonrpc"]) != `"2.0"` {
		t.Fatalf("parse error frame = %v", frame)
	}
	p.send(`{"jsonrpc":"2.0","id":1,"method":"echo","params":{"a":1}}`)
	reply := p.read()
	if string(reply["id"]) != "1" || string(reply["result"]) != `{"got":{"a":1}}` {
		t.Fatalf("reply after a parse error = %v", reply)
	}
}

func TestMissingJSONRPCVersionIsRejected(t *testing.T) {
	p := startConn(t, echo)
	p.send(`{"id":7,"method":"echo"}`)
	frame := p.read()
	e := errorOf(t, frame)
	if e.Code != -32600 || e.Message != "Invalid JSON-RPC message" || string(frame["id"]) != "7" {
		t.Fatalf("frame = %v", frame)
	}
	p.send(`{"jsonrpc":"1.0","id":8,"method":"echo"}`)
	if e := errorOf(t, p.read()); e.Message != "Invalid JSON-RPC message" {
		t.Fatalf("version 1.0 error = %v", e)
	}
}

func TestMalformedResponseFailsItsCallAndIsNotAnswered(t *testing.T) {
	p := startConn(t, echo)
	done := make(chan error, 1)
	go func() {
		_, err := p.conn.Call(context.Background(), "ask", nil)
		done <- err
	}()
	req := p.read()
	p.send(`{"jsonrpc":"2.0","id":` + string(req["id"]) + `,"error":{"code":"bad","message":"x"}}`)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the call succeeded")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the call never settled")
	}
	p.send(`{"jsonrpc":"2.0","id":"a","method":"echo"}`)
	if frame := p.read(); string(frame["id"]) != `"a"` {
		t.Fatalf("a response to the response was sent: %v", frame)
	}
}

func TestBlankLinesAreSkipped(t *testing.T) {
	p := startConn(t, echo)
	p.send("")
	p.send("   ")
	p.send(`{"jsonrpc":"2.0","id":"a","method":"echo"}`)
	frame := p.read()
	if string(frame["id"]) != `"a"` {
		t.Fatalf("frame = %v", frame)
	}
}

func TestUnknownMethodText(t *testing.T) {
	p := startConn(t, echo)
	p.send(`{"jsonrpc":"2.0","id":3,"method":"nope"}`)
	e := errorOf(t, p.read())
	if e.Code != -32601 || e.Message != `"Method not found": nope` || string(mustJSON(e.Data)) != `{"method":"nope"}` {
		t.Fatalf("error = %+v", e)
	}
}

func TestHandlerErrors(t *testing.T) {
	h := func(ctx context.Context, method string, params json.RawMessage, notification bool) (any, error) {
		switch method {
		case "plain":
			return nil, io.ErrUnexpectedEOF
		case "typed":
			return nil, &RequestError{Code: -32002, Message: "Resource not found: x", Data: map[string]any{"uri": "x"}}
		}
		return nil, nil
	}
	p := startConn(t, h)
	p.send(`{"jsonrpc":"2.0","id":1,"method":"plain"}`)
	e := errorOf(t, p.read())
	if e.Code != -32603 || e.Message != "Internal error" || string(mustJSON(e.Data)) != `{"details":"unexpected EOF"}` {
		t.Fatalf("plain error = %+v", e)
	}
	p.send(`{"jsonrpc":"2.0","id":2,"method":"typed"}`)
	if e := errorOf(t, p.read()); e.Code != -32002 || e.Message != "Resource not found: x" {
		t.Fatalf("typed error = %+v", e)
	}
	p.send(`{"jsonrpc":"2.0","id":3,"method":"empty"}`)
	if frame := p.read(); string(frame["result"]) != "{}" {
		t.Fatalf("nil result = %v", frame)
	}
}

func TestHandlerPanicAnswersInternalError(t *testing.T) {
	p := startConn(t, func(ctx context.Context, method string, params json.RawMessage, notification bool) (any, error) {
		if method == "boom" {
			panic("kaput")
		}
		return nil, nil
	})
	p.send(`{"jsonrpc":"2.0","id":1,"method":"boom"}`)
	e := errorOf(t, p.read())
	if e.Code != -32603 || string(mustJSON(e.Data)) != `{"details":"panic: kaput"}` {
		t.Fatalf("panic error = %+v", e)
	}
	p.send(`{"jsonrpc":"2.0","id":2,"method":"fine"}`)
	if frame := p.read(); string(frame["result"]) != "{}" {
		t.Fatalf("connection did not survive: %v", frame)
	}
}

func TestNotificationGetsNoResponse(t *testing.T) {
	seen := make(chan string, 1)
	h := func(ctx context.Context, method string, params json.RawMessage, notification bool) (any, error) {
		if notification {
			seen <- method
			return nil, MethodNotFound(method) // an error must not produce a frame either
		}
		return nil, nil
	}
	p := startConn(t, h)
	p.send(`{"jsonrpc":"2.0","method":"ping"}`)
	if got := <-seen; got != "ping" {
		t.Fatalf("method = %q", got)
	}
	p.send(`{"jsonrpc":"2.0","id":1,"method":"after"}`)
	if frame := p.read(); string(frame["id"]) != "1" {
		t.Fatalf("the first frame back was %v, want the reply to id 1", frame)
	}
}

func TestCallIsMatchedToItsResponse(t *testing.T) {
	p := startConn(t, echo)
	type result struct {
		raw json.RawMessage
		err error
	}
	results := make(chan result, 2)
	for _, method := range []string{"first", "second"} {
		go func() {
			raw, err := p.conn.Call(context.Background(), method, map[string]any{"m": method})
			results <- result{raw, err}
		}()
	}
	ids := map[string]string{}
	for i := 0; i < 2; i++ {
		frame := p.read()
		var method string
		json.Unmarshal(frame["method"], &method)
		ids[method] = string(frame["id"])
	}
	// answer out of order, one with an error
	p.send(`{"jsonrpc":"2.0","id":` + ids["second"] + `,"error":{"code":-32000,"message":"no"}}`)
	r := <-results
	var e *RequestError
	if r.err == nil || !errors.As(r.err, &e) || e.Code != -32000 {
		t.Fatalf("second call = %v, %v", r.raw, r.err)
	}
	p.send(`{"jsonrpc":"2.0","id":` + ids["first"] + `,"result":{"ok":true}}`)
	r = <-results
	if r.err != nil || string(r.raw) != `{"ok":true}` {
		t.Fatalf("first call = %s, %v", r.raw, r.err)
	}
	// an unknown or repeated id is ignored
	p.send(`{"jsonrpc":"2.0","id":` + ids["first"] + `,"result":{}}`)
	p.send(`{"jsonrpc":"2.0","id":99,"result":{}}`)
	p.send(`{"jsonrpc":"2.0","id":1,"method":"echo"}`)
	if frame := p.read(); string(frame["id"]) != "1" {
		t.Fatalf("stray responses changed the next frame: %v", frame)
	}
}

func TestCallCancelTellsThePeerAfterTheRequest(t *testing.T) {
	p := startConn(t, echo)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := p.conn.Call(ctx, "ask", nil); done <- err }()
	request := p.read()
	noticed := make(chan map[string]json.RawMessage, 1)
	go func() { noticed <- p.read() }() // the peer is reading when the call ends
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("Call = %v, want context.Canceled", err)
	}
	cancelFrame := <-noticed
	if string(cancelFrame["method"]) != `"$/cancel_request"` || !strings.Contains(string(cancelFrame["params"]), `"requestId":`+string(request["id"])) {
		t.Fatalf("cancel frame = %v for request %v", cancelFrame, request)
	}
	// a late answer to the cancelled request is ignored
	p.send(`{"jsonrpc":"2.0","id":` + string(request["id"]) + `,"result":{}}`)
	p.send(`{"jsonrpc":"2.0","id":5,"method":"echo"}`)
	if frame := p.read(); string(frame["id"]) != "5" {
		t.Fatalf("frame = %v", frame)
	}
}

func TestEOFRejectsPendingCallsAndEndsServe(t *testing.T) {
	p := startConn(t, echo)
	done := make(chan error, 1)
	go func() { _, err := p.conn.Call(context.Background(), "ask", nil); done <- err }()
	p.read()
	p.in.Close()
	if err := <-done; err != ErrClosed {
		t.Fatalf("pending Call = %v, want ErrClosed", err)
	}
	if err := <-p.done; err != nil {
		t.Fatalf("Serve = %v, want nil", err)
	}
	if _, err := p.conn.Call(context.Background(), "late", nil); err != ErrClosed {
		t.Fatalf("Call after close = %v, want ErrClosed", err)
	}
}

func TestHandlerContextEndsAtEOFAndServeWaitsForHandlers(t *testing.T) {
	entered := make(chan struct{})
	released := make(chan struct{})
	h := func(ctx context.Context, method string, params json.RawMessage, notification bool) (any, error) {
		close(entered)
		<-ctx.Done()
		close(released)
		return "late", nil
	}
	p := startConn(t, h)
	p.send(`{"jsonrpc":"2.0","id":1,"method":"hold"}`)
	<-entered
	go p.out.Scan() // takes the late response, so its write cannot block the drain
	p.in.Close()
	if err := <-p.done; err != nil {
		t.Fatalf("Serve = %v", err)
	}
	select {
	case <-released:
	default:
		t.Fatal("Serve returned before the handler finished")
	}
}

func mustJSON(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}

// blockedWriter never returns from Write until released.
type blockedWriter struct{ release chan struct{} }

func (w blockedWriter) Write(p []byte) (int, error) {
	<-w.release
	return len(p), nil
}

// A peer that stops reading fails the connection: writers queued behind the
// stuck frame give up after writeWait instead of piling up, later ones fail at
// once, and calls in flight end with ErrClosed.
func TestStuckWriteFailsTheConnection(t *testing.T) {
	w := blockedWriter{release: make(chan struct{})}
	t.Cleanup(func() { close(w.release) })
	c := NewConn(nil, w)
	c.writeWait = 50 * time.Millisecond
	stuck := make(chan error, 1)
	go func() { stuck <- c.Notify("a", nil) }()
	time.Sleep(20 * time.Millisecond) // let the first frame take the writer
	start := time.Now()
	if err := c.Notify("b", nil); err == nil {
		t.Fatal("a write behind a stuck frame succeeded")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("the queued write waited %v", time.Since(start))
	}
	start = time.Now()
	if err := c.Notify("c", nil); err == nil || time.Since(start) > 20*time.Millisecond {
		t.Fatalf("a write after the failure = %v after %v, want an immediate error", err, time.Since(start))
	}
	if _, err := c.Call(context.Background(), "d", nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("a call after the failure = %v, want ErrClosed", err)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// A failed write ends Serve with that error and cancels the handlers, instead
// of leaving a connection that reads requests it can no longer answer.
func TestWriteFailureEndsServe(t *testing.T) {
	inR, inW := io.Pipe()
	t.Cleanup(func() { inW.Close() })
	c := NewConn(inR, failingWriter{})
	entered := make(chan struct{})
	cancelled := make(chan struct{})
	h := func(ctx context.Context, method string, params json.RawMessage, notification bool) (any, error) {
		close(entered)
		<-ctx.Done()
		close(cancelled)
		return nil, nil
	}
	done := make(chan error, 1)
	go func() { done <- c.Serve(context.Background(), h) }()
	go io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"hold"}`+"\n")
	<-entered
	go io.WriteString(inW, "not json\n") // its parse-error reply cannot be written
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "broken pipe") {
			t.Fatalf("Serve = %v, want the write error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve kept running after a write failure")
	}
	select {
	case <-cancelled:
	default:
		t.Fatal("the handler context was not cancelled")
	}
}
