package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"omp-lite/internal/ompwire"
)

// Options selects the rpc variant: Dialogs carries rpc-ui and --no-ui. Without
// them the server runs headless, as `--mode rpc --no-ui` does.
type Options struct {
	Dialogs *Dialogs
}

// Server is one rpc session: it reads commands, runs them and writes frames.
type Server struct {
	b    Backend
	enc  *Encoder
	opts Options
	ctx  context.Context
	host *hostTools
	ui   *Dialogs

	mu         sync.Mutex
	running    bool
	runCancel  context.CancelFunc
	runDone    chan struct{}
	compacting bool
	followUps  []queued
	steers     []queued
	tickets    []*ticket
	agentStart int
	active     bool // agent activity since the last session_settled
	polling    bool // a goroutine waits for the subagents to end
	filter     map[string]bool
	deltas     bool
	messageSeq int
	openMsgs   []string
	bashCancel map[int]context.CancelFunc
	bashSeq    int
	sequence   int
	validFrom  int

	queue  *commandQueue
	bg     sync.WaitGroup
	closed bool // input is no longer accepted; guards bg.Add against bg.Wait
}

// queued is a user message waiting for the live run; ticket is the prompt that
// carried it, if any.
type queued struct {
	text   string
	ticket *ticket
}

// ticket is a prompt whose prompt_result is still owed (rpc-prompt-results.ts).
type ticket struct {
	id      string
	hasID   bool
	starts  int // agent_start count when the prompt was accepted
	own     *outcome
	waiting bool
	acked   chan struct{} // closed once the prompt's response is written
}

type outcome struct {
	status string
	err    map[string]any
}

// command is one parsed input frame.
type command struct {
	id    string
	hasID bool
	kind  string
	raw   map[string]json.RawMessage
	seq   int
	// tickets opened by the handler; each is acked after the response is written.
	tickets []*ticket
}

// reply is a handler's outcome: a success with optional data, or an error.
type reply struct {
	data  any
	err   string
	code  string
	after func() // runs once the response is written
}

// Serve runs the rpc protocol on in and out until in ends or ctx is done, and
// returns the process exit code.
func Serve(ctx context.Context, in io.Reader, out io.Writer, b Backend, o Options) int {
	s := &Server{
		b: b, enc: NewEncoder(out), opts: o, ctx: ctx,
		bashCancel: map[int]context.CancelFunc{}, queue: newCommandQueue(),
	}
	s.host = newHostTools(s.write, b.Scrub, b.ScrubJSON)
	s.ui = o.Dialogs
	if s.ui == nil {
		s.ui = NewDialogs(false, true)
	}
	s.ui.bind(s.write, b.Scrub, b.ScrubJSON)
	return s.serve(in)
}

func (s *Server) write(frame map[string]any) {
	// a failed write means the client is gone; serve then stops on the encoder's failure
	_ = s.enc.Write(frame)
}

func (s *Server) serve(in io.Reader) int {
	s.write(map[string]any{
		"type": "ready", "protocolVersion": 1, "supportedProtocolVersions": []int{1, 2},
		"maxFrameBytes": MaxFrameBytes, "maxReassembledFrameBytes": MaxReassembledBytes,
		"supportsBashExcludeFromContext": true,
	})
	s.emitCommands()

	worker := make(chan struct{})
	go func() {
		defer close(worker)
		for c := s.queue.next(); c != nil; c = s.queue.next() {
			s.execute(c)
		}
	}()
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		err := ReadCommands(in, s.dispatch, func(message string) {
			s.write(errorFrame("", false, "parse", message, ""))
		})
		if err != nil {
			s.write(errorFrame("", false, "parse", "Failed to read commands: "+err.Error(), ""))
		}
	}()
	exit := 0
	select {
	case <-readDone:
		s.shutdown()
	case <-s.ctx.Done():
		exit = 130
		// the reader is still live: stop it feeding the queue before waiting on it
		s.shutdown()
		s.abortAndWait(true)
	case <-s.enc.Failed():
		// the client cannot be written to: cancel the run and its dialogs, then exit
		exit = 1
		s.shutdown()
		s.abortAndWait(true)
	}
	s.host.close("RPC client disconnected before host tool execution completed")
	s.ui.close("RPC client disconnected before extension UI response completed")
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		<-worker
		s.bg.Wait()
	}()
	if exit == 0 {
		// Stdin EOF lets the run finish, but a signal or a dead client still ends it.
		select {
		case <-finished:
		case <-s.ctx.Done():
			exit = 130
			s.abortAndWait(true)
		case <-s.enc.Failed():
			exit = 1
			s.abortAndWait(true)
		}
	}
	<-finished
	s.abortIfIdleTickets()
	return exit
}

// shutdown stops accepting input: a frame the reader still delivers is dropped,
// and the worker ends once the queue drains.
func (s *Server) shutdown() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.queue.close()
}

func (s *Server) emitCommands() {
	s.write(map[string]any{"type": "available_commands_update", "commands": availableCommands()})
}

func response(id string, hasID bool, command string, data any) map[string]any {
	frame := map[string]any{"type": "response", "command": command, "success": true}
	if hasID {
		frame["id"] = id
	}
	if data != nil {
		frame["data"] = data
	}
	return frame
}

func errorFrame(id string, hasID bool, command, message, code string) map[string]any {
	frame := map[string]any{"type": "response", "command": command, "success": false, "error": message}
	if hasID {
		frame["id"] = id
	}
	if code != "" {
		frame["code"] = code
	}
	return frame
}

// dispatch routes one parsed input frame (rpc-mode.ts dispatchRpcControlFrame,
// RpcInputDispatcher.dispatch).
func (s *Server) dispatch(raw json.RawMessage) {
	var frame map[string]json.RawMessage
	if err := json.Unmarshal(raw, &frame); err != nil || frame == nil {
		s.write(errorFrame("", false, "parse", "Failed to parse command: command must be a JSON object", ""))
		return
	}
	c := &command{raw: frame}
	json.Unmarshal(frame["type"], &c.kind)
	if rawID, present := frame["id"]; present {
		// the wire type of id is a string: null counts as absent, anything else is refused
		var id *string
		if err := json.Unmarshal(rawID, &id); err != nil {
			s.write(errorFrame("", false, "parse", "Failed to parse command: id must be a string", ""))
			return
		}
		if id != nil {
			c.id, c.hasID = *id, true
		}
	}
	if s.control(c) {
		return
	}
	s.accept(c)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if c.kind == "bash" {
		s.bg.Add(1)
	}
	s.mu.Unlock()
	if c.kind == "bash" {
		go func() {
			defer s.bg.Done()
			s.execute(c)
		}()
		return
	}
	s.queue.push(c)
}

// control handles the frames that answer something the server asked.
func (s *Server) control(c *command) bool {
	switch c.kind {
	case "host_tool_result", "host_tool_update":
		return s.host.handle(c.kind, c.id, c.hasID, c.raw)
	case "extension_ui_response":
		// on the reader, not the serial queue: an approval waits inside the run
		// that the worker may be waiting on
		if c.hasID {
			s.ui.respond(c.raw)
		}
		return c.hasID
	case "host_uri_result":
		return c.hasID
	}
	return false
}

// accept numbers the commands the user-input gate orders (RpcUserInputGate.accept).
func (s *Server) accept(c *command) {
	switch c.kind {
	case "abort", "abort_and_prompt", "prompt", "steer", "follow_up", "new_session", "open_session", "switch_session":
		s.mu.Lock()
		s.sequence++
		c.seq = s.sequence
		if c.kind == "abort" || c.kind == "abort_and_prompt" {
			s.validFrom = c.seq
		}
		s.mu.Unlock()
	}
}

// current reports whether an abort or session change accepted after c left it valid.
func (s *Server) current(c *command) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return c.seq == 0 || c.seq >= s.validFrom
}

func (s *Server) commit(c *command) {
	s.mu.Lock()
	if c.seq > s.validFrom {
		s.validFrom = c.seq
	}
	s.mu.Unlock()
}

// handleSafely is handle with a panic in a command or backend call turned into
// that command's error, so one failing command does not end the process.
func (s *Server) handleSafely(c *command) (r reply, err error) {
	defer func() {
		if p := recover(); p != nil {
			r, err = reply{}, fmt.Errorf("internal error: %v", p)
		}
	}()
	return s.handle(c)
}

func (s *Server) execute(c *command) {
	r, err := s.handleSafely(c)
	var frame map[string]any
	switch {
	case err != nil:
		frame = errorFrame(c.id, c.hasID, c.kind, err.Error(), "")
	case r.err != "":
		frame = errorFrame(c.id, c.hasID, c.kind, r.err, r.code)
	default:
		frame = response(c.id, c.hasID, c.kind, r.data)
	}
	s.write(frame)
	if c.kind == "negotiate_protocol" && frame["success"] == true {
		s.enc.SetVersion(r.data.(map[string]any)["protocolVersion"].(int))
	}
	for _, t := range c.tickets {
		close(t.acked)
	}
	if r.after != nil && err == nil && r.err == "" {
		r.after()
	}
}

// commandQueue runs serial commands in arrival order; it has no bound so the
// reader never waits on a slow command.
type commandQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  []*command
	closed bool
}

func newCommandQueue() *commandQueue {
	q := &commandQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// push queues c; a closed queue drops it.
func (q *commandQueue) push(c *command) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.items = append(q.items, c)
	q.mu.Unlock()
	q.cond.Signal()
}

func (q *commandQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.cond.Broadcast()
}

// next blocks for the next command; it returns nil once the queue is closed and empty.
func (q *commandQueue) next() *command {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 && !q.closed {
		q.cond.Wait()
	}
	if len(q.items) == 0 {
		return nil
	}
	c := q.items[0]
	q.items = q.items[1:]
	return c
}

// ---- events -----------------------------------------------------------------

// event forwards one session event: it stamps message ids, applies the
// client's filter and projection, writes the frame, then feeds prompt results.
func (s *Server) event(ev ompwire.Event) {
	frame := make(map[string]any, len(ev)+1)
	for k, v := range ev {
		frame[k] = v
	}
	kind, _ := frame["type"].(string)
	s.mu.Lock()
	switch kind {
	case "message_start":
		frame["messageId"] = s.mintMessage()
	case "message_update":
		if len(s.openMsgs) == 0 {
			s.mintMessage()
		}
		frame["messageId"] = s.openMsgs[len(s.openMsgs)-1]
	case "message_end":
		if n := len(s.openMsgs); n > 0 {
			frame["messageId"] = s.openMsgs[n-1]
			s.openMsgs = s.openMsgs[:n-1]
		} else {
			s.messageSeq++
			frame["messageId"] = fmt.Sprintf("msg-%d", s.messageSeq)
		}
		// only the client's own steer retires a queued one: the loop also
		// steers itself (its repeated-call redirect), and that is not a ticket's
		if m, ok := frame["message"].(ompwire.UserMessage); ok && m.Steering && len(s.steers) > 0 &&
			userText(m) == s.b.Scrub(s.steers[0].text) {
			s.steers = s.steers[1:]
		}
	case "agent_start":
		s.agentStart++
		s.active = true
	case "agent_end":
		s.openMsgs = nil
	}
	pass := s.filter == nil || s.filter[kind]
	delta := s.deltas && kind == "message_update"
	s.mu.Unlock()
	if kind == "agent_start" {
		s.enc.ResetStreamed()
	}
	if pass {
		if delta {
			frame = project(frame)
		}
		s.write(frame)
	}
	if kind == "agent_end" {
		s.enc.ResetStreamed()
		s.observeEnd(frame)
	}
}

func userText(m ompwire.UserMessage) string {
	if len(m.Content) == 1 {
		if text, ok := m.Content[0].(ompwire.TextContent); ok {
			return text.Text
		}
	}
	return ""
}

func (s *Server) mintMessage() string {
	s.messageSeq++
	id := fmt.Sprintf("msg-%d", s.messageSeq)
	s.openMsgs = append(s.openMsgs, id)
	return id
}

// observeEnd records the outcome of a run that yielded for the prompts that own it.
func (s *Server) observeEnd(frame map[string]any) {
	if frame["yielded"] != true {
		return
	}
	messages, _ := frame["messages"].([]ompwire.Message)
	result := runOutcome(messages)
	s.mu.Lock()
	defer s.mu.Unlock()
	drained := len(s.followUps) == 0 && len(s.steers) == 0
	for _, t := range s.tickets {
		switch {
		case t.waiting:
			if drained {
				t.waiting, t.own = false, &result
			}
		case t.own == nil && s.agentStart > t.starts:
			t.own = &result
		}
	}
}

func runOutcome(messages []ompwire.Message) outcome {
	for i := len(messages) - 1; i >= 0; i-- {
		msg, ok := messages[i].(ompwire.AssistantMessage)
		if !ok {
			continue
		}
		switch msg.StopReason {
		case "error":
			text := msg.ErrorMessage
			if text == "" {
				text = "Provider request failed"
			}
			return outcome{status: "error", err: map[string]any{
				"message": text, "provider": msg.Provider, "model": msg.Model,
				"retryable": strings.HasPrefix(text, "Retry budget exhausted"),
			}}
		case "aborted":
			return outcome{status: "aborted"}
		}
		return outcome{status: "completed"}
	}
	return outcome{status: "completed"}
}

// project is toDelta (rpc-session-events.ts:27-70): the delta form of a
// message_update drops the accumulated snapshots.
func project(frame map[string]any) map[string]any {
	out := make(map[string]any, len(frame))
	for k, v := range frame {
		out[k] = v
	}
	if m, ok := frame["message"].(ompwire.AssistantMessage); ok {
		out["message"] = map[string]any{"role": m.Role}
	}
	if inner, ok := frame["assistantMessageEvent"].(ompwire.Event); ok {
		out["assistantMessageEvent"] = toDelta(inner)
	}
	return out
}

func toDelta(event ompwire.Event) ompwire.Event {
	partial, _ := event["partial"].(ompwire.AssistantMessage)
	out := ompwire.Event{}
	for k, v := range event {
		if k != "partial" {
			out[k] = v
		}
	}
	kind, _ := event["type"].(string)
	index, _ := event["contentIndex"].(int)
	var block any
	if index >= 0 && index < len(partial.Content) {
		block = partial.Content[index]
	}
	switch {
	case kind == "done" || kind == "error":
		return event
	case kind == "start":
		out["message"] = partial
	case strings.HasSuffix(kind, "_delta"), kind == "toolcall_end", kind == "image_end":
	case kind == "text_end", kind == "thinking_end":
		if _, ok := block.(ompwire.TextContent); ok {
			out["block"] = map[string]any{"type": "text"}
		} else if _, ok := block.(ompwire.ThinkingContent); ok {
			out["block"] = map[string]any{"type": "thinking"}
		}
	default:
		switch b := block.(type) {
		case ompwire.TextContent:
			out["block"] = ompwire.TextContent{Type: b.Type}
		case ompwire.ThinkingContent:
			out["block"] = ompwire.ThinkingContent{Type: b.Type}
		case ompwire.ToolCall:
			b.Arguments = json.RawMessage("{}")
			out["block"] = b
		}
	}
	return out
}

// ---- prompts and runs --------------------------------------------------------

func (s *Server) begin(c *command) *ticket {
	t := &ticket{id: c.id, hasID: c.hasID, acked: make(chan struct{})}
	s.mu.Lock()
	t.starts = s.agentStart
	s.tickets = append(s.tickets, t)
	s.mu.Unlock()
	c.tickets = append(c.tickets, t)
	return t
}

// dropLocked removes t from the open tickets; it reports whether t was open.
func (s *Server) dropLocked(t *ticket) bool {
	for i, o := range s.tickets {
		if o == t {
			s.tickets = append(s.tickets[:i], s.tickets[i+1:]...)
			return true
		}
	}
	return false
}

func (s *Server) discard(t *ticket) {
	s.mu.Lock()
	s.dropLocked(t)
	s.mu.Unlock()
}

func (s *Server) settledLocked() bool {
	return !s.running && !s.compacting && len(s.followUps) == 0 && len(s.steers) == 0
}

// report closes the open ticket t with its prompt_result. A ticket already
// closed by another path writes nothing, so a prompt gets one result.
func (s *Server) report(t *ticket, agentInvoked bool, o outcome) {
	s.mu.Lock()
	open := s.dropLocked(t)
	s.mu.Unlock()
	if open {
		s.send(t, agentInvoked, o)
	}
}

// send writes the prompt_result of a ticket the caller closed, after its
// response (RpcPromptResults.#report).
func (s *Server) send(t *ticket, agentInvoked bool, o outcome) {
	<-t.acked
	frame := map[string]any{"type": "prompt_result", "agentInvoked": agentInvoked, "status": o.status}
	if t.hasID {
		frame["id"] = t.id
	}
	if o.err != nil {
		frame["error"] = o.err
	}
	frame["sessionSettled"] = s.isSettled()
	s.write(frame)
}

func anyRunning(subs []Subagent) bool {
	for _, sub := range subs {
		if sub.Status == "running" {
			return true
		}
	}
	return false
}

// start begins a run for text. The caller holds no lock; running must be false.
func (s *Server) start(text string, t *ticket) {
	ctx, cancel := context.WithCancel(s.ctx)
	done := make(chan struct{})
	s.mu.Lock()
	// with no run going, every queued steer is one an abort held back and the
	// loop no longer has, so it waits as a follow-up instead
	s.followUps = append(append([]queued(nil), s.steers...), s.followUps...)
	s.steers = nil
	s.running, s.runCancel, s.runDone = true, cancel, done
	s.mu.Unlock()
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		defer close(done)
		s.drive(ctx, cancel, text, t)
	}()
}

// runSafely runs one prompt; a panic in the backend ends that run with an
// error frame instead of the process.
func (s *Server) runSafely(ctx context.Context, text string) {
	defer func() {
		if p := recover(); p != nil {
			s.write(errorFrame("", false, "run", fmt.Sprintf("internal error: %v", p), ""))
		}
	}()
	s.b.Run(ctx, text, s.event)
}

// drive runs text and then every queued follow-up, reporting each prompt that
// owned a run as it yields.
func (s *Server) drive(ctx context.Context, cancel context.CancelFunc, text string, t *ticket) {
	defer cancel()
	for {
		s.runSafely(ctx, text)
		s.mu.Lock()
		// The loop's leftover steering goes in the same step that ends the run,
		// so a steer sent meanwhile is either dropped here and re-queued below,
		// or arrives after running is false and starts a run of its own.
		s.b.DropSteers()
		aborted := ctx.Err() != nil
		if !aborted {
			// steering the loop never delivered runs as a follow-up
			s.followUps = append(append([]queued(nil), s.steers...), s.followUps...)
			s.steers = nil
		}
		var next *queued
		if !aborted && len(s.followUps) > 0 {
			next = &s.followUps[0]
			s.followUps = s.followUps[1:]
		} else {
			s.running = false
		}
		var own *outcome
		if t != nil {
			own = t.own
			if own == nil {
				own = &outcome{status: "aborted"}
			}
		}
		var ready []*ticket
		for _, w := range s.tickets {
			if w != t && w.own != nil {
				ready = append(ready, w)
			}
		}
		s.mu.Unlock()
		if t != nil {
			s.report(t, true, *own)
		}
		for _, w := range ready {
			s.report(w, true, *w.own)
		}
		if next == nil {
			break
		}
		text, t = next.text, next.ticket
		if t != nil {
			s.mu.Lock()
			t.waiting = false
			s.mu.Unlock()
		}
	}
	s.checkSettled()
}

// checkSettled writes session_settled once per stretch of activity.
func (s *Server) checkSettled() {
	children := anyRunning(s.b.Subagents())
	s.mu.Lock()
	settled := s.active && s.settledLocked()
	switch {
	case !settled:
	case !children:
		s.active = false
	case !s.polling && !s.closed:
		// nothing else calls again when the last subagent ends
		s.polling = true
		s.bg.Add(1)
		go s.awaitSubagents()
	}
	s.mu.Unlock()
	if settled && !children {
		s.write(map[string]any{"type": "session_settled"})
	}
}

func (s *Server) awaitSubagents() {
	defer s.bg.Done()
	for closed := false; !closed && anyRunning(s.b.Subagents()); {
		time.Sleep(100 * time.Millisecond)
		s.mu.Lock()
		closed = s.closed
		s.mu.Unlock()
	}
	s.mu.Lock()
	s.polling = false
	s.mu.Unlock()
	s.checkSettled()
}

// abortAndWait cancels the live run and any running bash, and waits until the
// run has ended. With dropQueues it also drops what was queued behind the run
// (a session change, compaction or shutdown); a plain abort leaves the queued
// steers and follow-ups, as omp's abort() does (agent-session.ts:13680-13686).
func (s *Server) abortAndWait(dropQueues bool) {
	s.ui.cancelAll()
	s.mu.Lock()
	for _, cancel := range s.bashCancel {
		cancel()
	}
	cancel, done, running := s.runCancel, s.runDone, s.running
	var owed []*ticket
	if dropQueues {
		s.followUps, s.steers = nil, nil
		for _, t := range append([]*ticket(nil), s.tickets...) {
			if t.waiting && s.dropLocked(t) {
				owed = append(owed, t)
			}
		}
	}
	s.mu.Unlock()
	for _, t := range owed {
		s.send(t, true, outcome{status: "aborted"})
	}
	if running {
		cancel()
		<-done
	}
}

// resumeSteers starts a run on the steers an abort left queued: omp lets a
// queued steer wake the session after an interrupt, while follow-ups stay held
// until the next prompt (agent-session.ts:11912-11931).
func (s *Server) resumeSteers() {
	s.mu.Lock()
	if s.running || len(s.steers) == 0 || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	first := s.steers[0]
	s.followUps = append(append([]queued(nil), s.steers[1:]...), s.followUps...)
	s.steers = nil
	if first.ticket != nil {
		first.ticket.waiting = false
	}
	s.mu.Unlock()
	s.start(first.text, first.ticket)
}

// abortIfIdleTickets reports prompts that never reached a run when the input ended.
func (s *Server) abortIfIdleTickets() {
	s.mu.Lock()
	open := s.tickets
	s.tickets = nil
	s.mu.Unlock()
	for _, t := range open {
		s.send(t, true, outcome{status: "aborted"})
	}
}
