package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"omp-lite/internal/agent"
)

// TaskSpec is one child job requested by the task tool. The tool schema
// exposes task, description, agent, model, and readonly; Role and Cwd are
// internal fields the runner and the isolated RPC mode set directly.
type TaskSpec struct {
	Task        string
	Description string
	Agent       string
	Model       string
	Role        string
	ReadOnly    bool
	Cwd         string
	Index       int // position in the batch, for progress events
}

// TaskReport is the assembled outcome of one child. A child failure is data,
// never a Go error: TaskRunner implementations always return one report per
// spec, in input order.
type TaskReport struct {
	Description string
	Model       string
	Session     string // child transcript path
	Text        string // child final text, or partial text when canceled
	Error       string // empty on success
	Canceled    bool
	Artifacts   []string // paths relative to the child session directory
}

// TaskRunner executes one child. The task tool calls it once per spec,
// concurrently, and assembles the reports in input order. Implementations
// (internal/subagent.Runner) own the per-child timeout, cancellation, and
// concurrency semaphore.
type TaskRunner interface {
	RunTask(ctx context.Context, spec TaskSpec) TaskReport
}

const taskSchema = `{
  "type": "object",
  "properties": {
    "tasks": {
      "type": "array",
      "minItems": 1,
      "items": {
        "type": "object",
        "properties": {
          "task": {"type": "string"},
          "description": {"type": "string"},
          "agent": {"type": "string"},
          "model": {"type": "string"},
          "readonly": {"type": "boolean"}
        },
        "required": ["task"]
      }
    }
  },
  "required": ["tasks"]
}`

// taskMaxBatch bounds the children one call starts, because every child runs
// at once and the runner's semaphore is unset by default.
const taskMaxBatch = 32

type taskHandler struct {
	registry *Registry
}

func (h *taskHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:        "task",
		Label:       "Task",
		Description: "Delegate work to child agents. Each task runs in its own session with its own transcript; the batch runs in parallel and results come back in input order. Set readonly to withhold write, edit, and bash from that child.",
		Schema:      taskSchema,
		Approval:    "read",
	}
}

type taskArgs struct {
	Tasks []taskItem `json:"tasks"`
}

type taskItem struct {
	Task        string `json:"task"`
	Description string `json:"description"`
	Agent       string `json:"agent"`
	Model       string `json:"model"`
	ReadOnly    bool   `json:"readonly"`
}

func (h *taskHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args taskArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("task: invalid arguments: %v", err), IsError: true}, nil
	}
	if len(args.Tasks) == 0 {
		return agent.ToolResult{Content: "task: tasks must contain at least one item", IsError: true}, nil
	}
	if len(args.Tasks) > taskMaxBatch {
		return agent.ToolResult{Content: fmt.Sprintf("task: tasks has %d items; the limit is %d per call", len(args.Tasks), taskMaxBatch), IsError: true}, nil
	}
	runner := h.registry.TaskRunner()
	if runner == nil {
		return agent.ToolResult{
			Content: "task: no subagent runner is configured for this session",
			IsError: true,
		}, nil
	}

	specs := make([]TaskSpec, len(args.Tasks))
	for i, item := range args.Tasks {
		if strings.TrimSpace(item.Task) == "" {
			return agent.ToolResult{Content: fmt.Sprintf("task: tasks[%d].task must not be empty", i), IsError: true}, nil
		}
		specs[i] = TaskSpec{
			Task:        item.Task,
			Description: item.Description,
			Agent:       item.Agent,
			Model:       item.Model,
			ReadOnly:    item.ReadOnly,
			Cwd:         tc.Cwd,
			Index:       i,
		}
	}

	// Every child runs concurrently; slot i is written only by goroutine i, so
	// the reports stay in input order without a mutex.
	reports := make([]TaskReport, len(specs))
	var wg sync.WaitGroup
	for i, spec := range specs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					reports[i] = TaskReport{
						Description: spec.Description,
						Error:       fmt.Sprintf("child panicked: %v", r),
					}
				}
			}()
			reports[i] = runner.RunTask(ctx, spec)
		}()
	}
	wg.Wait()

	failed := 0
	var body strings.Builder
	for i, report := range reports {
		if i > 0 {
			body.WriteString("\n\n")
		}
		writeTaskReport(&body, specs[i], report)
		if report.Error != "" {
			failed++
		}
	}
	return agent.ToolResult{Content: capOutput(tc, "task.txt", body.String(), fetchMaxOutput), IsError: failed == len(reports)}, nil
}

// writeTaskReport renders one child section:
//
//	### <description> (<model>, <session>)
//	<child text>
//	[child failed: <error>]
//	artifacts: <path>, <path>
func writeTaskReport(b *strings.Builder, spec TaskSpec, report TaskReport) {
	description := strings.TrimSpace(report.Description)
	if description == "" {
		description = strings.TrimSpace(spec.Description)
	}
	if description == "" {
		description = firstLine(spec.Task)
	}
	model := strings.TrimSpace(report.Model)
	if model == "" {
		model = "unknown"
	}
	session := strings.TrimSpace(report.Session)
	if session == "" {
		session = "no session"
	}
	fmt.Fprintf(b, "### %s (%s, %s)", description, model, session)

	if text := strings.TrimSpace(report.Text); text != "" {
		b.WriteString("\n")
		b.WriteString(strings.TrimRight(report.Text, "\n"))
	}
	if report.Error != "" {
		b.WriteString("\n[child failed: ")
		b.WriteString(report.Error)
		b.WriteString("]")
	}
	if len(report.Artifacts) > 0 {
		b.WriteString("\nartifacts: ")
		b.WriteString(strings.Join(report.Artifacts, ", "))
	}
}

// firstLine reduces a multiline task to a short heading.
func firstLine(task string) string {
	line := strings.TrimSpace(task)
	if cut := strings.IndexByte(line, '\n'); cut >= 0 {
		line = strings.TrimSpace(line[:cut])
	}
	const limit = 72
	if len([]rune(line)) > limit {
		runes := []rune(line)
		line = string(runes[:limit]) + "…"
	}
	if line == "" {
		line = "task"
	}
	return line
}
