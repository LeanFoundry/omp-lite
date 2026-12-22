package ompwire

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"omp-lite/internal/agent"
	"omp-lite/internal/loop"
)

// Event is one omp session event, keyed as events.ts names its fields. Values
// are typed messages and raw JSON, so an Event marshals to omp's frame as is.
type Event map[string]any

const abortedText = "Request was aborted"

type block struct {
	kind string // text | thinking | toolCall
	text strings.Builder
	call *agent.ToolCall
	open bool
}

type current struct {
	blocks []*block
	calls  []*agent.ToolCall
	byID   map[string]*agent.ToolCall
	usage  *agent.Usage
	meta   Meta
	start  time.Time
}

// Adapter converts the loop's stream events into omp session events. One
// Adapter serves one run: Begin, then Handle for every event the loop emits,
// then End. A tool's progress callback can run on its own goroutine, so the
// methods serialize on a mutex and emit is never called concurrently.
type Adapter struct {
	meta func() Meta
	emit func(Event)
	mu   sync.Mutex

	history     []Message
	turnOpen    bool
	turnMsg     *AssistantMessage
	turnResults []Message
	cur         *current
	calls       []*agent.ToolCall // tool calls of the last assistant message
	execIdx     int               // index in calls of the call now executing
	model       string            // key of the model serving the current round
	retryOpen   bool
	retryNo     int
	unretried   bool              // the loop does not retry lastErrored; a fallback may follow
	agentOpen   bool              // agent_start was sent and no agent_end closed it
	lastErrored *AssistantMessage // latest retryable failure, not yet in history
	finalized   bool              // a final error message has ended
	scrub       func(string) string
	hold        func(string) int  // length of a trailing partial secret
	liveOut     map[string]string // raw live output so far, per tool call id
}

// liveOutTail bounds the live output sent per update, as omp's tools tail their
// partial results.
const liveOutTail = 50 * 1024

// liveScrubMargin is the raw output kept past liveOutTail, longer than any
// secret the obfuscator matches.
const liveScrubMargin = 64 * 1024

// maxHeldWord bounds the trailing word held back from a live update, so long
// output without whitespace still shows.
const maxHeldWord = 4 * 1024

// NewAdapter builds an Adapter. meta reports the model the next request uses;
// emit receives each event in order.
func NewAdapter(meta func() Meta, emit func(Event)) *Adapter {
	return &Adapter{meta: meta, emit: emit}
}

// SetScrub sets the function that obfuscates live tool output, which reaches
// the loop's callback raw. A nil function leaves the output as is.
func (a *Adapter) SetScrub(f func(string) string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.scrub = f
}

// SetHold sets the function that reports how much of the scrubbed live output
// ends partway into a known secret, so that part waits for the next chunk.
func (a *Adapter) SetHold(f func(string) int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.hold = f
}

// Begin starts a run for prompt: agent_start, turn_start and the user message.
func (a *Adapter) Begin(prompt string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.history, a.turnOpen, a.turnMsg, a.turnResults = nil, false, nil, nil
	a.cur, a.calls, a.execIdx, a.model = nil, nil, 0, ""
	a.retryOpen, a.retryNo, a.lastErrored, a.finalized = false, 0, nil, false
	a.unretried, a.liveOut = false, nil
	a.agentOpen = true
	a.emit(Event{"type": "agent_start"})
	a.startTurn()
	a.userMessage(newUser(prompt, time.Now(), false))
}

func (a *Adapter) startTurn() {
	a.emit(Event{"type": "turn_start"})
	a.turnOpen = true
}

func (a *Adapter) closeTurn() {
	if !a.turnOpen {
		return
	}
	msg := AssistantMessage{}
	if a.turnMsg != nil {
		msg = *a.turnMsg
	} else {
		msg = newAssistant(a.meta(), time.Now())
	}
	results := a.turnResults
	if results == nil {
		results = []Message{}
	}
	a.emit(Event{"type": "turn_end", "message": msg, "toolResults": results})
	a.turnOpen, a.turnMsg, a.turnResults = false, nil, nil
}

func (a *Adapter) userMessage(msg UserMessage) {
	a.emit(Event{"type": "message_start", "message": msg})
	a.emit(Event{"type": "message_end", "message": msg})
	a.history = append(a.history, msg)
}

// ensureStarted opens the assistant message of the current round.
func (a *Adapter) ensureStarted() *current {
	if a.cur != nil {
		return a.cur
	}
	if !a.agentOpen {
		a.emit(Event{"type": "agent_start"})
		a.agentOpen = true
	}
	if !a.turnOpen {
		a.startTurn()
	}
	meta := a.meta()
	a.model = meta.Key
	a.cur = &current{meta: meta, start: time.Now()}
	a.emit(Event{"type": "message_start", "message": a.snapshot("stop", "")})
	return a.cur
}

// snapshot is the assistant message as streamed so far.
func (a *Adapter) snapshot(stop, errMsg string) AssistantMessage {
	msg := newAssistant(a.cur.meta, a.cur.start)
	msg.StopReason, msg.ErrorMessage = stop, errMsg
	msg.Usage = wireUsage(a.cur.usage)
	for _, b := range a.cur.blocks {
		switch b.kind {
		case "text":
			msg.Content = append(msg.Content, TextContent{Type: "text", Text: b.text.String()})
		case "thinking":
			msg.Content = append(msg.Content, ThinkingContent{Type: "thinking", Thinking: b.text.String()})
		case "toolCall":
			msg.Content = append(msg.Content, toolCall(b.call))
		}
	}
	return msg
}

func (a *Adapter) update(index int, kind string, fields Event) {
	inner := Event{"type": kind, "contentIndex": index}
	for k, v := range fields {
		inner[k] = v
	}
	snap := a.snapshot("stop", "")
	inner["partial"] = snap
	a.emit(Event{"type": "message_update", "message": snap, "assistantMessageEvent": inner})
}

// closeBlock ends the open text or thinking block, if any.
func (a *Adapter) closeBlock() {
	if a.cur == nil || len(a.cur.blocks) == 0 {
		return
	}
	last := len(a.cur.blocks) - 1
	b := a.cur.blocks[last]
	if !b.open {
		return
	}
	b.open = false
	a.update(last, b.kind+"_end", Event{"content": b.text.String()})
}

func (a *Adapter) delta(kind, text string) {
	cur := a.ensureStarted()
	last := len(cur.blocks) - 1
	if last < 0 || cur.blocks[last].kind != kind || !cur.blocks[last].open {
		a.closeBlock()
		cur.blocks = append(cur.blocks, &block{kind: kind, open: true})
		last = len(cur.blocks) - 1
		a.update(last, kind+"_start", nil)
	}
	cur.blocks[last].text.WriteString(text)
	a.update(last, kind+"_delta", Event{"delta": text})
}

// finish ends the open assistant message with the given stop reason.
func (a *Adapter) finish(stop, errMsg string) AssistantMessage {
	a.ensureStarted()
	a.closeBlock()
	msg := a.snapshot(stop, errMsg)
	a.cur = nil
	a.emit(Event{"type": "message_end", "message": msg})
	return msg
}

// settleRetry closes the auto-retry sequence, if one is open.
func (a *Adapter) settleRetry(success bool, finalError string) {
	if a.retryOpen {
		end := Event{"type": "auto_retry_end", "success": success, "attempt": a.retryNo}
		if !success {
			end["finalError"] = finalError
		}
		a.emit(end)
		a.retryOpen = false
	}
	a.unretried = false
}

// pauseLoop ends the failed attempt's agent loop: omp's loop ends there and a
// continuation after the backoff starts the next one.
func (a *Adapter) pauseLoop() {
	messages := append(append([]Message{}, a.history...), *a.lastErrored)
	a.emit(Event{"type": "agent_end", "messages": messages, "isTerminal": false, "yielded": false})
	a.agentOpen = false
}

// startRetry announces the next attempt after a failure.
func (a *Adapter) startRetry(attempt int, delay time.Duration, errText string) {
	a.retryNo, a.retryOpen, a.unretried = attempt, true, false
	a.emit(Event{
		"type": "auto_retry_start", "attempt": attempt, "maxAttempts": a.meta().MaxRetries,
		"delayMs": int(delay / time.Millisecond), "errorMessage": errText,
	})
	a.pauseLoop()
}

func execStart(call *agent.ToolCall) Event {
	return Event{"type": "tool_execution_start", "toolCallId": call.ID, "toolName": call.Name, "args": argsObject(call.Arguments)}
}

func textResult(text string) Event {
	return Event{"content": []any{TextContent{Type: "text", Text: text}}}
}

// Handle converts one loop event.
func (a *Adapter) Handle(ev agent.StreamEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch ev.Type {
	case "text", "thinking":
		if ev.Type == "text" && ev.Model != "" {
			a.emit(Event{"type": "retry_fallback_applied", "from": a.model, "to": ev.Model, "role": "default"})
			a.model = ev.Model
			if a.unretried {
				// The fallback model gets a fresh budget, its first attempt counted.
				a.startRetry(1, 0, a.lastErrored.ErrorMessage)
			}
			return
		}
		a.delta(ev.Type, ev.Delta)
	case "tool_call":
		if ev.ToolCall == nil {
			return
		}
		cur := a.ensureStarted()
		a.closeBlock()
		// A call can arrive in pieces: merge by id, as the loop does.
		call, ok := cur.byID[ev.ToolCall.ID]
		if !ok {
			call = &agent.ToolCall{ID: ev.ToolCall.ID}
			if cur.byID == nil {
				cur.byID = map[string]*agent.ToolCall{}
			}
			cur.byID[call.ID] = call
			cur.calls = append(cur.calls, call)
			cur.blocks = append(cur.blocks, &block{kind: "toolCall", call: call})
		}
		if ev.ToolCall.Name != "" {
			call.Name = ev.ToolCall.Name
		}
		call.Arguments += ev.ToolCall.Arguments
	case "usage":
		a.ensureStarted().usage = ev.Usage
	case "done":
		cur := a.ensureStarted()
		a.closeBlock()
		for i, b := range cur.blocks {
			if b.kind == "toolCall" {
				if b.call.Arguments == "" {
					b.call.Arguments = "{}"
				}
				a.update(i, "toolcall_end", Event{"toolCall": toolCall(b.call)})
			}
		}
		calls := cur.calls
		stop := "stop"
		if len(calls) > 0 {
			stop = "toolUse"
		}
		if ev.StopReason == "length" {
			stop = "length"
		}
		msg := a.finish(stop, "")
		a.settleRetry(true, "")
		a.history = append(a.history, msg)
		a.turnMsg, a.turnResults, a.lastErrored = &msg, nil, nil
		a.calls, a.execIdx = calls, 0
		if len(calls) > 0 {
			a.emit(execStart(calls[0]))
		}
	case "tool_update":
		if ev.ToolCall != nil {
			a.emit(Event{
				"type": "tool_execution_update", "toolCallId": ev.ToolCall.ID, "toolName": ev.ToolCall.Name,
				"args": argsObject(ev.ToolCall.Arguments), "partialResult": textResult(a.liveText(ev.ToolCall.ID, ev.Delta, ev.Replace)),
			})
		}
	case "tool_result":
		if ev.ToolCall != nil {
			a.toolResult(ev)
		}
	case "steer":
		a.closeTurn()
		a.startTurn()
		text := ev.Delta
		if a.scrub != nil { // the loop reports the steer as the client wrote it
			text = a.scrub(text)
		}
		a.userMessage(newUser(text, time.Now(), true))
	case "error":
		a.streamError(ev)
	}
}

// liveText is the obfuscated live output of a tool call so far. Chunks can
// split a secret, so the text is scrubbed whole, never chunk by chunk, and only
// then is its tail kept: a cut in the raw text could leave the end of a secret
// that no longer matches. A replace update carries the whole output, so it
// supersedes what came before.
func (a *Adapter) liveText(id, chunk string, replace bool) string {
	if a.scrub == nil {
		return chunk
	}
	if a.liveOut == nil {
		a.liveOut = map[string]string{}
	}
	text := chunk
	if !replace {
		text = a.liveOut[id] + chunk
	}
	// keep a margin past the tail so a secret cut by this bound falls outside
	// the scrubbed tail that is sent
	if keep := liveOutTail + liveScrubMargin; len(text) > keep {
		text = text[len(text)-keep:]
	}
	a.liveOut[id] = text
	text = a.scrub(text)
	if len(text) > liveOutTail {
		text = text[len(text)-liveOutTail:]
		for len(text) > 0 && !utf8.RuneStart(text[0]) {
			text = text[1:]
		}
	}
	if replace { // a snapshot comes from the client, which has it all already
		return text
	}
	return text[:len(text)-a.heldBack(text)]
}

// heldBack is how much of the end of the scrubbed live output waits for the
// next chunk: the trailing word, which may be a token cut short, or the start
// of a known secret, which may span lines. The tool's result shows it all.
func (a *Adapter) heldBack(text string) int {
	n := min(len(text), maxHeldWord)
	if i := strings.LastIndexFunc(text, unicode.IsSpace); i >= 0 {
		_, size := utf8.DecodeRuneInString(text[i:])
		n = min(n, len(text)-i-size)
	}
	if a.hold != nil {
		n = max(n, a.hold(text))
	}
	for n > 0 && n < len(text) && !utf8.RuneStart(text[len(text)-n]) {
		n++
	}
	return n
}

func (a *Adapter) toolResult(ev agent.StreamEvent) {
	call := ev.ToolCall
	delete(a.liveOut, call.ID)
	end := textResult(ev.Delta)
	a.emit(Event{
		"type": "tool_execution_end", "toolCallId": call.ID, "toolName": call.Name, "result": end, "isError": ev.IsError,
	})
	msg := newToolResult(call.ID, call.Name, ev.Delta, ev.IsError, time.Now())
	a.emit(Event{"type": "message_start", "message": msg})
	a.emit(Event{"type": "message_end", "message": msg})
	a.history = append(a.history, msg)
	a.turnResults = append(a.turnResults, msg)
	a.execIdx++
	if a.execIdx < len(a.calls) {
		a.emit(execStart(a.calls[a.execIdx]))
		return
	}
	a.closeTurn()
}

func (a *Adapter) streamError(ev agent.StreamEvent) {
	aborted := ev.Error == "aborted"
	if ev.Retryable && !aborted {
		msg := a.finish("error", ev.Error)
		a.lastErrored, a.turnMsg = &msg, &msg
		a.closeTurn()
		if ev.RetryAttempt > 0 {
			a.startRetry(ev.RetryAttempt, ev.RetryDelay, ev.Error)
		} else if a.meta().MaxRetries > 0 {
			// a fallback model may follow, else End reports the failure
			a.unretried = true
		}
		return
	}
	stop, text := "error", ev.Error
	if aborted {
		stop, text = "aborted", abortedText
	}
	msg := a.finish(stop, text)
	a.settleRetry(false, text)
	a.endWithError(msg)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func (a *Adapter) endWithError(msg AssistantMessage) {
	a.history = append(a.history, msg)
	a.turnMsg, a.lastErrored, a.finalized = &msg, nil, true
}

// End closes the run. err is what the loop's turn returned: a failure is
// reported as an assistant message with stopReason error or aborted, unless
// the loop already streamed it. A paused turn (round limit) is not a failure.
func (a *Adapter) End(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var paused *loop.RoundLimitError
	if err != nil && !a.finalized && !errors.As(err, &paused) {
		text, stop := err.Error(), "error"
		if errors.Is(err, context.Canceled) {
			stop, text = "aborted", abortedText
		}
		switch {
		case a.cur == nil && a.lastErrored != nil:
			failed := *a.lastErrored
			spent := a.unretried && a.retryOpen && a.retryNo >= a.meta().MaxRetries
			switch {
			case stop == "aborted" && a.retryOpen:
				a.settleRetry(false, "Retry cancelled")
			case spent:
				attempt := a.retryNo
				a.settleRetry(false, failed.ErrorMessage)
				if text != failed.ErrorMessage {
					// the loop failed for another reason after the budget was spent
					failed.ErrorMessage = text
				} else {
					failed.ErrorMessage = fmt.Sprintf("Retry budget exhausted after %d %s: %s", attempt, plural(attempt, "retry", "retries"), failed.ErrorMessage)
				}
			default:
				a.settleRetry(false, failed.ErrorMessage)
			}
			a.endWithError(failed)
		default:
			a.endWithError(a.finish(stop, text))
		}
	}
	a.settleRetry(false, "")
	a.closeTurn()
	a.emit(Event{"type": "agent_end", "messages": a.history, "isTerminal": true, "yielded": true})
}

// Printable shapes an event for json print mode (print-mode.ts printableEvent):
// the message snapshots in message_update and the partial in its stream
// event are dropped, so the output grows linearly with the conversation.
func Printable(ev Event) Event {
	switch ev["type"] {
	case "tool_stream_update":
		return Event{"type": ev["type"], "toolCallId": ev["toolCallId"], "toolName": ev["toolName"]}
	case "message_update":
		inner, _ := ev["assistantMessageEvent"].(Event)
		out := Event{}
		switch inner["type"] {
		case "done", "error":
			out = Event{"type": inner["type"], "reason": inner["reason"]}
		default:
			for k, v := range inner {
				if k != "partial" {
					out[k] = v
				}
			}
		}
		return Event{"type": "message_update", "assistantMessageEvent": out}
	}
	return ev
}
