package subagent

import (
	"encoding/json"
	"fmt"
	"strings"

	"omp-lite/internal/config"
	"omp-lite/internal/loop"
	"omp-lite/internal/tools"
)

// ReadOnlyTools are the tools a read-only child keeps. Everything else in
// RegisterDefaults is hidden, including write, edit, and bash, plus the task
// tool so a read-only child cannot spawn a writable grandchild.
var ReadOnlyTools = []string{"read", "glob", "grep", "fetch", "todo", "ask"}

// denyOutsideReadOnly denies every tool of the registry that is not in
// ReadOnlyTools, so a mutating tool added later is hidden without a list to extend.
func denyOutsideReadOnly(registry *tools.Registry) {
	keep := make(map[string]bool, len(ReadOnlyTools))
	for _, name := range ReadOnlyTools {
		keep[name] = true
	}
	for _, tool := range registry.Tools() {
		if !keep[tool.Name] {
			registry.SetDeniedTools(tool.Name)
		}
	}
}

// policyRecord is written to artifacts/policy.json in every child session so
// the decisions that shaped the child are visible after the fact.
type policyRecord struct {
	Agent       string   `json:"agent,omitempty"`
	Role        string   `json:"role"`
	Model       string   `json:"model"`
	ModelSource string   `json:"modelSource"` // explicit | agent-override | role
	ReadOnly    bool     `json:"readOnly"`
	Tools       []string `json:"tools"`
	Worktree    string   `json:"worktree,omitempty"`
}

// resolveModel builds the child model chain. Precedence is explicit model,
// then task.agentModelOverrides[agent], then the role chain. loop.ModelChain
// owns fallbacks and honors retry.modelFallback; a read-only child can still
// fall back across models because model capability is not a configured flag.
// Read-only is enforced by the tool set, never by the model: no model in the
// native config declares whether it can mutate files, so withholding write,
// edit, and bash from the child registry is the only sound enforcement.
func (r *Runner) resolveModel(spec tools.TaskSpec) (*loop.ModelChain, string, string, error) {
	if r.Config == nil {
		return nil, "", "", fmt.Errorf("subagent: no configuration")
	}
	role := strings.TrimSpace(spec.Role)
	if role == "" {
		role = "task"
	}
	override := strings.TrimSpace(spec.Model)
	source := "role"
	if override == "" && spec.Agent != "" {
		if configured, ok := r.Config.Task.AgentModelOverrides[spec.Agent]; ok && strings.TrimSpace(configured) != "" {
			override = strings.TrimSpace(configured)
			source = "agent-override"
		}
	}
	if override != "" && source == "role" {
		source = "explicit"
	}
	chain, err := loop.NewModelChain(r.Config, role, override)
	if err != nil {
		return nil, role, source, err
	}
	return chain, role, source, nil
}

// childToolNames lists the tools a model can actually see in a child.
func childToolNames(reg *tools.Registry) []string {
	registered := reg.Tools()
	names := make([]string, 0, len(registered))
	for _, tool := range registered {
		names = append(names, tool.Name)
	}
	return names
}

// writePolicy stores the policy record in the child session artifacts and
// returns its session-relative path. A failure is reported but never fails the
// child run: the result text still names the model and read-only state.
func writePolicy(reg *tools.Registry, record policyRecord, artifacts interface {
	Write(string, string) (string, error)
}) (string, error) {
	record.Tools = childToolNames(reg)
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return "", err
	}
	return artifacts.Write("policy.json", string(data)+"\n")
}

// modelKey renders a resolved model as provider/model[:thinking] without
// relying on config internals.
func modelKey(m config.ResolvedModel) string {
	if m.Key != "" {
		return m.Key
	}
	if m.Provider == "" && m.Model == "" {
		return ""
	}
	key := m.Provider + "/" + m.Model
	if m.Thinking != "" && m.Thinking != config.DefaultThinkingLevel {
		key += ":" + m.Thinking
	}
	return key
}
