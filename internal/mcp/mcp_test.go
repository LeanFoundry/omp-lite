//go:build !windows

package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"omp-lite/internal/tools"
)

var (
	fixtureBinary string
	fixtureErr    error
	fixtureRoot   string
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "omp-mcp-fixture-")
	if err == nil {
		fixtureRoot = dir
		bin := filepath.Join(dir, "fixture")
		cmd := exec.Command("go", "build", "-o", bin, "./fixtures/server")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		out, buildErr := cmd.CombinedOutput()
		if buildErr != nil {
			fixtureErr = fmt.Errorf("build fixture: %v: %s", buildErr, out)
		} else {
			fixtureBinary = bin
		}
	} else {
		fixtureErr = err
	}
	code := m.Run()
	if fixtureRoot != "" {
		_ = os.RemoveAll(fixtureRoot)
	}
	os.Exit(code)
}

func binary(t *testing.T) string {
	t.Helper()
	if fixtureErr != nil {
		t.Fatal(fixtureErr)
	}
	return fixtureBinary
}

func stdioServer(t *testing.T, args ...string) Server {
	return Server{Name: "fixture", Type: "stdio", Command: binary(t), Args: args, Timeout: 5 * time.Second}
}

func toolNames(t *testing.T, client *Client) []string {
	t.Helper()
	var names []string
	for _, tool := range client.Tools() {
		names = append(names, tool.Name)
	}
	return names
}

func processGone(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == syscall.ESRCH
}

func TestConfigValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	doc := `{"mcpServers":{
		"good":{"type":"stdio","command":"true","env":{"TOKEN":"${HOME}"}},
		"disabled":{"command":"true","enabled":false},
		"oauth":{"command":"true","oauth":{"clientId":"x"}},
		"both":{"command":"true","url":"http://x"},
		"unknown":{"command":"true","mystery":1},
		"legacy":{"type":"sse","url":"http://x"}
	}}`
	if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	servers, notes, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 1 || servers[0].Name != "good" {
		t.Fatalf("servers = %+v", servers)
	}
	if servers[0].Env["TOKEN"] != os.Getenv("HOME") {
		t.Fatalf("env expansion = %q", servers[0].Env["TOKEN"])
	}
	states := map[string]string{}
	for _, note := range notes {
		states[note.Server] = note.State
	}
	for _, name := range []string{"disabled", "oauth", "legacy"} {
		if states[name] != "skip" {
			t.Errorf("%s state = %q", name, states[name])
		}
	}
	for _, name := range []string{"both", "unknown"} {
		if states[name] != "warn" {
			t.Errorf("%s state = %q", name, states[name])
		}
	}
}

func TestConfigAuthFalseStillLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	doc := `{"mcpServers":{"plain":{"command":"true","oauth":false},"spelled":{"command":"true","auth":"none"}}}`
	if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	servers, notes, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 0 || len(servers) != 2 {
		t.Fatalf("servers=%+v notes=%+v", servers, notes)
	}
}

func TestConfigDisabledServersListSkipsServers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	doc := `{"disabledServers":["off",7],"mcpServers":{"off":{"command":"true"},"on":{"command":"true"}}}`
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	servers, notes, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 1 || servers[0].Name != "on" || len(notes) != 1 || notes[0].Server != "off" || notes[0].State != "skip" {
		t.Fatalf("servers=%+v notes=%+v", servers, notes)
	}
}

func TestConfigHugeTimeoutIsClamped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	doc := `{"mcpServers":{"slow":{"command":"true","timeout":9000000000000000000}}}`
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	servers, _, err := Load(path)
	if err != nil || len(servers) != 1 || servers[0].Timeout != MaxToolCallTimeout {
		t.Fatalf("servers=%+v err=%v, want the timeout clamped to %v", servers, err, MaxToolCallTimeout)
	}
}

func TestStdioDiscoverCallProgressErrorAndReap(t *testing.T) {
	client, err := Connect(context.Background(), stdioServer(t, "-mode", "stdio"))
	if err != nil {
		t.Fatal(err)
	}
	pid := client.PID()
	names := toolNames(t, client)
	expected := []string{"crash", "echo", "fail", "progress", "sum"}
	if strings.Join(names, ",") != strings.Join(expected, ",") {
		t.Fatalf("tools = %v", names)
	}
	result, err := client.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`), nil)
	if err != nil || result.Content != "hi" || result.IsError {
		t.Fatalf("echo = %+v err=%v", result, err)
	}
	result, err = client.Call(context.Background(), "sum", json.RawMessage(`{"a":2,"b":3}`), nil)
	if err != nil || result.Content != "5" {
		t.Fatalf("sum = %+v err=%v", result, err)
	}
	var progress []Progress
	result, err = client.Call(context.Background(), "progress", json.RawMessage(`{}`), func(p Progress) {
		progress = append(progress, p)
	})
	if err != nil || result.Content != "done" {
		t.Fatalf("progress = %+v err=%v", result, err)
	}
	if len(progress) != 2 || progress[0].Message != "half" || progress[0].Total == nil || *progress[0].Total != 2 {
		t.Fatalf("progress events = %+v", progress)
	}
	result, err = client.Call(context.Background(), "fail", json.RawMessage(`{}`), nil)
	if err != nil || !result.IsError || !strings.Contains(result.Content, "deliberate failure") {
		t.Fatalf("fail = %+v err=%v", result, err)
	}
	if _, err := client.Call(context.Background(), "missing", json.RawMessage(`{}`), nil); err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Fatalf("unknown tool error = %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !processGone(pid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !processGone(pid) {
		t.Fatalf("child %d is still alive after Close", pid)
	}
}

func TestCrashFailsFast(t *testing.T) {
	client, err := Connect(context.Background(), stdioServer(t, "-mode", "stdio"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, err = client.Call(context.Background(), "crash", json.RawMessage(`{}`), nil)
	if err == nil {
		t.Fatal("expected a crash error")
	}
	if !strings.Contains(err.Error(), "closed stdout") && !strings.Contains(err.Error(), "exited") {
		t.Fatalf("crash error = %v", err)
	}
}

// startHTTP launches the fixture in an HTTP mode and returns its URL and a
// cleanup that kills the process.
func startHTTP(t *testing.T, mode string) (string, func()) {
	t.Helper()
	cmd := exec.Command(binary(t), "-mode", mode)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := make(chan string, 1)
	go func() {
		reader := bufio.NewReader(stdout)
		line, _ := reader.ReadString('\n')
		lines <- strings.TrimSpace(line)
	}()
	select {
	case line := <-lines:
		if !strings.HasPrefix(line, "listening on ") {
			_ = cmd.Process.Kill()
			t.Fatalf("fixture line = %q", line)
		}
		url := strings.TrimPrefix(line, "listening on ")
		return url, func() {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("fixture did not start listening")
	}
	return "", nil
}

func TestHTTPAndSSE(t *testing.T) {
	for _, mode := range []string{"http", "http-sse"} {
		t.Run(mode, func(t *testing.T) {
			url, stop := startHTTP(t, mode)
			defer stop()
			server := Server{Name: "http-fixture", Type: "http", URL: url, Timeout: 5 * time.Second}
			client, err := Connect(context.Background(), server)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if len(client.Tools()) != 5 {
				t.Fatalf("tools = %v", toolNames(t, client))
			}
			result, err := client.Call(context.Background(), "echo", json.RawMessage(`{"text":"http"}`), nil)
			if err != nil || result.Content != "http" {
				t.Fatalf("echo = %+v err=%v", result, err)
			}
			if mode == "http-sse" {
				var progress []Progress
				result, err = client.Call(context.Background(), "progress", json.RawMessage(`{}`), func(p Progress) {
					progress = append(progress, p)
				})
				if err != nil || result.Content != "done" {
					t.Fatalf("progress = %+v err=%v", result, err)
				}
				if len(progress) != 2 {
					t.Fatalf("progress events = %+v", progress)
				}
			}
		})
	}
}

func TestHTTP401NamesServer(t *testing.T) {
	url, stop := startHTTP(t, "http401")
	defer stop()
	server := Server{Name: "denied", Type: "http", URL: url, Timeout: 2 * time.Second}
	_, err := Connect(context.Background(), server)
	if err == nil || !strings.Contains(err.Error(), "authentication required") || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("401 error = %v", err)
	}
}

func TestRegistryIntegrationAndCollisions(t *testing.T) {
	client, err := Connect(context.Background(), stdioServer(t, "-mode", "stdio"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	manager := &Manager{Clients: []*Client{client}}
	reg := tools.NewRegistry()
	names, err := manager.Register(reg)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"mcp__fixture__crash", "mcp__fixture__echo", "mcp__fixture__fail", "mcp__fixture__progress", "mcp__fixture__sum"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("registered = %v", names)
	}
	var progress []string
	result, err := reg.Call(context.Background(), "mcp__fixture__echo", json.RawMessage(`{"text":"reg"}`), &tools.Context{
		Progress: func(text string) { progress = append(progress, text) },
	})
	if err != nil || result.IsError || result.Content != "reg" {
		t.Fatalf("registry call = %+v err=%v", result, err)
	}
	result, err = reg.Call(context.Background(), "mcp__fixture__progress", json.RawMessage(`{}`), &tools.Context{
		Progress: func(text string) { progress = append(progress, text) },
	})
	if err != nil || result.Content != "done" {
		t.Fatalf("progress call = %+v err=%v", result, err)
	}
	if len(progress) != 2 || !strings.Contains(progress[0], "half") {
		t.Fatalf("handler progress = %v", progress)
	}

	// Two servers exposing the same tool name get deterministic suffixes.
	other := &Client{Server: Server{Name: "fixture"}, tools: []Tool{{Name: "echo", Schema: json.RawMessage(`{"type":"object"}`)}}}
	dup := &Manager{Clients: []*Client{client, other}}
	handlers := dup.Handlers()
	if handlers["mcp__fixture__echo"] == nil || handlers["mcp__fixture__echo_2"] == nil {
		names := make([]string, 0, len(handlers))
		for name := range handlers {
			names = append(names, name)
		}
		t.Fatalf("collision names = %v", names)
	}
}

func TestRegisterSkipsAToolTheRegistryRejects(t *testing.T) {
	client := &Client{Server: Server{Name: "srv"}, tools: []Tool{
		{Name: "bad"},
		{Name: "good", Schema: json.RawMessage(`{"type":"object"}`)},
	}}
	manager := &Manager{Clients: []*Client{client}}
	names, err := manager.Register(tools.NewRegistry())
	if err != nil {
		t.Fatalf("Register = %v, want a rejected tool skipped", err)
	}
	if strings.Join(names, ",") != "mcp__srv__good" {
		t.Fatalf("registered = %v, want only mcp__srv__good", names)
	}
	if len(manager.Notes) != 1 || manager.Notes[0].State != "warn" || manager.Notes[0].Server != "srv" || !strings.Contains(manager.Notes[0].Message, "mcp__srv__bad") {
		t.Fatalf("notes = %+v, want one warn note naming mcp__srv__bad", manager.Notes)
	}
}

func TestRegistryToolNameIsCappedAtSixtyFourCharacters(t *testing.T) {
	server := strings.Repeat("s", 40)
	a := RegistryToolName(server, strings.Repeat("t", 40)+"a")
	b := RegistryToolName(server, strings.Repeat("t", 40)+"b")
	if len(a) != MaxToolNameLength || len(b) != MaxToolNameLength || a == b {
		t.Fatalf("names = %q (%d) and %q (%d), want distinct 64-character names", a, len(a), b, len(b))
	}
	if again := RegistryToolName(server, strings.Repeat("t", 40)+"a"); again != a {
		t.Fatalf("name is not stable: %q vs %q", again, a)
	}
	client := &Client{Server: Server{Name: server}, tools: []Tool{{Name: strings.Repeat("t", 40) + "a"}, {Name: strings.Repeat("t", 40) + "a"}}}
	for name := range (&Manager{Clients: []*Client{client, client}}).Handlers() {
		if len(name) > MaxToolNameLength {
			t.Fatalf("collision name %q is %d characters", name, len(name))
		}
	}
}

func TestNonObjectInputSchemaStillRegisters(t *testing.T) {
	client, err := Connect(context.Background(), stdioServer(t, "-mode", "stdio", "-weird-schema"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	manager := &Manager{Clients: []*Client{client}}
	names, err := manager.Register(tools.NewRegistry())
	if err != nil {
		t.Fatalf("Register = %v, want a server with a boolean inputSchema to register", err)
	}
	if !strings.Contains(strings.Join(names, ","), "mcp__fixture__weird") {
		t.Fatalf("registered = %v", names)
	}
}

func TestManifestWithoutServers(t *testing.T) {
	servers, notes, err := Load(filepath.Join(t.TempDir(), "missing.json"))
	if err != nil || len(servers) != 0 || len(notes) != 0 {
		t.Fatalf("missing file = %v %v %v", servers, notes, err)
	}
}

func TestFixtureRejectsUnknownCursor(t *testing.T) {
	client, err := Connect(context.Background(), stdioServer(t, "-mode", "stdio"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, err = client.tr.Call(context.Background(), "tools/list", map[string]any{"cursor": "bogus"}, nil)
	if err == nil || !strings.Contains(err.Error(), "invalid cursor") {
		t.Fatalf("tools/list with a bogus cursor = %v, want invalid cursor", err)
	}
}

func TestConfigExpandsVariablesAsOmpDoes(t *testing.T) {
	t.Setenv("MCP_HOST", "mcp.example")
	t.Setenv("MCP_BIN", "/opt/bin")
	t.Setenv("MCP_EMPTY", "")
	path := filepath.Join(t.TempDir(), "mcp.json")
	doc := `{"mcpServers":{
		"local":{"command":"${MCP_BIN}/server","args":["--root","${MCP_UNSET:-/srv}","${MCP_UNSET}"],"cwd":"${MCP_BIN}",
			"env":{"EMPTY":"${MCP_EMPTY:-fallback}","KEPT":"${MCP_EMPTY}","UNSET":"${MCP_UNSET}"}},
		"remote":{"type":"http","url":"https://${MCP_HOST}/${MCP_UNSET:-mcp}","headers":{"X-A":"${MCP_UNSET:-d}"}}
	}}`
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	servers, notes, err := Load(path)
	if err != nil || len(notes) != 0 || len(servers) != 2 {
		t.Fatalf("servers=%+v notes=%+v err=%v", servers, notes, err)
	}
	local, remote := servers[0], servers[1]
	got := []string{local.Command, strings.Join(local.Args, " "), local.Cwd, local.Env["EMPTY"], local.Env["KEPT"], local.Env["UNSET"], remote.URL, remote.Headers["X-A"]}
	want := []string{"/opt/bin/server", "--root /srv ${MCP_UNSET}", "/opt/bin", "fallback", "", "${MCP_UNSET}", "https://mcp.example/mcp", "d"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("value %d = %q, want %q", i, got[i], want[i])
		}
	}
}
