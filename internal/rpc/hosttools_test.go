package rpc

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/ompwire"
	"omp-lite/internal/tools"
)

type hostOutcome struct {
	result  agent.ToolResult
	updates []string
}

// hostScenario registers echo_host and runs a prompt whose run calls it once.
func hostScenario(t *testing.T) (*harness, chan hostOutcome) {
	t.Helper()
	return hostScenarioArgs(t, `{"text":"SECRET x"}`)
}

func hostScenarioArgs(t *testing.T, args string) (*harness, chan hostOutcome) {
	t.Helper()
	b := newFake()
	done := make(chan hostOutcome, 1)
	b.run = func(ctx context.Context, p string, emit func(ompwire.Event)) {
		emit(ompwire.Event{"type": "agent_start"})
		b.mu.Lock()
		handler := b.hosts[0]
		b.mu.Unlock()
		var updates []string
		res, _ := handler.Execute(ctx, []byte(args), &tools.Context{
			ToolCallID: "call-1", Snapshot: func(text string) { updates = append(updates, text) },
		})
		done <- hostOutcome{res, updates}
		emit(ompwire.Event{"type": "agent_end", "messages": []ompwire.Message{assistant("completed", "")}, "isTerminal": true, "yielded": true})
	}
	h := start(t, b)
	h.startup()
	got := h.call(`{"id":"h","type":"set_host_tools","tools":[{"name":" echo_host ","description":"Echo","parameters":{"type":"object"}}]}`)
	if names, _ := data(t, got)["toolNames"].([]any); len(names) != 1 || names[0] != "echo_host" {
		t.Fatalf("set_host_tools %v", got)
	}
	h.send(`{"id":"p","type":"prompt","message":"go"}`)
	return h, done
}

func nextHostCall(t *testing.T, h *harness) map[string]any {
	t.Helper()
	for {
		if f := h.frame(); f["type"] == "host_tool_call" {
			return f
		}
	}
}

func TestHostToolRoundTrip(t *testing.T) {
	h, done := hostScenario(t)
	call := nextHostCall(t, h)
	args, _ := call["arguments"].(map[string]any)
	if call["toolName"] != "echo_host" || call["toolCallId"] != "call-1" || args["text"] != "<redacted> x" {
		t.Fatalf("host_tool_call %v", call)
	}
	id := call["id"].(string)
	h.send(`{"type":"host_tool_update","id":"` + id + `","partialResult":{"content":[{"type":"text","text":"half SECRET"}]}}`)
	h.send(`{"type":"host_tool_result","id":"` + id + `","result":{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}}`)
	out := <-done
	if out.result.IsError || out.result.Content != "a\nb" {
		t.Fatalf("result %+v", out.result)
	}
	if len(out.updates) != 1 || out.updates[0] != "half <redacted>" {
		t.Fatalf("updates %v", out.updates)
	}
	h.until("session_settled")
}

func TestHostToolErrorResult(t *testing.T) {
	h, done := hostScenario(t)
	id := nextHostCall(t, h)["id"].(string)
	h.send(`{"type":"host_tool_result","id":"` + id + `","isError":true,"result":{"content":[]}}`)
	if out := <-done; !out.result.IsError || out.result.Content != "Host tool execution failed" {
		t.Fatalf("result %+v", out.result)
	}
	h.until("session_settled")
}

func TestHostToolAbortSendsCancel(t *testing.T) {
	h, done := hostScenario(t)
	id := nextHostCall(t, h)["id"].(string)
	h.send(`{"id":"a","type":"abort"}`)
	var cancel map[string]any
	for cancel == nil {
		if f := h.frame(); f["type"] == "host_tool_cancel" {
			cancel = f
		}
	}
	if cancel["targetId"] != id {
		t.Fatalf("cancel %v", cancel)
	}
	if out := <-done; !out.result.IsError || out.result.Content != `Host tool "echo_host" was aborted` {
		t.Fatalf("result %+v", out.result)
	}
}

func TestHostToolFailsWhenTheClientDisconnects(t *testing.T) {
	h, done := hostScenario(t)
	nextHostCall(t, h)
	h.in.Close()
	if out := <-done; !out.result.IsError || out.result.Content != "RPC client disconnected before host tool execution completed" {
		t.Fatalf("result %+v", out.result)
	}
	for {
		if _, err := h.out.ReadString('\n'); err != nil {
			break
		}
	}
}

func TestMalformedHostToolFramesAreUnknownCommands(t *testing.T) {
	h := start(t, newFake())
	h.startup()
	got := h.call(`{"id":"x","type":"host_tool_result","result":{}}`)
	if got["error"] != "Unknown command: host_tool_result" {
		t.Fatalf("got %v", got)
	}
	// a well-formed result for an unknown id is ignored without a response
	h.send(`{"type":"host_tool_result","id":"nope","result":{"content":[]}}`)
	if got := h.call(`{"id":"y","type":"get_subagents"}`); got["id"] != "y" {
		t.Fatalf("got %v", got)
	}
}

func TestSetHostToolsValidation(t *testing.T) {
	h := start(t, newFake())
	h.startup()
	for line, want := range map[string]string{
		`{"type":"set_host_tools","tools":[{"name":" ","description":"d","parameters":{}}]}`:        "Host tool at index 0 must provide a non-empty name",
		`{"type":"set_host_tools","tools":[{"name":"a","description":" ","parameters":{}}]}`:        `Host tool "a" must provide a non-empty description`,
		`{"type":"set_host_tools","tools":[{"name":"a","description":"d","parameters":[]}]}`:        `Host tool "a" must provide a JSON Schema object`,
		`{"type":"set_host_tools","tools":[{"name":"mcp__x_y","description":"d","parameters":{}}]}`: `RPC host tool "mcp__x_y" uses the "mcp__" prefix, which is reserved for MCP tools`,
	} {
		if got := h.call(line); got["success"] != false || !strings.Contains(got["error"].(string), want) {
			t.Errorf("%s\n got %v\nwant %q", line, got, want)
		}
	}
}

func TestHostToolArgumentsAreScrubbedAsJSON(t *testing.T) {
	args, err := json.Marshal(map[string]string{"text": jsonSecret + " x", "plain": "ok"})
	if err != nil {
		t.Fatal(err)
	}
	h, done := hostScenarioArgs(t, string(args))
	call := nextHostCall(t, h)
	got, _ := call["arguments"].(map[string]any)
	if got["text"] != "<redacted> x" || got["plain"] != "ok" {
		t.Fatalf("host_tool_call arguments %v", call["arguments"])
	}
	h.send(`{"type":"host_tool_result","id":"` + call["id"].(string) + `","result":{"content":[]}}`)
	<-done
	h.until("session_settled")
}

func TestHostToolResultFlagMarksAnError(t *testing.T) {
	h, done := hostScenario(t)
	id := nextHostCall(t, h)["id"].(string)
	// omp: a resolved result whose own isError is set is an error result, text unchanged
	h.send(`{"type":"host_tool_result","id":"` + id + `","result":{"content":[{"type":"text","text":"nope"}],"isError":true}}`)
	if out := <-done; !out.result.IsError || out.result.Content != "nope" {
		t.Fatalf("result %+v", out.result)
	}
	h.until("session_settled")
}

func TestHostToolResultFrameFlagIsTestedForTruthiness(t *testing.T) {
	h, done := hostScenario(t)
	id := nextHostCall(t, h)["id"].(string)
	h.send(`{"type":"host_tool_result","id":"` + id + `","isError":"true","result":{"content":[{"type":"text","text":"nope"}]}}`)
	if out := <-done; !out.result.IsError || out.result.Content != "nope" {
		t.Fatalf("result %+v", out.result)
	}
	h.until("session_settled")
}

func TestHostToolResultNamesTheNonTextPartsItDrops(t *testing.T) {
	h, done := hostScenario(t)
	id := nextHostCall(t, h)["id"].(string)
	h.send(`{"type":"host_tool_result","id":"` + id + `","result":{"content":[{"type":"text","text":"a"},{"type":"image","data":"AA==","mimeType":"image/png"}]}}`)
	if out := <-done; out.result.IsError || out.result.Content != "a\n[image omitted]" {
		t.Fatalf("result %+v", out.result)
	}
	h.until("session_settled")
}

func TestHostToolResultWithOddContentStillResolvesTheCall(t *testing.T) {
	h, done := hostScenario(t)
	id := nextHostCall(t, h)["id"].(string)
	h.send(`{"type":"host_tool_result","id":"` + id + `","result":{"content":[{"type":"text","text":"a"},"x",{"type":3,"text":4}],"isError":"yes"}}`)
	select {
	case out := <-done:
		if !out.result.IsError || out.result.Content != "a\n[part omitted]\n[part omitted]" {
			t.Fatalf("result %+v", out.result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the host tool call is still pending")
	}
	h.until("session_settled")
}

func TestHostToolRejectsArgumentsThatAreNotAnObject(t *testing.T) {
	h, done := hostScenarioArgs(t, `["x"]`)
	for _, f := range h.until("session_settled") {
		if f["type"] == "host_tool_call" {
			t.Fatalf("a call with array arguments reached the client: %v", f)
		}
	}
	if out := <-done; !out.result.IsError || !strings.Contains(out.result.Content, "echo_host") {
		t.Fatalf("result %+v", out.result)
	}
}
