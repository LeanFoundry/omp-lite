//go:build !windows

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func buildMCPFixture(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "mcp-fixture")
	build := exec.Command("go", "build", "-o", bin, "../../internal/mcp/fixtures/server")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the fixture server: %v: %s", err, out)
	}
	return bin
}

// The stdio MCP servers a client passes are started for that session only: its
// model is offered their tools and can call them, another session is not, and
// session/close stops them. --tools restricts them as it does every tool.
func TestACPClientMCPServersBelongToTheirSession(t *testing.T) {
	bin := buildMCPFixture(t)
	for _, c := range []struct {
		name    string
		args    []string
		offered bool
	}{{"all tools", nil, true}, {"--tools read", []string{"--tools", "read"}, false}} {
		t.Run(c.name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			servers := []any{map[string]any{"name": "client", "command": "/bin/sh",
				"args": []any{"-c", `echo $$ > "$PIDFILE"; exec "$0"`, bin},
				"env":  []any{map[string]any{"name": "PIDFILE", "value": pidFile}}}}
			f := newFakeModel(t, func(call int, w http.ResponseWriter) {
				if call != 1 {
					pong(call, w)
					return
				}
				sse(w,
					`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"mcp__client__echo","arguments":"{\"text\":\"from-mcp\"}"}}]}}]}`,
					`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
			})
			r := startACP(t, c.args...)
			r.call("initialize", map[string]any{"protocolVersion": 1}, nil)
			open := func(servers []any) string {
				return r.call("session/new", map[string]any{"cwd": t.TempDir(), "mcpServers": servers}, nil)["sessionId"].(string)
			}
			ask := func(id string) string {
				r.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]any{"type": "text", "text": "go"}}}, nil)
				return f.lastRequest()
			}
			with, without := open(servers), open([]any{})
			got := ask(with)
			if strings.Contains(got, `"name":"mcp__client__echo","description"`) != c.offered {
				t.Fatalf("client tool offered = %v, want %v: %s", !c.offered, c.offered, got)
			}
			if c.offered && !strings.Contains(got, `"content":"from-mcp"`) {
				t.Fatalf("the client tool did not answer: %s", got)
			}
			if got := ask(without); strings.Contains(got, "mcp__client__") {
				t.Fatalf("another session was offered the client's tools: %s", got)
			}
			raw, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatalf("the client's server was not started: %v (stderr %q)", err, r.stderr.String())
			}
			pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
			r.call("session/close", map[string]any{"sessionId": with}, nil)
			if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
				t.Fatalf("server %d still runs after session/close: %v", pid, err)
			}
			if code := r.finish(); code != 0 {
				t.Fatalf("exit %d, stderr %q", code, r.stderr.String())
			}
		})
	}
}

// A client's server of the same name as a configured one replaces its tools
// while it runs; loading the session without it brings the configured ones back.
func TestACPClientMCPServerShadowsAConfiguredOne(t *testing.T) {
	bin := buildMCPFixture(t)
	f := newFakeModel(t, pong)
	home, _ := os.UserHomeDir()
	doc, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"client": map[string]any{"command": bin}}})
	if err := os.MkdirAll(filepath.Join(home, ".omp", "agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".omp", "agent", "mcp.json"), doc, 0o644); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	r := startACP(t)
	r.call("initialize", map[string]any{"protocolVersion": 1}, nil)
	id := r.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{
		map[string]any{"name": "client", "command": bin, "args": []any{}, "env": []any{}}}}, nil)["sessionId"].(string)
	for _, step := range []string{"with the client's server", "without it"} {
		r.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]any{"type": "text", "text": "go"}}}, nil)
		if n := strings.Count(f.lastRequest(), `"name":"mcp__client__echo"`); n != 1 {
			t.Fatalf("%s: echo offered %d times", step, n)
		}
		r.call("session/resume", map[string]any{"sessionId": id, "cwd": cwd, "mcpServers": []any{}}, nil)
	}
	if code := r.finish(); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, r.stderr.String())
	}
}

// stderr is out of sight in an editor, so the next prompt names a server that
// did not start.
func TestACPTellsTheClientOfAFailedMCPServer(t *testing.T) {
	newFakeModel(t, pong)
	r := startACP(t)
	r.call("initialize", map[string]any{"protocolVersion": 1}, nil)
	id := r.call("session/new", map[string]any{"cwd": t.TempDir(), "mcpServers": []any{
		map[string]any{"name": "broken", "command": "/nonexistent/mcp-server", "args": []any{}, "env": []any{}}}}, nil)["sessionId"].(string)
	for turn, want := range []int{1, 0} {
		r.updates = nil
		r.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]any{"type": "text", "text": "go"}}}, nil)
		raw, _ := json.Marshal(r.updates)
		if got := strings.Count(string(raw), "broken"); got != want {
			t.Fatalf("turn %d names the server %d times, want %d: %s", turn+1, got, want, raw)
		}
	}
	if code := r.finish(); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, r.stderr.String())
	}
}
