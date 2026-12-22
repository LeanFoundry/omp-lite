package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"omp-lite/internal/memory"
)

// acpRun drives run() as an ACP agent over in-process pipes, as an editor would.
type acpRun struct {
	t      *testing.T
	in     *io.PipeWriter
	out    *bufio.Reader
	stderr *lockedBuffer
	exit   chan int
	nextID int
	// updates collects the session/update notifications seen so far.
	updates []map[string]any
	// cancelled collects the requestId of every $/cancel_request seen.
	cancelled []any
}

func startACP(t *testing.T, args ...string) *acpRun {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r := &acpRun{t: t, in: inW, out: bufio.NewReaderSize(outR, 1<<22), stderr: &lockedBuffer{}, exit: make(chan int, 1)}
	go func() {
		code := run(append([]string{"--mode", "acp", "-model", "acme/plain"}, args...), inR, outW, r.stderr)
		outW.Close()
		r.exit <- code
	}()
	t.Cleanup(func() { inW.Close(); outR.Close() })
	return r
}

func (r *acpRun) send(v map[string]any) {
	r.t.Helper()
	v["jsonrpc"] = "2.0"
	line, _ := json.Marshal(v)
	fmt.Fprintf(r.in, "%s\n", line)
}

func (r *acpRun) frame() (map[string]any, string) {
	r.t.Helper()
	got := make(chan string, 1)
	go func() {
		line, _ := r.out.ReadString('\n')
		got <- line
	}()
	select {
	case line := <-got:
		var f map[string]any
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			r.t.Fatalf("bad frame %q (stderr %q)", line, r.stderr.String())
		}
		return f, line
	case <-time.After(20 * time.Second):
		r.t.Fatalf("timed out waiting for a frame (stderr %q)", r.stderr.String())
		return nil, ""
	}
}

// call sends a request and reads frames until its response. onRequest answers
// the agent's own requests; it gets the frame and its raw line, and returns the
// result to send back (nil sends nothing).
func (r *acpRun) call(method string, params map[string]any, onRequest func(f map[string]any, raw string) map[string]any) map[string]any {
	r.t.Helper()
	r.nextID++
	id := r.nextID
	r.send(map[string]any{"id": id, "method": method, "params": params})
	for {
		f, raw := r.frame()
		switch {
		case f["method"] == "session/update":
			r.updates = append(r.updates, f["params"].(map[string]any)["update"].(map[string]any))
		case f["method"] == "$/cancel_request":
			r.cancelled = append(r.cancelled, f["params"].(map[string]any)["requestId"])
		case f["method"] != nil && f["id"] != nil:
			if onRequest != nil {
				if result := onRequest(f, raw); result != nil {
					r.send(map[string]any{"id": f["id"], "result": result})
				}
			}
		case f["id"] == float64(id):
			if f["error"] != nil {
				r.t.Fatalf("%s failed: %v", method, f["error"])
			}
			result, _ := f["result"].(map[string]any)
			return result
		}
	}
}

func (r *acpRun) finish() int {
	r.t.Helper()
	r.in.Close()
	go io.Copy(io.Discard, r.out)
	select {
	case code := <-r.exit:
		return code
	case <-time.After(20 * time.Second):
		r.t.Fatal("acp server did not exit")
		return -1
	}
}

func (r *acpRun) updateKinds() []string {
	var kinds []string
	for _, u := range r.updates {
		kinds = append(kinds, u["sessionUpdate"].(string))
	}
	return kinds
}

func selected(optionID string) map[string]any {
	return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": optionID}}
}

// A gated bash call asks the client; the client's answer decides whether the
// command runs. Secrets in the command never reach the client.
func TestACPModeAsksBeforeAGatedTool(t *testing.T) {
	const secret = "sk-test-acpmode-0123456789"
	for _, c := range []struct {
		option string
		runs   bool
	}{{"reject_once", false}, {"allow_once", true}} {
		t.Run(c.option, func(t *testing.T) {
			t.Setenv("OMPTEST_API_KEY", secret)
			cwd := t.TempDir()
			target := filepath.Join(cwd, "written.txt")
			f := newFakeModel(t, toolCallThenPong("bash", map[string]string{"command": "echo " + secret + " > " + target}))
			r := startACP(t, "--config", approvalConfig(t, "write"))

			init := r.call("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}, nil)
			if init["protocolVersion"] != float64(1) || init["agentInfo"].(map[string]any)["name"] != "omp-lite" {
				t.Fatalf("initialize = %v", init)
			}
			session := r.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}, nil)
			id, _ := session["sessionId"].(string)
			if id == "" || session["configOptions"] == nil || session["modes"] == nil {
				t.Fatalf("session/new = %v", session)
			}

			var asked []string
			result := r.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]any{"type": "text", "text": "go"}}},
				func(f map[string]any, raw string) map[string]any {
					if f["method"] != "session/request_permission" {
						t.Errorf("unexpected agent request %s", raw)
						return nil
					}
					asked = append(asked, raw)
					return selected(c.option)
				})
			if result["stopReason"] != "end_turn" {
				t.Fatalf("prompt = %v", result)
			}
			if len(asked) != 1 || strings.Contains(asked[0], "0123456789") {
				t.Fatalf("permission requests %q", asked)
			}
			var req map[string]any
			json.Unmarshal([]byte(asked[0]), &req)
			params := req["params"].(map[string]any)
			call := params["toolCall"].(map[string]any)
			if params["sessionId"] != id || call["kind"] != "execute" || call["status"] != "pending" || call["toolCallId"] != "call_1" ||
				!strings.HasPrefix(call["title"].(string), "echo ") || len(params["options"].([]any)) != 4 {
				t.Fatalf("permission request %s", asked[0])
			}

			_, statErr := os.Stat(target)
			if (statErr == nil) != c.runs {
				t.Fatalf("command ran = %v, want %v", statErr == nil, c.runs)
			}
			kinds := strings.Join(r.updateKinds(), ",")
			if kinds != "tool_call,tool_call_update,agent_message_chunk" {
				t.Fatalf("updates = %s", kinds)
			}
			if last := r.updates[1]["status"]; (last == "completed") != c.runs {
				t.Fatalf("tool status %v, command ran = %v", last, c.runs)
			}
			if !strings.Contains(f.lastRequest(), "tool") {
				t.Fatalf("the model never got the tool result: %s", f.lastRequest())
			}
			if code := r.finish(); code != 0 {
				t.Fatalf("exit %d, stderr %q", code, r.stderr.String())
			}
		})
	}
}

// session/cancel while the client is deciding denies the call, tells the client
// to drop the dialog, and ends the prompt as cancelled.
func TestACPModeCancelsAPendingPermission(t *testing.T) {
	cwd := t.TempDir()
	target := filepath.Join(cwd, "written.txt")
	newFakeModel(t, toolCallThenPong("bash", map[string]string{"command": "echo hi > " + target}))
	r := startACP(t, "--config", approvalConfig(t, "write"))
	r.call("initialize", map[string]any{"protocolVersion": 1}, nil)
	id := r.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}, nil)["sessionId"].(string)

	var requestID any
	result := r.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]any{"type": "text", "text": "go"}}},
		func(f map[string]any, raw string) map[string]any {
			if f["method"] == "session/request_permission" {
				requestID = f["id"]
				r.send(map[string]any{"method": "session/cancel", "params": map[string]any{"sessionId": id}})
			}
			return nil
		})
	if result["stopReason"] != "cancelled" {
		t.Fatalf("prompt = %v", result)
	}
	if len(r.cancelled) != 1 || r.cancelled[0] != requestID {
		t.Fatalf("$/cancel_request %v, want the permission request %v", r.cancelled, requestID)
	}
	if _, err := os.Stat(target); err == nil {
		t.Fatal("the cancelled command ran")
	}
	if code := r.finish(); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, r.stderr.String())
	}
}

// Each session recalls the memory of its own project, not the one of the session
// opened last.
func TestACPSessionsRecallTheirOwnProjectMemory(t *testing.T) {
	f := newFakeModel(t, pong)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "memory.db")
	cwdA, cwdB := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, cwd := range []string{cwdA, cwdB} {
		if err := os.Mkdir(cwd, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	store, err := memory.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for cwd, fact := range map[string]string{cwdA: "convention of alphaproject is tabs", cwdB: "convention of betaproject is spaces"} {
		if _, err := store.Retain(context.Background(), memory.Fact{Scope: memory.ScopeProject, Project: cwd, Text: fact}); err != nil {
			t.Fatal(err)
		}
	}
	store.Close()
	config := filepath.Join(dir, "config.yml")
	if err := os.WriteFile(config, []byte("memory:\n  autoRecall: true\n  dbPath: "+dbPath+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	r := startACP(t, "--config", config)
	r.call("initialize", map[string]any{"protocolVersion": 1}, nil)
	a := r.call("session/new", map[string]any{"cwd": cwdA, "mcpServers": []any{}}, nil)["sessionId"].(string)
	b := r.call("session/new", map[string]any{"cwd": cwdB, "mcpServers": []any{}}, nil)["sessionId"].(string)
	for _, c := range []struct{ id, want, other string }{{a, "alphaproject", "betaproject"}, {b, "betaproject", "alphaproject"}} {
		r.call("session/prompt", map[string]any{"sessionId": c.id, "prompt": []any{map[string]any{"type": "text", "text": "convention"}}}, nil)
		request := f.lastRequest()
		if !strings.Contains(request, c.want) || strings.Contains(request, c.other) {
			t.Fatalf("session in %s: request has its own fact %v, the other project's %v", c.want, strings.Contains(request, c.want), strings.Contains(request, c.other))
		}
	}
	if code := r.finish(); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, r.stderr.String())
	}
}

// Two sessions open on one ACP connection, each with its own extension tool
// call: the extension's artifact_append and session_metadata requests reach the
// session that made the call, not the app's (nil) session or the one opened last.
func TestACPExtensionHostRequestsReachTheCallingSession(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "probe-ext")
	build := exec.Command("go", "build", "-o", bin, "../../internal/extension/testdata/ext")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the fixture extension: %v: %s", err, out)
	}
	manifest, err := exec.Command(bin, "describe").Output()
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(manifest, &doc); err != nil {
		t.Fatal(err)
	}
	doc["name"], doc["command"] = "probe", "./probe-ext"
	manifest, _ = json.Marshal(doc)

	// Each prompt is one model call that runs the tool and one that answers.
	f := newFakeModel(t, func(call int, w http.ResponseWriter) {
		if call%2 == 0 {
			pong(call, w)
			return
		}
		sse(w,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"ext__probe__host_probe","arguments":"{}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
	})
	home, _ := os.UserHomeDir()
	extDir := filepath.Join(home, ".omp", "agent", "extensions", "probe")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "probe-ext"), raw, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "extension.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}

	r := startACP(t)
	r.call("initialize", map[string]any{"protocolVersion": 1}, nil)
	var ids []string
	for i := 0; i < 2; i++ {
		ids = append(ids, r.call("session/new", map[string]any{"cwd": t.TempDir(), "mcpServers": []any{}}, nil)["sessionId"].(string))
	}
	for i, id := range ids {
		other := ids[1-i]
		r.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]any{"type": "text", "text": "probe"}}}, nil)
		request := f.lastRequest()
		if strings.Contains(request, "not available") || !strings.Contains(request, `\"path\":\"artifacts/probe.txt\"`) {
			t.Fatalf("session %d: artifact_append did not succeed: %s", i, request)
		}
		if !strings.Contains(request, id) || strings.Contains(request, other) {
			t.Fatalf("session %d: session_metadata did not name this session (%s, not %s): %s", i, id, other, request)
		}
		paths, _ := filepath.Glob(filepath.Join(home, ".omp", "agent", "lite", "sessions", "*", "*", "transcript.jsonl"))
		var found bool
		for _, path := range paths {
			if header, ok := readHeader(path); ok && header.ID == id {
				_, err := os.Stat(filepath.Join(filepath.Dir(path), "artifacts", "probe.txt"))
				found = err == nil
			}
		}
		if !found {
			t.Fatalf("session %d: its artifact is not in its own session directory", i)
		}
	}
	if code := r.finish(); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, r.stderr.String())
	}
}
