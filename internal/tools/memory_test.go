package tools

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"omp-lite/internal/agent"
	"omp-lite/internal/memory"
)

func newMemoryRegistry(t *testing.T, deps MemoryDeps) *Registry {
	t.Helper()
	if deps.Store != nil {
		t.Cleanup(func() {
			if err := deps.Store.Close(); err != nil {
				t.Errorf("close memory store: %v", err)
			}
		})
	}
	r := NewRegistry()
	if err := RegisterMemory(r, deps); err != nil {
		t.Fatalf("register memory: %v", err)
	}
	return r
}

func memoryStore(t *testing.T) *memory.Store {
	t.Helper()
	store, err := memory.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	return store
}

func callMemoryTool(t *testing.T, r *Registry, tc *Context, name, args string) agent.ToolResult {
	t.Helper()
	result, err := r.Call(context.Background(), name, json.RawMessage(args), tc)
	if err != nil {
		t.Fatalf("%s returned an internal error: %v", name, err)
	}
	return result
}

func TestMemoryToolsRegistered(t *testing.T) {
	r := newMemoryRegistry(t, MemoryDeps{Store: memoryStore(t), Project: "proj"})
	want := map[string]string{
		"retain":  "write",
		"recall":  "read",
		"reflect": "read",
		"forget":  "write",
	}
	got := map[string]string{}
	for _, tool := range r.Tools() {
		got[tool.Name] = tool.Approval
	}
	for name, tier := range want {
		if got[name] != tier {
			t.Fatalf("tool %s approval = %q, want %q (registered: %v)", name, got[name], tier, got)
		}
	}
}

func TestMemoryRetainRecallReflectForget(t *testing.T) {
	r := newMemoryRegistry(t, MemoryDeps{Store: memoryStore(t), Project: "proj"})
	tc := &Context{Cwd: "/work/proj"}

	retained := callMemoryTool(t, r, tc, "retain", `{"text":"SQLite memory uses an FTS5 index.","tags":["sqlite"]}`)
	if retained.IsError {
		t.Fatalf("retain: %s", retained.Content)
	}
	var out memoryRetainOutput
	if err := json.Unmarshal([]byte(retained.Content), &out); err != nil {
		t.Fatalf("decode retain: %v (%s)", err, retained.Content)
	}
	if out.ID == 0 || !out.Inserted || out.Scope != memory.ScopeProject || out.UpdatedAt == "" {
		t.Fatalf("retain output = %+v", out)
	}

	// The fact alias is accepted too.
	alias := callMemoryTool(t, r, tc, "retain", `{"fact":"Recall snippets obey the budget.","scope":"global"}`)
	if alias.IsError {
		t.Fatalf("retain alias: %s", alias.Content)
	}

	recalled := callMemoryTool(t, r, tc, "recall", `{"query":"FTS5 index"}`)
	if recalled.IsError {
		t.Fatalf("recall: %s", recalled.Content)
	}
	var recall memoryRecallOutput
	if err := json.Unmarshal([]byte(recalled.Content), &recall); err != nil {
		t.Fatalf("decode recall: %v (%s)", err, recalled.Content)
	}
	if recall.Count != 1 || recall.Hits[0].ID != out.ID || recall.Hits[0].Text == "" {
		t.Fatalf("recall output = %+v", recall)
	}

	// Empty query is a normal empty result.
	empty := callMemoryTool(t, r, tc, "recall", `{}`)
	if empty.IsError {
		t.Fatalf("empty recall: %s", empty.Content)
	}
	var emptyOut memoryRecallOutput
	if err := json.Unmarshal([]byte(empty.Content), &emptyOut); err != nil {
		t.Fatalf("decode empty recall: %v", err)
	}
	if emptyOut.Count != 0 || len(emptyOut.Hits) != 0 {
		t.Fatalf("empty recall = %+v", emptyOut)
	}

	// Reflect over recent facts groups by scope.
	reflected := callMemoryTool(t, r, tc, "reflect", `{}`)
	if reflected.IsError {
		t.Fatalf("reflect: %s", reflected.Content)
	}
	var reflection memoryReflectOutput
	if err := json.Unmarshal([]byte(reflected.Content), &reflection); err != nil {
		t.Fatalf("decode reflect: %v (%s)", err, reflected.Content)
	}
	if reflection.Source != "recent" || reflection.Count != 2 || len(reflection.Scopes) != 2 || reflection.Note == "" {
		t.Fatalf("reflect output = %+v", reflection)
	}

	// Reflect with a query uses the search path.
	queried := callMemoryTool(t, r, tc, "reflect", `{"query":"budget"}`)
	if queried.IsError {
		t.Fatalf("reflect query: %s", queried.Content)
	}
	if err := json.Unmarshal([]byte(queried.Content), &reflection); err != nil {
		t.Fatalf("decode queried reflect: %v", err)
	}
	if reflection.Source != "query" || reflection.Count != 1 {
		t.Fatalf("queried reflection = %+v", reflection)
	}

	forgotten := callMemoryTool(t, r, tc, "forget", `{"id":`+strconv.FormatInt(out.ID, 10)+`}`)
	if forgotten.IsError {
		t.Fatalf("forget: %s", forgotten.Content)
	}
	var forgetOut memoryForgetOutput
	if err := json.Unmarshal([]byte(forgotten.Content), &forgetOut); err != nil {
		t.Fatalf("decode forget: %v", err)
	}
	if forgetOut.Deleted != 1 {
		t.Fatalf("deleted = %d, want 1", forgetOut.Deleted)
	}
	gone := callMemoryTool(t, r, tc, "recall", `{"query":"FTS5 index"}`)
	if err := json.Unmarshal([]byte(gone.Content), &recall); err != nil {
		t.Fatalf("decode gone recall: %v", err)
	}
	if recall.Count != 0 {
		t.Fatalf("forgotten fact still recalled: %+v", recall)
	}

	wiped := callMemoryTool(t, r, tc, "forget", `{"all":true}`)
	if wiped.IsError {
		t.Fatalf("forget all: %s", wiped.Content)
	}
	if err := json.Unmarshal([]byte(wiped.Content), &forgetOut); err != nil {
		t.Fatalf("decode forget all: %v", err)
	}
	if forgetOut.Deleted != 1 {
		t.Fatalf("wiped %d, want 1", forgetOut.Deleted)
	}
}

func TestMemoryToolsRejectSecrets(t *testing.T) {
	r := newMemoryRegistry(t, MemoryDeps{Store: memoryStore(t), Project: "proj"})
	result := callMemoryTool(t, r, &Context{}, "retain", `{"text":"sk-abcdefghijklmnopqrstuvwxyz012345"}`)
	if !result.IsError {
		t.Fatalf("secret retain succeeded: %s", result.Content)
	}
	if !strings.Contains(result.Content, "credential") {
		t.Fatalf("secret error does not explain the refusal: %s", result.Content)
	}
	if strings.Contains(result.Content, "abcdefghijklmnopqrstuvwxyz") {
		t.Fatalf("secret leaked into the error: %s", result.Content)
	}
}

func TestMemoryToolsSchemaValidation(t *testing.T) {
	r := newMemoryRegistry(t, MemoryDeps{Store: memoryStore(t), Project: "proj"})
	if result := callMemoryTool(t, r, &Context{}, "retain", `{"bogus":true}`); !result.IsError {
		t.Fatalf("unknown property accepted: %s", result.Content)
	}
	if result := callMemoryTool(t, r, &Context{}, "recall", `{"limit":0}`); !result.IsError {
		t.Fatalf("limit below minimum accepted: %s", result.Content)
	}
	if result := callMemoryTool(t, r, &Context{}, "recall", `{"query":"x","scope":"elsewhere"}`); !result.IsError {
		t.Fatalf("invalid scope accepted: %s", result.Content)
	}
	if result := callMemoryTool(t, r, &Context{}, "retain", `{}`); !result.IsError {
		t.Fatalf("retain without text accepted: %s", result.Content)
	}
	if result := callMemoryTool(t, r, &Context{}, "forget", `{}`); !result.IsError {
		t.Fatalf("forget without a target accepted: %s", result.Content)
	}
}

func TestMemoryToolsProjectIsolation(t *testing.T) {
	r := newMemoryRegistry(t, MemoryDeps{Store: memoryStore(t)})
	tcAlpha := &Context{Cwd: "/work/alpha"}
	tcBeta := &Context{Cwd: "/work/beta"}

	if result := callMemoryTool(t, r, tcAlpha, "retain", `{"text":"alpha uses tabs"}`); result.IsError {
		t.Fatalf("retain alpha: %s", result.Content)
	}
	if result := callMemoryTool(t, r, tcBeta, "retain", `{"text":"beta uses spaces"}`); result.IsError {
		t.Fatalf("retain beta: %s", result.Content)
	}
	if result := callMemoryTool(t, r, tcAlpha, "retain", `{"text":"global uses a shared rule","scope":"global"}`); result.IsError {
		t.Fatalf("retain global: %s", result.Content)
	}

	alpha := callMemoryTool(t, r, tcAlpha, "recall", `{"query":"uses"}`)
	var out memoryRecallOutput
	if err := json.Unmarshal([]byte(alpha.Content), &out); err != nil {
		t.Fatalf("decode alpha: %v", err)
	}
	if out.Count != 2 {
		t.Fatalf("alpha recall = %+v, want its own fact plus global", out)
	}
	for _, hit := range out.Hits {
		if hit.Scope == memory.ScopeProject && hit.Project != "/work/alpha" {
			t.Fatalf("alpha recall leaked %q", hit.Project)
		}
	}

	beta := callMemoryTool(t, r, tcBeta, "recall", `{"query":"uses"}`)
	if err := json.Unmarshal([]byte(beta.Content), &out); err != nil {
		t.Fatalf("decode beta: %v", err)
	}
	if out.Count != 2 {
		t.Fatalf("beta recall = %+v", out)
	}
	for _, hit := range out.Hits {
		if strings.Contains(hit.Text, "alpha") {
			t.Fatalf("beta recall leaked alpha: %+v", hit)
		}
	}
}

func TestMemoryForgetByIDDoesNotEchoScope(t *testing.T) {
	r := newMemoryRegistry(t, MemoryDeps{Store: memoryStore(t), Project: "proj"})
	tc := &Context{}
	retained := callMemoryTool(t, r, tc, "retain", `{"text":"a project fact"}`)
	var out memoryRetainOutput
	if err := json.Unmarshal([]byte(retained.Content), &out); err != nil {
		t.Fatalf("decode retain: %v", err)
	}
	forgotten := callMemoryTool(t, r, tc, "forget", `{"id":`+strconv.FormatInt(out.ID, 10)+`,"scope":"global"}`)
	var got memoryForgetOutput
	if err := json.Unmarshal([]byte(forgotten.Content), &got); err != nil {
		t.Fatalf("decode forget: %v", err)
	}
	if got.Deleted != 1 || got.Scope != "" || got.Project != "" {
		t.Fatalf("forget by id = %+v, want the deleted count without a scope", got)
	}
}

func TestMemoryExplicitRelativeProjectResolvesAgainstCwd(t *testing.T) {
	r := newMemoryRegistry(t, MemoryDeps{Store: memoryStore(t)})
	dir := t.TempDir()
	tc := &Context{Cwd: dir}
	if result := callMemoryTool(t, r, tc, "retain", `{"text":"alpha uses tabs","project":"."}`); result.IsError {
		t.Fatalf("retain: %s", result.Content)
	}
	for _, args := range []string{`{"query":"tabs"}`, `{"query":"tabs","project":"../` + filepath.Base(dir) + `/"}`} {
		var out memoryRecallOutput
		recalled := callMemoryTool(t, r, tc, "recall", args)
		if err := json.Unmarshal([]byte(recalled.Content), &out); err != nil {
			t.Fatalf("decode recall: %v", err)
		}
		if out.Count != 1 || out.Hits[0].Project != dir {
			t.Fatalf("recall %s = %+v, want the fact under %s", args, out, dir)
		}
	}
}

func TestMemoryToolsBudget(t *testing.T) {
	r := newMemoryRegistry(t, MemoryDeps{Store: memoryStore(t), Project: "proj", RecallBudget: 80})
	long := "sqlite budget note " + strings.Repeat("with more words to clip ", 12)
	if result := callMemoryTool(t, r, &Context{}, "retain", `{"text":`+quote(long)+`}`); result.IsError {
		t.Fatalf("retain: %s", result.Content)
	}
	result := callMemoryTool(t, r, &Context{}, "recall", `{"query":"sqlite"}`)
	if result.IsError {
		t.Fatalf("recall: %s", result.Content)
	}
	var out memoryRecallOutput
	if err := json.Unmarshal([]byte(result.Content), &out); err != nil {
		t.Fatalf("decode recall: %v", err)
	}
	if out.Count != 1 {
		t.Fatalf("recall = %+v", out)
	}
	if out.Used > 80 {
		t.Fatalf("used %d bytes, budget 80", out.Used)
	}
}

func TestRegisterMemoryRejectsUnsupportedBackend(t *testing.T) {
	store := memoryStore(t)
	defer store.Close()
	for _, backend := range []string{"mnemopi", "hindsight"} {
		err := RegisterMemory(NewRegistry(), MemoryDeps{Store: store, Backend: backend})
		if !errors.Is(err, memory.ErrUnsupportedBackend) {
			t.Fatalf("RegisterMemory(%q) = %v, want ErrUnsupportedBackend", backend, err)
		}
	}
	if err := RegisterMemory(NewRegistry(), MemoryDeps{}); err == nil {
		t.Fatal("RegisterMemory accepted a nil store")
	}
}

func quote(s string) string {
	data, _ := json.Marshal(s)
	return string(data)
}
