package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

type httpTransport struct {
	server Server
	client *http.Client

	// renewMu serialises session renewal so concurrent calls that all see a
	// 404 start one new session. A call that starts meanwhile waits on it, so
	// it does not go out without a session id.
	renewMu sync.RWMutex

	mu         sync.Mutex
	session    string
	protocol   string
	initParams any
}

// newHTTPTransport bounds requests by their context: ConnectTimeout for the
// handshake and the tools/call deadline in Client.Call.
func newHTTPTransport(server Server) *httpTransport {
	client := &http.Client{}
	if server.OriginLocked {
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 { // net/http's own limit, which this replaces
				return errors.New("stopped after 10 redirects")
			}
			// Each hop starts from the first request's headers.
			if req.URL.Scheme != via[0].URL.Scheme || !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				for key := range server.Headers {
					req.Header.Del(key)
				}
			}
			return nil
		}
	}
	return &httpTransport{server: server, client: client}
}

func (t *httpTransport) Call(ctx context.Context, method string, params any, onProgress ProgressFunc) (result json.RawMessage, err error) {
	id := nextRequestID()
	defer func() {
		// Tell the server to stop work on a call the client gave up on, as the
		// stdio transport does. initialize must not be cancelled.
		if err != nil && ctx.Err() != nil && method != "initialize" {
			go t.cancelCall(id)
		}
	}()
	raw, err := withProgressToken(params, id)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: raw})
	if err != nil {
		return nil, err
	}
	if method != "initialize" { // the renewal itself calls initialize
		// Wait for a renewal in progress: its new session id is not set yet.
		t.renewMu.RLock()
		t.renewMu.RUnlock()
	}
	t.mu.Lock()
	sent := t.session
	if method == "initialize" {
		t.initParams = params
	}
	t.mu.Unlock()
	resp, err := t.post(ctx, body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound && sent != "" && method != "initialize" {
		// The server no longer knows this session (it restarted): start a new
		// one and retry the call once.
		resp.Body.Close()
		if err := t.renewSession(ctx, sent); err != nil {
			return nil, fmt.Errorf("mcp %s: session expired and could not be renewed: %w", t.server.Name, err)
		}
		if resp, err = t.post(ctx, body); err != nil {
			return nil, err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, t.httpError(resp)
	}
	t.captureSession(resp)
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return t.readSSE(resp.Body, id, onProgress)
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, MaxFrameBytes+1))
	if err != nil {
		return nil, fmt.Errorf("mcp %s: read response: %w", t.server.Name, err)
	}
	if len(payload) > MaxFrameBytes {
		return nil, fmt.Errorf("mcp %s: response exceeded 8 MiB", t.server.Name)
	}
	result, matched, err := selectResponse(payload, id, onProgress, t.answerRequest)
	if err != nil {
		return nil, fmt.Errorf("mcp %s: %w", t.server.Name, err)
	}
	if !matched {
		return nil, fmt.Errorf("mcp %s: no response for request %s", t.server.Name, id)
	}
	return result, nil
}

// cancelCall posts a best-effort notifications/cancelled for request id.
func (t *httpTransport) cancelCall(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = t.Notify(ctx, "notifications/cancelled", map[string]any{"requestId": id, "reason": "canceled"})
}

// answerRequest replies to a server-initiated request on the same URL, with the
// same answers as the stdio transport. The reply is best effort.
func (t *httpTransport) answerRequest(msg rpcMessage) {
	body, err := json.Marshal(requestReply(msg))
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := t.post(ctx, body)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}

// renewSession replaces the expired session id with a new one by replaying the
// initialize handshake. A call that finds the session already replaced does
// nothing.
func (t *httpTransport) renewSession(ctx context.Context, expired string) (err error) {
	t.renewMu.Lock()
	defer t.renewMu.Unlock()
	t.mu.Lock()
	if t.session != expired {
		t.mu.Unlock()
		return nil
	}
	protocol := t.protocol
	t.session = ""
	t.protocol = ""
	params := t.initParams
	t.mu.Unlock()
	defer func() {
		if err != nil {
			// Keep the expired id: without one, no later call would get the 404
			// that starts a renewal.
			t.mu.Lock()
			t.session, t.protocol = expired, protocol
			t.mu.Unlock()
		}
	}()
	raw, err := t.Call(ctx, "initialize", params, nil)
	if err != nil {
		return err
	}
	var result struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("initialize: malformed result: %w", err)
	}
	t.setProtocol(result.ProtocolVersion)
	return t.Notify(ctx, "notifications/initialized", map[string]any{})
}

func (t *httpTransport) Notify(ctx context.Context, method string, params any) error {
	raw, err := marshalParams(params)
	if err != nil {
		return err
	}
	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", Method: method, Params: raw})
	if err != nil {
		return err
	}
	resp, err := t.post(ctx, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return t.httpError(resp)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return t.httpError(resp)
	}
	t.captureSession(resp)
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return nil
}

func (t *httpTransport) Close() error {
	t.mu.Lock()
	session := t.session
	t.session = ""
	t.mu.Unlock()
	if session == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.server.URL, nil)
	if err != nil {
		return nil
	}
	t.setHeaders(req, session)
	resp, err := t.client.Do(req)
	if err != nil {
		return nil
	}
	_ = resp.Body.Close()
	// 405 is the spec's answer from a server that does not end sessions.
	if (resp.StatusCode < 200 || resp.StatusCode >= 300) && resp.StatusCode != http.StatusMethodNotAllowed {
		return fmt.Errorf("mcp %s: session termination: HTTP %d", t.server.Name, resp.StatusCode)
	}
	return nil
}

func (t *httpTransport) post(ctx context.Context, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.server.URL, bytes.NewReader(body))
	if err != nil { // the parse error quotes parts of the URL
		return nil, fmt.Errorf("mcp %s: invalid url %s", t.server.Name, DisplayURL(t.server.URL))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	t.mu.Lock()
	session := t.session
	t.mu.Unlock()
	t.setHeaders(req, session)
	resp, err := t.client.Do(req)
	if err != nil {
		// A *url.Error spells out the whole URL.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = fmt.Errorf("%s %s: %w", urlErr.Op, DisplayURL(urlErr.URL), urlErr.Err)
		}
		return nil, fmt.Errorf("mcp %s: %w", t.server.Name, err)
	}
	return resp, nil
}

// setHeaders adds the configured headers, the session id and the negotiated
// protocol version to a request.
func (t *httpTransport) setHeaders(req *http.Request, session string) {
	for key, value := range t.server.Headers {
		req.Header.Set(key, value)
	}
	t.mu.Lock()
	protocol := t.protocol
	t.mu.Unlock()
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	if protocol != "" {
		req.Header.Set("MCP-Protocol-Version", protocol)
	}
}

func (t *httpTransport) captureSession(resp *http.Response) {
	if session := resp.Header.Get("Mcp-Session-Id"); session != "" {
		t.mu.Lock()
		t.session = session
		t.mu.Unlock()
	}
}

func (t *httpTransport) setProtocol(version string) {
	t.mu.Lock()
	t.protocol = version
	t.mu.Unlock()
}

// hideKeys takes out of a server's text what can carry a key: the path, query
// and userinfo of its URL, and the configured header values.
func (t *httpTransport) hideKeys(text string) string {
	var keys []string
	if u, err := url.Parse(t.server.URL); err == nil {
		keys = append(keys, u.RequestURI(), u.EscapedPath(), u.Path, u.RawQuery)
		for _, values := range u.Query() {
			keys = append(keys, values...)
		}
		if u.User != nil {
			password, _ := u.User.Password()
			keys = append(keys, u.User.Username(), password)
		}
	}
	for _, value := range t.server.Headers {
		_, token, _ := strings.Cut(value, " ") // "Bearer token"
		keys = append(keys, value, token)
	}
	slices.SortFunc(keys, func(a, b string) int { return len(b) - len(a) }) // a key can hold another
	for _, key := range keys {
		if len(key) >= 4 { // a shorter one would match ordinary text
			text = strings.ReplaceAll(text, key, "…")
		}
	}
	return text
}

func (t *httpTransport) httpError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	detail := strings.TrimSpace(t.hideKeys(string(body)))
	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("mcp %s: authentication required (HTTP 401); no OAuth flow is implemented", t.server.Name)
	}
	if detail != "" {
		return fmt.Errorf("mcp %s: HTTP %d: %s", t.server.Name, resp.StatusCode, truncate(detail, 300))
	}
	return fmt.Errorf("mcp %s: HTTP %d", t.server.Name, resp.StatusCode)
}

// readSSE reads a streamable-HTTP event stream until the response for id
// arrives. Progress notifications on the same stream are routed to onProgress.
func (t *httpTransport) readSSE(reader io.Reader, id string, onProgress ProgressFunc) (json.RawMessage, error) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), MaxFrameBytes)
	var data strings.Builder
	total := 0
	dispatch := func() (json.RawMessage, bool, error) {
		if data.Len() == 0 {
			return nil, false, nil
		}
		payload := data.String()
		data.Reset()
		total += len(payload)
		if total > MaxFrameBytes {
			return nil, false, errors.New("SSE stream exceeded 8 MiB")
		}
		result, matched, err := selectResponse([]byte(payload), id, onProgress, t.answerRequest)
		return result, matched, err
	}
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			result, matched, err := dispatch()
			if err != nil {
				return nil, fmt.Errorf("mcp %s: %w", t.server.Name, err)
			}
			if matched {
				return result, nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("mcp %s: read event stream: %w", t.server.Name, err)
	}
	if result, matched, err := dispatch(); err != nil {
		return nil, fmt.Errorf("mcp %s: %w", t.server.Name, err)
	} else if matched {
		return result, nil
	}
	return nil, fmt.Errorf("mcp %s: response %s did not arrive on the event stream", t.server.Name, id)
}

// selectResponse decodes one JSON-RPC payload (object or batch), routes
// progress notifications, hands server-initiated requests to onRequest, and
// returns the response matching id.
func selectResponse(payload []byte, id string, onProgress ProgressFunc, onRequest func(rpcMessage)) (json.RawMessage, bool, error) {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return nil, false, errors.New("empty JSON-RPC response")
	}
	if trimmed[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			return nil, false, fmt.Errorf("malformed JSON-RPC batch: %w", err)
		}
		// A malformed element must not hide a matching response later in the
		// batch; its error is reported only when nothing matched.
		var skipped error
		for _, item := range batch {
			result, matched, err := selectResponse(item, id, onProgress, onRequest)
			if matched {
				return result, true, err
			}
			if err != nil && skipped == nil {
				skipped = err
			}
		}
		return nil, false, skipped
	}
	var msg rpcMessage
	if err := json.Unmarshal(trimmed, &msg); err != nil {
		return nil, false, fmt.Errorf("malformed JSON-RPC message: %w", err)
	}
	if msg.Method != "" {
		if idPresent(msg.ID) && onRequest != nil {
			onRequest(msg)
			return nil, false, nil
		}
		if msg.Method == "notifications/progress" && onProgress != nil {
			var params struct {
				ProgressToken json.RawMessage `json:"progressToken"`
				Progress      *float64        `json:"progress"`
				Total         *float64        `json:"total"`
				Message       string          `json:"message"`
			}
			if json.Unmarshal(msg.Params, &params) == nil && params.Progress != nil {
				if token, ok := progressTokenOf(params.ProgressToken); ok && token == id {
					onProgress(*params.Progress, params.Total, params.Message)
				}
			}
		}
		return nil, false, nil
	}
	responseID, ok := progressTokenOf(msg.ID)
	if !ok || responseID != id {
		return nil, false, nil
	}
	if msg.Error != nil {
		return nil, true, msg.Error
	}
	return msg.Result, true, nil
}
