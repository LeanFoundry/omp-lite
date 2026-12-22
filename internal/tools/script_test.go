package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"omp-lite/internal/config"
	"omp-lite/internal/script"
)

func scriptConfig() config.ScriptConfig {
	return config.ScriptConfig{Lua: true, HostRuntimes: "auto", TimeoutMS: 2000, MaxOutputBytes: 1 << 20}
}

func callScript(t *testing.T, r *Registry, tc *Context, args string) (string, bool) {
	t.Helper()
	result, err := r.Call(context.Background(), "script", json.RawMessage(args), tc)
	if err != nil {
		t.Fatalf("Call returned an internal error: %v", err)
	}
	return result.Content, result.IsError
}

func TestRegisterScriptTool(t *testing.T) {
	r := NewRegistry()
	if err := RegisterScript(r, ScriptDeps{Config: scriptConfig()}); err != nil {
		t.Fatalf("RegisterScript: %v", err)
	}
	handler, ok := r.Lookup("script")
	if !ok {
		t.Fatal("script tool was not registered")
	}
	tool := handler.Tool()
	if tool.Name != "script" || tool.Approval != "write" {
		t.Fatalf("tool = %#v", tool)
	}
	if !strings.Contains(tool.Description, "Lua") || !strings.Contains(tool.Description, "never installed") {
		t.Fatalf("description does not state the sandbox and host-runtime rules: %q", tool.Description)
	}
	if err := RegisterScript(r, ScriptDeps{Config: scriptConfig()}); err == nil {
		t.Fatal("duplicate registration succeeded")
	}
	if err := RegisterScript(nil, ScriptDeps{}); err == nil {
		t.Fatal("nil registry succeeded")
	}
}

func TestScriptToolLuaResult(t *testing.T) {
	r := NewRegistry()
	if err := RegisterScript(r, ScriptDeps{Config: scriptConfig()}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	content, isError := callScript(t, r, &Context{Cwd: root, Root: root}, `{"code":"return 1 + 1"}`)
	if isError || content != "result: 2" {
		t.Fatalf("content = %q, isError = %v", content, isError)
	}
	content, isError = callScript(t, r, &Context{Cwd: root, Root: root}, `{"code":"return args.n","args":{"n":7}}`)
	if isError || content != "result: 7" {
		t.Fatalf("args content = %q, isError = %v", content, isError)
	}
	content, isError = callScript(t, r, &Context{Cwd: root, Root: root}, `{"code":"print('hello')"}`)
	if isError || content != "hello" {
		t.Fatalf("print content = %q, isError = %v", content, isError)
	}
}

func TestScriptToolValidationAndSandbox(t *testing.T) {
	r := NewRegistry()
	if err := RegisterScript(r, ScriptDeps{Config: scriptConfig()}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	tc := &Context{Cwd: root, Root: root}

	content, isError := callScript(t, r, tc, `{}`)
	if !isError || !strings.Contains(content, "provide code or path") {
		t.Fatalf("empty content = %q, isError = %v", content, isError)
	}
	content, isError = callScript(t, r, tc, `{"language":"ruby","code":"1"}`)
	if !isError || !strings.Contains(content, "invalid arguments for script") {
		t.Fatalf("language content = %q, isError = %v", content, isError)
	}
	content, isError = callScript(t, r, tc, `{"code":"return omp.fs.read('../secret')"}`)
	if !isError || !strings.Contains(content, "escapes the allowed root") {
		t.Fatalf("traversal content = %q, isError = %v", content, isError)
	}
	content, isError = callScript(t, r, tc, `{"code":"return 1","path":"a.lua"}`)
	if !isError || !strings.Contains(content, "mutually exclusive") {
		t.Fatalf("both content = %q, isError = %v", content, isError)
	}
	content, isError = callScript(t, r, tc, `{"code":"while true do end","timeout_ms":100}`)
	if !isError || !strings.Contains(content, "timeout") {
		t.Fatalf("timeout content = %q, isError = %v", content, isError)
	}
}

func TestScriptToolExecBridge(t *testing.T) {
	var dir string
	r := NewRegistry()
	err := RegisterScript(r, ScriptDeps{
		Config: scriptConfig(),
		Exec: func(ctx context.Context, req script.ExecRequest) (script.ExecResult, error) {
			dir = req.Dir
			return script.ExecResult{Stdout: "ok", ExitCode: 0}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	content, isError := callScript(t, r, &Context{Cwd: root, Root: root}, `{"code":"local r = omp.exec('x'); return r.stdout"}`)
	if isError || content != `result: "ok"` {
		t.Fatalf("content = %q, isError = %v", content, isError)
	}
	if dir != root {
		t.Fatalf("exec dir = %q, want %q", dir, root)
	}

	noBridge := NewRegistry()
	if err := RegisterScript(noBridge, ScriptDeps{Config: scriptConfig()}); err != nil {
		t.Fatal(err)
	}
	content, isError = callScript(t, noBridge, &Context{Cwd: root, Root: root}, `{"code":"return omp.exec('x').error"}`)
	if isError || !strings.Contains(content, "no shell bridge configured") {
		t.Fatalf("missing bridge content = %q, isError = %v", content, isError)
	}
}

func TestScriptToolDisabledLua(t *testing.T) {
	cfg := scriptConfig()
	cfg.Lua = false
	r := NewRegistry()
	if err := RegisterScript(r, ScriptDeps{Config: cfg}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	content, isError := callScript(t, r, &Context{Cwd: root, Root: root}, `{"code":"return 1"}`)
	if !isError || !strings.Contains(content, "disabled") {
		t.Fatalf("content = %q, isError = %v", content, isError)
	}
}

func TestScriptResultFormatting(t *testing.T) {
	content, isError := scriptResultContent(script.Result{Language: "lua", Value: map[string]any{"a": 1}})
	if isError || content != `result: {"a":1}` {
		t.Fatalf("value content = %q, isError = %v", content, isError)
	}
	content, isError = scriptResultContent(script.Result{Language: "lua", Output: "line", Error: "boom"})
	if !isError || !strings.Contains(content, "line") || !strings.Contains(content, "boom") {
		t.Fatalf("error content = %q, isError = %v", content, isError)
	}
	content, isError = scriptResultContent(script.Result{Language: "js", Runtime: "node 24"})
	if isError || !strings.Contains(content, "shell-equivalent") || !strings.Contains(content, "node 24") {
		t.Fatalf("host note content = %q, isError = %v", content, isError)
	}
	content, isError = scriptResultContent(script.Result{Language: "lua"})
	if isError || !strings.Contains(content, "no output") {
		t.Fatalf("empty content = %q, isError = %v", content, isError)
	}
}

func TestScriptToolApprovals(t *testing.T) {
	r := NewRegistry()
	err := RegisterScript(r, ScriptDeps{
		Config: scriptConfig(),
		Exec: func(context.Context, script.ExecRequest) (script.ExecResult, error) {
			return script.ExecResult{Stdout: "ok"}, nil
		},
		CDP: func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{}`), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	code := `{"code":"omp.cdp('Runtime.evaluate', {expression = '1'}); omp.exec('a'); local r = omp.exec('b'); return r.error or r.stdout"}`
	for i, tt := range []struct {
		mode   string
		policy map[string]string
		want   int // shell prompts over two runs
	}{
		{"", nil, 0},
		{"yolo", nil, 0},
		{"write", nil, 1}, // allowed for the session
		{"always-ask", map[string]string{"bash": "allow"}, 0},
		{"yolo", map[string]string{"bash": "prompt"}, 4}, // prompt asks every time, as for bash
	} {
		r.SetApprovalPolicy(tt.mode, tt.policy)
		approver := &tierRecorder{decision: AllowSession}
		tc := &Context{Cwd: root, Root: root, SessionID: fmt.Sprintf("s%d", i), Approver: approver}
		for range 2 {
			if content, isError := callScript(t, r, tc, code); isError || content != `result: "ok"` {
				t.Fatalf("%s %v: %q", tt.mode, tt.policy, content)
			}
		}
		if got := strings.Count(strings.Join(approver.tiers, " "), "shell"); got != tt.want {
			t.Fatalf("%s %v: shell prompts = %d, want %d", tt.mode, tt.policy, got, tt.want)
		}
	}
	// A needed prompt with nobody to ask refuses the command, as for bash.
	r.SetApprovalPolicy("write", nil)
	content, _ := callScript(t, r, &Context{Cwd: root, Root: root, SessionID: "headless"}, code)
	if content != `result: "script exec requires shell approval, but this session has no interactive approver"` {
		t.Fatalf("no approver: %q", content)
	}
}

func TestScriptExecFollowsBashPolicy(t *testing.T) {
	run := func(t *testing.T, cfg config.BashConfig, policy map[string]string, command string) (string, int) {
		t.Helper()
		r := newRegistry(t)
		ConfigureBash(r, cfg)
		if policy != nil {
			r.SetApprovalPolicy("yolo", policy)
		}
		calls := 0
		if err := RegisterScript(r, ScriptDeps{
			Config: scriptConfig(),
			Exec: func(ctx context.Context, req script.ExecRequest) (script.ExecResult, error) {
				calls++
				return script.ExecResult{Stdout: "ran", ExitCode: 0}, nil
			},
		}); err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		args, err := json.Marshal(map[string]string{"code": fmt.Sprintf("local r = omp.exec(%q); return r.stdout .. '|' .. tostring(r.error)", command)})
		if err != nil {
			t.Fatal(err)
		}
		content, _ := callScript(t, r, &Context{Cwd: root, Root: root}, string(args))
		return content, calls
	}
	enabled := config.BashConfig{Enabled: true}
	if content, calls := run(t, enabled, nil, "echo hi"); calls != 1 || !strings.Contains(content, "ran") {
		t.Fatalf("allowed command: calls=%d content=%q", calls, content)
	}
	if content, calls := run(t, config.BashConfig{}, nil, "echo hi"); calls != 0 || !strings.Contains(content, "disabled") {
		t.Fatalf("bash disabled: calls=%d content=%q", calls, content)
	}
	if content, calls := run(t, enabled, map[string]string{"bash": "deny"}, "echo hi"); calls != 0 || !strings.Contains(content, "blocked") {
		t.Fatalf("bash denied by approval policy: calls=%d content=%q", calls, content)
	}
	intercept := config.BashConfig{Enabled: true, Interceptor: config.BashInterceptorConfig{Enabled: true}}
	if content, calls := run(t, intercept, nil, "cat notes.txt"); calls != 0 || !strings.Contains(content, "Use the `read` tool") {
		t.Fatalf("interceptor: calls=%d content=%q", calls, content)
	}
}

func TestScriptCDPFollowsBrowserPolicy(t *testing.T) {
	run := func(t *testing.T, deny bool, policy map[string]string) (string, bool, int) {
		t.Helper()
		r := newRegistry(t)
		if policy != nil {
			r.SetApprovalPolicy("yolo", policy)
		}
		if deny {
			r.SetDeniedTools("browser")
		}
		calls := 0
		if err := RegisterScript(r, ScriptDeps{
			Config: scriptConfig(),
			CDP: func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
				calls++
				return json.RawMessage(`{}`), nil
			},
		}); err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		content, isError := callScript(t, r, &Context{Cwd: root, Root: root}, `{"code":"omp.cdp('Runtime.evaluate', {expression = '1'}); return 1"}`)
		return content, isError, calls
	}
	if content, isError, calls := run(t, false, nil); isError || calls != 1 {
		t.Fatalf("allowed: calls=%d isError=%v content=%q", calls, isError, content)
	}
	if content, isError, calls := run(t, true, nil); !isError || calls != 0 || !strings.Contains(content, "disabled") {
		t.Fatalf("browser denied: calls=%d isError=%v content=%q", calls, isError, content)
	}
	if content, isError, calls := run(t, false, map[string]string{"browser": "deny"}); !isError || calls != 0 || !strings.Contains(content, "blocked") {
		t.Fatalf("browser blocked by approval policy: calls=%d isError=%v content=%q", calls, isError, content)
	}
}

func TestScriptExecReportsTimeoutAndCancelInStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sleep")
	}
	result, err := ScriptExec(context.Background(), script.ExecRequest{Command: "sleep 5", Dir: t.TempDir(), TimeoutMS: 100})
	if err != nil {
		t.Fatal(err)
	}
	if result.Truncated || !strings.Contains(result.Stderr, "timed out") || result.ExitCode == 0 {
		t.Fatalf("timeout result = %+v", result)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	result, err = ScriptExec(ctx, script.ExecRequest{Command: "sleep 5", Dir: t.TempDir(), TimeoutMS: 60000})
	if err != nil {
		t.Fatal(err)
	}
	if result.Truncated || !strings.Contains(result.Stderr, "canceled") {
		t.Fatalf("cancel result = %+v", result)
	}
}

type argsRecorder struct{ args []string }

func (a *argsRecorder) Prompt(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	a.args = append(a.args, req.Args)
	return Allow, nil
}

func TestScriptExecApprovalArgsAreBounded(t *testing.T) {
	r := NewRegistry()
	err := RegisterScript(r, ScriptDeps{
		Config: scriptConfig(),
		Exec: func(context.Context, script.ExecRequest) (script.ExecResult, error) {
			return script.ExecResult{Stdout: "ok"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	r.SetApprovalPolicy("write", nil)
	approver := &argsRecorder{}
	tc := &Context{Cwd: root, Root: root, SessionID: "s1", Approver: approver}
	if content, isError := callScript(t, r, tc, `{"code":"omp.exec(string.rep('x', 100000)); return 1"}`); isError {
		t.Fatalf("script: %q", content)
	}
	if len(approver.args) != 1 || !strings.HasPrefix(approver.args[0], "exec: x") || len(approver.args[0]) > approvalArgsLimit+64 {
		t.Fatalf("approval args = %d prompts, first %d bytes", len(approver.args), len(approver.args[0]))
	}
}

// fakeBunMarker puts a fake bun first on PATH and returns the file that a run
// of it creates.
func fakeBunMarker(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the runtime")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	body := "#!/bin/sh\n[ \"$1\" = --version ] || : > '" + marker + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "bun"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return marker
}

type tierRecorder struct {
	decision ApprovalDecision
	tiers    []string
}

func (a *tierRecorder) Prompt(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	a.tiers = append(a.tiers, req.Tier)
	return a.decision, nil
}

func TestScriptHostLanguagesNeedShellApproval(t *testing.T) {
	marker := fakeBunMarker(t)
	r := NewRegistry()
	if err := RegisterScript(r, ScriptDeps{Config: scriptConfig()}); err != nil {
		t.Fatal(err)
	}
	r.SetApprovalPolicy("write", nil)
	root := t.TempDir()
	for _, name := range []string{"a.js", "a.MJS", "a.cjs", "a.ts", "a.mts", "a.cts"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	approver := &tierRecorder{decision: Deny}
	tc := &Context{Cwd: root, Root: root, SessionID: "s1", Approver: approver}
	for _, args := range []string{
		`{"language":"js","code":"1"}`, `{"language":"ts","code":"1"}`,
		`{"path":"a.js"}`, `{"path":"a.MJS"}`, `{"path":"a.cjs"}`,
		`{"path":"a.ts"}`, `{"path":"a.mts"}`, `{"path":"a.cts"}`,
	} {
		approver.tiers = nil
		content, isError := callScript(t, r, tc, args)
		if !isError || content != "user denied script" || len(approver.tiers) != 1 || approver.tiers[0] != "shell" {
			t.Fatalf("%s: tiers = %v, content = %q", args, approver.tiers, content)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a denied script reached the host runtime")
	}
	approver.tiers = nil
	for _, args := range []string{`{"code":"return 1"}`, `{"language":"lua","code":"return 1"}`} {
		if content, isError := callScript(t, r, tc, args); isError || len(approver.tiers) != 0 {
			t.Fatalf("%s: tiers = %v, content = %q", args, approver.tiers, content)
		}
	}
}

func TestScriptLuaSessionApprovalDoesNotCoverHostLanguages(t *testing.T) {
	fakeBunMarker(t)
	r := NewRegistry()
	if err := RegisterScript(r, ScriptDeps{Config: scriptConfig()}); err != nil {
		t.Fatal(err)
	}
	r.SetApprovalPolicy("always-ask", nil)
	root := t.TempDir()
	approver := &tierRecorder{decision: AllowSession}
	tc := &Context{Cwd: root, Root: root, SessionID: "s1", Approver: approver}
	for _, args := range []string{`{"code":"return 1"}`, `{"code":"return 1"}`, `{"language":"js","code":"1"}`} {
		if content, isError := callScript(t, r, tc, args); isError {
			t.Fatalf("%s: %q", args, content)
		}
	}
	if strings.Join(approver.tiers, ",") != "write,shell" {
		t.Fatalf("tiers = %v, want one write and one shell prompt", approver.tiers)
	}
}

func TestScriptHostLanguagesFollowBashPolicy(t *testing.T) {
	marker := fakeBunMarker(t)
	root := t.TempDir()
	for _, tt := range []struct {
		name    string
		enabled bool
		policy  map[string]string
		want    string
	}{
		{"disabled", false, nil, `tool "bash" is disabled in this session; script js is refused`},
		{"denied", true, map[string]string{"bash": "deny"}, `tool "bash" is blocked by tools.approval; script js is refused`},
		{"denied, script allowed", true, map[string]string{"bash": "deny", "script": "allow"}, `tool "bash" is blocked by tools.approval; script js is refused`},
	} {
		r := newRegistry(t)
		ConfigureBash(r, config.BashConfig{Enabled: tt.enabled})
		r.SetApprovalPolicy("yolo", tt.policy)
		if err := RegisterScript(r, ScriptDeps{Config: scriptConfig()}); err != nil {
			t.Fatal(err)
		}
		tc := &Context{Cwd: root, Root: root}
		content, isError := callScript(t, r, tc, `{"language":"js","code":"1"}`)
		if !isError || content != tt.want {
			t.Fatalf("%s: content = %q, isError = %v", tt.name, content, isError)
		}
		if content, isError := callScript(t, r, tc, `{"code":"return 1"}`); isError {
			t.Fatalf("%s: lua was refused: %q", tt.name, content)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a refused script reached the host runtime")
	}
}

// tools.approval.bash: prompt asks for js and ts as it does for bash: every
// time, whatever the mode and the script policy say.
func TestScriptHostLanguagesPromptLikeBash(t *testing.T) {
	fakeBunMarker(t)
	root := t.TempDir()
	r := newRegistry(t)
	r.SetApprovalPolicy("yolo", map[string]string{"bash": "prompt", "script": "allow"})
	if err := RegisterScript(r, ScriptDeps{Config: scriptConfig()}); err != nil {
		t.Fatal(err)
	}
	approver := &countingApprover{decision: AllowSession}
	tc := &Context{Cwd: root, Root: root, Approver: approver}
	for want := 1; want <= 2; want++ {
		callScript(t, r, tc, `{"language":"js","code":"1"}`)
		if approver.calls != want {
			t.Fatalf("%d prompts after js call %d", approver.calls, want)
		}
	}
	if content, isError := callScript(t, r, tc, `{"code":"return 1"}`); isError || approver.calls != 2 {
		t.Fatalf("lua: %q, %d prompts", content, approver.calls)
	}
}

// slowApprover answers after delay, or never when delay is negative.
type slowApprover struct {
	delay time.Duration
	asked chan struct{}
}

func (a *slowApprover) Prompt(ctx context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
	if a.asked != nil {
		a.asked <- struct{}{}
	}
	var answered <-chan time.Time
	if a.delay >= 0 {
		answered = time.After(a.delay)
	}
	select {
	case <-answered:
		return Allow, nil
	case <-ctx.Done():
		return Deny, ctx.Err()
	}
}

// fakeExecBun puts a runtime on PATH that calls omp.exec once and prints the
// bridge reply.
func fakeExecBun(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	body := `#!/bin/sh
[ "$1" = --version ] && exit 0
printf '%s\n' '{"op":"exec","args":["x",null]}' >&4
IFS= read -r reply <&3
echo "REPLY=$reply"
`
	if err := os.WriteFile(filepath.Join(dir, "bun"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestScriptTimeoutExcludesApprovalWait(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the runtime")
	}
	fakeExecBun(t)
	r := NewRegistry()
	err := RegisterScript(r, ScriptDeps{
		Config: scriptConfig(),
		Exec: func(ctx context.Context, _ script.ExecRequest) (script.ExecResult, error) {
			return script.ExecResult{Stdout: "ran"}, ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.SetApprovalPolicy("yolo", map[string]string{"bash": "prompt"})
	root := t.TempDir()
	tc := &Context{Cwd: root, Root: root, Approver: &slowApprover{delay: 700 * time.Millisecond}}
	for _, args := range []string{
		`{"code":"return omp.exec('x').stdout","timeout_ms":500}`,
		`{"language":"js","code":"1","timeout_ms":500}`,
	} {
		if content, isError := callScript(t, r, tc, args); isError || !strings.Contains(content, "ran") {
			t.Fatalf("%s: %q", args, content)
		}
	}
	// The script's own time still counts after the answer.
	content, isError := callScript(t, r, tc, `{"code":"omp.exec('x'); while true do end","timeout_ms":500}`)
	if !isError || !strings.Contains(content, "timeout after 500ms") {
		t.Fatalf("after the prompt: %q", content)
	}
}

func TestScriptCancelEndsApprovalPrompt(t *testing.T) {
	r := NewRegistry()
	err := RegisterScript(r, ScriptDeps{
		Config: scriptConfig(),
		Exec: func(context.Context, script.ExecRequest) (script.ExecResult, error) {
			t.Error("a canceled prompt ran the command")
			return script.ExecResult{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.SetApprovalPolicy("write", nil)
	root := t.TempDir()
	approver := &slowApprover{delay: -1, asked: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-approver.asked
		cancel()
	}()
	result, err := r.Call(ctx, "script", json.RawMessage(`{"code":"omp.exec('x')","timeout_ms":60000}`), &Context{Cwd: root, Root: root, Approver: approver})
	if err != nil || !result.IsError || !strings.Contains(result.Content, "canceled") {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
}

type rawRecorder struct{ raw []byte }

func (a *rawRecorder) Prompt(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	a.raw = req.RawArgs
	return Allow, nil
}

// Hosts scrub secrets from RawArgs before they cut the preview, so an omp.exec
// prompt carries the whole command there.
func TestScriptExecApprovalCarriesTheWholeCommand(t *testing.T) {
	r := NewRegistry()
	err := RegisterScript(r, ScriptDeps{Config: config.ScriptConfig{Lua: true, TimeoutMS: 3000, MaxOutputBytes: 64 << 10}, Exec: func(context.Context, script.ExecRequest) (script.ExecResult, error) {
		return script.ExecResult{}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	r.SetApprovalPolicy("write", nil)
	approver := &rawRecorder{}
	tc := &Context{Cwd: root, Root: root, SessionID: "s1", Approver: approver}
	if content, isError := callScript(t, r, tc, `{"code":"omp.exec(string.rep('x', 3000) .. ' && y'); return 1"}`); isError {
		t.Fatalf("script: %q", content)
	}
	want := `{"command":"` + strings.Repeat("x", 3000) + ` && y"}`
	if string(approver.raw) != want {
		t.Fatalf("raw args = %d bytes, want %d", len(approver.raw), len(want))
	}
}

// Only an explicit yes runs a command, as Registry.Call does for a tool.
func TestScriptExecRefusesAnUnknownDecision(t *testing.T) {
	r := newRegistry(t)
	ConfigureBash(r, config.BashConfig{Enabled: true})
	r.SetApprovalPolicy("write", nil)
	calls := 0
	if err := RegisterScript(r, ScriptDeps{Config: scriptConfig(), Exec: func(context.Context, script.ExecRequest) (script.ExecResult, error) {
		calls++
		return script.ExecResult{}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	tc := &Context{Cwd: root, Root: root, Approver: &countingApprover{decision: ApprovalDecision(99)}}
	if content, _ := callScript(t, r, tc, `{"code":"local r, err = omp.exec('x'); return tostring(err or (r and (r.error or r.stderr)))"}`); calls != 0 || !strings.Contains(content, "invalid approval decision") {
		t.Fatalf("calls=%d content=%q", calls, content)
	}
}

// tools.approval.browser: prompt asks for every omp.cdp call.
func TestScriptCDPPromptsLikeBrowser(t *testing.T) {
	r := newRegistry(t)
	r.SetApprovalPolicy("yolo", map[string]string{"browser": "prompt"})
	calls := 0
	if err := RegisterScript(r, ScriptDeps{Config: scriptConfig(), CDP: func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		calls++
		return json.RawMessage(`{}`), nil
	}}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	code := `{"code":"omp.cdp('Page.reload'); omp.cdp('Page.reload'); return 1"}`
	approver := &countingApprover{decision: AllowSession}
	if content, isError := callScript(t, r, &Context{Cwd: root, Root: root, Approver: approver}, code); isError || approver.calls != 2 || calls != 2 {
		t.Fatalf("prompts=%d calls=%d content=%q", approver.calls, calls, content)
	}
	approver = &countingApprover{decision: Deny}
	if content, isError := callScript(t, r, &Context{Cwd: root, Root: root, Approver: approver}, code); !isError || calls != 2 || !strings.Contains(content, "script cdp denied") {
		t.Fatalf("denied: calls=%d content=%q", calls, content)
	}
}
