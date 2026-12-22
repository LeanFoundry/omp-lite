package browser

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func wsURLFor(t *testing.T, f *fakeCDP) string {
	t.Helper()
	discovery, err := DiscoverWithClient(context.Background(), f.server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if discovery.Version.WebSocketDebuggerURL == "" {
		t.Fatal("fake discovery has no browser websocket URL")
	}
	return discovery.Version.WebSocketDebuggerURL
}

func TestDiscoverVersionAndTargets(t *testing.T) {
	f := newFakeCDP(t,
		TargetInfo{ID: "t1", Type: "page", Title: "one", URL: "https://one.example/"},
		TargetInfo{ID: "t2", Type: "page", Title: "two", URL: "about:blank"},
	)
	discovery, err := DiscoverWithClient(context.Background(), f.server.URL+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if discovery.Endpoint != f.server.URL {
		t.Fatalf("endpoint = %q", discovery.Endpoint)
	}
	if discovery.Version.Browser != "FakeChrome/1.0" {
		t.Fatalf("version = %+v", discovery.Version)
	}
	if !strings.HasPrefix(discovery.Version.WebSocketDebuggerURL, "ws://") {
		t.Fatalf("ws url = %q", discovery.Version.WebSocketDebuggerURL)
	}
	if len(discovery.Targets) != 2 || discovery.Targets[1].ID != "t2" || discovery.Targets[0].Title != "one" {
		t.Fatalf("targets = %+v", discovery.Targets)
	}
}

func TestDiscoverRejectsMalformedJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"Browser":`))
	}))
	defer server.Close()
	_, err := DiscoverWithClient(context.Background(), server.URL, nil)
	if err == nil || !strings.Contains(err.Error(), "GET /json/version: decode") {
		t.Fatalf("err = %v, want a malformed version error naming the request", err)
	}
}

func TestConnectAndCallCorrelatesEvents(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Test.echo" {
			return false
		}
		_ = ws.Write(map[string]any{"method": "Test.event", "params": map[string]any{"n": 1}})
		_ = ws.Write(map[string]any{"method": "Test.event", "sessionId": "s1", "params": map[string]any{"n": 2}})
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"value": "ok"}})
		return true
	})
	client, discovery, err := Connect(context.Background(), ConnectOptions{Endpoint: f.server.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if discovery.Endpoint != f.server.URL {
		t.Fatalf("discovery endpoint = %q", discovery.Endpoint)
	}
	sub := client.Subscribe(8)
	defer sub.Close()

	raw, err := client.Call(context.Background(), "Test.echo", map[string]any{"input": 1})
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.Value != "ok" {
		t.Fatalf("result = %s (%v)", raw, err)
	}

	var events []Event
	for len(events) < 2 {
		select {
		case ev := <-sub.Events():
			events = append(events, ev)
		case <-time.After(2 * time.Second):
			t.Fatalf("only received %d events", len(events))
		}
	}
	if events[0].Method != "Test.event" || events[1].SessionID != "s1" {
		t.Fatalf("events = %+v", events)
	}
}

func TestCallTimeout(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		return cmd.Method == "Test.hang"
	})
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	start := time.Now()
	_, err = client.CallTimeout(context.Background(), 100*time.Millisecond, "Test.hang", nil)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("error = %v, want ErrTimeout", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout took %s", elapsed)
	}
}

func TestCallCancellation(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		return cmd.Method == "Test.hang"
	})
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := client.Call(ctx, "Test.hang", nil)
		done <- err
	}()
	waitForCommand(t, f, "Test.hang")
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("call did not return after cancellation")
	}
}

func TestMalformedFrameClosesConnection(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Test.bad" {
			return false
		}
		_ = ws.WriteRaw([]byte("not-json"))
		return true
	})
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, err = client.Call(context.Background(), "Test.bad", nil)
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("error = %v, want ErrProtocol", err)
	}
	select {
	case <-client.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("connection did not close after malformed frame")
	}
	waitFor(t, func() bool { return f.lastConn() == nil })
}

func TestPeerCloseFrameIsEchoedAndStopsKeepAlive(t *testing.T) {
	clientSide, peer := net.Pipe()
	defer peer.Close()
	defer clientSide.Close()
	c := &wsClient{conn: clientSide, br: bufio.NewReader(clientSide), done: make(chan struct{})}
	go func() { _ = writeWSFrame(peer, 0x8, []byte{0x03, 0xe8}) }()
	readErr := make(chan error, 1)
	go func() {
		_, err := c.ReadMessage()
		readErr <- err
	}()
	_ = peer.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, opcode, _, err := readWSFrame(bufio.NewReader(peer))
	if err != nil || opcode != 0x8 {
		t.Fatalf("peer read opcode %d, err %v; want the echoed close frame", opcode, err)
	}
	if err := <-readErr; !errors.Is(err, io.EOF) {
		t.Fatalf("ReadMessage error = %v, want io.EOF", err)
	}
	select {
	case <-c.done:
	default:
		t.Fatal("keepalive was not stopped on peer close")
	}
}

func TestEventQueueIsBoundedByBytes(t *testing.T) {
	c := &Client{eventsIn: make(chan Event, maxEventQueue)}
	big := json.RawMessage(make([]byte, maxEventQueueBytes/2+1))
	c.enqueue(Event{Method: "A", Params: big})
	c.enqueue(Event{Method: "B", Params: big})
	if got := len(c.eventsIn); got != 1 || c.DroppedEvents() != 1 {
		t.Fatalf("queued %d events, dropped %d; want 1 queued and the second dropped for size", got, c.DroppedEvents())
	}
}

func TestFrameSizeLimit(t *testing.T) {
	var header bytes.Buffer
	header.WriteByte(0x81)
	header.WriteByte(0x7f)
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(maxWSFrameBytes)+1)
	header.Write(size[:])
	br := bufio.NewReader(bytes.NewReader(header.Bytes()))
	_, _, _, err := readWSFrame(br)
	if err == nil || !strings.Contains(err.Error(), "frame too large") {
		t.Fatalf("error = %v", err)
	}
}

func TestOversizedResponseFailsOnlyThatCall(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Test.huge" {
			return false
		}
		head := fmt.Sprintf(`{"id":%d,"result":{"value":"`, cmd.ID)
		body := head + strings.Repeat("x", maxWSFrameBytes+1024) + `"}}`
		_ = ws.WriteRaw([]byte(body))
		return true
	})
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, err = client.Call(context.Background(), "Test.huge", nil)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("error = %v, want ErrResponseTooLarge", err)
	}
	select {
	case <-client.Done():
		t.Fatal("connection closed by an oversized response")
	default:
	}
	if _, err := client.Call(context.Background(), "Test.after", nil); err != nil {
		t.Fatalf("call after the oversized response: %v", err)
	}
}

func TestWSWriteAndReadDeadlines(t *testing.T) {
	oldWrite, oldRead := wsWriteTimeout, wsReadTimeout
	wsWriteTimeout, wsReadTimeout = 50*time.Millisecond, 50*time.Millisecond
	defer func() { wsWriteTimeout, wsReadTimeout = oldWrite, oldRead }()
	local, peer := net.Pipe()
	defer local.Close()
	defer peer.Close()
	c := &wsClient{conn: local, br: bufio.NewReader(local), done: make(chan struct{})}
	// The peer never reads, so a synchronous pipe write blocks until the deadline.
	if err := c.WriteText([]byte("x")); err == nil {
		t.Fatal("write to a stalled peer returned no error")
	}
	// The peer never writes, so the read must time out instead of blocking.
	if _, err := c.ReadMessage(); err == nil {
		t.Fatal("read from a silent peer returned no error")
	}
}

func TestCloseFailsPendingCall(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		return cmd.Method == "Test.hang"
	})
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := client.Call(context.Background(), "Test.hang", nil)
		done <- err
	}()
	waitForCommand(t, f, "Test.hang")
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("error = %v, want ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending call did not fail on close")
	}
}

func TestEnqueueAfterCloseDoesNotPanic(t *testing.T) {
	f := newFakeCDP(t)
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	client.Close()
	// readLoop may still hold a parsed frame when Close runs.
	client.enqueue(Event{Method: "Page.loadEventFired"})
}

func TestCallSessionSendsSessionID(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.echo" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"session": cmd.SessionID}})
		return true
	})
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var result struct {
		Session string `json:"session"`
	}
	if err := client.CallSessionInto(context.Background(), "session-9", "Page.echo", map[string]any{}, &result); err != nil {
		t.Fatal(err)
	}
	if result.Session != "session-9" {
		t.Fatalf("session = %q", result.Session)
	}
}

func waitForCommand(t *testing.T, f *fakeCDP, method string) fakeCommand {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cmd, ok := f.command(method); ok {
			return cmd
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("command %s was not received", method)
	return fakeCommand{}
}

func TestCDPErrorIsTyped(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Test.error" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "error": map[string]any{"code": -32602, "message": "bad params"}})
		return true
	})
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, err = client.Call(context.Background(), "Test.error", nil)
	var cdpErr *CDPError
	if !errors.As(err, &cdpErr) {
		t.Fatalf("error = %v, want *CDPError", err)
	}
	if cdpErr.Code != -32602 || cdpErr.Method != "Test.error" || !strings.Contains(err.Error(), "bad params") {
		t.Fatalf("cdp error = %+v", cdpErr)
	}
}

func TestListTargetsOverCDP(t *testing.T) {
	f := newFakeCDP(t,
		TargetInfo{ID: "a", Type: "page", Title: "A", URL: "https://a.example/"},
		TargetInfo{ID: "b", Type: "page", Title: "B", URL: "about:blank"},
	)
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	targets, err := client.ListTargets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 2 || targets[0].ID != "a" || targets[1].Title != "B" {
		t.Fatalf("targets = %+v", targets)
	}
}

func TestSubscriptionFilter(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Test.events" {
			return false
		}
		_ = ws.Write(map[string]any{"method": "Wanted.event"})
		_ = ws.Write(map[string]any{"method": "Noise.event"})
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{}})
		return true
	})
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	sub := client.SubscribeMatch(4, func(ev Event) bool { return ev.Method == "Wanted.event" })
	defer sub.Close()
	if _, err := client.Call(context.Background(), "Test.events", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-sub.Events():
		if ev.Method != "Wanted.event" {
			t.Fatalf("event = %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("filtered event not received")
	}
	select {
	case ev := <-sub.Events():
		t.Fatalf("unexpected second event: %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestConnectWithoutBrowserWebSocket(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]any{"Browser": "x"})
		case "/json/list":
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	_, _, err := Connect(context.Background(), ConnectOptions{Endpoint: server.URL})
	if !errors.Is(err, ErrNoBrowserWebSocket) {
		t.Fatalf("error = %v", err)
	}
}

func TestWaitForCommandHelper(t *testing.T) {
	// Guard the helper itself so a fake-server regression fails clearly.
	f := newFakeCDP(t)
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.CallInto(context.Background(), "Page.enable", map[string]any{}, nil); err != nil {
		t.Fatal(err)
	}
	waitForCommand(t, f, "Page.enable")
	_ = fmt.Sprintf("%v", f.targetIDs())
}
