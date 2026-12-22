package tools

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"omp-lite/internal/agent"
)

// fakeTaskRunner runs each spec through fn. The task tool calls it once per
// spec from its own goroutine.
type fakeTaskRunner struct {
	fn func(context.Context, TaskSpec) TaskReport
}

func (f fakeTaskRunner) RunTask(ctx context.Context, spec TaskSpec) TaskReport {
	return f.fn(ctx, spec)
}

func callTask(t *testing.T, r *Registry, args map[string]any) agent.ToolResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	result, err := r.Call(context.Background(), "task", raw, &Context{Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("task returned a Go error: %v", err)
	}
	return result
}

// TestTaskAssemblesResultsInInputOrder proves the tool fans children out
// concurrently and still renders input order even when later children finish
// first.
func TestTaskAssemblesResultsInInputOrder(t *testing.T) {
	var started atomic.Int32
	both := make(chan struct{})
	runner := fakeTaskRunner{fn: func(ctx context.Context, spec TaskSpec) TaskReport {
		if started.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-ctx.Done():
			return TaskReport{Description: spec.Description, Error: "children did not overlap"}
		case <-time.After(3 * time.Second):
			return TaskReport{Description: spec.Description, Error: "children did not overlap"}
		}
		if spec.Description == "first" {
			time.Sleep(40 * time.Millisecond)
		}
		return TaskReport{
			Description: spec.Description,
			Model:       spec.Model,
			Session:     "/sessions/" + spec.Description + "/transcript.jsonl",
			Text:        "result of " + spec.Description,
			Artifacts:   []string{"artifacts/policy.json"},
		}
	}}
	registry := NewRegistry()
	if err := RegisterDefaults(registry); err != nil {
		t.Fatal(err)
	}
	registry.SetTaskRunner(runner)

	result := callTask(t, registry, map[string]any{"tasks": []map[string]any{
		{"task": "first task", "description": "first", "model": "fake/small"},
		{"task": "second task", "description": "second", "model": "fake/big", "readonly": true},
	}})
	if result.IsError {
		t.Fatalf("task result is an error: %s", result.Content)
	}
	first := strings.Index(result.Content, "### first ")
	second := strings.Index(result.Content, "### second ")
	if first < 0 || second < 0 {
		t.Fatalf("missing result headers:\n%s", result.Content)
	}
	if first > second {
		t.Errorf("results are not in input order:\n%s", result.Content)
	}
	wantHeader := "### first (fake/small, /sessions/first/transcript.jsonl)"
	if !strings.Contains(result.Content, wantHeader) {
		t.Errorf("missing header %q in:\n%s", wantHeader, result.Content)
	}
	if !strings.Contains(result.Content, "artifacts: artifacts/policy.json") {
		t.Errorf("artifact path missing:\n%s", result.Content)
	}
	if !strings.Contains(result.Content, "result of second") {
		t.Errorf("second child text missing:\n%s", result.Content)
	}
}

// TestTaskFailureIsData proves a failed child is rendered inline and does not
// become a Go error. A mixed batch is not itself an error result.
func TestTaskFailureIsData(t *testing.T) {
	runner := fakeTaskRunner{fn: func(_ context.Context, spec TaskSpec) TaskReport {
		if spec.Description == "bad" {
			return TaskReport{Description: spec.Description, Model: "fake/small", Session: "/s/bad", Text: "partial", Error: "boom"}
		}
		return TaskReport{Description: spec.Description, Model: "fake/small", Session: "/s/good", Text: "fine"}
	}}
	registry := NewRegistry()
	if err := RegisterDefaults(registry); err != nil {
		t.Fatal(err)
	}
	registry.SetTaskRunner(runner)

	result := callTask(t, registry, map[string]any{"tasks": []map[string]any{
		{"task": "good task", "description": "good"},
		{"task": "bad task", "description": "bad"},
	}})
	if result.IsError {
		t.Fatalf("mixed batch marked as an error result: %s", result.Content)
	}
	if !strings.Contains(result.Content, "partial") || !strings.Contains(result.Content, "[child failed: boom]") {
		t.Errorf("failure text missing:\n%s", result.Content)
	}

	allBad := callTask(t, registry, map[string]any{"tasks": []map[string]any{{"task": "bad task", "description": "bad"}}})
	if !allBad.IsError {
		t.Errorf("all-failed batch is not an error result: %s", allBad.Content)
	}
}

func TestTaskCapsLargeBatchOutput(t *testing.T) {
	runner := fakeTaskRunner{fn: func(_ context.Context, spec TaskSpec) TaskReport {
		return TaskReport{Description: spec.Description, Text: strings.Repeat("x", fetchMaxOutput)}
	}}
	registry := NewRegistry()
	if err := RegisterDefaults(registry); err != nil {
		t.Fatal(err)
	}
	registry.SetTaskRunner(runner)
	t.Setenv("TMPDIR", t.TempDir())
	result := callTask(t, registry, map[string]any{"tasks": []map[string]any{
		{"task": "a", "description": "a"}, {"task": "b", "description": "b"},
	}})
	if len(result.Content) > fetchMaxOutput+512 || !strings.Contains(result.Content, "output truncated") {
		t.Fatalf("batch output not capped: %d bytes", len(result.Content))
	}
}

func TestTaskWithoutRunnerFailsExplicitly(t *testing.T) {
	registry := NewRegistry()
	if err := RegisterDefaults(registry); err != nil {
		t.Fatal(err)
	}
	result := callTask(t, registry, map[string]any{"tasks": []map[string]any{{"task": "work"}}})
	if !result.IsError || !strings.Contains(result.Content, "no subagent runner") {
		t.Errorf("result = %+v", result)
	}
}

func TestTaskSchemaRequiresNonEmptyBatch(t *testing.T) {
	registry := NewRegistry()
	if err := RegisterDefaults(registry); err != nil {
		t.Fatal(err)
	}
	registry.SetTaskRunner(fakeTaskRunner{fn: func(_ context.Context, spec TaskSpec) TaskReport {
		return TaskReport{Description: spec.Description}
	}})
	result := callTask(t, registry, map[string]any{"tasks": []map[string]any{}})
	if !result.IsError || !strings.Contains(result.Content, "minimum 1") {
		t.Errorf("result = %+v", result)
	}
}

// TestDeniedToolsAreHiddenAndRefused covers the registry side of the read-only
// child policy independently of the runner.
func TestDeniedToolsAreHiddenAndRefused(t *testing.T) {
	registry := NewRegistry()
	if err := RegisterDefaults(registry); err != nil {
		t.Fatal(err)
	}
	registry.SetDeniedTools("write", "edit", "bash")
	for _, tool := range registry.Tools() {
		switch tool.Name {
		case "write", "edit", "bash":
			t.Errorf("denied tool %q is still advertised", tool.Name)
		}
	}
	result, err := registry.Call(context.Background(), "bash", json.RawMessage(`{"command":"true"}`), &Context{Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError || !strings.Contains(result.Content, "disabled") {
		t.Errorf("denied bash result = %+v", result)
	}
}

func TestTaskRejectsOversizedBatch(t *testing.T) {
	registry := NewRegistry()
	if err := RegisterDefaults(registry); err != nil {
		t.Fatal(err)
	}
	var started atomic.Int32
	registry.SetTaskRunner(fakeTaskRunner{fn: func(_ context.Context, spec TaskSpec) TaskReport {
		started.Add(1)
		return TaskReport{Description: spec.Description}
	}})
	items := make([]map[string]any, taskMaxBatch+1)
	for i := range items {
		items[i] = map[string]any{"task": "work"}
	}
	result := callTask(t, registry, map[string]any{"tasks": items})
	if !result.IsError || !strings.Contains(result.Content, "limit is 32") || started.Load() != 0 {
		t.Errorf("started=%d result=%+v", started.Load(), result)
	}
	result = callTask(t, registry, map[string]any{"tasks": items[:taskMaxBatch]})
	if result.IsError || started.Load() != taskMaxBatch {
		t.Errorf("full batch: started=%d result=%+v", started.Load(), result)
	}
}
