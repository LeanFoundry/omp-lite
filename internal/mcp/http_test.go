package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHTTPCloseSendsHeadersAndReportsStatus(t *testing.T) {
	var mu sync.Mutex
	var deletes []http.Header
	status := http.StatusUnauthorized
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodDelete {
			deletes = append(deletes, r.Header.Clone())
			w.WriteHeader(status)
		}
	}))
	defer srv.Close()
	tr := newHTTPTransport(Server{Name: "auth", Type: "http", URL: srv.URL, Headers: map[string]string{"Authorization": "Bearer t"}})
	tr.session = "sess-1"
	tr.protocol = "2025-06-18"
	err := tr.Close()
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("Close = %v, want the 401 status", err)
	}
	if len(deletes) != 1 || deletes[0].Get("Authorization") != "Bearer t" || deletes[0].Get("Mcp-Session-Id") != "sess-1" || deletes[0].Get("MCP-Protocol-Version") != "2025-06-18" {
		t.Fatalf("DELETE headers = %v", deletes)
	}
	if err := tr.Close(); err != nil || len(deletes) != 1 {
		t.Fatalf("second Close = %v after %d DELETEs, want a no-op", err, len(deletes))
	}
}

// A server that declares no tools capability is not asked for tools, so a
// prompts-only server that answers tools/list with -32601 still connects.
func TestConnectSkipsToolsListWithoutToolsCapability(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcMessage
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		switch req.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-06-18","capabilities":{"prompts":{}}}}`, req.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		default:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"method not found"}}`, req.ID)
		}
	}))
	defer srv.Close()
	client, err := Connect(context.Background(), Server{Name: "prompts", Type: "http", URL: srv.URL})
	if err != nil {
		t.Fatalf("Connect = %v, want a prompts-only server to connect with no tools", err)
	}
	defer client.Close()
	if len(client.Tools()) != 0 {
		t.Fatalf("tools = %v", client.Tools())
	}
}

func TestHTTPOversizedBodyIsReportedAsOversized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"x","result":{}}` + strings.Repeat(" ", MaxFrameBytes)))
	}))
	defer srv.Close()
	tr := newHTTPTransport(Server{Name: "huge", Type: "http", URL: srv.URL})
	_, err := tr.Call(context.Background(), "tools/call", map[string]any{}, nil)
	if err == nil || !strings.Contains(err.Error(), "exceeded 8 MiB") {
		t.Fatalf("Call = %v, want an oversized-response error", err)
	}
}

func TestSelectResponseSkipsMalformedBatchElement(t *testing.T) {
	batch := []byte(`[{"method":1},{"jsonrpc":"2.0","id":"x","result":{"ok":true}}]`)
	result, matched, err := selectResponse(batch, "x", nil, nil)
	if err != nil || !matched || string(result) != `{"ok":true}` {
		t.Fatalf("selectResponse = %s, %v, %v, want the later element's result", result, matched, err)
	}
	if _, _, err := selectResponse([]byte(`[{"method":1}]`), "x", nil, nil); err == nil {
		t.Fatal("a batch with no matching response must still report the malformed element")
	}
}

func TestHTTPCancelledCallNotifiesTheServer(t *testing.T) {
	cancelled := make(chan rpcMessage, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcMessage
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		switch req.Method {
		case "tools/call":
			<-r.Context().Done() // the work the client abandons
		case "notifications/cancelled":
			cancelled <- req
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer srv.Close()
	tr := newHTTPTransport(Server{Name: "slow", Type: "http", URL: srv.URL})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := tr.Call(ctx, "tools/call", map[string]any{}, nil); err == nil {
		t.Fatal("Call succeeded, want the context error")
	}
	select {
	case req := <-cancelled:
		var params struct {
			RequestID string `json:"requestId"`
		}
		if json.Unmarshal(req.Params, &params) != nil || !strings.HasPrefix(params.RequestID, "omp-") {
			t.Fatalf("notifications/cancelled params = %s", req.Params)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the server never received notifications/cancelled")
	}
}

// A server that pings mid-call and waits for the pong before it answers must
// get the pong over HTTP.
func TestHTTPAnswersServerPing(t *testing.T) {
	pong := make(chan rpcMessage, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcMessage
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		if req.Method == "" { // the client's reply to the ping
			pong <- req
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"srv-1\",\"method\":\"ping\"}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-pong:
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"ok\":true}}\n\n", req.ID)
		case <-time.After(3 * time.Second):
		}
	}))
	defer srv.Close()
	tr := newHTTPTransport(Server{Name: "pinger", Type: "http", URL: srv.URL})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, err := tr.Call(ctx, "tools/call", map[string]any{}, nil)
	if err != nil || string(raw) != `{"ok":true}` {
		t.Fatalf("Call = %s, %v, want the result once the ping was answered", raw, err)
	}
}

func TestHTTPExpiredSessionIsRenewed(t *testing.T) {
	var mu sync.Mutex
	valid := map[string]bool{}
	initializes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var req rpcMessage
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		reply := func(result string) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
		}
		switch req.Method {
		case "initialize":
			initializes++
			session := fmt.Sprintf("s%d", initializes)
			valid[session] = true
			w.Header().Set("Mcp-Session-Id", session)
			reply(`{"protocolVersion":"2025-06-18"}`)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		default:
			if !valid[r.Header.Get("Mcp-Session-Id")] {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if req.Method == "tools/list" {
				reply(`{"tools":[]}`)
				return
			}
			reply(`{"content":[{"type":"text","text":"ok"}]}`)
		}
	}))
	defer srv.Close()
	client, err := Connect(context.Background(), Server{Name: "restart", Type: "http", URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	mu.Lock()
	valid = map[string]bool{} // the server restarted and forgot every session
	mu.Unlock()
	result, err := client.Call(context.Background(), "echo", json.RawMessage(`{}`), nil)
	if err != nil || result.Content != "ok" {
		t.Fatalf("Call after restart = %+v, %v", result, err)
	}
	if initializes != 2 {
		t.Fatalf("initialize ran %d times, want 2", initializes)
	}
}

// A call that starts while another renews the session waits for the new id
// instead of going out without one.
func TestHTTPCallDuringSessionRenewalWaitsForTheNewSession(t *testing.T) {
	initStarted := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcMessage
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		switch req.Method {
		case "initialize":
			close(initStarted)
			<-release
			w.Header().Set("Mcp-Session-Id", "new")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-06-18"}}`, req.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		default:
			switch r.Header.Get("Mcp-Session-Id") {
			case "new":
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{}}`, req.ID)
			case "":
				w.WriteHeader(http.StatusBadRequest)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}
	}))
	defer srv.Close()
	tr := newHTTPTransport(Server{Name: "renew", Type: "http", URL: srv.URL})
	tr.session = "old"
	tr.initParams = map[string]any{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	first := make(chan error, 1)
	go func() { _, err := tr.Call(ctx, "tools/call", map[string]any{}, nil); first <- err }()
	<-initStarted // the renewal is under way
	second := make(chan error, 1)
	go func() { _, err := tr.Call(ctx, "tools/list", map[string]any{}, nil); second <- err }()
	time.Sleep(200 * time.Millisecond) // long enough for the second request to be sent
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("call that renewed the session: %v", err)
	}
	if err := <-second; err != nil {
		t.Fatalf("call during the renewal: %v", err)
	}
}

// A renewal that fails must not leave the client without a session id for
// good: the next call gets a 404 again and retries the handshake.
func TestHTTPFailedSessionRenewalIsRetriedByTheNextCall(t *testing.T) {
	var mu sync.Mutex
	valid := map[string]bool{}
	initializes, failing := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var req rpcMessage
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		reply := func(result string) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
		}
		switch req.Method {
		case "initialize":
			if failing > 0 {
				failing--
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			initializes++
			session := fmt.Sprintf("s%d", initializes)
			valid[session] = true
			w.Header().Set("Mcp-Session-Id", session)
			reply(`{"protocolVersion":"2025-06-18"}`)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		default:
			if !valid[r.Header.Get("Mcp-Session-Id")] {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if req.Method == "tools/list" {
				reply(`{"tools":[]}`)
				return
			}
			reply(`{"content":[{"type":"text","text":"ok"}]}`)
		}
	}))
	defer srv.Close()
	client, err := Connect(context.Background(), Server{Name: "flaky", Type: "http", URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	mu.Lock()
	valid = map[string]bool{} // restarted, and not ready for the first handshake
	failing = 1
	mu.Unlock()
	if _, err := client.Call(context.Background(), "echo", json.RawMessage(`{}`), nil); err == nil {
		t.Fatal("Call during the failed renewal succeeded")
	}
	result, err := client.Call(context.Background(), "echo", json.RawMessage(`{}`), nil)
	if err != nil || result.Content != "ok" {
		t.Fatalf("Call once the server is healthy = %+v, %v", result, err)
	}
}

// The errors become tool results and startup notes, so they name only the
// server's scheme and host.
func TestHTTPErrorsDoNotCarryTheServerURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close() // nothing listens: the request fails
	host := strings.TrimPrefix(srv.URL, "http://")
	for name, url := range map[string]string{
		"request": "http://user:pw-secret@" + host + "/s/path-secret/mcp?api_key=query-secret",
		"parse":   "http://user:pw/pw-secret@" + host + "/mcp",
		"escape":  "http://" + host + "/s/path-secret%zz",
	} {
		tr := newHTTPTransport(Server{Name: "keyed", Type: "http", URL: url})
		_, err := tr.Call(context.Background(), "tools/call", map[string]any{}, nil)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("%s: Call = %v, want an error without the URL's secrets", name, err)
		}
		if name == "request" && !strings.Contains(err.Error(), "http://"+host+"/…") {
			t.Fatalf("Call = %v, want the scheme and host", err)
		}
	}
}

// origin-locked headers are literal and stay with the configured origin.
func TestHTTPOriginLockedHeadersStayLiteralAndOnTheirOrigin(t *testing.T) {
	t.Setenv("LOCKED_VALUE", "from-the-environment")
	var atOrigin, elsewhere http.Header
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere = r.Header.Clone()
		var msg struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{}}`, msg.ID)
	}))
	defer other.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atOrigin = r.Header.Clone()
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	raw := fmt.Sprintf(`{"type":"http","url":%q,"headerPolicy":"origin-locked","headers":{"X-API-Key":"${LOCKED_VALUE}","Authorization":"Bearer k"}}`, origin.URL)
	server, note := parseServer("locked", json.RawMessage(raw))
	if note != nil {
		t.Fatalf("note = %+v", note)
	}
	if _, err := newHTTPTransport(server).Call(context.Background(), "tools/list", map[string]any{}, nil); err != nil {
		t.Fatal(err)
	}
	if got := atOrigin.Get("X-API-Key"); got != "${LOCKED_VALUE}" {
		t.Errorf("X-API-Key at the origin = %q, want the literal value", got)
	}
	if atOrigin.Get("Authorization") != "Bearer k" {
		t.Errorf("Authorization at the origin = %q", atOrigin.Get("Authorization"))
	}
	for _, name := range []string{"X-API-Key", "Authorization"} {
		if got := elsewhere.Get(name); got != "" {
			t.Errorf("%s reached another origin: %q", name, got)
		}
	}
}

// Many servers quote the request in an error page.
func TestHTTPErrorBodyDoesNotCarryTheKeys(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Cannot POST "+r.URL.RequestURI()+" as "+r.Header.Get("Authorization")+" ("+r.URL.Query().Get("api_key")+", "+r.URL.Path+"): bad request", http.StatusBadRequest)
	}))
	defer srv.Close()
	tr := newHTTPTransport(Server{Name: "keyed", Type: "http", URL: srv.URL + "/s/path-secret/mcp?api_key=query%20secret", Headers: map[string]string{"Authorization": "Bearer header-secret"}})
	_, err := tr.Call(context.Background(), "tools/call", map[string]any{}, nil)
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "bad request") {
		t.Fatalf("Call = %v, want the server's text without the keys", err)
	}
}
