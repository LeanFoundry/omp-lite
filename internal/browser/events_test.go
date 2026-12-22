package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func newCollectorFixture(t *testing.T, opts CollectorOptions) (*fakeCDP, *Client, *Collector) {
	t.Helper()
	f := newFakeCDP(t)
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	collector := NewCollector(client, opts)
	t.Cleanup(collector.Close)
	client.setSessionTarget("session-1", "target-1")
	client.setSessionTarget("session-2", "target-2")
	return f, client, collector
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met before deadline")
}

// The client field is guarded by mu; run with -race to catch a regression.
func TestCollectorCloseWhileHandling(t *testing.T) {
	_, _, collector := newCollectorFixture(t, CollectorOptions{})
	ev := Event{Method: "Log.entryAdded", SessionID: "session-1", Params: []byte(`{"entry":{"source":"javascript","level":"info","text":"x"}}`)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			collector.Handle(ev)
		}
	}()
	collector.Close()
	<-done
	collector.Close()
}

func TestCollectorKeepsSameRequestIDApartPerSession(t *testing.T) {
	f, _, collector := newCollectorFixture(t, CollectorOptions{})
	for session, path := range map[string]string{"session-1": "/one", "session-2": "/two"} {
		f.SendEvent("Network.requestWillBeSent", session, map[string]any{
			"requestId": "same", "type": "XHR",
			"request": map[string]any{"url": "https://api.example" + path, "method": "GET"},
		})
	}
	f.SendEvent("Network.loadingFailed", "session-1", map[string]any{"requestId": "same", "type": "XHR", "errorText": "net::ERR_FAILED"})
	f.SendEvent("Network.loadingFailed", "session-2", map[string]any{"requestId": "same", "type": "XHR", "errorText": "net::ERR_FAILED"})
	waitFor(t, func() bool { return len(collector.Network("")) == 2 })
	for target, url := range map[string]string{"target-1": "https://api.example/one", "target-2": "https://api.example/two"} {
		if got := collector.Network(target); len(got) != 1 || got[0].URL != url {
			t.Fatalf("%s entries = %+v, want url %s", target, got, url)
		}
	}
}

func TestCollectorIgnoresCancelledRequests(t *testing.T) {
	f, _, collector := newCollectorFixture(t, CollectorOptions{})
	f.SendEvent("Network.requestWillBeSent", "session-1", map[string]any{
		"requestId": "r1", "type": "XHR",
		"request": map[string]any{"url": "https://api.example/a", "method": "GET"},
	})
	f.SendEvent("Network.loadingFailed", "session-1", map[string]any{
		"requestId": "r1", "type": "XHR", "errorText": "net::ERR_ABORTED", "canceled": true,
	})
	f.SendEvent("Network.loadingFailed", "session-1", map[string]any{
		"requestId": "r2", "type": "XHR", "errorText": "net::ERR_FAILED",
	})
	waitFor(t, func() bool { return len(collector.Network("")) >= 1 })
	got := collector.Network("")
	if len(got) != 1 || got[0].RequestID != "r2" {
		t.Fatalf("network entries = %+v", got)
	}
}

func TestCollectorFinishedRequestsFreePendingSlots(t *testing.T) {
	f, _, collector := newCollectorFixture(t, CollectorOptions{})
	f.SendEvent("Network.requestWillBeSent", "session-1", map[string]any{
		"requestId": "slow", "type": "XHR",
		"request": map[string]any{"url": "https://api.example/slow", "method": "GET"},
	})
	for i := 0; i < maxNetworkPending+10; i++ {
		id := fmt.Sprintf("ok-%d", i)
		f.SendEvent("Network.requestWillBeSent", "session-1", map[string]any{
			"requestId": id, "type": "XHR",
			"request": map[string]any{"url": "https://api.example/ok", "method": "GET"},
		})
		f.SendEvent("Network.loadingFinished", "session-1", map[string]any{"requestId": id})
	}
	f.SendEvent("Network.loadingFailed", "session-1", map[string]any{
		"requestId": "slow", "type": "XHR", "errorText": "net::ERR_FAILED",
	})
	waitFor(t, func() bool { return len(collector.Network("")) == 1 })
	got := collector.Network("")
	if got[0].URL != "https://api.example/slow" || got[0].Method != "GET" {
		t.Fatalf("failed entry lost its request metadata: %+v", got[0])
	}
}

func TestCollectorCapturesConsoleVariants(t *testing.T) {
	f, _, collector := newCollectorFixture(t, CollectorOptions{})
	f.SendEvent("Runtime.consoleAPICalled", "session-1", map[string]any{
		"type":      "log",
		"timestamp": 1700000000.5,
		"args": []map[string]any{
			{"type": "string", "value": "hello"},
			{"type": "number", "value": 42},
			{"type": "object", "description": "Object"},
		},
	})
	f.SendEvent("Runtime.exceptionThrown", "session-1", map[string]any{
		"timestamp": 1700000001,
		"exceptionDetails": map[string]any{
			"text":         "Uncaught",
			"url":          "https://example.com/app.js?token=abc",
			"lineNumber":   12,
			"columnNumber": 3,
			"exception":    map[string]any{"description": "TypeError: boom"},
		},
	})
	f.SendEvent("Log.entryAdded", "session-1", map[string]any{
		"entry": map[string]any{
			"source": "javascript", "level": "warning", "text": "deprecated",
			"url": "https://example.com/log.js?secret=1", "lineNumber": 4, "timestamp": 1700000002,
		},
	})
	waitFor(t, func() bool { return len(collector.Console("")) == 3 })

	entries := collector.Console("target-1")
	if len(entries) != 3 {
		t.Fatalf("entries = %+v", entries)
	}
	if entries[0].Source != "console" || entries[0].Level != "log" || entries[0].Text != "hello 42 Object" {
		t.Fatalf("console entry = %+v", entries[0])
	}
	if entries[0].TargetID != "target-1" || entries[0].SessionID != "session-1" {
		t.Fatalf("identity = %+v", entries[0])
	}
	if entries[1].Source != "exception" || entries[1].Level != "error" ||
		!strings.Contains(entries[1].Text, "TypeError") || entries[1].Line != 12 {
		t.Fatalf("exception entry = %+v", entries[1])
	}
	if strings.Contains(entries[1].URL, "token=") {
		t.Fatalf("exception URL leaked query: %q", entries[1].URL)
	}
	if entries[2].Source != "log" || entries[2].Level != "warning" || entries[2].Text != "deprecated" {
		t.Fatalf("log entry = %+v", entries[2])
	}
	if strings.Contains(entries[2].URL, "secret=") {
		t.Fatalf("log URL leaked query: %q", entries[2].URL)
	}
	if entries[0].Timestamp.IsZero() || entries[0].Timestamp.Year() < 2020 {
		t.Fatalf("timestamp = %v", entries[0].Timestamp)
	}
}

func TestCollectorCapturesFailedNetworkOnly(t *testing.T) {
	f, _, collector := newCollectorFixture(t, CollectorOptions{})
	f.SendEvent("Network.requestWillBeSent", "session-1", map[string]any{
		"requestId": "r1", "type": "Fetch",
		"request": map[string]any{
			"url": "https://api.example/path?token=secret", "method": "POST", "postData": "secret-body",
		},
	})
	f.SendEvent("Network.loadingFailed", "session-1", map[string]any{
		"requestId": "r1", "type": "Fetch", "errorText": "net::ERR_FAILED",
	})
	f.SendEvent("Network.requestWillBeSent", "session-1", map[string]any{
		"requestId": "r2", "type": "XHR",
		"request": map[string]any{"url": "https://api.example/broken", "method": "GET"},
	})
	f.SendEvent("Network.responseReceived", "session-1", map[string]any{
		"requestId": "r2", "type": "XHR",
		"response": map[string]any{"url": "https://api.example/broken", "status": 503, "statusText": "Unavailable"},
	})
	f.SendEvent("Network.requestWillBeSent", "session-1", map[string]any{
		"requestId": "r3", "type": "XHR",
		"request": map[string]any{"url": "https://api.example/ok", "method": "GET"},
	})
	f.SendEvent("Network.responseReceived", "session-1", map[string]any{
		"requestId": "r3", "type": "XHR",
		"response": map[string]any{"url": "https://api.example/ok", "status": 200},
	})
	waitFor(t, func() bool { return len(collector.Network("")) == 2 })

	entries := collector.Network("target-1")
	if len(entries) != 2 {
		t.Fatalf("entries = %+v", entries)
	}
	if entries[0].RequestID != "r1" || !entries[0].Failed || entries[0].ErrorText != "net::ERR_FAILED" {
		t.Fatalf("failed entry = %+v", entries[0])
	}
	if entries[0].URL != "https://api.example/path" {
		t.Fatalf("URL not redacted: %q", entries[0].URL)
	}
	if entries[0].Method != "POST" || entries[0].Type != "Fetch" {
		t.Fatalf("meta = %+v", entries[0])
	}
	if entries[1].RequestID != "r2" || entries[1].Status != 503 || !strings.Contains(entries[1].ErrorText, "503") {
		t.Fatalf("status entry = %+v", entries[1])
	}
	rendered := fmt.Sprintf("%+v", entries)
	if strings.Contains(rendered, "secret-body") || strings.Contains(rendered, "token=") {
		t.Fatalf("collector leaked request content: %s", rendered)
	}
}

func TestCollectorRingAndClear(t *testing.T) {
	f, _, collector := newCollectorFixture(t, CollectorOptions{ConsoleLimit: 3, NetworkLimit: 2})
	for i := range 6 {
		f.SendEvent("Log.entryAdded", "session-1", map[string]any{
			"entry": map[string]any{"source": "javascript", "level": "info", "text": fmt.Sprintf("msg-%d", i), "timestamp": 1700000000 + i},
		})
	}
	waitFor(t, func() bool {
		entries := collector.Console("")
		return len(entries) == 3 && entries[2].Text == "msg-5"
	})
	entries := collector.Console("")
	if entries[0].Text != "msg-3" || entries[2].Text != "msg-5" {
		t.Fatalf("ring = %+v", entries)
	}
	collector.Clear()
	if len(collector.Console("")) != 0 || len(collector.Network("")) != 0 {
		t.Fatalf("buffers not cleared: %d %d", len(collector.Console("")), len(collector.Network("")))
	}
}

func TestCollectorTakeConsoleKeepsOtherTargets(t *testing.T) {
	f, _, collector := newCollectorFixture(t, CollectorOptions{})
	for session, text := range map[string]string{"session-1": "one", "session-2": "two"} {
		f.SendEvent("Log.entryAdded", session, map[string]any{
			"entry": map[string]any{"source": "javascript", "level": "info", "text": text},
		})
	}
	waitFor(t, func() bool { return len(collector.Console("")) == 2 })
	if got := collector.TakeConsole("target-2", 1<<20); len(got) != 1 || got[0].Text != "two" {
		t.Fatalf("taken = %+v", got)
	}
	if got := collector.Console(""); len(got) != 1 || got[0].Text != "one" {
		t.Fatalf("left = %+v, want only target-1's entry", got)
	}
}

func TestClientForgetsSessionsChromeDetaches(t *testing.T) {
	f, client, _ := newCollectorFixture(t, CollectorOptions{})
	f.SendEvent("Target.detachedFromTarget", "", map[string]any{"sessionId": "session-1"})
	f.SendEvent("Inspector.detached", "session-2", map[string]any{"reason": "target_closed"})
	waitFor(t, func() bool {
		return client.TargetIDForSession("session-1") == "" && client.TargetIDForSession("session-2") == ""
	})
}

func TestCollectorTargetFilter(t *testing.T) {
	f, _, collector := newCollectorFixture(t, CollectorOptions{})
	f.SendEvent("Log.entryAdded", "session-1", map[string]any{
		"entry": map[string]any{"source": "javascript", "level": "info", "text": "one"},
	})
	f.SendEvent("Log.entryAdded", "session-2", map[string]any{
		"entry": map[string]any{"source": "javascript", "level": "info", "text": "two"},
	})
	waitFor(t, func() bool { return len(collector.Console("")) == 2 })
	if got := collector.Console("target-2"); len(got) != 1 || got[0].Text != "two" {
		t.Fatalf("filtered = %+v", got)
	}
	if got := collector.Console("missing"); len(got) != 0 {
		t.Fatalf("unexpected entries: %+v", got)
	}
}

func TestCollectorClearOnNavigation(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.navigate" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"frameId": "f"}})
		_ = ws.Write(map[string]any{"method": "Page.loadEventFired", "sessionId": cmd.SessionID, "params": map[string]any{}})
		return true
	})
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	collector := NewCollector(client, CollectorOptions{})
	defer collector.Close()
	page, err := client.Attach(context.Background(), "target-1")
	if err != nil {
		t.Fatal(err)
	}
	page.SetCollector(collector)
	client.setSessionTarget(page.SessionID(), "target-1")
	f.SendEvent("Log.entryAdded", page.SessionID(), map[string]any{
		"entry": map[string]any{"source": "javascript", "level": "info", "text": "before"},
	})
	waitFor(t, func() bool { return len(collector.Console("")) == 1 })
	if _, err := page.Navigate(context.Background(), "https://example.com/", NavigateOptions{ClearEvents: true}); err != nil {
		t.Fatal(err)
	}
	if got := collector.Console(""); len(got) != 0 {
		t.Fatalf("console not cleared on navigation: %+v", got)
	}
}

func TestRedactURLOptions(t *testing.T) {
	raw := "https://user:pw@example.com/path?token=abc#frag"
	if got := redactURL(raw, false); got != "https://example.com/path" {
		t.Fatalf("redacted = %q", got)
	}
	if got := redactURL(raw, true); !strings.Contains(got, "token=abc") || strings.Contains(got, "user:pw") {
		t.Fatalf("keepQuery = %q", got)
	}
}

func TestReadEventsHonoursMaxBytes(t *testing.T) {
	f, _, collector := newCollectorFixture(t, CollectorOptions{})
	text := strings.Repeat("x", 8<<10)
	for range 10 {
		f.SendEvent("Log.entryAdded", "session-1", map[string]any{
			"entry": map[string]any{"source": "javascript", "level": "info", "text": text},
		})
	}
	waitFor(t, func() bool { return len(collector.Console("")) == 10 })
	tool := NewBrowserTool()
	tool.collector = collector
	small := tool.readEvents(browserArgs{Op: "console"})
	if !strings.Contains(small.Content, `"truncated":true`) {
		t.Fatalf("default cap should truncate 80 KiB of entries, got %d bytes", len(small.Content))
	}
	large := tool.readEvents(browserArgs{Op: "console", MaxBytes: 200000})
	if strings.Contains(large.Content, `"truncated":true`) || !strings.Contains(large.Content, `"count":10`) {
		t.Fatalf("maxBytes 200000 should return all entries, got %d bytes", len(large.Content))
	}
}

// Reading with clear removes only the entries the reply shows; the rest come
// with the next reads.
func TestReadEventsClearKeepsWhatDidNotFit(t *testing.T) {
	f, _, collector := newCollectorFixture(t, CollectorOptions{})
	for i := range 10 {
		f.SendEvent("Log.entryAdded", "session-1", map[string]any{
			"entry": map[string]any{"source": "javascript", "level": "info", "text": fmt.Sprintf("msg-%d %s", i, strings.Repeat("x", 8<<10-10))},
		})
	}
	waitFor(t, func() bool { return len(collector.Console("")) == 10 })
	tool := NewBrowserTool()
	tool.collector = collector

	type reply struct {
		Entries   []ConsoleEntry `json:"entries"`
		Count     int            `json:"count"`
		Remaining int            `json:"remaining"`
		Truncated bool           `json:"truncated"`
		Note      string         `json:"note"`
	}
	read := func(maxBytes int) (got reply) {
		result := tool.readEvents(browserArgs{Op: "console", Clear: true, MaxBytes: maxBytes})
		if err := json.Unmarshal([]byte(result.Content), &got); err != nil || got.Truncated {
			t.Fatalf("reply of %d bytes: truncated %v, %v", len(result.Content), got.Truncated, err)
		}
		return got
	}

	if got := read(100); got.Count != 0 || got.Remaining != 10 || !strings.Contains(got.Note, "maxBytes") {
		t.Fatalf("a cap too small for one entry: count %d, remaining %d, note %q", got.Count, got.Remaining, got.Note)
	}
	first := read(0)
	if first.Count == 0 || first.Count >= 10 || first.Remaining != 10-first.Count {
		t.Fatalf("first read: count %d, remaining %d", first.Count, first.Remaining)
	}
	seen := first.Entries
	for len(seen) < 10 {
		next := read(0)
		if next.Count == 0 {
			t.Fatalf("no progress after %d entries", len(seen))
		}
		seen = append(seen, next.Entries...)
	}
	for i, entry := range seen {
		if !strings.HasPrefix(entry.Text, fmt.Sprintf("msg-%d ", i)) {
			t.Fatalf("entry %d is %.8q", i, entry.Text)
		}
	}
}
