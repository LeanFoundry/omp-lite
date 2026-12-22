package acp

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"omp-lite/internal/ompwire"
)

func asJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestToolKindTable is the table of acp-event-mapper.ts mapToolKind (155-187).
func TestToolKindTable(t *testing.T) {
	for tool, want := range map[string]string{
		"read": "read", "write": "edit", "edit": "edit", "delete": "delete", "move": "move",
		"bash": "execute", "shell": "execute", "exec": "execute", "eval": "execute",
		"grep": "search", "glob": "search", "ast_grep": "search",
		"web_search": "fetch", "todo": "think",
		"fetch": "other", "ask": "other", "task": "other", "": "other",
	} {
		if got := ToolKind(tool); got != want {
			t.Errorf("ToolKind(%q) = %q, want %q", tool, got, want)
		}
	}
}

func delta(kind, text string) ompwire.Event {
	return ompwire.Event{"type": "message_update", "assistantMessageEvent": ompwire.Event{"type": kind, "delta": text}}
}

func TestTextAndThinkingDeltasAreChunks(t *testing.T) {
	m := &Mapper{}
	got := m.Updates(delta("text_delta", "hello"))
	if len(got) != 1 || asJSON(t, got[0]) != `{"content":{"text":"hello","type":"text"},"sessionUpdate":"agent_message_chunk"}` {
		t.Fatalf("text = %v", got)
	}
	got = m.Updates(delta("thinking_delta", "hmm"))
	if len(got) != 1 || asJSON(t, got[0]) != `{"content":{"text":"hmm","type":"text"},"sessionUpdate":"agent_thought_chunk"}` {
		t.Fatalf("thinking = %v", got)
	}
	if got := m.Updates(delta("text_delta", "")); len(got) != 0 {
		t.Fatalf("an empty delta made %v", got)
	}
	for _, kind := range []string{"text_start", "text_end", "thinking_start", "toolcall_end"} {
		if got := m.Updates(delta(kind, "x")); len(got) != 0 {
			t.Errorf("%s made %v", kind, got)
		}
	}
}

func assistantEnd(stop, errText string, content ...any) ompwire.Event {
	return ompwire.Event{"type": "message_end", "message": ompwire.AssistantMessage{
		Role: "assistant", Content: content, StopReason: stop, ErrorMessage: errText,
	}}
}

func TestFailedAssistantMessageSurfacesItsError(t *testing.T) {
	m := &Mapper{}
	got := m.Updates(assistantEnd("error", "provider down"))
	if len(got) != 1 || asJSON(t, got[0]) != `{"content":{"text":"provider down","type":"text"},"sessionUpdate":"agent_message_chunk"}` {
		t.Fatalf("error message = %v", got)
	}
	if got := m.Updates(assistantEnd("aborted", "Request was aborted")); len(got) != 0 {
		t.Fatalf("an abort is the stop reason, not a message: %v", got)
	}
	// a message whose text streamed is not repeated at its end
	m.Updates(ompwire.Event{"type": "message_start", "message": ompwire.AssistantMessage{Role: "assistant"}})
	m.Updates(delta("text_delta", "hi"))
	if got := m.Updates(assistantEnd("stop", "", ompwire.TextContent{Type: "text", Text: "hi"})); len(got) != 0 {
		t.Fatalf("streamed text repeated: %v", got)
	}
	// text that never streamed is delivered at the end
	m.Updates(ompwire.Event{"type": "message_start", "message": ompwire.AssistantMessage{Role: "assistant"}})
	got = m.Updates(assistantEnd("stop", "", ompwire.TextContent{Type: "text", Text: "whole"}))
	if len(got) != 1 || asJSON(t, got[0]) != `{"content":{"text":"whole","type":"text"},"sessionUpdate":"agent_message_chunk"}` {
		t.Fatalf("end text = %v", got)
	}
}

func execStart(id, tool, args string) ompwire.Event {
	return ompwire.Event{"type": "tool_execution_start", "toolCallId": id, "toolName": tool, "args": json.RawMessage(args)}
}

func textResult(text string) ompwire.Event {
	return ompwire.Event{"content": []any{ompwire.TextContent{Type: "text", Text: text}}}
}

func TestToolStartIsAPendingToolCall(t *testing.T) {
	m := &Mapper{Cwd: "/work"}
	got := m.Updates(execStart("c1", "bash", `{"command":"ls -la"}`))
	want := `{"content":[{"content":{"text":"$ ls -la","type":"text"},"type":"content"}],"kind":"execute","name":"bash","rawInput":{"command":"ls -la"},"sessionUpdate":"tool_call","status":"pending","title":"$ ls -la","toolCallId":"c1"}`
	if len(got) != 1 || asJSON(t, got[0]) != want {
		t.Fatalf("bash start = %s\nwant %s", asJSON(t, got), want)
	}
	got = m.Updates(execStart("c2", "read", `{"path":"src/a.go"}`))
	want = `{"kind":"read","locations":[{"path":"/work/src/a.go"}],"name":"read","rawInput":{"path":"src/a.go"},"sessionUpdate":"tool_call","status":"pending","title":"read: src/a.go","toolCallId":"c2"}`
	if len(got) != 1 || asJSON(t, got[0]) != want {
		t.Fatalf("read start = %s\nwant %s", asJSON(t, got), want)
	}
	got = m.Updates(execStart("c3", "todo", `{}`))
	if asJSON(t, got[0]) != `{"kind":"think","name":"todo","rawInput":{},"sessionUpdate":"tool_call","status":"pending","title":"todo","toolCallId":"c3"}` {
		t.Fatalf("todo start = %s", asJSON(t, got))
	}
	got = m.Updates(execStart("c4", "grep", `{"pattern":"foo"}`))
	if !strings.Contains(asJSON(t, got[0]), `"title":"grep: foo"`) {
		t.Fatalf("pattern title = %s", asJSON(t, got))
	}
}

func TestToolStartTitlesComeFromScrubbedArguments(t *testing.T) {
	m := &Mapper{ScrubJSON: func(raw string) string { return strings.ReplaceAll(raw, "sk-secret", "#S#") }}
	got := asJSON(t, m.Updates(execStart("c1", "bash", `{"command":"curl -H sk-secret"}`)))
	if strings.Contains(got, "sk-secret") || !strings.Contains(got, `"title":"$ curl -H #S#"`) {
		t.Fatalf("update = %s", got)
	}
}

func TestLongCommandIsLimitedTo4000Characters(t *testing.T) {
	m := &Mapper{}
	cmd := strings.Repeat("a", 5000)
	got := m.Updates(execStart("c1", "bash", `{"command":"`+cmd+`"}`))
	title := got[0]["title"].(string)
	if want := "$ " + strings.Repeat("a", 3997) + "…"; title != want {
		t.Fatalf("title is %d runes, want the 4000-rune limit with an ellipsis", len([]rune(title)))
	}
}

func TestToolUpdateAndEnd(t *testing.T) {
	m := &Mapper{}
	m.Updates(execStart("c1", "bash", `{"command":"make"}`))
	got := m.Updates(ompwire.Event{"type": "tool_execution_update", "toolCallId": "c1", "toolName": "bash", "args": json.RawMessage(`{"command":"make"}`), "partialResult": textResult("building")})
	want := `{"content":[{"content":{"text":"$ make","type":"text"},"type":"content"},{"content":{"text":"building","type":"text"},"type":"content"}],"rawOutput":{"content":[{"type":"text","text":"building"}]},"sessionUpdate":"tool_call_update","status":"in_progress","toolCallId":"c1"}`
	if len(got) != 1 || asJSON(t, got[0]) != want {
		t.Fatalf("update = %s\nwant %s", asJSON(t, got), want)
	}
	got = m.Updates(ompwire.Event{"type": "tool_execution_end", "toolCallId": "c1", "toolName": "bash", "result": textResult("done"), "isError": false})
	want = `{"content":[{"content":{"text":"$ make","type":"text"},"type":"content"},{"content":{"text":"done","type":"text"},"type":"content"}],"rawOutput":{"content":[{"type":"text","text":"done"}]},"sessionUpdate":"tool_call_update","status":"completed","toolCallId":"c1"}`
	if len(got) != 1 || asJSON(t, got[0]) != want {
		t.Fatalf("end = %s\nwant %s", asJSON(t, got), want)
	}
	got = m.Updates(ompwire.Event{"type": "tool_execution_end", "toolCallId": "c2", "toolName": "read", "result": textResult(""), "isError": true})
	if asJSON(t, got[0]) != `{"rawOutput":{"content":[{"type":"text","text":""}]},"sessionUpdate":"tool_call_update","status":"failed","toolCallId":"c2"}` {
		t.Fatalf("failed end = %s", asJSON(t, got))
	}
}

func TestOtherEventsMakeNoUpdates(t *testing.T) {
	m := &Mapper{}
	for _, typ := range []string{"agent_start", "turn_start", "message_start", "turn_end", "auto_retry_start", "agent_end"} {
		if got := m.Updates(ompwire.Event{"type": typ}); len(got) != 0 {
			t.Errorf("%s made %v", typ, got)
		}
	}
}

func TestReplayRebuildsTheTranscript(t *testing.T) {
	m := &Mapper{Cwd: "/work"}
	history := []ompwire.Message{
		ompwire.UserMessage{Role: "user", Content: []any{ompwire.TextContent{Type: "text", Text: "list it"}}},
		ompwire.AssistantMessage{Role: "assistant", Content: []any{
			ompwire.ThinkingContent{Type: "thinking", Thinking: "plan"},
			ompwire.TextContent{Type: "text", Text: "running"},
			ompwire.ToolCall{Type: "toolCall", ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"command":"ls"}`)},
		}},
		ompwire.ToolResultMessage{Role: "toolResult", ToolCallID: "c1", ToolName: "bash", Content: []any{ompwire.TextContent{Type: "text", Text: "a.go"}}},
	}
	var kinds []string
	for _, u := range m.Replay(history) {
		kinds = append(kinds, u["sessionUpdate"].(string))
	}
	if got := strings.Join(kinds, ","); got != "user_message_chunk,agent_thought_chunk,agent_message_chunk,tool_call,tool_call_update" {
		t.Fatalf("replayed updates = %s", got)
	}
	last := m.Replay(history)[4]
	if last["status"] != "completed" || last["toolCallId"] != "c1" {
		t.Fatalf("result update = %v", last)
	}
}

// A call whose result never reached the transcript is closed out, not left pending.
func TestReplayClosesACallWithoutAResult(t *testing.T) {
	m := &Mapper{Cwd: "/work"}
	history := []ompwire.Message{
		ompwire.AssistantMessage{Role: "assistant", Content: []any{
			ompwire.ToolCall{Type: "toolCall", ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"command":"ls"}`)},
			ompwire.ToolCall{Type: "toolCall", ID: "c2", Name: "bash", Arguments: json.RawMessage(`{"command":"pwd"}`)},
		}},
		ompwire.ToolResultMessage{Role: "toolResult", ToolCallID: "c1", ToolName: "bash", Content: []any{ompwire.TextContent{Type: "text", Text: "a.go"}}},
	}
	var got []string
	for _, u := range m.Replay(history) {
		got = append(got, fmt.Sprint(u["sessionUpdate"], ":", u["toolCallId"], ":", u["status"]))
	}
	want := "tool_call:c1:pending,tool_call:c2:pending,tool_call_update:c1:completed,tool_call_update:c2:failed"
	if strings.Join(got, ",") != want {
		t.Fatalf("replayed updates = %s, want %s", strings.Join(got, ","), want)
	}
}

func TestToolTitleFromAnArgumentIsCapped(t *testing.T) {
	got := title("grep", map[string]any{"pattern": strings.Repeat("a", 2*textLimit)})
	if n := len([]rune(got)); n != textLimit {
		t.Fatalf("title has %d runes, want %d", n, textLimit)
	}
}

func TestCloseOpenFailsCallsWithoutAResult(t *testing.T) {
	m := &Mapper{Cwd: "/work"}
	m.Updates(execStart("c2", "read", `{"path":"b"}`))
	m.Updates(execStart("c1", "read", `{"path":"a"}`))
	m.Updates(ompwire.Event{"type": "tool_execution_end", "toolCallId": "c2", "toolName": "read", "result": textResult("ok")})
	got := m.CloseOpen()
	if len(got) != 1 || got[0]["toolCallId"] != "c1" || got[0]["status"] != "failed" {
		t.Fatalf("close = %v", got)
	}
	if again := m.CloseOpen(); len(again) != 0 {
		t.Fatalf("closed twice: %v", again)
	}
}
