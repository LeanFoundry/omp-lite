package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

// roles lists the roles of a model request's messages after the system one.
func roles(t *testing.T, request string) string {
	t.Helper()
	var body struct {
		Messages []struct {
			Role string `json:"role"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(request), &body); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range body.Messages {
		if m.Role != "system" {
			out = append(out, m.Role)
		}
	}
	return strings.Join(out, " ")
}

// A bash command that ends while a tool of the live run is executing is held,
// so it never comes between the tool call and its result: it joins the session
// before the next prompt, and a session left before that still gets it.
func TestRPCBashDuringARunIsHeld(t *testing.T) {
	for _, next := range []struct {
		name, want string
		leave      func(r *rpcRun)
	}{
		{"next prompt", "user assistant tool assistant user user", func(r *rpcRun) { r.prompt("again") }},
		{"session switch", "", func(r *rpcRun) { r.data(map[string]any{"type": "new_session"}) }},
		{"exit", "", func(*rpcRun) {}},
	} {
		t.Run(next.name, func(t *testing.T) {
			f := newFakeModel(t, toolCallThenPong("probe", map[string]string{}))
			r := startRPC(t)
			r.data(map[string]any{"type": "set_host_tools", "tools": []any{
				map[string]any{"name": "probe", "description": "probe", "parameters": map[string]any{"type": "object"}},
			}})
			file, _ := r.data(map[string]any{"type": "get_state"})["sessionFile"].(string)
			fmt.Fprintf(r.in, `{"id":"p","type":"prompt","message":"go"}`+"\n")
			frames := r.until("host_tool_call")
			id := frames[len(frames)-1]["id"]
			r.data(map[string]any{"type": "bash", "command": "echo mid-run"})
			fmt.Fprintf(r.in, `{"type":"host_tool_result","id":%q,"result":{"content":[{"type":"text","text":"done"}]}}`+"\n", id)
			r.until("session_settled")
			next.leave(r)
			if next.want != "" {
				if got := roles(t, f.lastRequest()); got != next.want {
					t.Fatalf("request roles %q, want %q", got, next.want)
				}
			}
			r.finish()
			transcript, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			result, held := strings.Index(string(transcript), `"toolResult"`), strings.Index(string(transcript), "!echo mid-run")
			if result < 0 || held < result {
				t.Fatalf("bash output at %d, tool result at %d:\n%s", held, result, transcript)
			}
		})
	}
}
