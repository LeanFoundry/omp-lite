package browser

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeCommand struct {
	ID        int
	Method    string
	SessionID string
	Params    json.RawMessage
}

type fakeWS struct {
	conn net.Conn
	br   *bufio.Reader
	mu   sync.Mutex
}

func (w *fakeWS) ReadCommand() (fakeCommand, error) {
	for {
		message, err := readFakeMessage(w.br)
		if err != nil {
			return fakeCommand{}, err
		}
		var envelope struct {
			ID        int             `json:"id"`
			Method    string          `json:"method"`
			SessionID string          `json:"sessionId"`
			Params    json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(message, &envelope); err != nil {
			return fakeCommand{}, err
		}
		return fakeCommand{ID: envelope.ID, Method: envelope.Method, SessionID: envelope.SessionID, Params: envelope.Params}, nil
	}
}

func readFakeMessage(br *bufio.Reader) ([]byte, error) {
	var message []byte
	for {
		fin, opcode, payload, err := readWSFrame(br)
		if err != nil {
			return nil, err
		}
		switch opcode {
		case 0x1, 0x2, 0x0:
			message = append(message, payload...)
			if fin {
				return message, nil
			}
		case 0x8:
			return nil, fmt.Errorf("closed")
		case 0x9:
			continue
		}
	}
}

func (w *fakeWS) Write(value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return w.WriteRaw(data)
}

func (w *fakeWS) WriteRaw(data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return writeWSFrame(w.conn, 0x1, data)
}

type fakeCDP struct {
	t       *testing.T
	server  *httptest.Server
	mu      sync.Mutex
	targets []TargetInfo
	version Version
	conns   []*fakeWS
	cmds    []fakeCommand
	handle  func(*fakeWS, fakeCommand) bool
	nextID  int
	nextSes int
	closed  bool
}

func newFakeCDP(t *testing.T, targets ...TargetInfo) *fakeCDP {
	t.Helper()
	f := &fakeCDP{t: t, targets: append([]TargetInfo(nil), targets...)}
	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		version := f.version
		actual := f.server.URL
		f.mu.Unlock()
		if version.Browser == "" {
			version.Browser = "FakeChrome/1.0"
		}
		if version.ProtocolVersion == "" {
			version.ProtocolVersion = "1.3"
		}
		if version.WebSocketDebuggerURL == "" {
			version.WebSocketDebuggerURL = "ws" + strings.TrimPrefix(actual, "http") + "/devtools/browser/fake"
		}
		_ = json.NewEncoder(w).Encode(version)
	})
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		targets := append([]TargetInfo(nil), f.targets...)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(targets)
	})
	mux.HandleFunc("/devtools/browser/fake", f.serveWS)
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeCDP) Close() {
	f.mu.Lock()
	f.closed = true
	conns := append([]*fakeWS(nil), f.conns...)
	f.mu.Unlock()
	for _, conn := range conns {
		conn.conn.Close()
	}
	f.server.Close()
}

func (f *fakeCDP) setHandler(handle func(*fakeWS, fakeCommand) bool) {
	f.mu.Lock()
	f.handle = handle
	f.mu.Unlock()
}

func (f *fakeCDP) serveWS(w http.ResponseWriter, r *http.Request) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	sum := sha1.Sum([]byte(key + wsGUID))
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n")
	_ = rw.Flush()
	ws := &fakeWS{conn: conn, br: rw.Reader}
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		conn.Close()
		return
	}
	f.conns = append(f.conns, ws)
	f.mu.Unlock()
	defer func() {
		conn.Close()
		f.mu.Lock()
		for i, candidate := range f.conns {
			if candidate == ws {
				f.conns = append(f.conns[:i], f.conns[i+1:]...)
				break
			}
		}
		f.mu.Unlock()
	}()
	for {
		cmd, err := ws.ReadCommand()
		if err != nil {
			return
		}
		f.mu.Lock()
		f.cmds = append(f.cmds, cmd)
		handle := f.handle
		f.mu.Unlock()
		if handle != nil && handle(ws, cmd) {
			continue
		}
		f.defaultResponse(ws, cmd)
	}
}

func (f *fakeCDP) defaultResponse(ws *fakeWS, cmd fakeCommand) {
	switch cmd.Method {
	case "Target.getTargets":
		f.mu.Lock()
		infos := make([]map[string]any, 0, len(f.targets))
		for _, target := range f.targets {
			infos = append(infos, map[string]any{
				"targetId": target.ID, "type": target.Type, "title": target.Title, "url": target.URL,
			})
		}
		f.mu.Unlock()
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"targetInfos": infos}})
	case "Target.createTarget":
		var params struct {
			URL string `json:"url"`
		}
		_ = json.Unmarshal(cmd.Params, &params)
		f.mu.Lock()
		f.nextID++
		id := fmt.Sprintf("created-%d", f.nextID)
		f.targets = append(f.targets, TargetInfo{ID: id, Type: "page", URL: params.URL})
		f.mu.Unlock()
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"targetId": id}})
	case "Target.closeTarget":
		var params struct {
			TargetID string `json:"targetId"`
		}
		_ = json.Unmarshal(cmd.Params, &params)
		f.mu.Lock()
		found := false
		for i, target := range f.targets {
			if target.ID == params.TargetID {
				f.targets = append(f.targets[:i], f.targets[i+1:]...)
				found = true
				break
			}
		}
		f.mu.Unlock()
		if !found {
			_ = ws.Write(map[string]any{"id": cmd.ID, "error": map[string]any{"code": -32000, "message": "No target with given id found"}})
			return
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"success": true}})
	case "Target.attachToTarget":
		f.mu.Lock()
		f.nextSes++
		session := fmt.Sprintf("session-%d", f.nextSes)
		f.mu.Unlock()
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"sessionId": session}})
	case "Page.getLayoutMetrics":
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{
			"cssContentSize": map[string]any{"width": 800, "height": 600},
		}})
	default:
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{}})
	}
}

func (f *fakeCDP) lastConn() *fakeWS {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.conns) == 0 {
		return nil
	}
	return f.conns[len(f.conns)-1]
}

func (f *fakeCDP) waitConn() *fakeWS {
	f.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if conn := f.lastConn(); conn != nil {
			return conn
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.t.Fatalf("fake CDP: no websocket connection")
	return nil
}

func (f *fakeCDP) SendEvent(method, sessionID string, params any) {
	f.t.Helper()
	conn := f.waitConn()
	envelope := map[string]any{"method": method, "params": params}
	if sessionID != "" {
		envelope["sessionId"] = sessionID
	}
	if err := conn.Write(envelope); err != nil {
		f.t.Fatalf("send event %s: %v", method, err)
	}
}

func (f *fakeCDP) commands() []fakeCommand {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeCommand(nil), f.cmds...)
}

func (f *fakeCDP) command(method string) (fakeCommand, bool) {
	for _, cmd := range f.commands() {
		if cmd.Method == method {
			return cmd, true
		}
	}
	return fakeCommand{}, false
}

func (f *fakeCDP) targetIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]string, 0, len(f.targets))
	for _, target := range f.targets {
		ids = append(ids, target.ID)
	}
	return ids
}
