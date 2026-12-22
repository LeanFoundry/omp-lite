package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"omp-lite/internal/agent"
)

// TodoStatus is one task's lifecycle state.
type TodoStatus string

const (
	TodoPending    TodoStatus = "pending"
	TodoInProgress TodoStatus = "in_progress"
	TodoCompleted  TodoStatus = "completed"
	TodoAbandoned  TodoStatus = "abandoned"
)

// TodoTask is one checklist entry.
type TodoTask struct {
	Content string     `json:"content"`
	Status  TodoStatus `json:"status"`
}

// TodoPhase groups tasks under a named phase.
type TodoPhase struct {
	Name  string     `json:"name"`
	Tasks []TodoTask `json:"tasks"`
}

const defaultTodoPhase = "Tasks"

// todoStore keeps one checklist per session so concurrent sessions do not
// share state.
type todoStore struct {
	mu     sync.Mutex
	phases map[string][]TodoPhase
}

func newTodoStore() *todoStore {
	return &todoStore{phases: make(map[string][]TodoPhase)}
}

func (s *todoStore) get(sessionID string) []TodoPhase {
	s.mu.Lock()
	defer s.mu.Unlock()
	return clonePhases(s.phases[sessionID])
}

func (s *todoStore) has(sessionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.phases[sessionID]
	return ok
}

func (s *todoStore) set(sessionID string, phases []TodoPhase) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.phases[sessionID] = clonePhases(phases)
}

func (s *todoStore) drop(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.phases, sessionID)
}

func clonePhases(in []TodoPhase) []TodoPhase {
	out := make([]TodoPhase, len(in))
	for i, phase := range in {
		tasks := make([]TodoTask, len(phase.Tasks))
		copy(tasks, phase.Tasks)
		out[i] = TodoPhase{Name: phase.Name, Tasks: tasks}
	}
	return out
}

// RestoreTodos replaces a session's checklist, for resume from a transcript.
func (r *Registry) RestoreTodos(sessionID string, phases []TodoPhase) {
	r.mu.RLock()
	store := r.todos
	r.mu.RUnlock()
	if store != nil {
		store.set(sessionID, phases)
	}
}

// RestoreTodosFromMessages rebuilds a session's checklist from the rendered
// checklist in the last successful todo result of its transcript, so a resumed
// session continues the list the model last saw even when compaction dropped
// the calls that built it. A transcript with no such result, or a session
// whose checklist is already in memory, is left untouched.
func (r *Registry) RestoreTodosFromMessages(sessionID string, msgs []agent.Message) {
	r.mu.RLock()
	store := r.todos
	r.mu.RUnlock()
	if store == nil || store.has(sessionID) {
		return
	}
	todoCalls := map[string]bool{}
	var phases []TodoPhase
	found := false
	for _, msg := range msgs {
		for _, part := range msg.Content {
			switch {
			case part.ToolCall != nil && part.ToolCall.Name == "todo":
				todoCalls[part.ToolCall.ID] = true
			case part.ToolResult != nil && !part.ToolResult.IsError && todoCalls[part.ToolResult.ToolCallID]:
				if parsed, ok := parseTodos(part.ToolResult.Content); ok {
					phases, found = parsed, true
				}
			}
		}
	}
	if found {
		store.set(sessionID, phases)
	}
}

// parseTodos reads the checklist back from renderTodos output: unindented
// lines are phase names, indented lines carry a status marker and the task.
func parseTodos(text string) ([]TodoPhase, bool) {
	body, _, _ := strings.Cut(text, "\n\n")
	markers := map[string]TodoStatus{"[ ]": TodoPending, "[>]": TodoInProgress, "[x]": TodoCompleted, "[-]": TodoAbandoned}
	var phases []TodoPhase
	for _, line := range strings.Split(body, "\n") {
		task, indented := strings.CutPrefix(line, "  ")
		if !indented {
			phases = append(phases, TodoPhase{Name: line})
			continue
		}
		if len(task) < 4 || len(phases) == 0 {
			return nil, false
		}
		status, ok := markers[task[:3]]
		if !ok {
			return nil, false
		}
		content := task[4:]
		phase := &phases[len(phases)-1]
		phase.Tasks = append(phase.Tasks, TodoTask{Content: content, Status: status})
	}
	return phases, len(phases) > 0 && phases[0].Name != "" && !strings.HasPrefix(text, "todo:")
}

// DropTodos releases a session's checklist once the session is closed or
// switched away from.
func (r *Registry) DropTodos(sessionID string) {
	r.mu.RLock()
	store := r.todos
	r.mu.RUnlock()
	if store != nil {
		store.drop(sessionID)
	}
}

// Todos returns a copy of a session's checklist.
func (r *Registry) Todos(sessionID string) []TodoPhase {
	r.mu.RLock()
	store := r.todos
	r.mu.RUnlock()
	if store == nil {
		return nil
	}
	return store.get(sessionID)
}

type todoHandler struct {
	store *todoStore
}

type todoListEntry struct {
	Phase string   `json:"phase"`
	Items []string `json:"items"`
}

type todoArgs struct {
	Op    string          `json:"op"`
	List  []todoListEntry `json:"list"`
	Task  json.RawMessage `json:"task"`
	Phase string          `json:"phase"`
	Items []string        `json:"items"`
}

const todoSchema = `{
  "type": "object",
  "properties": {
    "op": {"type": "string", "enum": ["init", "start", "done", "rm", "drop", "append", "view"]},
    "list": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "phase": {"type": "string"},
          "items": {"type": "array", "items": {"type": "string"}, "minItems": 1}
        },
        "required": ["items"],
        "additionalProperties": false
      }
    },
    "task": {"type": ["string", "array"]},
    "phase": {"type": "string"},
    "items": {"type": "array", "items": {"type": "string"}}
  },
  "required": ["op"],
  "additionalProperties": false
}`

func (h *todoHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:        "todo",
		Label:       "Todo",
		Description: "Maintain the session checklist. Ops: init, start, done, drop, rm, append, view. Exactly one task is in progress.",
		Schema:      todoSchema,
		Approval:    "read",
	}
}

func (h *todoHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args todoArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("todo: invalid arguments: %v", err), IsError: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return agent.ToolResult{Content: "todo: canceled", IsError: true}, nil
	}
	phases := h.store.get(tc.SessionID)
	updated, err := applyTodo(phases, args)
	if err != nil {
		return agent.ToolResult{Content: "todo: " + err.Error(), IsError: true}, nil
	}
	if args.Op != "view" {
		normalizeTodoStatus(updated)
		h.store.set(tc.SessionID, updated)
	}
	return agent.ToolResult{Content: renderTodos(updated)}, nil
}

func applyTodo(phases []TodoPhase, args todoArgs) ([]TodoPhase, error) {
	next := clonePhases(phases)
	switch args.Op {
	case "view":
		return next, nil
	case "init":
		return initTodo(args)
	case "start":
		contents, err := todoTargets(args.Task)
		if err != nil {
			return nil, err
		}
		if len(contents) != 1 {
			return nil, fmt.Errorf("start takes a single task; only one task can be in progress")
		}
		target, err := findTodo(next, contents[0], args.Phase)
		if err != nil {
			return nil, err
		}
		for pi := range next {
			for ti := range next[pi].Tasks {
				if next[pi].Tasks[ti].Status == TodoInProgress {
					next[pi].Tasks[ti].Status = TodoPending
				}
			}
		}
		target.Status = TodoInProgress
		return next, nil
	case "done", "drop":
		contents, err := todoTargets(args.Task)
		if err != nil {
			return nil, err
		}
		if len(contents) == 0 {
			return nil, fmt.Errorf("%s needs a task", args.Op)
		}
		status := TodoCompleted
		if args.Op == "drop" {
			status = TodoAbandoned
		}
		for _, content := range contents {
			target, findErr := findTodo(next, content, args.Phase)
			if findErr != nil {
				return nil, findErr
			}
			target.Status = status
		}
		return next, nil
	case "rm":
		contents, err := todoTargets(args.Task)
		if err != nil {
			return nil, err
		}
		if len(contents) == 0 {
			contents = args.Items
		}
		if len(contents) == 0 && args.Phase == "" {
			return nil, fmt.Errorf("rm needs a task, items or a phase")
		}
		if len(contents) > 0 {
			for _, content := range contents {
				if _, findErr := findTodo(next, content, args.Phase); findErr != nil {
					return nil, findErr
				}
			}
			remove := map[string]bool{}
			for _, content := range contents {
				remove[content] = true
			}
			for pi := range next {
				filtered := next[pi].Tasks[:0]
				for _, task := range next[pi].Tasks {
					if !remove[task.Content] {
						filtered = append(filtered, task)
					}
				}
				next[pi].Tasks = filtered
			}
			return next, nil
		}
		phase := findPhase(next, args.Phase)
		if phase == nil {
			return nil, fmt.Errorf("unknown phase %q", args.Phase)
		}
		phase.Tasks = nil
		return next, nil
	case "append":
		entries := []todoListEntry{{Phase: args.Phase, Items: args.Items}}
		if len(args.Items) == 0 {
			entries = nil
			for _, entry := range args.List {
				if entry.Phase == "" {
					entry.Phase = args.Phase
				}
				entries = append(entries, entry)
			}
		}
		count := 0
		for _, entry := range entries {
			count += len(entry.Items)
		}
		if count == 0 {
			return nil, fmt.Errorf("append needs items")
		}
		seen := map[string]bool{}
		for _, phase := range next {
			for _, task := range phase.Tasks {
				seen[task.Content] = true
			}
		}
		for _, entry := range entries {
			if err := checkPhaseName(entry.Phase); err != nil {
				return nil, err
			}
			for _, item := range entry.Items {
				if strings.TrimSpace(item) == "" {
					return nil, fmt.Errorf("append items must not be empty")
				}
				if strings.ContainsAny(item, "\r\n") {
					return nil, fmt.Errorf("append items must be a single line")
				}
				if seen[item] {
					return nil, fmt.Errorf("task %q already exists", item)
				}
				seen[item] = true
			}
		}
		for _, entry := range entries {
			if len(entry.Items) == 0 {
				continue
			}
			name := entry.Phase
			if name == "" {
				name = defaultTodoPhase
			}
			phase := findPhase(next, name)
			if phase == nil {
				next = append(next, TodoPhase{Name: name})
				phase = &next[len(next)-1]
			}
			for _, item := range entry.Items {
				phase.Tasks = append(phase.Tasks, TodoTask{Content: item, Status: TodoPending})
			}
		}
		return next, nil
	default:
		return nil, fmt.Errorf("unknown op %q; use init, start, done, drop, rm, append, or view", args.Op)
	}
}

// checkPhaseName rejects names that renderTodos output could not parse back:
// a newline splits the line, and a leading two-space indent reads as a task.
func checkPhaseName(name string) error {
	if strings.ContainsAny(name, "\r\n") {
		return fmt.Errorf("phase names must be a single line")
	}
	if strings.HasPrefix(name, "  ") {
		return fmt.Errorf("phase names must not start with two spaces")
	}
	return nil
}

func initTodo(args todoArgs) ([]TodoPhase, error) {
	list := args.List
	if len(list) == 0 && len(args.Items) > 0 {
		list = []todoListEntry{{Phase: args.Phase, Items: args.Items}}
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("init wants list: [{\"phase\": \"Name\", \"items\": [\"task\"]}] or flat items")
	}
	var phases []TodoPhase
	seenPhases := map[string]bool{}
	seenTasks := map[string]bool{}
	for _, entry := range list {
		if len(entry.Items) == 0 {
			return nil, fmt.Errorf("init phase %q has no items", entry.Phase)
		}
		if err := checkPhaseName(entry.Phase); err != nil {
			return nil, err
		}
		name := entry.Phase
		if name == "" {
			name = defaultTodoPhase
		}
		if seenPhases[name] {
			return nil, fmt.Errorf("duplicate phase %q in init list", name)
		}
		seenPhases[name] = true
		phase := TodoPhase{Name: name}
		for _, content := range entry.Items {
			if strings.TrimSpace(content) == "" {
				return nil, fmt.Errorf("init items must not be empty")
			}
			if strings.ContainsAny(content, "\r\n") {
				return nil, fmt.Errorf("init items must be a single line")
			}
			if seenTasks[content] {
				return nil, fmt.Errorf("duplicate task %q in init list", content)
			}
			seenTasks[content] = true
			phase.Tasks = append(phase.Tasks, TodoTask{Content: content, Status: TodoPending})
		}
		phases = append(phases, phase)
	}
	return phases, nil
}

func normalizeTodoStatus(phases []TodoPhase) {
	inProgress := 0
	for pi := range phases {
		for ti := range phases[pi].Tasks {
			if phases[pi].Tasks[ti].Status == TodoInProgress {
				inProgress++
			}
		}
	}
	if inProgress == 0 {
		for pi := range phases {
			for ti := range phases[pi].Tasks {
				if phases[pi].Tasks[ti].Status == TodoPending {
					phases[pi].Tasks[ti].Status = TodoInProgress
					return
				}
			}
		}
	}
}

func todoTargets(raw json.RawMessage) ([]string, error) {
	raw = json.RawMessage(strings.TrimSpace(string(raw)))
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		if single == "" {
			return nil, fmt.Errorf("task must not be empty")
		}
		return []string{single}, nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		for _, item := range many {
			if item == "" {
				return nil, fmt.Errorf("task must not be empty")
			}
		}
		return many, nil
	}
	return nil, fmt.Errorf("task must be a string or an array of strings")
}

func findTodo(phases []TodoPhase, content, phaseName string) (*TodoTask, error) {
	var match *TodoTask
	for pi := range phases {
		if phaseName != "" && phases[pi].Name != phaseName {
			continue
		}
		for ti := range phases[pi].Tasks {
			if phases[pi].Tasks[ti].Content == content {
				if match != nil {
					return nil, fmt.Errorf("task %q is ambiguous; pass phase to disambiguate", content)
				}
				match = &phases[pi].Tasks[ti]
			}
		}
	}
	if match == nil {
		if phaseName != "" {
			return nil, fmt.Errorf("task %q is not in phase %q", content, phaseName)
		}
		return nil, fmt.Errorf("task %q was not found", content)
	}
	return match, nil
}

func findPhase(phases []TodoPhase, name string) *TodoPhase {
	for i := range phases {
		if phases[i].Name == name {
			return &phases[i]
		}
	}
	return nil
}

func renderTodos(phases []TodoPhase) string {
	if len(phases) == 0 {
		return "todo: the checklist is empty"
	}
	var body strings.Builder
	total, completed := 0, 0
	for _, phase := range phases {
		fmt.Fprintf(&body, "%s\n", phase.Name)
		for _, task := range phase.Tasks {
			total++
			marker := "[ ]"
			switch task.Status {
			case TodoInProgress:
				marker = "[>]"
			case TodoCompleted:
				marker = "[x]"
				completed++
			case TodoAbandoned:
				marker = "[-]"
			}
			fmt.Fprintf(&body, "  %s %s\n", marker, task.Content)
		}
	}
	fmt.Fprintf(&body, "\n%d/%d completed", completed, total)
	return body.String()
}
