package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"omp-lite/internal/agent"
)

func testContext(t *testing.T) *Context {
	t.Helper()
	return &Context{Cwd: t.TempDir(), SessionID: t.Name()}
}

func callTool(t *testing.T, r *Registry, name string, args any, tc *Context) agent.ToolResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	result, err := r.Call(context.Background(), name, raw, tc)
	if err != nil {
		t.Fatalf("%s returned an internal error: %v", name, err)
	}
	return result
}

type countingApprover struct {
	decision ApprovalDecision
	calls    int
}

func (a *countingApprover) Prompt(context.Context, ApprovalRequest) (ApprovalDecision, error) {
	a.calls++
	return a.decision, nil
}

type stubHandler struct {
	tool agent.Tool
	ran  bool
}

func (s *stubHandler) Tool() agent.Tool { return s.tool }
func (s *stubHandler) Execute(context.Context, json.RawMessage, *Context) (agent.ToolResult, error) {
	s.ran = true
	return agent.ToolResult{Content: "ran"}, nil
}

func TestValidateSchemaSubset(t *testing.T) {
	schema := []byte(`{
		"type": "object",
		"properties": {
			"name": {"type": "string", "minLength": 2, "maxLength": 4},
			"count": {"type": "integer", "minimum": 1, "maximum": 9},
			"ratio": {"type": "number"},
			"tags": {"type": "array", "items": {"type": "string"}, "minItems": 1},
			"mode": {"type": "string", "enum": ["a", "b"]},
			"on": {"type": "boolean"},
			"nested": {"type": "object", "properties": {"x": {"type": "string"}}, "additionalProperties": false}
		},
		"required": ["name", "count"],
		"additionalProperties": false
	}`)
	valid := []string{
		`{"name":"abc","count":2}`,
		`{"name":"ab","count":9,"ratio":1.5,"tags":["x"],"mode":"a","on":true,"nested":{"x":"y"}}`,
	}
	for _, value := range valid {
		if err := Validate(schema, []byte(value)); err != nil {
			t.Errorf("valid %s rejected: %v", value, err)
		}
	}
	invalid := map[string]string{
		`{"name":"abc"}`:                            "required",
		`{"name":"abc","count":"2"}`:                "expected integer",
		`{"name":"a","count":2}`:                    "shorter",
		`{"name":"abcde","count":2}`:                "longer",
		`{"name":"abc","count":0}`:                  "less than",
		`{"name":"abc","count":10}`:                 "greater than",
		`{"name":"abc","count":2,"tags":[]}`:        "minimum",
		`{"name":"abc","count":2,"mode":"c"}`:       "allowed values",
		`{"name":"abc","count":2,"extra":1}`:        "unknown property",
		`{"name":"abc","count":2,"nested":{"z":1}}`: "unknown property",
		`{"name":"abc","count":2.5}`:                "expected integer",
	}
	for value, want := range invalid {
		err := Validate(schema, []byte(value))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("invalid %s: err = %v, want substring %q", value, err, want)
		}
	}
	if err := Validate(schema, []byte(`{`)); err == nil {
		t.Error("malformed JSON accepted")
	}
}

func TestRegistryRegisterAndTools(t *testing.T) {
	r := NewRegistry()
	h := &stubHandler{tool: agent.Tool{Name: "probe", Schema: `{"type":"object"}`, Approval: "read"}}
	if err := r.Register(h); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(h); err == nil {
		t.Fatal("duplicate registration accepted")
	}
	if err := r.Register(&stubHandler{tool: agent.Tool{Name: "bad", Schema: `[]`}}); err == nil {
		t.Fatal("array schema accepted")
	}
	tools := r.Tools()
	if len(tools) != 1 || tools[0].Name != "probe" {
		t.Fatalf("tools = %+v", tools)
	}
}

func TestApprovalTiersAndSessionAllowlist(t *testing.T) {
	r := NewRegistry()
	r.SetApprovalPolicy("always-ask", nil)
	read := &stubHandler{tool: agent.Tool{Name: "look", Schema: `{"type":"object"}`, Approval: "read"}}
	write := &stubHandler{tool: agent.Tool{Name: "mutate", Schema: `{"type":"object"}`, Approval: "write"}}
	for _, h := range []Handler{read, write} {
		if err := r.Register(h); err != nil {
			t.Fatal(err)
		}
	}
	tc := testContext(t)
	result := callTool(t, r, "look", map[string]any{}, tc)
	if result.IsError || !read.ran {
		t.Fatalf("read tier should not prompt: %+v", result)
	}

	tc.Approver = nil
	result = callTool(t, r, "mutate", map[string]any{}, tc)
	if !result.IsError || !strings.Contains(result.Content, "approval") || write.ran {
		t.Fatalf("write without approver = %+v", result)
	}

	approver := &countingApprover{decision: AllowSession}
	tc.Approver = approver
	result = callTool(t, r, "mutate", map[string]any{}, tc)
	if result.IsError || !write.ran {
		t.Fatalf("AllowSession result = %+v", result)
	}
	if approver.calls != 1 {
		t.Fatalf("prompt calls = %d, want 1", approver.calls)
	}
	write.ran = false
	result = callTool(t, r, "mutate", map[string]any{}, tc)
	if !write.ran || approver.calls != 1 {
		t.Fatalf("session allowlist did not skip the prompt (calls=%d, result=%+v)", approver.calls, result)
	}

	denied := NewRegistry()
	denied.SetApprovalPolicy("always-ask", nil)
	denyHandler := &stubHandler{tool: agent.Tool{Name: "mutate", Schema: `{"type":"object"}`, Approval: "write"}}
	if err := denied.Register(denyHandler); err != nil {
		t.Fatal(err)
	}
	tc2 := testContext(t)
	tc2.Approver = &countingApprover{decision: Deny}
	result = callTool(t, denied, "mutate", map[string]any{}, tc2)
	if !result.IsError || denyHandler.ran || !strings.Contains(result.Content, "denied") {
		t.Fatalf("deny result = %+v", result)
	}
}

func TestCallRejectsUnknownAndInvalid(t *testing.T) {
	r := NewRegistry()
	h := &stubHandler{tool: agent.Tool{
		Name:     "probe",
		Schema:   `{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"],"additionalProperties":false}`,
		Approval: "read",
	}}
	if err := r.Register(h); err != nil {
		t.Fatal(err)
	}
	if result, _ := r.Call(context.Background(), "missing", json.RawMessage("{}"), testContext(t)); !result.IsError {
		t.Fatal("unknown tool accepted")
	}
	if result, _ := r.Call(context.Background(), "probe", json.RawMessage(`{"n":"x"}`), testContext(t)); !result.IsError || h.ran {
		t.Fatalf("invalid args ran: %+v", result)
	}
	if result, _ := r.Call(context.Background(), "probe", json.RawMessage(`not-json`), testContext(t)); !result.IsError {
		t.Fatal("invalid JSON accepted")
	}
}

func TestPlanModeGuard(t *testing.T) {
	r := NewRegistry()
	write := &stubHandler{tool: agent.Tool{Name: "edit", Schema: `{"type":"object"}`, Approval: "write"}}
	todo := &stubHandler{tool: agent.Tool{Name: "todo", Schema: `{"type":"object"}`, Approval: "read"}}
	for _, h := range []Handler{write, todo} {
		if err := r.Register(h); err != nil {
			t.Fatal(err)
		}
	}
	r.SetPlanMode(true)
	tc := testContext(t)
	tc.Approver = &countingApprover{decision: Allow}
	result := callTool(t, r, "edit", map[string]any{}, tc)
	if !result.IsError || write.ran || !strings.Contains(result.Content, "plan mode is active") {
		t.Fatalf("plan guard result = %+v", result)
	}
	result = callTool(t, r, "todo", map[string]any{}, tc)
	if result.IsError || !todo.ran {
		t.Fatalf("plan-safe tool blocked: %+v", result)
	}
}

func TestRegisterDefaultsHasAllTenTools(t *testing.T) {
	r := NewRegistry()
	if err := RegisterDefaults(r); err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tool := range r.Tools() {
		names[tool.Name] = true
	}
	for _, want := range []string{"read", "write", "edit", "glob", "grep", "bash", "todo", "ask", "fetch", "task"} {
		if !names[want] {
			t.Errorf("RegisterDefaults missing %q", want)
		}
	}
	if len(names) != 10 {
		t.Errorf("registered %d tools, want 10", len(names))
	}
}

func TestPathSandbox(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	tc := &Context{Cwd: root, Root: root}
	if _, err := resolvePath(tc, "inside.txt"); err != nil {
		t.Errorf("inside path rejected: %v", err)
	}
	if _, err := resolvePath(tc, outside); err == nil {
		t.Error("absolute escape accepted")
	}
	if _, err := resolvePath(tc, "../secret.txt"); err == nil {
		t.Error("relative escape accepted")
	}
	link := filepath.Join(root, "link.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := resolvePath(tc, link); err == nil {
		t.Error("symlink escape accepted")
	}
	// Unrestricted mode allows the same path.
	if _, err := resolvePath(&Context{Cwd: root}, outside); err != nil {
		t.Errorf("unrestricted path rejected: %v", err)
	}
}

func TestApprovalModesAndPolicies(t *testing.T) {
	newRegistry := func(mode string, policies map[string]string) (*Registry, *stubHandler, *stubHandler, *stubHandler) {
		r := NewRegistry()
		r.SetApprovalPolicy(mode, policies)
		read := &stubHandler{tool: agent.Tool{Name: "look", Schema: `{"type":"object"}`, Approval: "read"}}
		write := &stubHandler{tool: agent.Tool{Name: "mutate", Schema: `{"type":"object"}`, Approval: "write"}}
		shell := &stubHandler{tool: agent.Tool{Name: "run", Schema: `{"type":"object"}`, Approval: "shell"}}
		for _, h := range []Handler{read, write, shell} {
			if err := r.Register(h); err != nil {
				t.Fatal(err)
			}
		}
		return r, read, write, shell
	}
	t.Run("default yolo", func(t *testing.T) {
		r, _, write, shell := newRegistry("", nil)
		tc := testContext(t)
		approver := &countingApprover{decision: Allow}
		tc.Approver = approver
		for _, name := range []string{"mutate", "run"} {
			if result := callTool(t, r, name, map[string]any{}, tc); result.IsError {
				t.Fatalf("%s under default mode: %+v", name, result)
			}
		}
		if !write.ran || !shell.ran || approver.calls != 0 {
			t.Fatalf("default yolo ran=%v/%v calls=%d", write.ran, shell.ran, approver.calls)
		}
	})
	t.Run("always ask", func(t *testing.T) {
		r, read, write, shell := newRegistry("always-ask", nil)
		tc := testContext(t)
		approver := &countingApprover{decision: Allow}
		tc.Approver = approver
		if result := callTool(t, r, "look", map[string]any{}, tc); result.IsError || approver.calls != 0 {
			t.Fatalf("read tier prompted: %+v calls=%d", result, approver.calls)
		}
		if !read.ran {
			t.Fatal("read tier did not run")
		}
		if result := callTool(t, r, "mutate", map[string]any{}, tc); result.IsError || approver.calls != 1 || !write.ran {
			t.Fatalf("write tier: %+v calls=%d ran=%v", result, approver.calls, write.ran)
		}
		if result := callTool(t, r, "run", map[string]any{}, tc); result.IsError || approver.calls != 2 || !shell.ran {
			t.Fatalf("shell tier: %+v calls=%d ran=%v", result, approver.calls, shell.ran)
		}
	})
	t.Run("write mode", func(t *testing.T) {
		r, _, write, shell := newRegistry("write", nil)
		tc := testContext(t)
		approver := &countingApprover{decision: Allow}
		tc.Approver = approver
		if result := callTool(t, r, "mutate", map[string]any{}, tc); result.IsError || approver.calls != 0 || !write.ran {
			t.Fatalf("write tier prompted: %+v calls=%d", result, approver.calls)
		}
		if result := callTool(t, r, "run", map[string]any{}, tc); result.IsError || approver.calls != 1 || !shell.ran {
			t.Fatalf("shell tier: %+v calls=%d", result, approver.calls)
		}
	})
	t.Run("policies override mode", func(t *testing.T) {
		r, _, write, shell := newRegistry("yolo", map[string]string{"mutate": "deny", "run": "prompt"})
		tc := testContext(t)
		approver := &countingApprover{decision: Allow}
		tc.Approver = approver
		if result := callTool(t, r, "mutate", map[string]any{}, tc); !result.IsError || write.ran || !strings.Contains(result.Content, "blocked") {
			t.Fatalf("deny policy: %+v ran=%v", result, write.ran)
		}
		if result := callTool(t, r, "run", map[string]any{}, tc); result.IsError || approver.calls != 1 || !shell.ran {
			t.Fatalf("prompt policy: %+v calls=%d", result, approver.calls)
		}
	})
	t.Run("read policy stays authoritative", func(t *testing.T) {
		r, read, _, _ := newRegistry("yolo", map[string]string{"look": "deny"})
		tc := testContext(t)
		tc.Approver = &countingApprover{decision: Allow}
		if result := callTool(t, r, "look", map[string]any{}, tc); !result.IsError || read.ran {
			t.Fatalf("read deny policy: %+v ran=%v", result, read.ran)
		}
	})
	t.Run("allow policy bypasses always ask", func(t *testing.T) {
		r, _, write, _ := newRegistry("always-ask", map[string]string{"mutate": "allow"})
		tc := testContext(t)
		approver := &countingApprover{decision: Deny}
		tc.Approver = approver
		if result := callTool(t, r, "mutate", map[string]any{}, tc); result.IsError || approver.calls != 0 || !write.ran {
			t.Fatalf("allow policy: %+v calls=%d", result, approver.calls)
		}
	})
}

func TestPathSandboxSymlinkedRoot(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	linkRoot := filepath.Join(base, "linkroot")
	if err := os.Symlink(real, linkRoot); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(real, "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	tc := &Context{Cwd: linkRoot, Root: linkRoot}
	if _, err := resolvePath(tc, "a.txt"); err != nil {
		t.Errorf("path inside a symlinked root rejected: %v", err)
	}
	outside := filepath.Join(base, "outside.txt")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(real, "out.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := resolvePath(tc, "out.txt"); err == nil {
		t.Error("symlink escape accepted under a symlinked root")
	}
}

func TestRenderApprovalArgsKeepsWholeRunes(t *testing.T) {
	got := RenderApprovalArgs([]byte(strings.Repeat("a", approvalArgsLimit-1) + "é tail"))
	if !utf8.ValidString(got) {
		t.Fatalf("preview is not valid UTF-8: %q", got[len(got)-24:])
	}
}
