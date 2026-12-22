package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/memory"
)

// MemoryDeps wires the memory tools to the native store. Store must be open
// and non-nil. Project is the default project key; when both Project and the
// call's project argument are empty the tools use the context cwd. Backend is
// validated so a caller that passes a host-only backend directly fails; the
// startup path reports that refusal and explicitly rewrites the backend to
// sqlite before registering these tools. RecallBudget caps snippet bytes; zero or less
// uses memory.DefaultRecallBudget.
type MemoryDeps struct {
	Store        *memory.Store
	Project      string
	Backend      string
	RecallBudget int
}

// RegisterMemory registers retain (write), recall (read), reflect (read) and
// forget (write).
func RegisterMemory(r *Registry, deps MemoryDeps) error {
	if r == nil {
		return errors.New("tools: nil registry")
	}
	if err := memory.ValidateBackend(deps.Backend); err != nil {
		return err
	}
	if deps.Store == nil {
		return errors.New("tools: memory store is nil")
	}
	budget := deps.RecallBudget
	if budget <= 0 {
		budget = memory.DefaultRecallBudget
	}
	base := memoryToolBase{store: deps.Store, project: deps.Project, budget: budget}
	handlers := []Handler{
		&memoryRetainHandler{base: base},
		&memoryRecallHandler{base: base},
		&memoryReflectHandler{base: base},
		&memoryForgetHandler{base: base},
	}
	for _, handler := range handlers {
		if err := r.Register(handler); err != nil {
			return err
		}
	}
	return nil
}

// memoryToolBase is the shared store, default project and budget.
type memoryToolBase struct {
	store   *memory.Store
	project string
	budget  int
}

// projectFor resolves the project key: explicit argument, then the configured
// project, then the call's cwd. The result is cleaned, and a relative explicit
// key is resolved against the call's cwd, so the same directory spelled two
// ways lands in one scope.
func (b memoryToolBase) projectFor(tc *Context, explicit string) string {
	if p := strings.TrimSpace(explicit); p != "" {
		if tc != nil && filepath.IsAbs(tc.Cwd) && !filepath.IsAbs(p) {
			p = filepath.Join(tc.Cwd, p)
		}
		return filepath.Clean(p)
	}
	if p := strings.TrimSpace(b.project); p != "" {
		return filepath.Clean(p)
	}
	if tc != nil && tc.Cwd != "" {
		return filepath.Clean(tc.Cwd)
	}
	return ""
}

func memoryError(op string, err error) agent.ToolResult {
	return agent.ToolResult{Content: op + ": " + err.Error(), IsError: true}
}

func memoryJSON(v any) (agent.ToolResult, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return agent.ToolResult{}, err
	}
	return agent.ToolResult{Content: string(data)}, nil
}

// --- retain -----------------------------------------------------------------

type memoryRetainHandler struct {
	base memoryToolBase
}

type memoryRetainArgs struct {
	Text    string   `json:"text"`
	Fact    string   `json:"fact"`
	Scope   string   `json:"scope"`
	Tags    []string `json:"tags"`
	Source  string   `json:"source"`
	Project string   `json:"project"`
}

const memoryRetainSchema = `{
  "type": "object",
  "properties": {
    "text": {"type": "string"},
    "fact": {"type": "string"},
    "scope": {"type": "string", "enum": ["project", "global"]},
    "tags": {"type": "array", "items": {"type": "string"}},
    "source": {"type": "string"},
    "project": {"type": "string"}
  },
  "additionalProperties": false
}`

func (h *memoryRetainHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:        "retain",
		Label:       "Retain",
		Description: "Store one short durable fact (project-scoped by default) for later recall. Pass text (or the fact alias), optional scope (project|global), tags and source. Credential-looking text and oversized transcripts are refused. Retaining the same normalized text again refreshes the existing fact instead of duplicating it.",
		Schema:      memoryRetainSchema,
		Approval:    "write",
	}
}

type memoryRetainOutput struct {
	ID        int64  `json:"id"`
	Inserted  bool   `json:"inserted"`
	Scope     string `json:"scope"`
	Project   string `json:"project,omitempty"`
	UpdatedAt string `json:"updatedAt"`
}

func (h *memoryRetainHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args memoryRetainArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return memoryError("retain", fmt.Errorf("invalid arguments: %w", err)), nil
	}
	text := args.Text
	if strings.TrimSpace(text) == "" {
		text = args.Fact
	}
	if strings.TrimSpace(text) == "" {
		return memoryError("retain", errors.New("text (or fact) is required")), nil
	}
	scope := strings.TrimSpace(args.Scope)
	if scope == "" {
		scope = memory.ScopeProject
	}
	project := ""
	if scope == memory.ScopeProject {
		project = h.base.projectFor(tc, args.Project)
	}
	result, err := h.base.store.Retain(ctx, memory.Fact{
		Scope:   scope,
		Project: project,
		Text:    text,
		Tags:    args.Tags,
		Source:  args.Source,
	})
	if err != nil {
		return memoryError("retain", err), nil
	}
	return memoryJSON(memoryRetainOutput{
		ID:        result.ID,
		Inserted:  result.Inserted,
		Scope:     scope,
		Project:   project,
		UpdatedAt: result.UpdatedAt.Format(time.RFC3339Nano),
	})
}

// --- recall -----------------------------------------------------------------

type memoryRecallHandler struct {
	base memoryToolBase
}

type memoryRecallArgs struct {
	Query   string   `json:"query"`
	Scope   string   `json:"scope"`
	Tags    []string `json:"tags"`
	Limit   int      `json:"limit"`
	Budget  int      `json:"budget"`
	Project string   `json:"project"`
}

const memoryRecallSchema = `{
  "type": "object",
  "properties": {
    "query": {"type": "string"},
    "scope": {"type": "string", "enum": ["project", "global"]},
    "tags": {"type": "array", "items": {"type": "string"}},
    "limit": {"type": "integer", "minimum": 1, "maximum": 50},
    "budget": {"type": "integer", "minimum": 0},
    "project": {"type": "string"}
  },
  "additionalProperties": false
}`

func (h *memoryRecallHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:        "recall",
		Label:       "Recall",
		Description: "Search native memory for facts matching a query. A fact matches when it shares query words (common words such as \"the\" and \"how\" are ignored; the last letters of a word may differ, so \"report\" finds \"reports\"); facts sharing more words rank first, and a fact must share at least half of them. Returns ranked snippets within the byte budget. Project scope (default) sees the facts of the current project plus global facts; the project argument overrides the project key and selects that project's facts instead; an empty query or no match is a normal empty result.",
		Schema:      memoryRecallSchema,
		Approval:    "read",
	}
}

type memoryRecallHit struct {
	ID        int64    `json:"id"`
	Scope     string   `json:"scope"`
	Project   string   `json:"project,omitempty"`
	Text      string   `json:"text"`
	Tags      []string `json:"tags,omitempty"`
	Source    string   `json:"source,omitempty"`
	UpdatedAt string   `json:"updatedAt"`
	Truncated bool     `json:"truncated,omitempty"`
}

type memoryRecallOutput struct {
	Query  string            `json:"query"`
	Count  int               `json:"count"`
	Budget int               `json:"budget"`
	Used   int               `json:"used"`
	Hits   []memoryRecallHit `json:"hits"`
}

func (h *memoryRecallHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args memoryRecallArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return memoryError("recall", fmt.Errorf("invalid arguments: %w", err)), nil
	}
	budget := args.Budget
	if budget <= 0 {
		budget = h.base.budget
	}
	hits, err := h.base.store.Recall(ctx, memory.Query{
		Text:        args.Query,
		Scope:       args.Scope,
		Project:     h.base.projectFor(tc, args.Project),
		Tags:        args.Tags,
		Limit:       args.Limit,
		BudgetBytes: budget,
	})
	if err != nil {
		return memoryError("recall", err), nil
	}
	out := memoryRecallOutput{Query: args.Query, Budget: budget, Hits: make([]memoryRecallHit, 0, len(hits))}
	for _, hit := range hits {
		out.Used += len(hit.Snippet)
		out.Hits = append(out.Hits, memoryRecallHit{
			ID:        hit.ID,
			Scope:     hit.Scope,
			Project:   hit.Project,
			Text:      hit.Snippet,
			Tags:      hit.Tags,
			Source:    hit.Source,
			UpdatedAt: hit.UpdatedAt.Format(time.RFC3339Nano),
			Truncated: hit.Truncated,
		})
	}
	out.Count = len(out.Hits)
	return memoryJSON(out)
}

// --- reflect ----------------------------------------------------------------

type memoryReflectHandler struct {
	base memoryToolBase
}

type memoryReflectArgs struct {
	Query   string   `json:"query"`
	Scope   string   `json:"scope"`
	Tags    []string `json:"tags"`
	Limit   int      `json:"limit"`
	Budget  int      `json:"budget"`
	Project string   `json:"project"`
}

const memoryReflectSchema = `{
  "type": "object",
  "properties": {
    "query": {"type": "string"},
    "scope": {"type": "string", "enum": ["project", "global"]},
    "tags": {"type": "array", "items": {"type": "string"}},
    "limit": {"type": "integer", "minimum": 1, "maximum": 50},
    "budget": {"type": "integer", "minimum": 0},
    "project": {"type": "string"}
  },
  "additionalProperties": false
}`

func (h *memoryReflectHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:        "reflect",
		Label:       "Reflect",
		Description: "Read-only reflection over stored memory: groups recalled facts by scope with counts, within the byte budget. With an empty query it reflects the most recently updated facts. No model call and no writes.",
		Schema:      memoryReflectSchema,
		Approval:    "read",
	}
}

type memoryReflectGroup struct {
	Scope string `json:"scope"`
	Count int    `json:"count"`
}

type memoryReflectFact struct {
	ID        int64    `json:"id"`
	Scope     string   `json:"scope"`
	Project   string   `json:"project,omitempty"`
	Text      string   `json:"text"`
	Tags      []string `json:"tags,omitempty"`
	UpdatedAt string   `json:"updatedAt"`
}

type memoryReflectOutput struct {
	Query  string               `json:"query"`
	Source string               `json:"source"` // query | recent
	Count  int                  `json:"count"`
	Budget int                  `json:"budget"`
	Used   int                  `json:"used"`
	Scopes []memoryReflectGroup `json:"scopes"`
	Facts  []memoryReflectFact  `json:"facts"`
	Note   string               `json:"note"`
}

func (h *memoryReflectHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args memoryReflectArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return memoryError("reflect", fmt.Errorf("invalid arguments: %w", err)), nil
	}
	budget := args.Budget
	if budget <= 0 {
		budget = h.base.budget
	}
	query := memory.Query{
		Scope:       args.Scope,
		Project:     h.base.projectFor(tc, args.Project),
		Tags:        args.Tags,
		Limit:       args.Limit,
		BudgetBytes: budget,
	}
	source := "query"
	var (
		hits []memory.Hit
		err  error
	)
	if strings.TrimSpace(args.Query) == "" {
		source = "recent"
		hits, err = h.base.store.Recent(ctx, query)
	} else {
		query.Text = args.Query
		hits, err = h.base.store.Recall(ctx, query)
	}
	if err != nil {
		return memoryError("reflect", err), nil
	}

	out := memoryReflectOutput{
		Query:  args.Query,
		Source: source,
		Budget: budget,
		Scopes: make([]memoryReflectGroup, 0, 2),
		Facts:  make([]memoryReflectFact, 0, len(hits)),
		Note:   "read-only reflection over stored facts; no model call",
	}
	counts := map[string]int{}
	for _, hit := range hits {
		counts[hit.Scope]++
		out.Used += len(hit.Snippet)
		out.Facts = append(out.Facts, memoryReflectFact{
			ID:        hit.ID,
			Scope:     hit.Scope,
			Project:   hit.Project,
			Text:      hit.Snippet,
			Tags:      hit.Tags,
			UpdatedAt: hit.UpdatedAt.Format(time.RFC3339Nano),
		})
	}
	for _, scope := range []string{memory.ScopeProject, memory.ScopeGlobal} {
		if n := counts[scope]; n > 0 {
			out.Scopes = append(out.Scopes, memoryReflectGroup{Scope: scope, Count: n})
		}
	}
	out.Count = len(out.Facts)
	return memoryJSON(out)
}

// --- forget -----------------------------------------------------------------

type memoryForgetHandler struct {
	base memoryToolBase
}

type memoryForgetArgs struct {
	ID      int64  `json:"id"`
	Scope   string `json:"scope"`
	Project string `json:"project"`
	All     bool   `json:"all"`
}

const memoryForgetSchema = `{
  "type": "object",
  "properties": {
    "id": {"type": "integer", "minimum": 1},
    "scope": {"type": "string", "enum": ["project", "global"]},
    "project": {"type": "string"},
    "all": {"type": "boolean"}
  },
  "additionalProperties": false
}`

func (h *memoryForgetHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:        "forget",
		Label:       "Forget",
		Description: "Delete stored memory facts: one by id, all facts in a scope (project needs its key), or the whole store with all=true. Reports how many rows were removed.",
		Schema:      memoryForgetSchema,
		Approval:    "write",
	}
}

type memoryForgetOutput struct {
	Deleted int64  `json:"deleted"`
	Scope   string `json:"scope,omitempty"`
	Project string `json:"project,omitempty"`
	All     bool   `json:"all"`
}

func (h *memoryForgetHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args memoryForgetArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return memoryError("forget", fmt.Errorf("invalid arguments: %w", err)), nil
	}
	if !args.All && args.ID <= 0 && strings.TrimSpace(args.Scope) == "" {
		return memoryError("forget", errors.New("pass id, scope or all")), nil
	}
	if args.All {
		deleted, err := h.base.store.ForgetAll(ctx)
		if err != nil {
			return memoryError("forget", err), nil
		}
		return memoryJSON(memoryForgetOutput{Deleted: deleted, All: true})
	}
	// An id deletes that row whatever its scope, so the filter carries no
	// scope and the reply does not claim one.
	filter := memory.ForgetFilter{ID: args.ID}
	if args.ID <= 0 {
		filter.Scope = args.Scope
		if strings.EqualFold(strings.TrimSpace(args.Scope), memory.ScopeProject) {
			filter.Project = h.base.projectFor(tc, args.Project)
		}
	}
	deleted, err := h.base.store.Forget(ctx, filter)
	if err != nil {
		return memoryError("forget", err), nil
	}
	return memoryJSON(memoryForgetOutput{Deleted: deleted, Scope: filter.Scope, Project: filter.Project})
}
