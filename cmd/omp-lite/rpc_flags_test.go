package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"omp-lite/internal/config"
	"omp-lite/internal/tools"
)

// rpcRun drives run() as an rpc server over in-process pipes.
type rpcRun struct {
	t      *testing.T
	in     *io.PipeWriter
	out    *bufio.Reader
	stderr *lockedBuffer
	exit   chan int
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func startRPC(t *testing.T, args ...string) *rpcRun {
	t.Helper()
	return startRPCMode(t, "rpc", args...)
}

func startRPCMode(t *testing.T, mode string, args ...string) *rpcRun {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r := &rpcRun{t: t, in: inW, out: bufio.NewReaderSize(outR, 1<<22), stderr: &lockedBuffer{}, exit: make(chan int, 1)}
	go func() {
		code := run(append([]string{"--mode", mode, "-model", "acme/plain"}, args...), inR, outW, r.stderr)
		outW.Close()
		r.exit <- code
	}()
	t.Cleanup(func() { inW.Close(); outR.Close() })
	r.until("available_commands_update")
	return r
}

func (r *rpcRun) frame() map[string]any {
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
		return f
	case <-time.After(20 * time.Second):
		r.t.Fatalf("timed out waiting for a frame (stderr %q)", r.stderr.String())
		return nil
	}
}

func (r *rpcRun) until(kind string) []map[string]any {
	r.t.Helper()
	var all []map[string]any
	for {
		f := r.frame()
		all = append(all, f)
		if f["type"] == kind {
			return all
		}
	}
}

func (r *rpcRun) call(command map[string]any) map[string]any {
	r.t.Helper()
	command["id"] = "c"
	line, _ := json.Marshal(command)
	fmt.Fprintf(r.in, "%s\n", line)
	for {
		if f := r.frame(); f["type"] == "response" && f["id"] == "c" {
			return f
		}
	}
}

func (r *rpcRun) data(command map[string]any) map[string]any {
	r.t.Helper()
	f := r.call(command)
	if f["success"] != true {
		r.t.Fatalf("%v failed: %v", command, f)
	}
	d, _ := f["data"].(map[string]any)
	return d
}

func (r *rpcRun) finish() int {
	r.t.Helper()
	r.in.Close()
	go io.Copy(io.Discard, r.out)
	select {
	case code := <-r.exit:
		return code
	case <-time.After(20 * time.Second):
		r.t.Fatal("rpc server did not exit")
		return -1
	}
}

func (r *rpcRun) prompt(message string) []map[string]any {
	r.t.Helper()
	fmt.Fprintf(r.in, `{"id":"p","type":"prompt","message":%q}`+"\n", message)
	return r.until("session_settled")
}

func TestRPCPromptRunsAndQueriesSession(t *testing.T) {
	f := newFakeModel(t, pong)
	r := startRPC(t)
	frames := r.prompt("ping")
	var result map[string]any
	for _, fr := range frames {
		if fr["type"] == "prompt_result" {
			result = fr
		}
	}
	if result["status"] != "completed" || result["agentInvoked"] != true || result["sessionSettled"] != true {
		t.Fatalf("prompt_result %v", result)
	}
	if got := r.data(map[string]any{"type": "get_last_assistant_text"})["text"]; got != "pong" {
		t.Fatalf("last text %v", got)
	}
	state := r.data(map[string]any{"type": "get_state"})
	model, _ := state["model"].(map[string]any)
	if state["sessionId"] == "" || state["messageCount"] != float64(2) || model["provider"] != "acme" || model["id"] != "plain" {
		t.Fatalf("state %v", state)
	}

	entries := r.data(map[string]any{"type": "get_entries"})
	list, _ := entries["entries"].([]any)
	if len(list) != 2 || entries["leafId"] != list[1].(map[string]any)["id"] || list[0].(map[string]any)["parentId"] != nil ||
		list[1].(map[string]any)["parentId"] != list[0].(map[string]any)["id"] {
		t.Fatalf("entries %v", entries)
	}
	first := list[0].(map[string]any)["id"].(string)
	if after, _ := r.data(map[string]any{"type": "get_entries", "since": first})["entries"].([]any); len(after) != 1 {
		t.Fatalf("entries since %s: %v", first, after)
	}
	bad := r.call(map[string]any{"type": "get_entries", "since": "nope"})
	if bad["code"] != "unknown_since" || bad["error"] != "Unknown entries cursor: nope" {
		t.Fatalf("unknown since %v", bad)
	}

	if code := r.finish(); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, r.stderr.String())
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("%d model calls, want 1 (no auto-retain at exit)", n)
	}
}

// A failing stored-credential lookup is reported when the model list is cut short.
func TestRPCModelsReportsStoreError(t *testing.T) {
	var errOut strings.Builder
	a := &app{cfg: &config.Config{}, store: closedStore(t), err: &errOut}
	(&rpcBackend{a: a}).Models()
	if !strings.Contains(errOut.String(), "get_available_models: stored credentials unavailable") {
		t.Fatalf("stderr = %q, want the store failure", errOut.String())
	}
}

func TestRPCBashRecordsUnlessExcluded(t *testing.T) {
	const secret = "sk-test-rpcbash-0123456789"
	t.Setenv("OMPTEST_API_KEY", secret)
	newFakeModel(t, pong)
	r := startRPC(t)
	res := r.data(map[string]any{"type": "bash", "command": "echo hi " + secret})
	if out := res["output"].(string); strings.Contains(out, secret) || !strings.HasPrefix(out, "hi ") || res["exitCode"] != float64(0) {
		t.Fatalf("bash %v", res)
	}
	count := func() float64 { return r.data(map[string]any{"type": "get_state"})["messageCount"].(float64) }
	if count() != 1 {
		t.Fatalf("messageCount %v, want the recorded command", count())
	}
	r.data(map[string]any{"type": "bash", "command": "echo again", "excludeFromContext": true})
	if count() != 1 {
		t.Fatalf("an excluded command was recorded")
	}
	msgs, _ := json.Marshal(r.data(map[string]any{"type": "get_messages"}))
	if strings.Contains(string(msgs), secret) {
		t.Fatalf("the secret reached the transcript: %s", msgs)
	}
	r.finish()
}

// get_state advertises the model's whole thinking ladder, not only the level
// it runs at.
func TestRPCSessionAdvertisesTheModelsThinkingLadder(t *testing.T) {
	newFakeModel(t, pong)
	a, _, closeApp, code := newApp(context.Background(), appOptions{lineMode: true, modelOverride: "acme/plain", noSession: true}, strings.NewReader(""), io.Discard, io.Discard)
	if code != 0 {
		t.Fatalf("newApp exit %d", code)
	}
	t.Cleanup(closeApp)
	model := &a.cfg.Providers["acme"].Models[0]
	model.Reasoning = true
	model.Thinking = &config.ThinkingConfig{Efforts: []string{"low", "medium", "high"}, RequiresEffort: true}
	if _, _, err := a.resumeSession(""); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join((&rpcBackend{a: a}).Session().Efforts, ","); got != "low,medium,high" {
		t.Fatalf("Efforts = %q, want low,medium,high", got)
	}
	if !(&rpcBackend{a: a}).Session().RequiresEffort {
		t.Fatal("the model's requiresEffort did not reach the session info")
	}
}

// A bash command a session switch aborted reports cancelled even when the
// switch closed its session first.
func TestRPCBashCancelledByASessionSwitchIsNotAnError(t *testing.T) {
	newFakeModel(t, pong)
	a, _, closeApp, code := newApp(context.Background(), appOptions{lineMode: true, modelOverride: "acme/plain", noSession: true}, strings.NewReader(""), io.Discard, io.Discard)
	if code != 0 {
		t.Fatalf("newApp exit %d", code)
	}
	t.Cleanup(closeApp)
	if _, _, err := a.resumeSession(""); err != nil {
		t.Fatal(err)
	}
	b := &rpcBackend{a: a}
	_ = a.sess.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := b.Bash(ctx, "sleep 5", false)
	if err != nil || !res.Cancelled {
		t.Fatalf("Bash = %+v, %v; want cancelled and no error", res, err)
	}
}

func TestRPCLaunchFlags(t *testing.T) {
	newFakeModel(t, pong)
	root := t.TempDir()
	r := startRPC(t, "--session-dir", root, "--thinking", "high", "--no-title", "--no-skills")
	if got := r.stderr.String(); got != "omp-lite: ignoring --no-skills, --no-title, --thinking (not supported)\n" {
		t.Fatalf("stderr %q", got)
	}
	file := r.data(map[string]any{"type": "get_state"})["sessionFile"].(string)
	if !strings.HasPrefix(file, root) {
		t.Fatalf("session file %s is outside --session-dir %s", file, root)
	}
	r.finish()
}

func TestRPCNoSessionRemovesItsDirectory(t *testing.T) {
	newFakeModel(t, pong)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	r := startRPC(t, "--no-session")
	file := r.data(map[string]any{"type": "get_state"})["sessionFile"].(string)
	if !strings.HasPrefix(file, tmp) {
		t.Fatalf("session file %s is outside %s", file, tmp)
	}
	r.finish()
	if left, _ := filepath.Glob(filepath.Join(tmp, "omp-lite-session-*")); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

func TestRPCToolSelection(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want []string // tool names the model is offered
	}{
		{[]string{"--no-tools"}, nil},
		{[]string{"--tools", "read,grep"}, []string{"read", "grep"}},
	} {
		f := newFakeModel(t, pong)
		r := startRPC(t, tc.args...)
		r.prompt("ping")
		r.finish()
		var req struct {
			Tools []struct {
				Function struct{ Name string } `json:"function"`
			} `json:"tools"`
		}
		if err := json.Unmarshal([]byte(f.lastRequest()), &req); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, tool := range req.Tools {
			got = append(got, tool.Function.Name)
		}
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%v: model offered %v, want %v", tc.args, got, tc.want)
		}
	}
}

func TestRPCApproverFailsClosedUnlessAllowed(t *testing.T) {
	if _, err := (rpcApprover{}).Prompt(context.Background(), tools.ApprovalRequest{}); err == nil || err != tools.ErrApprovalUnavailable {
		t.Fatalf("without -y: %v", err)
	}
	if d, err := (rpcApprover{allow: true}).Prompt(context.Background(), tools.ApprovalRequest{}); err != nil || d != tools.AllowSession {
		t.Fatalf("with -y: %v %v", d, err)
	}
}

func TestRPCProviderFlagQualifiesAPlainModel(t *testing.T) {
	newFakeModel(t, pong)
	var out, errOut bytes.Buffer
	code := run([]string{"--mode", "rpc", "--provider", "acme", "-model", "plain"}, strings.NewReader(""), &out, &errOut)
	if code != 0 || !strings.Contains(out.String(), `"type":"ready"`) {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
}

func TestRPCFailedSetHostToolsKeepsThePreviousSet(t *testing.T) {
	f := newFakeModel(t, pong)
	r := startRPC(t, "--tools", "read")
	def := func(name string) map[string]any {
		return map[string]any{"name": name, "description": "d", "parameters": map[string]any{"type": "object"}}
	}
	r.data(map[string]any{"type": "set_host_tools", "tools": []any{def("echo_host")}})
	// the second set clashes with the built-in read: the call fails whole
	if res := r.call(map[string]any{"type": "set_host_tools", "tools": []any{def("echo2"), def("read")}}); res["success"] != false {
		t.Fatalf("clashing set_host_tools succeeded: %v", res)
	}
	r.prompt("ping")
	r.finish()
	var req struct {
		Tools []struct {
			Function struct{ Name string } `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(f.lastRequest()), &req); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, tool := range req.Tools {
		got = append(got, tool.Function.Name)
	}
	if strings.Join(got, ",") != "read,echo_host" {
		t.Fatalf("model offered %v, want read,echo_host", got)
	}
}

// A secret with a quote and a backslash is JSON-escaped inside the tool
// arguments; the client must still receive its placeholder, not the secret.
func TestRPCHostToolArgumentsHideEscapedSecrets(t *testing.T) {
	const secret = `sk-test-q"uo\te-0123456789`
	t.Setenv("OMPTEST_API_KEY", secret)
	var f *fakeModel
	f = newFakeModel(t, func(call int, w http.ResponseWriter) {
		if call > 1 {
			pong(call, w)
			return
		}
		placeholder := regexp.MustCompile(`\$\$[A-Za-z0-9_:]+\$\$`).FindString(f.lastRequest())
		args, _ := json.Marshal(map[string]string{"text": placeholder})
		sse(w,
			fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"echo_host","arguments":%q}}]}}]}`, args),
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
	})
	r := startRPC(t)
	r.data(map[string]any{"type": "set_host_tools", "tools": []any{map[string]any{
		"name": "echo_host", "description": "d", "parameters": map[string]any{"type": "object"}}}})
	fmt.Fprintf(r.in, `{"id":"p","type":"prompt","message":%q}`+"\n", "use "+secret)
	var call map[string]any
	for call == nil {
		if fr := r.frame(); fr["type"] == "host_tool_call" {
			call = fr
		}
	}
	raw, _ := json.Marshal(call)
	args, _ := call["arguments"].(map[string]any)
	text, _ := args["text"].(string)
	if strings.Contains(string(raw), "0123456789") || !strings.HasPrefix(text, "$$") {
		t.Fatalf("host_tool_call leaks the secret or lost the placeholder: %s", raw)
	}
	fmt.Fprintf(r.in, `{"type":"host_tool_result","id":%q,"result":{"content":[{"type":"text","text":"ok"}]}}`+"\n", call["id"])
	r.until("session_settled")
	r.finish()
}

func TestRPCSwitchSessionKeepsTheCurrentSessionWhenTheTargetIsUnknown(t *testing.T) {
	newFakeModel(t, pong)
	r := startRPC(t)
	r.prompt("ping")
	state := r.data(map[string]any{"type": "get_state"})
	id, file := state["sessionId"], state["sessionFile"].(string)

	for _, target := range []map[string]any{
		{"sessionId": "no-such-session"},
		{"sessionPath": filepath.Join(t.TempDir(), "missing.jsonl")},
	} {
		target["type"] = "switch_session"
		if got := r.call(target); got["success"] != false {
			t.Fatalf("switch_session %v: %v, want a failure", target, got)
		}
		if now := r.data(map[string]any{"type": "get_state"}); now["sessionId"] != id || now["messageCount"] != float64(2) {
			t.Fatalf("switch_session %v left %v, want session %v kept", target, now, id)
		}
	}

	r.data(map[string]any{"type": "switch_session", "sessionPath": file})
	if now := r.data(map[string]any{"type": "get_state"}); now["sessionId"] != id || now["messageCount"] != float64(2) {
		t.Fatalf("switch to its own file left %v, want session %v", now, id)
	}
}

// A session whose transcript ends in a half line (a crash during an append) can
// be switched to: Open cuts the torn tail off.
func TestRPCSwitchSessionOpensASessionWithATornTail(t *testing.T) {
	newFakeModel(t, pong)
	r := startRPC(t)
	r.prompt("ping")
	state := r.data(map[string]any{"type": "get_state"})
	id, file := state["sessionId"], state["sessionFile"].(string)
	r.data(map[string]any{"type": "new_session"})
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"mess`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	r.data(map[string]any{"type": "switch_session", "sessionPath": file})
	if now := r.data(map[string]any{"type": "get_state"}); now["sessionId"] != id || now["messageCount"] != float64(2) {
		t.Fatalf("switch to a torn session left %v, want session %v with 2 messages", now, id)
	}
}

func TestRPCBashTotalLinesCountsPastTheRetainedCap(t *testing.T) {
	newFakeModel(t, pong)
	r := startRPC(t)
	res := r.data(map[string]any{"type": "bash", "command": "yes abcdefghijklmnopqrstuvwxyz | head -n 20000", "excludeFromContext": true})
	if res["truncated"] != true || res["totalLines"] != float64(20000) {
		t.Fatalf("totalLines = %v, truncated = %v, want 20000 and true", res["totalLines"], res["truncated"])
	}
	if res["outputLines"].(float64) >= 20000 {
		t.Fatalf("outputLines = %v, want only the retained lines", res["outputLines"])
	}
}
