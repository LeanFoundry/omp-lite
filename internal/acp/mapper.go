package acp

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"omp-lite/internal/ompwire"
)

// textLimit caps one text block of a tool update (acp-event-mapper.ts ACP_TEXT_LIMIT).
const textLimit = 4000

// Update is the body of one session/update notification.
type Update = map[string]any

// ToolKind is the ACP kind of a tool (acp-event-mapper.ts mapToolKind).
func ToolKind(tool string) string {
	switch tool {
	case "read":
		return "read"
	case "write", "edit":
		return "edit"
	case "delete":
		return "delete"
	case "move":
		return "move"
	case "bash", "shell", "exec", "eval":
		return "execute"
	case "grep", "glob", "ast_grep":
		return "search"
	case "web_search":
		return "fetch"
	case "todo":
		return "think"
	}
	return "other"
}

// Mapper turns the omp events of one session into session updates
// (mapAgentSessionEventToAcpSessionUpdates). Events arrive one at a time.
type Mapper struct {
	// Cwd resolves relative tool paths into the absolute locations ACP needs.
	Cwd string
	// ScrubJSON obfuscates a JSON document; tool arguments pass through it before
	// a title or location is cut from them. Nil leaves them as they are.
	ScrubJSON func(string) string

	args        map[string]json.RawMessage // scrubbed arguments of the calls in flight
	textEmitted bool                       // text of the open assistant message was streamed
}

func chunk(kind, text string) Update {
	return Update{"sessionUpdate": kind, "content": map[string]any{"type": "text", "text": text}}
}

// Updates maps one event; most events make none.
func (m *Mapper) Updates(ev ompwire.Event) []Update {
	switch ev["type"] {
	case "message_start":
		if _, ok := ev["message"].(ompwire.AssistantMessage); ok {
			m.textEmitted = false
		}
	case "message_update":
		inner, _ := ev["assistantMessageEvent"].(ompwire.Event)
		text, _ := inner["delta"].(string)
		if text == "" {
			return nil
		}
		switch inner["type"] {
		case "text_delta":
			m.textEmitted = true
			return []Update{chunk("agent_message_chunk", text)}
		case "thinking_delta":
			return []Update{chunk("agent_thought_chunk", text)}
		}
	case "message_end":
		msg, ok := ev["message"].(ompwire.AssistantMessage)
		if !ok {
			return nil
		}
		text := ""
		switch {
		case msg.StopReason == "error" && msg.ErrorMessage != "":
			text = msg.ErrorMessage
		case !m.textEmitted:
			var b strings.Builder
			for _, part := range msg.Content {
				if t, ok := part.(ompwire.TextContent); ok {
					b.WriteString(t.Text)
				}
			}
			text = b.String()
		}
		if text == "" {
			return nil
		}
		m.textEmitted = true
		return []Update{chunk("agent_message_chunk", text)}
	case "tool_execution_start":
		id, _ := ev["toolCallId"].(string)
		tool, _ := ev["toolName"].(string)
		return []Update{m.start(id, tool, rawArgs(ev["args"]))}
	case "tool_execution_update":
		id, _ := ev["toolCallId"].(string)
		tool, _ := ev["toolName"].(string)
		if _, known := m.args[id]; !known {
			if m.args == nil {
				m.args = map[string]json.RawMessage{}
			}
			m.args[id] = m.scrub(rawArgs(ev["args"]))
		}
		return []Update{m.progress(id, tool, "in_progress", ev["partialResult"])}
	case "tool_execution_end":
		id, _ := ev["toolCallId"].(string)
		tool, _ := ev["toolName"].(string)
		status := "completed"
		if failed, _ := ev["isError"].(bool); failed {
			status = "failed"
		}
		update := m.progress(id, tool, status, ev["result"])
		delete(m.args, id)
		return []Update{update}
	}
	return nil
}

// Replay is the transcript of a loaded session as updates.
func (m *Mapper) Replay(history []ompwire.Message) []Update {
	var out []Update
	var calls []ompwire.ToolCall
	for _, msg := range history {
		switch msg := msg.(type) {
		case ompwire.UserMessage:
			for _, part := range msg.Content {
				if t, ok := part.(ompwire.TextContent); ok && t.Text != "" {
					out = append(out, chunk("user_message_chunk", t.Text))
				}
			}
		case ompwire.AssistantMessage:
			for _, part := range msg.Content {
				switch part := part.(type) {
				case ompwire.TextContent:
					if part.Text != "" {
						out = append(out, chunk("agent_message_chunk", part.Text))
					}
				case ompwire.ThinkingContent:
					if strings.TrimSpace(part.Thinking) != "" {
						out = append(out, chunk("agent_thought_chunk", part.Thinking))
					}
				case ompwire.ToolCall:
					calls = append(calls, part)
					out = append(out, m.Updates(ompwire.Event{
						"type": "tool_execution_start", "toolCallId": part.ID, "toolName": part.Name, "args": part.Arguments,
					})...)
				}
			}
		case ompwire.ToolResultMessage:
			out = append(out, m.Updates(ompwire.Event{
				"type": "tool_execution_end", "toolCallId": msg.ToolCallID, "toolName": msg.ToolName,
				"result": ompwire.Event{"content": msg.Content}, "isError": msg.IsError,
			})...)
		}
	}
	for _, call := range calls { // the transcript ended before the call's result
		if _, open := m.args[call.ID]; open {
			out = append(out, m.Updates(ompwire.Event{
				"type": "tool_execution_end", "toolCallId": call.ID, "toolName": call.Name,
				"result": ompwire.Event{"content": []any{}}, "isError": true,
			})...)
		}
	}
	return out
}

// CloseOpen fails the calls that started but never ended, as a turn that stopped
// between a call's start and its result leaves them.
func (m *Mapper) CloseOpen() []Update {
	var out []Update
	for _, id := range slices.Sorted(maps.Keys(m.args)) {
		out = append(out, m.progress(id, "", "failed", ompwire.Event{"content": []any{}}))
		delete(m.args, id)
	}
	return out
}

func rawArgs(v any) json.RawMessage {
	raw, _ := v.(json.RawMessage)
	if len(raw) == 0 {
		return json.RawMessage("{}")
	}
	return raw
}

func (m *Mapper) scrub(raw json.RawMessage) json.RawMessage {
	if m.ScrubJSON == nil {
		return raw
	}
	return json.RawMessage(m.ScrubJSON(string(raw)))
}

// start is the tool_call for a call that begins (buildToolCallStartUpdate).
func (m *Mapper) start(id, tool string, raw json.RawMessage) Update {
	raw = m.scrub(raw)
	if m.args == nil {
		m.args = map[string]json.RawMessage{}
	}
	m.args[id] = raw
	var args map[string]any
	json.Unmarshal(raw, &args)
	update := Update{
		"sessionUpdate": "tool_call", "toolCallId": id, "name": tool,
		"title": title(tool, args), "kind": ToolKind(tool), "status": "pending", "rawInput": raw,
	}
	if content := startContent(tool, args); len(content) > 0 {
		update["content"] = content
	}
	if locations := m.locations(args); len(locations) > 0 {
		update["locations"] = locations
	}
	return update
}

// progress is the tool_call_update for a running or finished call: the call's
// own text first, then what its result says.
func (m *Mapper) progress(id, tool, status string, result any) Update {
	var args map[string]any
	json.Unmarshal(m.args[id], &args)
	content := startContent(tool, args)
	if text := resultText(result); text != "" && (len(content) == 0 || content[0]["content"].(map[string]any)["text"] != text) {
		content = append(content, textContent(text))
	}
	update := Update{"sessionUpdate": "tool_call_update", "toolCallId": id, "status": status, "rawOutput": result}
	if len(content) > 0 {
		update["content"] = content
	}
	return update
}

func textContent(text string) map[string]any {
	return map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": text}}
}

func isCommandTool(tool string) bool { return tool == "bash" || tool == "shell" || tool == "exec" }

func stringArg(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return s
}

func limitText(text string) string {
	if runes := []rune(text); len(runes) > textLimit {
		return string(runes[:textLimit-1]) + "…"
	}
	return text
}

// startContent is the command line of a shell call (buildToolStartContent).
func startContent(tool string, args map[string]any) []map[string]any {
	if isCommandTool(tool) {
		if command := stringArg(args, "command"); command != "" {
			return []map[string]any{textContent(limitText("$ " + command))}
		}
	}
	return nil
}

// title is the call's one-line label (buildToolTitle).
func title(tool string, args map[string]any) string {
	if isCommandTool(tool) {
		if command := stringArg(args, "command"); command != "" {
			return limitText("$ " + command)
		}
	}
	for _, key := range []string{"path", "command", "pattern", "query"} {
		if subject := stringArg(args, key); subject != "" {
			return limitText(tool + ": " + subject)
		}
	}
	return tool
}

// locations are the files a call names, as absolute paths.
func (m *Mapper) locations(args map[string]any) []map[string]any {
	var out []map[string]any
	seen := map[string]bool{}
	for _, key := range []string{"path", "oldPath", "newPath"} {
		path := stringArg(args, key)
		if path == "" {
			continue
		}
		if m.Cwd != "" && !filepath.IsAbs(path) {
			path = filepath.Join(m.Cwd, path)
		}
		if !seen[path] {
			seen[path] = true
			out = append(out, map[string]any{"path": path})
		}
	}
	return out
}

// resultText is the readable text of a tool result: its text blocks joined,
// trimmed and limited (extractReadableText).
func resultText(result any) string {
	ev, _ := result.(ompwire.Event)
	blocks, _ := ev["content"].([]any)
	var parts []string
	for _, block := range blocks {
		if t, ok := block.(ompwire.TextContent); ok && t.Text != "" {
			parts = append(parts, t.Text)
		}
	}
	return limitText(strings.TrimSpace(strings.Join(parts, "\n")))
}
