package rpc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"omp-lite/internal/ompwire"
)

const (
	defaultPageLimit = 100
	maxPageLimit     = 256
	maxPageBytes     = 768 * 1024
	maxCursorChars   = 2048
)

// thinkingLevels are the values omp's ThinkingLevel enum accepts.
var thinkingLevels = map[string]bool{
	"inherit": true, "off": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true,
}

// availableCommands is the slash-command catalog: omp-lite has /compact.
func availableCommands() []map[string]any {
	return []map[string]any{{"name": "compact", "description": "Compact the conversation", "source": "builtin"}}
}

func ok(data any) (reply, error) { return reply{data: data}, nil }

func fail(format string, args ...any) (reply, error) {
	return reply{err: fmt.Sprintf(format, args...)}, nil
}

func failCode(code, format string, args ...any) (reply, error) {
	return reply{err: fmt.Sprintf(format, args...), code: code}, nil
}

// str reads a string field; set is false when it is absent or not a string.
func (c *command) str(key string) (value string, set bool) {
	raw, present := c.raw[key]
	if !present || json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func isCompactCommand(text string) bool {
	rest, ok := strings.CutPrefix(strings.TrimSpace(text), "/compact")
	return ok && (rest == "" || rest[0] == ' ' || rest[0] == ':')
}

// hasImages reports an images field that is not an empty list.
func (c *command) hasImages() bool {
	raw, present := c.raw["images"]
	var images []any
	return present && (json.Unmarshal(raw, &images) != nil || len(images) > 0)
}

// handle runs one command (rpc-mode.ts handleCommandImpl).
func (s *Server) handle(c *command) (reply, error) {
	switch c.kind {
	case "prompt", "steer", "follow_up", "abort_and_prompt":
		// omp forwards them; omp-lite has no way to attach an image to a turn
		if c.hasImages() {
			return fail("images are not supported")
		}
	}
	switch c.kind {
	case "negotiate_protocol":
		var version float64
		raw := c.raw["protocolVersion"]
		if json.Unmarshal(raw, &version) != nil || (version != 1 && version != 2) {
			shown := "undefined"
			var text string
			if len(raw) > 0 {
				if shown = string(raw); json.Unmarshal(raw, &text) == nil {
					shown = text
				}
			}
			return fail("Unsupported RPC protocol version: %s", shown)
		}
		return ok(map[string]any{"protocolVersion": int(version)})

	case "prompt":
		message, set := c.str("message")
		if !set {
			return fail("message must be a string")
		}
		behavior, _ := c.str("streamingBehavior")
		return s.prompt(c, message, behavior)

	case "steer", "follow_up":
		message, set := c.str("message")
		if !set {
			return fail("message must be a string")
		}
		if strings.TrimSpace(message) == "" {
			return ok(nil)
		}
		s.queueOrStart(message, c.kind == "steer", nil)
		return ok(nil)

	case "abort":
		s.abortAndWait(false)
		s.resumeSteers()
		return ok(nil)

	case "abort_and_prompt":
		message, set := c.str("message")
		if !set {
			return fail("message must be a string")
		}
		s.abortAndWait(false)
		t := s.begin(c)
		if strings.TrimSpace(message) == "" || isCompactCommand(message) {
			var compactErr error
			if isCompactCommand(message) {
				_, compactErr = s.compactLocal()
			}
			s.resumeSteers()
			if compactErr != nil {
				s.discard(t)
				return reply{}, compactErr
			}
			return reply{after: func() { s.report(t, false, outcome{status: "completed"}) }}, nil
		}
		s.start(message, t)
		return ok(nil)

	case "new_session", "open_session", "switch_session":
		return s.changeSession(c)

	case "get_state":
		return ok(s.state())

	case "get_available_commands":
		return ok(map[string]any{"commands": availableCommands()})

	case "get_messages":
		messages, err := s.b.Messages()
		if err != nil {
			return reply{}, err
		}
		return ok(map[string]any{"messages": nonNil(messages)})

	case "get_messages_page":
		return s.messagesPage(c)

	case "get_last_assistant_text":
		messages, err := s.b.Messages()
		if err != nil {
			return reply{}, err
		}
		return ok(map[string]any{"text": lastAssistantText(messages)})

	case "get_entries":
		since, hasSince := "", false
		if raw, present := c.raw["since"]; present && string(raw) != "null" {
			if hasSince = json.Unmarshal(raw, &since) == nil; !hasSince {
				return fail("since must be a string")
			}
		}
		entries, err := s.b.Entries(since, hasSince)
		var unknown *UnknownSinceError
		if errors.As(err, &unknown) {
			return failCode("unknown_since", "%s", err.Error())
		} else if err != nil {
			return reply{}, err
		}
		if entries.Entries == nil {
			entries.Entries = []json.RawMessage{}
		}
		return ok(entries)

	case "set_model":
		provider, _ := c.str("provider")
		modelID, _ := c.str("modelId")
		info, err := s.b.SetModel(provider, modelID)
		if err != nil {
			return fail("Model not found: %s/%s", provider, modelID)
		}
		return ok(info)

	case "get_available_models":
		models := s.b.Models()
		if models == nil {
			models = []ModelInfo{}
		}
		return ok(map[string]any{"models": models})

	case "compact":
		s.abortAndWait(true)
		result, err := s.compactLocal()
		if err != nil {
			return reply{}, err
		}
		return ok(result)

	case "bash":
		return s.bash(c)

	case "abort_bash":
		s.mu.Lock()
		for _, cancel := range s.bashCancel {
			cancel()
		}
		s.mu.Unlock()
		return ok(nil)

	case "get_session_stats":
		return s.stats()

	case "set_event_filter":
		return s.setEventFilter(c)

	case "set_subagent_subscription":
		level, _ := c.str("level")
		if level != "off" && level != "progress" && level != "events" {
			shown := level
			if raw := c.raw["level"]; shown == "" && len(raw) > 0 {
				shown = string(raw)
			} else if len(raw) == 0 {
				shown = "undefined"
			}
			return fail("Invalid subagent subscription level: %s", shown)
		}
		// omp-lite emits no subagent events, so the level in force is always off.
		return ok(map[string]any{"level": "off"})

	case "get_subagents":
		return ok(map[string]any{"subagents": subagentSnapshots(s.b.Subagents())})

	case "cancel_subagent":
		if id, _ := c.str("subagentId"); id == "" {
			return fail("`subagentId` must be a non-empty string.")
		}
		// the runner has no per-child cancel, so no id is ever live
		return ok(map[string]any{"cancelled": false})

	case "set_ask_dialog":
		// omp opts a client in to `ask` requests for extension ui.askDialog calls;
		// omp-lite sends none, so the setting in force is always off.
		return ok(map[string]any{"enabled": false})

	case "set_host_tools":
		handlers, names, hidden, err := s.host.define(c.raw["tools"])
		if err != nil {
			return reply{}, err
		}
		if err := s.b.SetHostTools(handlers, hidden); err != nil {
			return reply{}, err
		}
		if names == nil {
			names = []string{}
		}
		return ok(map[string]any{"toolNames": names})
	}
	return fail("Unknown command: %s", c.kind)
}

func nonNil[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}

// ---- prompts --------------------------------------------------------------

// prompt admits a prompt command (rpc-mode.ts case "prompt").
func (s *Server) prompt(c *command, message, behavior string) (reply, error) {
	if strings.TrimSpace(message) == "" {
		return ok(map[string]any{"agentInvoked": false})
	}
	if isCompactCommand(message) {
		if s.busy() {
			return fail("Cannot compact while session maintenance or user work is still running")
		}
		if _, err := s.compactLocal(); err != nil {
			return reply{}, err
		}
		return ok(map[string]any{"agentInvoked": false})
	}
	t := s.begin(c)
	if !s.current(c) {
		return reply{after: func() { s.report(t, true, outcome{status: "aborted"}) }}, nil
	}
	s.mu.Lock()
	running, compacting := s.running, s.compacting
	s.mu.Unlock()
	switch {
	case compacting:
		s.discard(t)
		return fail("Cannot prompt while session maintenance or user work is still running")
	case running && behavior == "":
		s.discard(t)
		return fail("Agent is already processing. Use steer() or followUp() to queue messages, or wait for completion.")
	case running:
		s.queueOrStart(message, behavior == "steer", t)
		return ok(nil)
	}
	s.start(message, t)
	return ok(nil)
}

func (s *Server) busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running || s.compacting
}

// queueOrStart delivers a steer or follow-up: into the live run, or as a new
// run when the session is idle. A ticket waits for the queue to drain.
func (s *Server) queueOrStart(message string, steer bool, t *ticket) {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		s.start(message, t)
		return
	}
	if t != nil {
		t.waiting = true
	}
	if steer {
		s.steers = append(s.steers, queued{text: message, ticket: t})
		// under the lock: drive drops the loop's leftover in the step that ends
		// the run, so this steer is in the loop exactly while the run is live
		s.b.Steer(message)
	} else {
		s.followUps = append(s.followUps, queued{text: message, ticket: t})
	}
	s.mu.Unlock()
}

// compactLocal compacts the session as a manual compaction, framed like omp's
// manual_compaction events.
func (s *Server) compactLocal() (Compaction, error) {
	s.mu.Lock()
	s.compacting = true
	s.mu.Unlock()
	s.event(ompwire.Event{"type": "manual_compaction_start"})
	result, err := s.b.Compact(s.ctx)
	s.mu.Lock()
	s.compacting = false
	s.mu.Unlock()
	end := ompwire.Event{"type": "manual_compaction_end", "aborted": errors.Is(err, context.Canceled)}
	if err != nil {
		end["errorMessage"] = err.Error()
	}
	s.event(end)
	return result, err
}

// changeSession runs new_session, open_session and switch_session: the live
// run ends first, and the new session re-announces the commands.
func (s *Server) changeSession(c *command) (reply, error) {
	provider, hasProvider := c.str("provider")
	modelID, hasModel := c.str("modelId")
	if hasProvider != hasModel {
		return fail("provider and modelId must be given together")
	}
	if hasProvider {
		found := false
		for _, m := range s.b.Models() {
			found = found || m.Provider == provider && m.ID == modelID
		}
		if !found {
			return fail("Model not found: %s/%s", provider, modelID)
		}
	}
	dir, _ := c.str("sessionDir")
	id, _ := c.str("sessionId")
	path, hasPath := c.str("sessionPath")
	if c.kind == "switch_session" && hasPath == (id != "") {
		return fail("switch_session requires exactly one of sessionPath or sessionId")
	}
	if c.kind == "switch_session" {
		target := id
		if hasPath {
			target = path
		}
		if err := s.b.FindSession(target); err != nil {
			return fail("%v", err)
		}
	}
	// open_session starts a fresh session for an unknown id, so only a target
	// that exists but cannot be opened (ambiguous, unreadable) fails here.
	if c.kind == "open_session" && id != "" && dir == "" {
		if err := s.b.FindSession(id); err != nil && !errors.Is(err, ErrSessionNotFound) {
			return fail("%v", err)
		}
	}
	s.abortAndWait(true)
	var resumed bool
	var err error
	switch c.kind {
	case "new_session":
		err = s.b.NewSession()
	case "open_session":
		resumed, err = s.b.OpenSession(dir, id)
	default:
		if hasPath {
			id = path
		}
		resumed, err = s.b.OpenSession("", id)
	}
	if err != nil {
		return reply{}, err
	}
	if hasProvider {
		if _, err := s.b.SetModel(provider, modelID); err != nil {
			return reply{}, err
		}
	}
	s.commit(c)
	s.checkSettled()
	data := map[string]any{"cancelled": false}
	if c.kind == "open_session" {
		info := s.b.Session()
		data["resumed"], data["sessionId"] = resumed, info.ID
		if info.File != "" {
			data["sessionFile"] = info.File
		}
	}
	return reply{data: data, after: s.emitCommands}, nil
}

// ---- bash -----------------------------------------------------------------

func (s *Server) bash(c *command) (reply, error) {
	exclude := false
	if raw, present := c.raw["excludeFromContext"]; present && (string(raw) == "null" || json.Unmarshal(raw, &exclude) != nil) {
		return fail("excludeFromContext must be a boolean")
	}
	command, set := c.str("command")
	if !set {
		return fail("command must be a string")
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.mu.Lock()
	s.bashSeq++
	n := s.bashSeq
	s.bashCancel[n] = cancel
	s.mu.Unlock()
	result, err := s.b.Bash(ctx, command, exclude)
	cancel()
	s.mu.Lock()
	delete(s.bashCancel, n)
	s.mu.Unlock()
	if err != nil {
		return reply{}, err
	}
	result.Output = s.b.Scrub(result.Output)
	return ok(result)
}

// ---- state ----------------------------------------------------------------

func (s *Server) isSettled() bool {
	s.mu.Lock()
	settled := s.settledLocked()
	s.mu.Unlock()
	return settled && !anyRunning(s.b.Subagents())
}

func (s *Server) state() map[string]any {
	info := s.b.Session()
	messages, _ := s.b.Messages()
	s.mu.Lock()
	steering, followUp := texts(s.steers), texts(s.followUps)
	streaming, compacting := s.running, s.compacting
	s.mu.Unlock()
	thinking := "off"
	if thinkingLevels[info.Thinking] {
		thinking = info.Thinking
	}
	levels := []string{}
	if !info.RequiresEffort {
		levels = append(levels, "off")
	}
	for _, effort := range info.Efforts {
		if thinkingLevels[effort] && effort != "off" {
			levels = append(levels, effort)
		}
	}
	pending := anyRunning(s.b.Subagents())
	state := map[string]any{
		"sessionId": info.ID, "thinkingLevel": thinking, "configuredThinkingLevel": thinking, "thinkingLevels": levels,
		"isStreaming": streaming, "isCompacting": compacting,
		"steeringMode": "one-at-a-time", "followUpMode": "one-at-a-time", "interruptMode": "immediate",
		"autoCompactionEnabled": false, "fastModeEnabled": false, "fastModeActive": false,
		"slowModeSupported": false, "slowModeEnabled": false, "tokensPerSecond": nil,
		"messageCount": len(messages), "queuedMessageCount": len(steering) + len(followUp),
		"hasPendingAsyncWork": pending, "isSettled": !streaming && !compacting && len(steering)+len(followUp) == 0 && !pending,
		"queuedMessages": map[string]any{"steering": steering, "followUp": followUp, "liveSteered": 0},
		"todoPhases":     []any{}, "systemPrompt": []any{}, "dumpTools": []any{}, "goal": nil,
	}
	if info.Model != nil {
		state["model"] = info.Model
	}
	if info.File != "" {
		state["sessionFile"] = info.File
	}
	return state
}

func texts(items []queued) []string {
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = item.text
	}
	return out
}

func (s *Server) stats() (reply, error) {
	info := s.b.Session()
	messages, err := s.b.Messages()
	if err != nil {
		return reply{}, err
	}
	usage, err := s.b.Usage()
	if err != nil {
		return reply{}, err
	}
	var users, assistants, calls, results int
	var cost float64
	for _, m := range messages {
		switch m := m.(type) {
		case ompwire.UserMessage:
			users++
		case ompwire.AssistantMessage:
			assistants++
			cost += m.Usage.Cost.Total
			for _, block := range m.Content {
				if _, isCall := block.(ompwire.ToolCall); isCall {
					calls++
				}
			}
		case ompwire.ToolResultMessage:
			results++
		}
	}
	data := map[string]any{
		"sessionId": info.ID, "userMessages": users, "assistantMessages": assistants, "toolCalls": calls,
		"toolResults": results, "totalMessages": len(messages), "premiumRequests": 0, "cost": cost,
		"tokens": map[string]any{
			"input": usage.Input, "output": usage.Output, "cacheRead": usage.CacheRead, "cacheWrite": usage.CacheWrite,
			"total": usage.Input + usage.Output + usage.CacheRead + usage.CacheWrite, "reasoning": 0,
		},
	}
	if info.File != "" {
		data["sessionFile"] = info.File
	}
	return ok(data)
}

// lastAssistantText is agent-session.ts getLastAssistantText: the text of the
// last assistant message, skipping an aborted one without content.
func lastAssistantText(messages []ompwire.Message) any {
	for i := len(messages) - 1; i >= 0; i-- {
		m, isAssistant := messages[i].(ompwire.AssistantMessage)
		if !isAssistant || m.StopReason == "aborted" && len(m.Content) == 0 {
			continue
		}
		var text strings.Builder
		for _, block := range m.Content {
			if t, isText := block.(ompwire.TextContent); isText {
				text.WriteString(t.Text)
			}
		}
		if trimmed := strings.TrimSpace(text.String()); trimmed != "" {
			return trimmed
		}
		return nil
	}
	return nil
}

func subagentSnapshots(subs []Subagent) []map[string]any {
	out := make([]map[string]any, len(subs))
	for i, sub := range subs {
		out[i] = map[string]any{
			"id": sub.ID, "index": i, "agent": "task", "agentSource": "bundled",
			"status": sub.Status, "lastUpdate": sub.LastUpdate, "description": sub.Description,
		}
		if sub.SessionFile != "" {
			out[i]["sessionFile"] = sub.SessionFile
		}
	}
	return out
}

func (s *Server) setEventFilter(c *command) (reply, error) {
	const eventsError = "events must be null or an array of non-empty event type strings"
	raw, present := c.raw["events"]
	if !present {
		return fail(eventsError)
	}
	var events []string
	var filter map[string]bool
	if string(raw) != "null" {
		var list []any
		if json.Unmarshal(raw, &list) != nil {
			return fail(eventsError)
		}
		filter = map[string]bool{}
		events = []string{}
		for _, item := range list {
			name, isString := item.(string)
			if !isString || name == "" {
				return fail(eventsError)
			}
			if !filter[name] {
				events = append(events, name)
			}
			filter[name] = true
		}
	}
	updates := "full"
	if raw, present := c.raw["messageUpdates"]; present {
		if json.Unmarshal(raw, &updates) != nil || updates != "full" && updates != "delta" {
			return fail(`messageUpdates must be "full" or "delta"`)
		}
	}
	s.mu.Lock()
	s.filter, s.deltas = filter, updates == "delta"
	s.mu.Unlock()
	return ok(map[string]any{"events": events, "messageUpdates": updates})
}

// ---- message paging (rpc-messages.ts) ---------------------------------------

var cursorChars = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type pageCursor struct {
	Version      int     `json:"version"`
	SessionID    string  `json:"sessionId"`
	LeafID       *string `json:"leafId"`
	MessageCount int     `json:"messageCount"`
	Offset       int     `json:"offset"`
}

func decodeCursor(cursor string) (pageCursor, bool) {
	var out pageCursor
	if cursor == "" || len(cursor) > maxCursorChars || !cursorChars.MatchString(cursor) {
		return out, false
	}
	data, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || base64.RawURLEncoding.EncodeToString(data) != cursor || json.Unmarshal(data, &out) != nil {
		return out, false
	}
	valid := out.Version == 1 && out.SessionID != "" && len(out.SessionID) <= 256 &&
		(out.LeafID == nil || *out.LeafID != "" && len(*out.LeafID) <= 256) &&
		out.MessageCount >= 0 && out.Offset >= 0 && out.Offset <= out.MessageCount
	return out, valid
}

func (s *Server) messagesPage(c *command) (reply, error) {
	if s.busy() {
		return failCode("session_busy", "Cannot page messages while the session is changing")
	}
	messages, err := s.b.Messages()
	if err != nil {
		return reply{}, err
	}
	info := s.b.Session()
	limit := defaultPageLimit
	if raw, present := c.raw["limit"]; present {
		var n float64
		if json.Unmarshal(raw, &n) != nil || n != float64(int(n)) || n < 1 || n > maxPageLimit {
			return fail("RPC message page limit must be between 1 and %d", maxPageLimit)
		}
		limit = int(n)
	}
	var leaf *string
	if info.LeafID != "" {
		leaf = &info.LeafID
	}
	offset := 0
	if cursor, present := c.str("cursor"); present {
		cur, valid := decodeCursor(cursor)
		if !valid {
			return fail("Invalid RPC message cursor")
		}
		sameLeaf := cur.LeafID == nil && leaf == nil || cur.LeafID != nil && leaf != nil && *cur.LeafID == *leaf
		if cur.SessionID != info.ID || !sameLeaf || cur.MessageCount != len(messages) {
			return failCode("stale_cursor", "RPC message cursor is stale")
		}
		offset = cur.Offset
	}
	page := []ompwire.Message{}
	bytes := 2
	for offset+len(page) < len(messages) && len(page) < limit {
		raw, err := json.Marshal(messages[offset+len(page)])
		if err != nil {
			return reply{}, err
		}
		size := len(raw)
		if len(page) > 0 {
			size++
		}
		if len(page) > 0 && bytes+size > maxPageBytes {
			break
		}
		page = append(page, messages[offset+len(page)])
		bytes += size
	}
	data := map[string]any{"messages": page, "totalMessages": len(messages)}
	if next := offset + len(page); next < len(messages) {
		payload, _ := json.Marshal(pageCursor{Version: 1, SessionID: info.ID, LeafID: leaf, MessageCount: len(messages), Offset: next})
		data["nextCursor"] = base64.RawURLEncoding.EncodeToString(payload)
	}
	return ok(data)
}
