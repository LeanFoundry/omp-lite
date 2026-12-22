package tools

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"omp-lite/internal/agent"
)

func TestTodoLifecycle(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	result := callTool(t, r, "todo", map[string]any{
		"op": "init",
		"list": []map[string]any{
			{"phase": "Build", "items": []string{"one", "two"}},
			{"phase": "Ship", "items": []string{"three"}},
		},
	}, tc)
	if result.IsError {
		t.Fatalf("init: %s", result.Content)
	}
	phases := r.Todos(tc.SessionID)
	if len(phases) != 2 || phases[0].Tasks[0].Status != TodoInProgress {
		t.Fatalf("init state = %+v", phases)
	}
	if phases[0].Tasks[1].Status != TodoPending {
		t.Fatalf("second task should be pending: %+v", phases)
	}

	result = callTool(t, r, "todo", map[string]any{"op": "start", "task": "two"}, tc)
	if result.IsError {
		t.Fatalf("start: %s", result.Content)
	}
	phases = r.Todos(tc.SessionID)
	if phases[0].Tasks[0].Status != TodoPending || phases[0].Tasks[1].Status != TodoInProgress {
		t.Fatalf("start transition = %+v", phases)
	}

	result = callTool(t, r, "todo", map[string]any{"op": "done", "task": "two"}, tc)
	if result.IsError {
		t.Fatalf("done: %s", result.Content)
	}
	phases = r.Todos(tc.SessionID)
	if phases[0].Tasks[1].Status != TodoCompleted {
		t.Fatalf("done transition = %+v", phases)
	}

	result = callTool(t, r, "todo", map[string]any{"op": "append", "phase": "Ship", "items": []string{"four"}}, tc)
	if result.IsError {
		t.Fatalf("append: %s", result.Content)
	}
	result = callTool(t, r, "todo", map[string]any{"op": "rm", "task": "four"}, tc)
	if result.IsError {
		t.Fatalf("rm: %s", result.Content)
	}
	phases = r.Todos(tc.SessionID)
	if len(phases[1].Tasks) != 1 {
		t.Fatalf("rm state = %+v", phases)
	}

	result = callTool(t, r, "todo", map[string]any{"op": "view"}, tc)
	if result.IsError || !strings.Contains(result.Content, "Build") || !strings.Contains(result.Content, "1/3 completed") {
		t.Fatalf("view = %+v", result)
	}
}

func TestTodoRejectsUnparseablePhaseNames(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	for _, phase := range []string{"A\nB", "A\r", "  [ ] fake task"} {
		if result := callTool(t, r, "todo", map[string]any{"op": "init", "list": []map[string]any{{"phase": phase, "items": []string{"a"}}}}, tc); !result.IsError {
			t.Errorf("init accepted phase %q", phase)
		}
	}
	callTool(t, r, "todo", map[string]any{"op": "init", "items": []string{"a"}}, tc)
	for _, phase := range []string{"A\nB", "  [ ] fake task"} {
		if result := callTool(t, r, "todo", map[string]any{"op": "append", "list": []map[string]any{{"phase": phase, "items": []string{"b"}}}}, tc); !result.IsError {
			t.Errorf("append accepted phase %q", phase)
		}
	}
}

func TestTodoInvalidTransitions(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	if result := callTool(t, r, "todo", map[string]any{"op": "start", "task": "missing"}, tc); !result.IsError {
		t.Fatal("start on empty checklist accepted")
	}
	if result := callTool(t, r, "todo", map[string]any{"op": "init", "list": []map[string]any{{"phase": "P", "items": []string{}}}}, tc); !result.IsError {
		t.Fatal("empty init phase accepted")
	}
	if result := callTool(t, r, "todo", map[string]any{"op": "init", "items": []string{"a\nb"}}, tc); !result.IsError {
		t.Fatal("multi-line init item accepted")
	}
	callTool(t, r, "todo", map[string]any{"op": "init", "items": []string{"a"}}, tc)
	if result := callTool(t, r, "todo", map[string]any{"op": "start", "task": []string{"a", "b"}}, tc); !result.IsError {
		t.Fatal("start with two tasks accepted")
	}
	if result := callTool(t, r, "todo", map[string]any{"op": "done", "task": "nope"}, tc); !result.IsError {
		t.Fatal("done on missing task accepted")
	}
	if result := callTool(t, r, "todo", map[string]any{"op": "append", "items": []string{"a"}}, tc); !result.IsError {
		t.Fatal("duplicate append accepted")
	}
	if result := callTool(t, r, "todo", map[string]any{"op": "append", "items": []string{"c\nd"}}, tc); !result.IsError {
		t.Fatal("multi-line append item accepted")
	}
	if result := callTool(t, r, "todo", map[string]any{"op": "bogus"}, tc); !result.IsError {
		t.Fatal("unknown op accepted")
	}
}

func TestTodoResumeFromRestoredState(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	restored := []TodoPhase{
		{Name: "Phase", Tasks: []TodoTask{{Content: "a", Status: TodoCompleted}, {Content: "b", Status: TodoInProgress}}},
	}
	r.RestoreTodos(tc.SessionID, restored)
	result := callTool(t, r, "todo", map[string]any{"op": "view"}, tc)
	if result.IsError || !strings.Contains(result.Content, "[x] a") || !strings.Contains(result.Content, "[>] b") {
		t.Fatalf("restored view = %+v", result)
	}
	result = callTool(t, r, "todo", map[string]any{"op": "done", "task": "b"}, tc)
	if result.IsError {
		t.Fatal(result.Content)
	}
	if got := r.Todos(tc.SessionID); got[0].Tasks[1].Status != TodoCompleted {
		t.Fatalf("resume did not persist: %+v", got)
	}
}

func TestPlanGuardBlocksMutation(t *testing.T) {
	r := newRegistry(t)
	tc := bashContext(t)
	r.SetPlanMode(true)
	path := t.TempDir() + "/x.txt"
	result := callTool(t, r, "write", map[string]any{"path": path, "content": "x"}, tc)
	if !result.IsError || !strings.Contains(result.Content, "plan mode is active") {
		t.Fatalf("write not blocked: %+v", result)
	}
	result = callTool(t, r, "bash", map[string]any{"command": "echo hi"}, tc)
	if !result.IsError || !strings.Contains(result.Content, "plan mode is active") {
		t.Fatalf("bash not blocked: %+v", result)
	}
	result = callTool(t, r, "todo", map[string]any{"op": "init", "items": []string{"plan"}}, tc)
	if result.IsError {
		t.Fatalf("todo blocked in plan mode: %s", result.Content)
	}
}

func TestTodoRmAcceptsItems(t *testing.T) {
	phases := []TodoPhase{{Name: "Tasks", Tasks: []TodoTask{
		{Content: "a", Status: TodoPending}, {Content: "b", Status: TodoPending}, {Content: "c", Status: TodoPending},
	}}}
	next, err := applyTodo(phases, todoArgs{Op: "rm", Items: []string{"a", "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(next) != 1 || len(next[0].Tasks) != 1 || next[0].Tasks[0].Content != "c" {
		t.Fatalf("after rm items = %+v", next)
	}
}

func TestTodoAppendListKeepsPhases(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	result := callTool(t, r, "todo", map[string]any{
		"op": "append",
		"list": []map[string]any{
			{"phase": "Build", "items": []string{"one", "two"}},
			{"phase": "Ship", "items": []string{"three"}},
		},
	}, tc)
	if result.IsError {
		t.Fatalf("append: %s", result.Content)
	}
	phases := r.Todos(tc.SessionID)
	if len(phases) != 2 || phases[0].Name != "Build" || len(phases[0].Tasks) != 2 || phases[1].Name != "Ship" || len(phases[1].Tasks) != 1 {
		t.Fatalf("append list phases = %+v", phases)
	}
}

func TestRestoreTodosFromMessagesUsesTheLastSuccessfulResult(t *testing.T) {
	calls := []map[string]any{
		{"op": "init", "list": []map[string]any{{"phase": "Build", "items": []string{"one", "two"}}}},
		{"op": "done", "task": "missing"}, // fails, so it must not count
		{"op": "start", "task": "two"},
		{"op": "view"},
		{"op": "done", "task": "two"},
	}
	live := newRegistry(t)
	tc := testContext(t)
	var msgs []agent.Message
	for i, args := range calls {
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		id := "call-" + strconv.Itoa(i)
		result := callTool(t, live, "todo", args, tc)
		msgs = append(msgs,
			agent.Message{Role: agent.RoleAssistant, Content: []agent.ContentPart{{Type: "tool_call", ToolCall: &agent.ToolCall{ID: id, Name: "todo", Arguments: string(raw)}}}},
			agent.Message{Role: agent.RoleTool, Content: []agent.ContentPart{{Type: "tool_result", ToolResult: &agent.ToolResult{ToolCallID: id, Content: result.Content, IsError: result.IsError}}}},
		)
	}
	resumed := newRegistry(t)
	resumed.RestoreTodosFromMessages(tc.SessionID, msgs)
	want, got := live.Todos(tc.SessionID), resumed.Todos(tc.SessionID)
	if len(want) != 1 || len(got) != len(want) || got[0].Tasks[0] != want[0].Tasks[0] || got[0].Tasks[1] != want[0].Tasks[1] {
		t.Fatalf("restored = %+v, want %+v", got, want)
	}
	if got[0].Tasks[1].Status != TodoCompleted {
		t.Fatalf("second task = %+v", got[0].Tasks[1])
	}
	empty := newRegistry(t)
	empty.RestoreTodosFromMessages("other", nil)
	if len(empty.Todos("other")) != 0 {
		t.Fatal("a transcript without todo calls restored a checklist")
	}
}

func TestDropTodosReleasesTheSessionChecklist(t *testing.T) {
	r := newRegistry(t)
	r.RestoreTodos("a", []TodoPhase{{Name: "P", Tasks: []TodoTask{{Content: "x", Status: TodoPending}}}})
	r.RestoreTodos("b", []TodoPhase{{Name: "P", Tasks: []TodoTask{{Content: "y", Status: TodoPending}}}})
	r.DropTodos("a")
	if len(r.Todos("a")) != 0 || len(r.Todos("b")) != 1 {
		t.Fatalf("after drop: a = %+v, b = %+v", r.Todos("a"), r.Todos("b"))
	}
	if _, ok := r.todos.phases["a"]; ok {
		t.Fatal("dropped session still has a map entry")
	}
}

// todoMessages is the transcript of one todo call and its result.
func todoMessages(id, args, result string, isError bool) []agent.Message {
	return []agent.Message{
		{Role: agent.RoleAssistant, Content: []agent.ContentPart{{Type: "tool_call", ToolCall: &agent.ToolCall{ID: id, Name: "todo", Arguments: args}}}},
		{Role: agent.RoleTool, Content: []agent.ContentPart{{Type: "tool_result", ToolResult: &agent.ToolResult{ToolCallID: id, Content: result, IsError: isError}}}},
	}
}

// After a compaction the transcript starts past the init call; the checklist
// still comes back from the result of the calls that remain.
func TestRestoreTodosFromMessagesWithoutTheInitCall(t *testing.T) {
	result := "Build\n  [x] one\n  [>] two\n  [ ] three\nShip\n  [-] ship it\n\n1/4 completed"
	msgs := todoMessages("c1", `{"op":"done","task":"one"}`, result, false)
	msgs = append(msgs, todoMessages("c2", `{"op":"done","task":"nope"}`, "todo: task was not found", true)...)
	r := newRegistry(t)
	r.RestoreTodosFromMessages("s", msgs)
	want := []TodoPhase{
		{Name: "Build", Tasks: []TodoTask{{Content: "one", Status: TodoCompleted}, {Content: "two", Status: TodoInProgress}, {Content: "three", Status: TodoPending}}},
		{Name: "Ship", Tasks: []TodoTask{{Content: "ship it", Status: TodoAbandoned}}},
	}
	got := r.Todos("s")
	if len(got) != len(want) {
		t.Fatalf("restored = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].Name != want[i].Name || len(got[i].Tasks) != len(want[i].Tasks) {
			t.Fatalf("restored = %+v, want %+v", got, want)
		}
		for j := range want[i].Tasks {
			if got[i].Tasks[j] != want[i].Tasks[j] {
				t.Fatalf("restored = %+v, want %+v", got, want)
			}
		}
	}
}

func TestRestoreTodosFromMessagesKeepsTheListInMemory(t *testing.T) {
	r := newRegistry(t)
	live := []TodoPhase{{Name: "Live", Tasks: []TodoTask{{Content: "x", Status: TodoInProgress}}}}
	r.RestoreTodos("s", live)
	r.RestoreTodosFromMessages("s", todoMessages("c1", `{"op":"init","list":[{"phase":"Old","items":["y"]}]}`, "Old\n  [>] y\n\n0/1 completed", false))
	if got := r.Todos("s"); len(got) != 1 || got[0].Name != "Live" {
		t.Fatalf("an in-memory checklist was overwritten: %+v", got)
	}
}
