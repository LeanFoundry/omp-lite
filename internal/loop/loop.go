// Package loop runs the native turn loop: provider stream -> transcript ->
// tool execution -> next round. Only this package mutates the transcript; the
// UI observes immutable snapshots and streamed events.
package loop

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/extension"
	"omp-lite/internal/prompts"
	"omp-lite/internal/provider"
	"omp-lite/internal/secrets"
	"omp-lite/internal/session"
	"omp-lite/internal/store"
	"omp-lite/internal/tools"
)

// Retry timing, from omp's retry.baseDelayMs (500ms) and retry.maxDelayMs
// (5 min); a provider Retry-After past retryMaxDelay skips the same-model
// retries so a fallback model can take over.
const (
	retryBaseDelay  = 500 * time.Millisecond
	retryBackoffCap = 8 * time.Second
	retryMaxDelay   = 5 * time.Minute
)

// repeatRoundLimit is omp's model.toolCallLoopGuard.threshold: once a round
// repeats the previous round's tool calls this many times in a row, every
// further repeat gets a corrective message and the turn continues.
const repeatRoundLimit = 5

// loopRedirect is omp's tool-call-loop-redirect prompt.
const loopRedirect = `<system-interrupt reason="tool_call_loop_detected">
The ` + "`%s`" + ` call pattern repeated for %d consecutive turns:
` + "`%s`" + `

Last result (truncated): ` + "`%s`" + `

NEVER repeat the ` + "`%s`" + ` call pattern this turn. Change the operation or choose a different tool. Summarize findings and yield if complete.
</system-interrupt>`

// RoundLimitError pauses a turn that is still requesting tools. It is not a
// failure: the transcript is intact and the user can send "continue".
type RoundLimitError struct {
	Rounds int
}

func (e *RoundLimitError) Error() string {
	return fmt.Sprintf("paused after %d tool rounds; send \"continue\" to keep going", e.Rounds)
}

// Deps are the immutable collaborators of one native session.
type Deps struct {
	Config   *config.Config
	Model    config.ResolvedModel
	Session  *session.Session
	Store    *store.Store
	Tools    *tools.Registry
	Models   ModelSwitcher // nil = fixed Model, no fallback
	Out      func(agent.StreamEvent)
	Approver tools.Prompter
	// KeyFor resolves a provider credential (env, models.yml, stored rows).
	// When nil the model's configured APIKey value is used verbatim.
	KeyFor func(ctx context.Context, provider string) (string, error)
	// KeyRejected records that the provider refused key (HTTP 401/403), so
	// the next KeyFor call can pick another stored credential. nil disables
	// the retry with the next key.
	KeyRejected func(provider, key string)
	// NewProvider overrides transport construction; nil uses provider.New.
	NewProvider func(config.ResolvedModel) (provider.Provider, error)
	// Events receives extension lifecycle events. Nil disables delivery.
	Events EventSink
	// Memory supplies an advisory block for the current prompt. It is
	// ephemeral: the block is added to the provider history, never to the
	// session transcript, so a recalled fact cannot overwrite the user's
	// current instruction or be stored again as user text.
	Memory MemoryContext
	// MemoryBudget bounds the advisory block in bytes; <= 0 disables recall.
	MemoryBudget int
	// Secrets swaps credential-shaped strings for placeholders before a
	// request leaves the process and restores them in tool arguments. Nil
	// disables it. Child loops share the parent's value.
	Secrets *secrets.Obfuscator
}

// MemoryContext is the loop-facing memory surface. Implementations must be
// safe to call before every provider round and must not return credentials.
type MemoryContext interface {
	PromptContext(ctx context.Context, query string, budget int) (string, error)
}

// EventSink receives ordered session/agent/tool events for extension
// subscribers. Emit must not block the turn.
type EventSink interface {
	Emit(name string, payload map[string]any)
}

// queuedSteer is one pending steering message. A literal one is loop-generated
// text built from tool arguments and results, so @-mentions in it stay text.
type queuedSteer struct {
	text    string
	literal bool
}

// Loop executes turns for one session.
type Loop struct {
	d        Deps
	model    config.ResolvedModel
	apiNanos atomic.Int64

	steerMu sync.Mutex
	steers  []queuedSteer

	modelsMu sync.Mutex // guards d.Models, which /model swaps during a turn
}

// NewLoop validates the dependency set and freezes the initial model.
func NewLoop(d Deps) (*Loop, error) {
	if d.Session == nil {
		return nil, errors.New("agent: nil session")
	}
	if d.Tools == nil {
		return nil, errors.New("agent: nil tool registry")
	}
	if d.Out == nil {
		d.Out = func(agent.StreamEvent) {}
	}
	l := &Loop{d: d, model: d.Model}
	if l.model.Key == "" && d.Models != nil {
		l.model = d.Models.Current()
	}
	if l.model.Key == "" {
		return nil, errors.New("agent: no model resolved")
	}
	return l, nil
}

// MaxRetries is how many times a retryable provider error is retried on one
// model before the fallback chain is consulted. The config default is 3; an
// explicit 0 disables same-model retries.
func (l *Loop) MaxRetries() int {
	if l.d.Config != nil {
		return l.d.Config.Retry.MaxRetries
	}
	return 3
}

// APIDuration is the cumulative time spent waiting on provider streams. The
// status line uses it for the ⇄ segment; tool time stays outside this value.
func (l *Loop) APIDuration() time.Duration {
	return time.Duration(l.apiNanos.Load())
}

// Model is the model the next turn starts with.
func (l *Loop) Model() config.ResolvedModel {
	if models := l.models(); models != nil {
		return models.Current()
	}
	return l.model
}

func (l *Loop) models() ModelSwitcher {
	l.modelsMu.Lock()
	defer l.modelsMu.Unlock()
	return l.d.Models
}

// SetOut replaces the event sink. Front ends call it before their first turn
// because the sink is bound to the UI that consumes the stream.
func (l *Loop) SetOut(out func(agent.StreamEvent)) {
	if out == nil {
		out = func(agent.StreamEvent) {}
	}
	l.d.Out = out
}

// Summarize asks the active model for a compact durable-memory summary of the
// session transcript. It is used at session end when memory.autoRetain is on;
// the caller stores only the returned summary, never the transcript.
func (l *Loop) Summarize(ctx context.Context, instruction string) (string, error) {
	model := l.Model()
	client, err := l.provider(model)
	if err != nil {
		return "", fmt.Errorf("provider %s: %w", model.API, err)
	}
	apiKey := model.APIKey
	if l.d.KeyFor != nil {
		key, err := l.d.KeyFor(ctx, model.Provider)
		if err != nil {
			return "", err
		}
		apiKey = key
	}
	records, err := l.d.Session.Snapshot()
	if err != nil {
		return "", err
	}
	history := summaryHistory(messages(records))
	user := agent.Message{
		Role:    agent.RoleUser,
		Content: []agent.ContentPart{{Type: "text", Text: instruction}},
		Time:    time.Now().UTC(),
	}
	var text strings.Builder
	req := provider.Request{
		Model:    model,
		APIKey:   apiKey,
		System:   "Extract durable memory. Return at most 1000 characters of decisions, preferences, and project facts. No transcript, tool output, credentials, or file contents. If nothing is durable, reply exactly NONE.",
		Messages: append(history, user),
		Stream: func(ev agent.StreamEvent) error {
			if ev.Type == "text" {
				text.WriteString(ev.Delta)
			}
			return nil
		},
	}
	if err := l.streamRotating(ctx, client, req); err != nil {
		return "", err
	}
	return strings.TrimSpace(text.String()), nil
}

// summaryHistory keeps the last 24 messages as plain text for the summary
// request. Tool calls and results go, because the request defines no tools and
// the cut can orphan either half of a tool round; the history then starts at
// the first user message, as providers require.
func summaryHistory(history []agent.Message) []agent.Message {
	if len(history) > 24 {
		history = history[len(history)-24:]
	}
	out := make([]agent.Message, 0, len(history))
	for _, msg := range history {
		var parts []agent.ContentPart
		for _, part := range msg.Content {
			if part.Type != "tool_call" && part.Type != "tool_result" {
				parts = append(parts, part)
			}
		}
		if len(parts) == 0 {
			continue
		}
		msg.Content = parts
		if len(out) == 0 && msg.Role != agent.RoleUser {
			continue
		}
		out = append(out, msg)
	}
	return out
}

// SetModels replaces the fallback chain, used by /model in the line and TUI
// front ends. The chain is consulted only for retryable provider failures.
func (l *Loop) provider(m config.ResolvedModel) (provider.Provider, error) {
	var client provider.Provider
	var err error
	if l.d.NewProvider != nil {
		client, err = l.d.NewProvider(m)
	} else {
		client, err = provider.New(m)
	}
	if err != nil || l.d.Secrets == nil {
		return client, err
	}
	return secretProvider{inner: client, secrets: l.d.Secrets}, nil
}

// secretProvider obfuscates the system prompt and messages of every request.
// Tools, the API key and the model pass through, as in omp.
type secretProvider struct {
	inner   provider.Provider
	secrets *secrets.Obfuscator
}

func (p secretProvider) Stream(ctx context.Context, req provider.Request) error {
	req.System = p.secrets.Obfuscate(req.System)
	req.Messages = p.secrets.Messages(req.Messages)
	return p.inner.Stream(ctx, req)
}

func (l *Loop) SetModels(m ModelSwitcher) {
	l.modelsMu.Lock()
	l.d.Models = m
	l.modelsMu.Unlock()
}

// Steer queues a user message for the running turn. The loop delivers it
// after the current tool round, or as one more round when the model has
// already answered, so the model sees it before the turn ends.
func (l *Loop) Steer(text string) {
	l.d.Secrets.ScanPrompt(text)
	l.enqueueSteer(queuedSteer{text: text})
}

// queueSteer queues a message without scanning it for pasted secrets or
// expanding @-mentions; the loop's own redirect text is not user input.
func (l *Loop) queueSteer(text string) {
	l.enqueueSteer(queuedSteer{text: text, literal: true})
}

func (l *Loop) enqueueSteer(s queuedSteer) {
	l.steerMu.Lock()
	l.steers = append(l.steers, s)
	l.steerMu.Unlock()
}

// TakeSteers removes and returns the queued messages the loop has not
// delivered, for example after a canceled turn.
func (l *Loop) TakeSteers() []string {
	var out []string
	for _, s := range l.takeSteers() {
		out = append(out, s.text)
	}
	return out
}

func (l *Loop) takeSteers() []queuedSteer {
	l.steerMu.Lock()
	defer l.steerMu.Unlock()
	out := l.steers
	l.steers = nil
	return out
}

// deliverSteers appends queued steering messages to the transcript and the
// provider history, emitting one steer event per message.
func (l *Loop) deliverSteers(history []agent.Message) ([]agent.Message, bool, error) {
	pending := l.takeSteers()
	for _, steer := range pending {
		text := steer.text
		body := text
		if !steer.literal {
			body = expandMentions(text, l.d.Session.Header().Cwd, l.d.Tools.Root())
		}
		msg := agent.Message{
			Role:    agent.RoleUser,
			Content: []agent.ContentPart{{Type: "text", Text: l.d.Secrets.Obfuscate(body)}},
			Time:    time.Now().UTC(),
		}
		if err := l.d.Session.AppendMessage(msg); err != nil {
			return history, false, fmt.Errorf("append steering message: %w", err)
		}
		history = append(history, msg)
		l.emit(agent.StreamEvent{Type: "steer", Delta: text})
	}
	return history, len(pending) > 0, nil
}

// cutOffResult answers a tool call whose arguments the output token limit cut
// off, in omp's words.
const cutOffResult = "Tool call was not executed because the assistant hit its output token limit (stop_reason: length) before the arguments could complete. Do NOT retry by re-emitting the same large payload; split the work into several smaller tool calls."

// Turn runs one user prompt to a final answer, bracketed by agent and turn
// events for extension subscribers.
func (l *Loop) Turn(ctx context.Context, prompt string) error {
	if models := l.models(); models != nil {
		models.Reset()
	}
	sessionID := l.d.Session.Header().ID
	l.event("agent_start", map[string]any{"sessionId": sessionID})
	l.event("turn_start", map[string]any{"sessionId": sessionID})
	err := l.turn(ctx, prompt)
	l.event("turn_end", map[string]any{"sessionId": sessionID, "ok": err == nil})
	l.event("agent_end", map[string]any{"sessionId": sessionID, "ok": err == nil})
	return err
}

// turn is the unbracketed turn body.
func (l *Loop) turn(ctx context.Context, prompt string) error {
	if strings.TrimSpace(prompt) == "" {
		return errors.New("agent: empty prompt")
	}
	l.d.Secrets.ScanPrompt(prompt)
	recallQuery := prompt // before @-mention expansion, which would flood the query
	prompt = l.d.Secrets.Obfuscate(expandMentions(prompt, l.d.Session.Header().Cwd, l.d.Tools.Root()))
	user := agent.Message{
		Role:    agent.RoleUser,
		Content: []agent.ContentPart{{Type: "text", Text: prompt}},
		Time:    time.Now().UTC(),
	}
	if err := l.d.Session.AppendMessage(user); err != nil {
		return fmt.Errorf("append user message: %w", err)
	}

	records, err := l.d.Session.Snapshot()
	if err != nil {
		return fmt.Errorf("read transcript: %w", err)
	}
	history := messages(records)
	if l.d.Memory != nil && l.d.MemoryBudget > 0 {
		if block, err := l.d.Memory.PromptContext(ctx, l.d.Secrets.Obfuscate(recallQuery), l.d.MemoryBudget); err == nil && strings.TrimSpace(block) != "" {
			history = append([]agent.Message{{
				Role:    agent.RoleSystem,
				Content: []agent.ContentPart{{Type: "text", Text: block}},
				Time:    time.Now().UTC(),
			}}, history...)
		}
	}

	maxRetries := l.MaxRetries()

	maxRounds := 0 // no limit
	if l.d.Config != nil {
		maxRounds = l.d.Config.MaxToolRounds
	}
	lastCalls, repeats := "", 0
	for round := 0; maxRounds <= 0 || round < maxRounds; round++ {
		model := l.Model()
		client, err := l.provider(model)
		if err != nil {
			return fmt.Errorf("provider %s: %w", model.API, err)
		}

		attempt := 0
		var assistant agent.Message
		var calls []*agent.ToolCall
		var usage *agent.Usage
		var cut bool // the response was cut at the output token limit
		for {
			assistant, calls, usage, cut, err = l.stream(ctx, client, model, history)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				l.emit(agent.StreamEvent{Type: "error", Error: "aborted", Retryable: false})
				if err := l.appendAborted(assistant); err != nil {
					return fmt.Errorf("append aborted message: %w", errors.Join(ctx.Err(), err))
				}
				return ctx.Err()
			}
			classified := provider.Classify(err)
			// The retry is decided first, so the event says what happens next.
			failed := agent.StreamEvent{Type: "error", Error: classified.Message, Retryable: classified.Retryable}
			if classified.Retryable && attempt < maxRetries && !classified.NoReplay && classified.RetryAfter <= retryMaxDelay {
				attempt++
				failed.RetryAttempt, failed.RetryDelay = attempt, retryDelay(attempt, classified.RetryAfter)
			}
			l.emit(failed)
			if !classified.Retryable {
				return err
			}
			if failed.RetryAttempt > 0 {
				if err := sleep(ctx, failed.RetryDelay); err != nil {
					return err
				}
			}
			// A model picked while this one was failing takes its place.
			next, fallback := l.Model(), false
			if next.Key == model.Key {
				if failed.RetryAttempt > 0 {
					continue
				}
				models := l.models()
				if models == nil {
					return err
				}
				if next, fallback = models.Next(classified); !fallback {
					return err
				}
			}
			model = next
			client, err = l.provider(model)
			if err != nil {
				return fmt.Errorf("provider %s: %w", model.API, err)
			}
			attempt = 0
			if fallback {
				l.emit(agent.StreamEvent{Type: "text", Delta: fmt.Sprintf("\n[fallback: %s]\n", model.Key), Model: model.Key})
			}
		}

		if len(assistant.Content) == 0 && len(calls) == 0 {
			return errors.New("agent: provider returned an empty response")
		}
		if err := l.d.Session.AppendMessage(assistant); err != nil {
			return fmt.Errorf("append assistant message: %w", err)
		}
		if usage != nil {
			if err := l.d.Session.AppendEvent(agent.StreamEvent{Type: "usage", Usage: usage}); err != nil {
				return fmt.Errorf("append usage event: %w", err)
			}
		}
		if len(calls) == 0 {
			steered, ok, err := l.deliverSteers(append(history, assistant))
			if err != nil {
				return err
			}
			if ok {
				history = steered
				round-- // the model asked for no tools: answering a steer is not a tool round
				continue
			}
			return l.finish(ctx, model, usage)
		}

		signature := callSignature(calls)
		if signature == lastCalls {
			repeats++
		} else {
			lastCalls, repeats = signature, 1
		}
		history = append(history, assistant)
		var firstResult string
		ended := false
		for i, call := range calls {
			l.event("tool_call", map[string]any{"tool": call.Name, "callId": call.ID})
			// After a cancel or a call that ends the turn the remaining calls get a cancelled result without
			// running, which keeps every tool call paired with a result.
			result := agent.ToolResult{ToolCallID: call.ID, Content: "cancelled", IsError: true}
			switch {
			case cut && !json.Valid([]byte(call.Arguments)):
				result.Content = cutOffResult
			case ctx.Err() == nil && !ended:
				result = l.runTool(ctx, call)
				ended = result.EndTurn
			}
			result.Content = l.d.Secrets.Obfuscate(result.Content)
			msg := agent.Message{
				Role: agent.RoleTool,
				Content: []agent.ContentPart{{
					Type:       "tool_result",
					ToolResult: &result,
				}},
				Time: time.Now().UTC(),
			}
			if result.Image != nil {
				msg.Content = append(msg.Content, *result.Image)
			}
			if err := l.d.Session.AppendMessage(msg); err != nil {
				return fmt.Errorf("append tool result: %w", err)
			}
			l.event("tool_result", map[string]any{"tool": call.Name, "callId": call.ID, "isError": result.IsError})
			history = append(history, msg)
			if i == 0 {
				firstResult = result.Content
			}
			l.emit(agent.StreamEvent{Type: "tool_result", Delta: result.Content, ToolCall: call, IsError: result.IsError})
		}
		if ended {
			return l.finish(ctx, model, usage)
		}
		if repeats >= repeatRoundLimit {
			l.queueSteer(fmt.Sprintf(loopRedirect, calls[0].Name, repeats, summarize(calls[0].Arguments, 400),
				cmp.Or(summarize(firstResult, 200), "(no text result)"), calls[0].Name))
		}
		if history, _, err = l.deliverSteers(history); err != nil {
			return err
		}
	}
	return &RoundLimitError{Rounds: maxRounds}
}

// appendAborted keeps the text the user saw of a cancelled answer, followed by
// the error event that marks it aborted. Thinking a signature has not closed is
// dropped; tool calls never ran and are not part of partial.
func (l *Loop) appendAborted(partial agent.Message) error {
	partial.Content = slices.DeleteFunc(partial.Content, func(p agent.ContentPart) bool {
		return p.Type == "thinking" && p.Signature == ""
	})
	if !slices.ContainsFunc(partial.Content, func(p agent.ContentPart) bool {
		return p.Type == "text" && strings.TrimSpace(p.Text) != "" // providers refuse blank text
	}) {
		return nil
	}
	if err := l.d.Session.AppendMessage(partial); err != nil {
		return err
	}
	return l.d.Session.AppendEvent(agent.StreamEvent{Type: "error", Error: "aborted"})
}

// finish records a completed turn.
func (l *Loop) finish(ctx context.Context, model config.ResolvedModel, usage *agent.Usage) error {
	if err := l.d.Session.AppendEvent(agent.StreamEvent{Type: "done", Usage: usage}); err != nil {
		return fmt.Errorf("append done event: %w", err)
	}
	if l.d.Store != nil {
		_ = l.d.Store.MarkModelUsed(ctx, model.Provider+"/"+model.Model)
	}
	return nil
}

// summarize collapses whitespace and truncates to limit runes, as omp does
// for the loop redirect.
func summarize(text string, limit int) string {
	text = strings.Join(strings.Fields(text), " ")
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return text
}

// callSignature identifies one round's tool calls by name and arguments.
func callSignature(calls []*agent.ToolCall) string {
	var b strings.Builder
	for _, call := range calls {
		b.WriteString(call.Name)
		b.WriteByte(0)
		b.WriteString(call.Arguments)
		b.WriteByte(0)
	}
	return b.String()
}

// stream performs one provider request and assembles the assistant message.
func (l *Loop) stream(ctx context.Context, client provider.Provider, model config.ResolvedModel, history []agent.Message) (agent.Message, []*agent.ToolCall, *agent.Usage, bool, error) {
	started := time.Now()
	defer func() { l.apiNanos.Add(time.Since(started).Nanoseconds()) }()
	var assistant agent.Message
	assistant.Role = agent.RoleAssistant
	assistant.Time = time.Now().UTC()

	// parts holds thinking, redacted thinking and text in arrival order, the
	// order Anthropic expects back. run is the content of the block that is
	// still growing, and runType its type.
	var parts []agent.ContentPart
	var run strings.Builder
	var runType, reasoning string
	closeRun := func() {
		if runType != "" {
			parts = append(parts, agent.ContentPart{Type: runType, Text: run.String()})
			run.Reset()
			runType = ""
		}
	}
	grow := func(kind, delta string) {
		if delta == "" {
			return
		}
		if kind != runType {
			closeRun()
			runType = kind
		}
		run.WriteString(delta)
	}
	seen := make(map[string]*agent.ToolCall)
	var order []string
	var usage *agent.Usage
	var cut bool
	var requestStart time.Time
	var firstDelta time.Time // when the first text or thinking delta arrived

	apiKey := model.APIKey
	if l.d.KeyFor != nil {
		key, err := l.d.KeyFor(ctx, model.Provider)
		if err != nil {
			return assistant, nil, nil, false, err
		}
		apiKey = key
	}
	req := provider.Request{
		Model:    model,
		APIKey:   apiKey,
		System:   prompts.Render(prompts.System(), prompts.Discover(l.d.Session.Header().Cwd)),
		Messages: history,
		Tools:    l.d.Tools.Tools(),
		Stream: func(ev agent.StreamEvent) error {
			switch ev.Type {
			case "text", "thinking":
				// A tool call is not a first token: providers emit it once the
				// whole call is assembled.
				if firstDelta.IsZero() {
					firstDelta = time.Now()
				}
			}
			switch ev.Type {
			case "text", "thinking":
				grow(ev.Type, ev.Delta)
			case "signature":
				// Kept for the transcript; not a display event. It closes the
				// block it signs, which carries no text when the API hides it.
				closeRun()
				if n := len(parts); n > 0 && parts[n-1].Type == "thinking" && parts[n-1].Signature == "" {
					parts[n-1].Signature = ev.Delta
				} else {
					parts = append(parts, agent.ContentPart{Type: "thinking", Signature: ev.Delta})
				}
				return nil
			case "redacted_thinking":
				// Kept for replay like the signature; not a display event.
				closeRun()
				parts = append(parts, agent.ContentPart{Type: "redacted_thinking", Data: ev.Delta})
				return nil
			case "reasoning":
				// Opaque reasoning items, kept like the signature.
				reasoning = ev.Delta
				return nil
			case "tool_call":
				if ev.ToolCall != nil {
					call, ok := seen[ev.ToolCall.ID]
					if !ok {
						call = &agent.ToolCall{ID: ev.ToolCall.ID, Name: ev.ToolCall.Name}
						seen[ev.ToolCall.ID] = call
						order = append(order, ev.ToolCall.ID)
					}
					if ev.ToolCall.Name != "" {
						call.Name = ev.ToolCall.Name
					}
					call.Arguments += ev.ToolCall.Arguments
				}
			case "usage":
				if ev.Usage != nil {
					usage = ev.Usage
				}
			case "done":
				cut = ev.StopReason == "length"
			case "error":
				if ev.Error != "" {
					kind := ev.ErrorKind
					if kind == "" {
						kind = "stream"
					}
					return &provider.Error{Message: ev.Error, Retryable: ev.Retryable, Kind: kind, RetryAfter: ev.RetryAfter, NoReplay: ev.NoReplay}
				}
			}
			l.emit(ev)
			return nil
		},
	}
	if err := ctx.Err(); err != nil {
		return assistant, nil, nil, false, err
	}
	// The perf clock starts here, after the key lookup and prompt rendering.
	requestStart = time.Now()
	err := l.streamRotating(ctx, client, req)
	closeRun()
	for i := range parts {
		if parts[i].Type == "thinking" || parts[i].Type == "redacted_thinking" {
			parts[i].Provider, parts[i].Model = model.Provider, model.Model
		}
	}
	if err != nil {
		// What had streamed, which a cancelled turn keeps.
		assistant.Content = parts
		return assistant, nil, nil, false, err
	}
	l.recordPerf(model, usage, requestStart, firstDelta)

	if reasoning != "" {
		// Reasoning items go on the last thinking part, or on one of their own
		// ahead of the answer.
		i := len(parts) - 1
		for i >= 0 && parts[i].Type != "thinking" {
			i--
		}
		if i < 0 {
			parts = append([]agent.ContentPart{{Type: "thinking"}}, parts...)
			i = 0
		}
		parts[i].Reasoning = json.RawMessage(reasoning)
	}
	assistant.Content = parts
	calls := make([]*agent.ToolCall, 0, len(order))
	for _, id := range order {
		call := seen[id]
		if call.Arguments == "" && !cut {
			call.Arguments = "{}"
		}
		calls = append(calls, call)
		assistant.Content = append(assistant.Content, agent.ContentPart{Type: "tool_call", ToolCall: call})
	}
	return assistant, calls, usage, cut, nil
}

// streamRotating sends req and, when the provider refuses its key as
// unauthorized, reports the key and retries with the next one KeyFor returns,
// as omp rotates to a sibling credential after a 401. Each key is tried once.
func (l *Loop) streamRotating(ctx context.Context, client provider.Provider, req provider.Request) error {
	tried := map[string]bool{}
	for {
		err := client.Stream(ctx, req)
		var perr *provider.Error
		if err == nil || l.d.KeyFor == nil || l.d.KeyRejected == nil || req.APIKey == "" ||
			!errors.As(err, &perr) || perr.Kind != "auth" {
			return err
		}
		tried[req.APIKey] = true
		l.d.KeyRejected(req.Model.Provider, req.APIKey)
		key, kerr := l.d.KeyFor(ctx, req.Model.Provider)
		if kerr != nil || key == "" || tried[key] {
			return err
		}
		req.APIKey = key
	}
}

// recordPerf folds one completed request into the shared model_perf table, as
// omp does after every assistant message. The write is best-effort and short.
func (l *Loop) recordPerf(model config.ResolvedModel, usage *agent.Usage, started, firstDelta time.Time) {
	if l.d.Store == nil || usage == nil {
		return
	}
	sample := store.ModelPerfSample{OutputTokens: usage.OutputTokens, Duration: time.Since(started)}
	if !firstDelta.IsZero() {
		sample.TTFT = firstDelta.Sub(started)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = l.d.Store.RecordModelPerf(ctx, model.Provider+"/"+model.Model, sample)
}

func (l *Loop) runTool(ctx context.Context, call *agent.ToolCall) agent.ToolResult {
	args := strings.TrimSpace(call.Arguments)
	if args == "" {
		args = "{}"
	}
	if !json.Valid([]byte(args)) {
		return agent.ToolResult{ToolCallID: call.ID, Content: "invalid tool arguments: not valid JSON", IsError: true}
	}
	if !keepsPlaceholders(call.Name) {
		if l.d.Secrets.Unrestorable(args) {
			return agent.ToolResult{ToolCallID: call.ID, IsError: true, Content: "not run: the value behind a secret placeholder in these arguments is no longer available; read it again from its source (or ask the user for it), then retry with the new placeholder"}
		}
		args = l.d.Secrets.RestoreJSON(args)
	}
	tc := &tools.Context{
		Cwd:        l.d.Session.Header().Cwd,
		SessionID:  l.d.Session.Header().ID,
		ToolCallID: call.ID,
		Artifacts:  l.d.Session.Artifacts(),
		Approver:   l.d.Approver,
		Redact:     l.d.Secrets.Obfuscate,
		Progress: func(text string) {
			l.emit(agent.StreamEvent{Type: "tool_update", Delta: text, ToolCall: call})
		},
		Snapshot: func(text string) {
			l.emit(agent.StreamEvent{Type: "tool_update", Delta: text, ToolCall: call, Replace: true})
		},
	}
	result, err := l.d.Tools.Call(ctx, call.Name, json.RawMessage(args), tc)
	if err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Content: err.Error(), IsError: true}
	}
	result.ToolCallID = call.ID
	return result
}

// keepsPlaceholders reports the tools that receive placeholders, not secrets:
// a child agent restores them itself, yield's data is printed, ask shows its question to the user as the
// model wrote it, and an extension is third-party code.
func keepsPlaceholders(tool string) bool {
	return tool == "task" || tool == "ask" || tool == "yield" || strings.HasPrefix(tool, extension.ToolPrefix)
}

func (l *Loop) emit(ev agent.StreamEvent) {
	if l.d.Out != nil {
		l.d.Out(ev)
	}
}

// event delivers one extension event; a nil sink is a no-op.
func (l *Loop) event(name string, payload map[string]any) {
	if l.d.Events != nil {
		l.d.Events.Emit(name, payload)
	}
}

func messages(records []agent.TranscriptRecord) []agent.Message {
	out := make([]agent.Message, 0, len(records))
	for _, record := range records {
		if record.Message != nil {
			out = append(out, *record.Message)
		}
	}
	return out
}

// retryDelay is omp's retry wait: retry.baseDelayMs doubled per attempt, capped
// at 8s, jittered down by up to 25%. A longer provider Retry-After wins.
func retryDelay(attempt int, retryAfter time.Duration) time.Duration {
	backoff := min(retryBaseDelay<<max(attempt-1, 0), retryBackoffCap)
	backoff = time.Duration(float64(backoff) * (1 - rand.Float64()*0.25))
	return max(backoff, retryAfter)
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
