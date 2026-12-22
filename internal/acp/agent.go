package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"omp-lite/internal/loop"
	"omp-lite/internal/ompwire"
	"omp-lite/internal/provider"
	"omp-lite/internal/tools"
)

const (
	protocolVersion = 1 // utils/src/acp/protocol.ts:13
	defaultMode     = "default"
	sessionPageSize = 50 // acp-agent.ts SESSION_PAGE_SIZE
	// maxQueuedPrompts bounds the prompts a session holds, running and queued:
	// a client that pipelines more is refused instead of growing the queue.
	maxQueuedPrompts = 32
)

// disposeWait bounds how long the end of a connection waits for running turns
// before it gives up on them.
var disposeWait = 5 * time.Second

// Model is one selectable model.
type Model struct {
	ID   string // provider/model
	Name string
}

// SessionInfo describes a stored session for session/list.
type SessionInfo struct {
	ID      string
	Cwd     string
	Updated time.Time
	Size    int64
}

// Session is one omp-lite session as the agent drives it.
type Session interface {
	ID() string
	Cwd() string
	// Run runs one prompt as one turn: every omp event goes to emit in order, and
	// the turn's error is returned. Live output is scrubbed by the session.
	Run(ctx context.Context, prompt string, emit func(ompwire.Event)) error
	// History is the transcript in omp's message shape, for session/load.
	History() ([]ompwire.Message, error)
	// Model is the provider/model the next turn uses; Models lists the choices.
	Model() string
	Models() []Model
	SetModel(id string) error
	// SetMCPServers replaces the MCP servers the client passed for the
	// session. Their tools are this session's alone, and Close stops them.
	SetMCPServers(servers []MCPServer)
	Close()
}

// MCPServer is one stdio MCP server a client asks a session to run.
type MCPServer struct {
	Name, Command string
	Args          []string
	Env           map[string]string
}

// mcpEntry is one item of mcpServers in session/new, load and resume. A stdio
// entry has no type; http and sse are not advertised.
type mcpEntry struct {
	Type, Name, Command string
	Args                []string
	Env                 []struct{ Name, Value string }
}

func mcpServers(entries []mcpEntry) ([]MCPServer, error) {
	var out []MCPServer
	for _, e := range entries {
		if e.Type != "" && e.Type != "stdio" {
			return nil, InvalidParams(fmt.Sprintf("MCP server %q: %s servers are not supported, only stdio", e.Name, e.Type))
		}
		if e.Command == "" {
			return nil, InvalidParams(fmt.Sprintf("MCP server %q has no command", e.Name))
		}
		env := map[string]string{}
		for _, v := range e.Env {
			env[v.Name] = v.Value
		}
		out = append(out, MCPServer{Name: e.Name, Command: e.Command, Args: e.Args, Env: env})
	}
	return out, nil
}

// Factory opens sessions. approver answers the gated tool calls of the session
// it is passed to.
type Factory interface {
	New(cwd string, approver tools.Prompter) (Session, error)
	Open(id, cwd string, approver tools.Prompter) (Session, error)
	// List returns the stored sessions, newest first.
	List() ([]SessionInfo, error)
}

// Options configure Serve.
type Options struct {
	Factory Factory
	Version string
	// Scrub and ScrubJSON obfuscate secrets in text and in JSON documents. Every
	// frame the agent sends passes through ScrubJSON.
	Scrub     func(string) string
	ScrubJSON func(string) string
}

// Serve speaks ACP on r and w until the client disconnects, then closes every
// session. It returns the process exit code: 0 for a disconnect, 130 when ctx
// ended first (acp-mode.ts), 1 when a write to or a read from the client failed.
func Serve(ctx context.Context, r io.Reader, w io.Writer, o Options) int {
	conn := NewConn(r, w)
	conn.Scrub = o.Scrub
	a := &Agent{conn: conn, o: o, sessions: map[string]*record{}, disposeWait: disposeWait}
	conn.Admit = a.admit
	err := conn.Serve(ctx, a.handle)
	a.dispose()
	if err != nil && ctx.Err() != nil {
		return 130
	}
	if conn.writeErr() != nil || err != nil {
		return 1
	}
	return 0
}

// Agent is the agent side of one ACP connection.
type Agent struct {
	conn *Conn
	o    Options

	mu       sync.Mutex
	sessions map[string]*record
	opening  map[string]chan struct{} // session ids being opened; closed once opened
	disposed bool                     // the connection is over: no session registers

	disposeWait time.Duration
}

// record is a session the client opened on this connection.
type record struct {
	id     string
	sess   Session
	perm   *permission
	mapper *Mapper

	mu      sync.Mutex
	closed  bool // session/close or the end of the connection came; no turn may start
	running bool
	stopped bool               // session/cancel arrived during the running turn
	cancel  context.CancelFunc // of the running turn
	turn    sync.WaitGroup     // the running turn
	tail    chan struct{}      // closed when the newest accepted prompt is done
	pending []*ticket          // accepted prompts, running or queued
}

// ticket is a prompt the agent accepted: it waits for prev (the prompt accepted
// before it), runs, then closes done. cancelled is set by session/cancel, under
// the record's mu, while the prompt has not started (acp-agent.ts
// pendingPromptDispatches).
type ticket struct {
	rec       *record
	prev      chan struct{}
	done      chan struct{}
	cancelled bool
}

type ticketKey struct{}

// enqueue accepts a prompt in arrival order. A turn that is running is
// cancelled: the new prompt runs behind it (acp-agent.ts:1271-1306). It fails
// for a closed session and for one that already holds maxQueuedPrompts.
func (r *record) enqueue() (*ticket, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, ResourceNotFound(r.id)
	}
	if len(r.pending) >= maxQueuedPrompts {
		return nil, internalError("too many prompts queued")
	}
	r.stopLocked()
	t := &ticket{rec: r, prev: r.tail, done: make(chan struct{})}
	r.tail = t.done
	r.pending = append(r.pending, t)
	return t, nil
}

func (r *record) release(t *ticket) {
	r.mu.Lock()
	for i, p := range r.pending {
		if p == t {
			r.pending = append(r.pending[:i], r.pending[i+1:]...)
			break
		}
	}
	r.mu.Unlock()
	close(t.done)
}

// stopLocked cancels the running turn, if any.
func (r *record) stopLocked() {
	if r.running {
		r.stopped = true
		r.cancel()
	}
}

// cancelAll stops the running turn and every prompt accepted but not started.
func (r *record) cancelAll() {
	for _, t := range r.pending {
		t.cancelled = true
	}
	r.stopLocked()
}

// halt ends the session's turns for good: nothing starts after it.
func (r *record) halt() {
	r.mu.Lock()
	r.closed = true
	r.cancelAll()
	r.mu.Unlock()
}

// admit runs on the connection's reader, so a prompt is accepted before any
// frame that follows it (a cancel, another prompt) is looked at.
func (a *Agent) admit(ctx context.Context, method string, raw json.RawMessage) context.Context {
	if method == "session/cancel" {
		a.cancelTurn(raw) // now, not in the handler's goroutine: it would race the prompts around it
		return ctx
	}
	if method != "session/prompt" {
		return ctx
	}
	var p promptParams
	if json.Unmarshal(raw, &p) != nil { // prompt() answers it; it must not cancel the running turn
		return ctx
	}
	rec, err := a.record(p.SessionID)
	if err != nil {
		return ctx
	}
	if t, err := rec.enqueue(); err == nil {
		return context.WithValue(ctx, ticketKey{}, t)
	}
	return ctx // prompt() asks again and answers the refusal
}

func (a *Agent) scrubJSON(s string) string {
	if a.o.ScrubJSON == nil {
		return s
	}
	return a.o.ScrubJSON(s)
}

// scrubText hides secrets in plain text.
func (a *Agent) scrubText(s string) string {
	quoted, err := json.Marshal(s)
	if err != nil || json.Unmarshal([]byte(a.scrubJSON(string(quoted))), &s) != nil {
		return ""
	}
	return s
}

func (a *Agent) handle(ctx context.Context, method string, raw json.RawMessage, notification bool) (any, error) {
	switch method {
	case "initialize":
		return a.initialize(), nil
	case "authenticate":
		var p struct {
			MethodID string `json:"methodId"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		if p.MethodID != "agent" {
			return nil, fmt.Errorf("Unknown ACP auth method: %s", p.MethodID)
		}
		return struct{}{}, nil
	case "session/new":
		return a.newSession(raw)
	case "session/load":
		return a.openSession(raw, true)
	case "session/resume":
		return a.openSession(raw, false)
	case "session/list":
		return a.list(raw)
	case "session/close":
		return a.closeSession(raw)
	case "session/set_mode":
		return a.setMode(raw)
	case "session/set_config_option":
		return a.setConfigOption(raw)
	case "session/prompt":
		return a.prompt(ctx, raw)
	case "session/cancel": // done by admit
		return nil, nil
	case "session/fork": // acp-agent.ts offers it; omp-lite has no branching
		return nil, MethodNotFound(method)
	case "$/cancel_request":
		return nil, nil
	}
	if notification {
		return nil, nil
	}
	return nil, errors.New("Unknown ACP ext method: " + method)
}

func decode(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return InvalidParams(err.Error())
	}
	return nil
}

// initialize answers as acp-agent.ts:1065-1116 does, for what omp-lite offers.
func (a *Agent) initialize() any {
	return map[string]any{
		"protocolVersion": protocolVersion,
		"agentInfo":       map[string]any{"name": "omp-lite", "title": "omp-lite", "version": a.o.Version},
		"authMethods": []any{map[string]any{
			"id": "agent", "name": "Use existing local credentials",
			"description": "Authenticate via the provider keys/OAuth state already configured under ~/.omp.",
		}},
		"agentCapabilities": map[string]any{
			"loadSession":        true,
			"mcpCapabilities":    map[string]any{"http": false, "sse": false},
			"promptCapabilities": map[string]any{"embeddedContext": true, "image": false},
			"sessionCapabilities": map[string]any{
				"list": map[string]any{}, "resume": map[string]any{}, "close": map[string]any{},
			},
		},
	}
}

func assertAbsolute(cwd string) error {
	if !filepath.IsAbs(cwd) {
		return fmt.Errorf("ACP cwd must be absolute: %s", cwd)
	}
	return nil
}

// assertMatchingCwd refuses a session that works in another directory than the
// client named: its tools would act on the wrong tree (acp-agent.ts
// #assertMatchingCwd and #openStoredSession). A symlink spelling of the same
// directory passes.
func assertMatchingCwd(sess Session, cwd string) error {
	actual := sess.Cwd()
	if actual == "" || filepath.Clean(actual) == filepath.Clean(cwd) {
		return nil
	}
	have, errHave := os.Stat(actual)
	want, errWant := os.Stat(cwd)
	if errHave == nil && errWant == nil && os.SameFile(have, want) {
		return nil
	}
	return fmt.Errorf("ACP session %s is for %s, not %s", sess.ID(), actual, cwd)
}

// register opens a session through open and records it. approver is the
// session's permission asker, bound to the session's id once it exists.
func (a *Agent) register(open func(approver tools.Prompter) (Session, error)) (*record, error) {
	mapper := &Mapper{ScrubJSON: a.o.ScrubJSON}
	perm := &permission{conn: a.conn, scrubJSON: a.o.ScrubJSON, mapper: mapper}
	sess, err := open(perm)
	if err != nil {
		return nil, err
	}
	perm.bind(sess.ID())
	mapper.Cwd = sess.Cwd()
	rec := &record{id: sess.ID(), sess: sess, perm: perm, mapper: mapper}
	a.mu.Lock()
	if a.disposed { // the connection ended while the session opened: nothing would close it
		a.mu.Unlock()
		sess.Close()
		return nil, errors.New("connection closed")
	}
	if existing := a.sessions[rec.id]; existing != nil { // opened under another name meanwhile (an id prefix)
		a.mu.Unlock()
		sess.Close()
		return existing, nil
	}
	a.sessions[rec.id] = rec
	a.mu.Unlock()
	return rec, nil
}

// openOnce returns the session id has on this connection, opening it first when
// it has none. Concurrent calls for one id open it once and share the record.
func (a *Agent) openOnce(id string, open func(approver tools.Prompter) (Session, error)) (*record, error) {
	for {
		a.mu.Lock()
		if rec := a.sessions[id]; rec != nil {
			a.mu.Unlock()
			return rec, nil
		}
		wait := a.opening[id]
		if wait == nil {
			if a.opening == nil {
				a.opening = map[string]chan struct{}{}
			}
			wait = make(chan struct{})
			a.opening[id] = wait
			a.mu.Unlock()
			rec, err := a.register(open)
			a.mu.Lock()
			if err == nil && a.sessions[id] == nil { // opened by an alias (an id prefix or a path): it answers to it too
				a.sessions[id] = rec
			}
			delete(a.opening, id)
			a.mu.Unlock()
			close(wait)
			return rec, err
		}
		a.mu.Unlock()
		<-wait
	}
}

func (a *Agent) record(id string) (*record, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if rec := a.sessions[id]; rec != nil {
		return rec, nil
	}
	return nil, ResourceNotFound(id)
}

func (a *Agent) newSession(raw json.RawMessage) (any, error) {
	var p struct {
		Cwd        string     `json:"cwd"`
		MCPServers []mcpEntry `json:"mcpServers"`
	}
	if err := decode(raw, &p); err != nil {
		return nil, err
	}
	if err := assertAbsolute(p.Cwd); err != nil {
		return nil, err
	}
	servers, err := mcpServers(p.MCPServers)
	if err != nil {
		return nil, err
	}
	rec, err := a.register(func(approver tools.Prompter) (Session, error) { return a.o.Factory.New(p.Cwd, approver) })
	if err != nil {
		return nil, err
	}
	rec.sess.SetMCPServers(servers)
	return map[string]any{"sessionId": rec.id, "configOptions": configOptions(rec.sess), "modes": modeState()}, nil
}

// openSession serves session/load (replay true) and session/resume.
func (a *Agent) openSession(raw json.RawMessage, replay bool) (any, error) {
	var p struct {
		SessionID  string     `json:"sessionId"`
		Cwd        string     `json:"cwd"`
		MCPServers []mcpEntry `json:"mcpServers"`
	}
	if err := decode(raw, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" { // the factory would create one
		return nil, InvalidParams("sessionId is required")
	}
	if err := assertAbsolute(p.Cwd); err != nil {
		return nil, err
	}
	servers, err := mcpServers(p.MCPServers)
	if err != nil {
		return nil, err
	}
	rec, err := a.openOnce(p.SessionID, func(approver tools.Prompter) (Session, error) {
		sess, err := a.o.Factory.Open(p.SessionID, p.Cwd, approver)
		if err != nil {
			return nil, err
		}
		if err := assertMatchingCwd(sess, p.Cwd); err != nil {
			sess.Close()
			return nil, err
		}
		return sess, nil
	})
	if err != nil {
		return nil, err
	}
	if err := assertMatchingCwd(rec.sess, p.Cwd); err != nil { // loaded earlier on this connection
		return nil, err
	}
	rec.mu.Lock()
	busy := len(rec.pending) > 0
	rec.mu.Unlock()
	if busy { // a replay would interleave with the live turn's updates, new MCP servers would stop its own
		return nil, InvalidParams("session " + p.SessionID + " has a prompt in progress")
	}
	if replay {
		history, err := rec.sess.History()
		if err != nil {
			return nil, err
		}
		for _, u := range (&Mapper{Cwd: rec.sess.Cwd(), ScrubJSON: a.o.ScrubJSON}).Replay(history) {
			a.update(rec.id, u)
		}
	}
	rec.sess.SetMCPServers(servers)
	return map[string]any{"configOptions": configOptions(rec.sess), "modes": modeState()}, nil
}

func (a *Agent) list(raw json.RawMessage) (any, error) {
	var p struct {
		Cwd    string  `json:"cwd"`
		Cursor *string `json:"cursor"`
	}
	if err := decode(raw, &p); err != nil {
		return nil, err
	}
	if p.Cwd != "" {
		if err := assertAbsolute(p.Cwd); err != nil {
			return nil, err
		}
	}
	offset := 0
	if p.Cursor != nil && *p.Cursor != "" {
		n, err := strconv.Atoi(*p.Cursor)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("Invalid ACP session cursor: %s", *p.Cursor)
		}
		offset = n
	}
	stored, err := a.o.Factory.List()
	if err != nil {
		return nil, err
	}
	var matching []SessionInfo
	for _, info := range stored {
		if p.Cwd == "" || filepath.Clean(info.Cwd) == filepath.Clean(p.Cwd) {
			matching = append(matching, info)
		}
	}
	if offset > len(matching) {
		offset = len(matching)
	}
	page := matching[offset:min(offset+sessionPageSize, len(matching))]
	infos := make([]any, 0, len(page))
	for _, info := range page {
		infos = append(infos, map[string]any{
			"sessionId": info.ID, "cwd": info.Cwd,
			"updatedAt": info.Updated.UTC().Format("2006-01-02T15:04:05.000Z"),
			"_meta":     map[string]any{"size": info.Size},
		})
	}
	out := map[string]any{"sessions": infos}
	if next := offset + len(page); next < len(matching) {
		out["nextCursor"] = strconv.Itoa(next)
	}
	return out, nil
}

func (a *Agent) closeSession(raw json.RawMessage) (any, error) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := decode(raw, &p); err != nil {
		return nil, err
	}
	a.mu.Lock()
	rec := a.sessions[p.SessionID]
	for key, r := range a.sessions { // the real id and every alias
		if r == rec {
			delete(a.sessions, key)
		}
	}
	a.mu.Unlock()
	if rec != nil {
		rec.halt()
		ended := make(chan struct{})
		go func() { rec.turn.Wait(); close(ended) }()
		select {
		case <-ended:
		case <-time.After(a.disposeWait): // a turn that ignores its context: answer anyway
		}
		rec.sess.Close()
	}
	return struct{}{}, nil
}

func (a *Agent) cancelTurn(raw json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if decode(raw, &p) != nil {
		return
	}
	if rec, err := a.record(p.SessionID); err == nil {
		rec.mu.Lock()
		rec.cancelAll()
		rec.mu.Unlock()
	}
}

func modeState() any {
	return map[string]any{"availableModes": []any{defaultModeInfo()}, "currentModeId": defaultMode}
}

func defaultModeInfo() any {
	return map[string]any{"id": defaultMode, "name": "Default", "description": "Standard ACP headless mode"}
}

// configOptions are the selectors a client may change (acp-agent.ts
// buildConfigOptions without thinking).
func configOptions(sess Session) []any {
	options := []any{map[string]any{
		"id": "mode", "name": "Mode", "category": "mode", "type": "select", "currentValue": defaultMode,
		"options": []any{map[string]any{"value": defaultMode, "name": "Default", "description": "Standard ACP headless mode"}},
	}}
	if models := sess.Models(); len(models) > 0 {
		current := sess.Model()
		if current == "" {
			current = models[0].ID
		}
		choices := make([]any, len(models))
		for i, m := range models {
			choices[i] = map[string]any{"value": m.ID, "name": m.Name, "description": m.ID}
		}
		options = append(options, map[string]any{
			"id": "model", "name": "Model", "category": "model", "type": "select", "currentValue": current, "options": choices,
		})
	}
	return options
}

func (a *Agent) setMode(raw json.RawMessage) (any, error) {
	var p struct {
		SessionID string `json:"sessionId"`
		ModeID    string `json:"modeId"`
	}
	if err := decode(raw, &p); err != nil {
		return nil, err
	}
	rec, err := a.record(p.SessionID)
	if err != nil {
		return nil, err
	}
	if p.ModeID != defaultMode {
		return nil, fmt.Errorf("Unsupported ACP mode: %s", p.ModeID)
	}
	a.update(rec.id, Update{"sessionUpdate": "current_mode_update", "currentModeId": defaultMode})
	a.update(rec.id, Update{"sessionUpdate": "config_option_update", "configOptions": configOptions(rec.sess)})
	return struct{}{}, nil
}

func (a *Agent) setConfigOption(raw json.RawMessage) (any, error) {
	var p struct {
		SessionID string `json:"sessionId"`
		ConfigID  string `json:"configId"`
		Value     any    `json:"value"`
	}
	if err := decode(raw, &p); err != nil {
		return nil, err
	}
	rec, err := a.record(p.SessionID)
	if err != nil {
		return nil, err
	}
	if _, isBool := p.Value.(bool); isBool {
		return nil, fmt.Errorf("Unsupported boolean ACP config option: %s", p.ConfigID)
	}
	value, _ := p.Value.(string)
	switch p.ConfigID {
	case "mode":
		if value != defaultMode {
			return nil, fmt.Errorf("Unsupported ACP mode: %s", value)
		}
		a.update(rec.id, Update{"sessionUpdate": "current_mode_update", "currentModeId": defaultMode})
	case "model":
		known := false
		for _, m := range rec.sess.Models() {
			known = known || m.ID == value
		}
		if !known {
			return nil, fmt.Errorf("Unknown ACP model: %s", value)
		}
		if err := rec.sess.SetModel(value); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("Unknown ACP config option: %s", p.ConfigID)
	}
	options := configOptions(rec.sess)
	a.update(rec.id, Update{"sessionUpdate": "config_option_update", "configOptions": options})
	return map[string]any{"configOptions": options}, nil
}

// promptBlock is one content block of session/prompt.
type promptBlock struct {
	Type     string  `json:"type"`
	Text     string  `json:"text"`
	URI      string  `json:"uri"`
	Name     *string `json:"name"`
	Title    *string `json:"title"`
	Resource *struct {
		URI  string  `json:"uri"`
		Text *string `json:"text"`
	} `json:"resource"`
}

// promptParams is the body of session/prompt.
type promptParams struct {
	SessionID string        `json:"sessionId"`
	Prompt    []promptBlock `json:"prompt"`
}

// promptText joins the blocks as acp-agent.ts convertPromptBlocks does, except
// that an image, which omp-lite does not take, leaves a marker.
func promptText(blocks []promptBlock) string {
	var parts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			parts = append(parts, b.Text)
		case "resource":
			switch {
			case b.Resource != nil && b.Resource.Text != nil:
				parts = append(parts, *b.Resource.Text)
			case b.Resource != nil:
				parts = append(parts, "[embedded resource: "+b.Resource.URI+"]")
			}
		case "resource_link":
			switch {
			case b.Title != nil:
				parts = append(parts, *b.Title)
			case b.Name != nil:
				parts = append(parts, *b.Name)
			default:
				parts = append(parts, b.URI)
			}
		case "image":
			parts = append(parts, "[image omitted]")
		case "audio":
			parts = append(parts, "[audio omitted]")
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n\n"))
}

func (a *Agent) prompt(ctx context.Context, raw json.RawMessage) (any, error) {
	// The reader accepted the prompt (admit); its place in the queue is held
	// until this returns, whatever happens to it.
	t, _ := ctx.Value(ticketKey{}).(*ticket)
	if t != nil {
		defer t.rec.release(t)
	}
	var p promptParams
	if err := decode(raw, &p); err != nil {
		return nil, err
	}
	rec, err := a.record(p.SessionID)
	if err != nil {
		return nil, err
	}
	if t == nil || t.rec != rec { // called without the reader's admission
		var err error
		if t, err = rec.enqueue(); err != nil {
			return nil, err
		}
		defer rec.release(t)
	}
	if t.prev != nil {
		select {
		case <-t.prev:
		case <-ctx.Done():
		}
		// select picks at random when both are ready: once the connection is
		// gone, the turn ahead may still be unwinding, so never start
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	rec.mu.Lock()
	switch {
	case rec.closed:
		rec.mu.Unlock()
		return nil, ResourceNotFound(p.SessionID)
	case t.cancelled: // session/cancel came before the turn could start
		rec.mu.Unlock()
		return map[string]any{"stopReason": "cancelled"}, nil
	}
	rec.running, rec.stopped, rec.cancel = true, false, cancel
	rec.turn.Add(1)
	rec.mu.Unlock()

	lastStop := ""
	runErr := rec.sess.Run(turnCtx, promptText(p.Prompt), func(ev ompwire.Event) {
		if msg, ok := ev["message"].(ompwire.AssistantMessage); ok && ev["type"] == "message_end" {
			lastStop = msg.StopReason
		}
		rec.perm.track(ev)
		for _, u := range rec.mapper.Updates(ev) {
			a.update(rec.id, u)
		}
	})

	for _, u := range rec.mapper.CloseOpen() { // a call the turn left without a result
		a.update(rec.id, u)
	}

	rec.mu.Lock()
	stopped := rec.stopped
	rec.running, rec.cancel = false, nil
	rec.mu.Unlock()
	rec.turn.Done()

	var paused *loop.RoundLimitError
	switch {
	case stopped || errors.Is(runErr, context.Canceled):
		return map[string]any{"stopReason": "cancelled"}, nil
	case runErr == nil && lastStop == "length":
		return map[string]any{"stopReason": "max_tokens"}, nil
	case runErr == nil:
		return map[string]any{"stopReason": "end_turn"}, nil
	case errors.As(runErr, &paused):
		return map[string]any{"stopReason": "max_turn_requests"}, nil
	}
	failure := provider.Classify(runErr)
	if failure.Kind == "unknown" { // a local failure (transcript, empty prompt): name the cause
		return nil, internalError(runErr.Error())
	}
	providerID, model, _ := strings.Cut(rec.sess.Model(), "/")
	return nil, &RequestError{
		Code: -32603, Message: "Internal error: Provider request failed: " + a.scrubText(failure.Message),
		Data: map[string]any{"provider": providerID, "model": model},
	}
}

// update sends one session/update. The whole frame is scrubbed as JSON, so a
// secret in any string (text, rawInput, rawOutput, a title) is hidden.
func (a *Agent) update(sessionID string, u Update) {
	line, err := marshal(map[string]any{"sessionId": sessionID, "update": u})
	if err != nil {
		return
	}
	a.conn.Notify("session/update", json.RawMessage(a.scrubJSON(strings.TrimSuffix(string(line), "\n"))))
}

// dispose closes every session once the connection is over. Turns that do not
// end within disposeWait are left behind: the process is exiting.
func (a *Agent) dispose() {
	a.mu.Lock()
	records := a.sessions
	a.sessions = map[string]*record{}
	a.disposed = true
	a.mu.Unlock()
	unique := make(map[*record]bool, len(records)) // an alias maps to the record of its real id
	for id, rec := range records {
		if unique[rec] {
			delete(records, id)
		}
		unique[rec] = true
	}
	for _, rec := range records {
		rec.halt()
	}
	deadline := time.NewTimer(a.disposeWait)
	defer deadline.Stop()
	type waiting struct {
		rec   *record
		ended chan struct{}
	}
	var all []waiting
	for _, rec := range records {
		ended := make(chan struct{})
		go func() { rec.turn.Wait(); close(ended) }()
		all = append(all, waiting{rec, ended})
	}
	expired := false
	for _, w := range all {
		if !expired {
			select {
			case <-w.ended:
				w.rec.sess.Close()
				continue
			case <-deadline.C:
				expired = true
			}
		}
		select { // after the deadline, still close the sessions whose turns have ended
		case <-w.ended:
			w.rec.sess.Close()
		default:
		}
	}
}
