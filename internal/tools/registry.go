// Package tools implements the native built-in tools: registry, schema
// validation, approvals, and the read/write/edit/search/shell/todo/ask/fetch
// handlers. Every handler executes against a sandboxed Context and returns
// agent.ToolResult values; only internal faults surface as Go errors.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"omp-lite/internal/agent"
	"omp-lite/internal/session"
)

// Context is the per-call execution environment.
type Context struct {
	Cwd       string
	Root      string // path sandbox; empty = unrestricted
	SessionID string
	// ToolCallID names the model's call; host tools echo it to their client.
	ToolCallID string
	Artifacts  *session.Artifacts
	Approver   Prompter
	Env        []string // nil = scrubbed default environment
	// Progress receives streaming updates from a tool that reports them
	// (extension and MCP calls). Nil discards updates.
	Progress func(text string)
	// Snapshot receives a tool's partial result as the whole output so far,
	// replacing the earlier updates (host tools stream snapshots). Nil
	// discards them.
	Snapshot func(text string)
	// Redact hides the secrets of a text the tool is about to cut, since a cut
	// secret may no longer be recognized. Nil changes nothing.
	Redact func(text string) string
}

// Handler is one built-in tool.
type Handler interface {
	Tool() agent.Tool
	Execute(ctx context.Context, args json.RawMessage, tc *Context) (agent.ToolResult, error)
}

// Registry holds the registered handlers and the per-session approval
// allowlist. It is safe for concurrent use.
type Registry struct {
	mu      sync.RWMutex
	order   []string
	byName  map[string]Handler
	denied  map[string]bool            // tools hidden from models and refused by Call
	allowed map[string]map[string]bool // session id -> approval key set
	todos   *todoStore
	plan    bool
	asker   Asker
	taskRun TaskRunner
	root    string // default path sandbox; empty = unrestricted
	// approvalMode and approval mirror tools.approvalMode and
	// tools.approval from omp's config. The zero values mean yolo with no
	// per-tool overrides, so a registry used outside the CLI keeps omp's
	// schema default rather than silently denying mutations.
	approvalMode string
	approval     map[string]string
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{
		byName:   make(map[string]Handler),
		denied:   make(map[string]bool),
		allowed:  make(map[string]map[string]bool),
		approval: make(map[string]string),
	}
}

// Register adds a handler. The tool schema must be a JSON object and the name
// must be unique and non-empty.
func (r *Registry) Register(h Handler) error {
	name, err := validate(h)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.byName[name]; exists {
		return fmt.Errorf("tools: %q is already registered", name)
	}
	r.byName[name] = h
	r.order = append(r.order, name)
	return nil
}

// validate checks a handler's name and schema and returns its name.
func validate(h Handler) (string, error) {
	if h == nil {
		return "", errors.New("tools: nil handler")
	}
	tool := h.Tool()
	if strings.TrimSpace(tool.Name) == "" {
		return "", errors.New("tools: handler has an empty name")
	}
	var spec map[string]any
	if err := json.Unmarshal([]byte(tool.Schema), &spec); err != nil {
		return "", fmt.Errorf("tools: %s: invalid schema: %w", tool.Name, err)
	}
	if spec == nil {
		return "", fmt.Errorf("tools: %s: schema must be a JSON object", tool.Name)
	}
	return tool.Name, nil
}

// Replace removes the handlers named in old, with any denial of their names,
// and registers handlers in their place. It checks the new set first (a bad
// handler, a twin, or a name another handler holds) and then changes nothing
// on failure, so a failed swap keeps the previous handlers.
func (r *Registry) Replace(old []string, handlers []Handler) error {
	removing := map[string]bool{}
	for _, name := range old {
		removing[name] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	incoming := map[string]bool{}
	for _, h := range handlers {
		name, err := validate(h)
		if err != nil {
			return err
		}
		if _, held := r.byName[name]; (held && !removing[name]) || incoming[name] {
			return fmt.Errorf("tools: %q is already registered", name)
		}
		incoming[name] = true
	}
	kept := r.order[:0:0]
	for _, name := range r.order {
		if removing[name] {
			delete(r.byName, name)
			delete(r.denied, name)
		} else {
			kept = append(kept, name)
		}
	}
	r.order = kept
	for _, h := range handlers {
		name := h.Tool().Name
		r.byName[name] = h
		r.order = append(r.order, name)
	}
	return nil
}

// Tools returns every registered tool in registration order, minus tools
// denied for this registry. A child registry hides mutating tools from the
// model entirely; Call refuses them even if a model names one anyway.
func (r *Registry) Tools() []agent.Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]agent.Tool, 0, len(r.order))
	for _, name := range r.order {
		if r.denied[name] {
			continue
		}
		out = append(out, r.byName[name].Tool())
	}
	return out
}

// SetDeniedTools hides and refuses the named tools. A denied tool stays
// registered but is omitted from Tools and rejected by Call. The subagent
// runner uses it to build read-only child registries.
func (r *Registry) SetDeniedTools(names ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range names {
		if name != "" {
			r.denied[name] = true
		}
	}
}

// ToolDenied reports whether name is denied for this registry.
func (r *Registry) ToolDenied(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.denied[name]
}

// SetApprovalPolicy installs omp's tools.approvalMode and tools.approval
// policy. An empty or unknown mode behaves as yolo, matching omp's schema
// default and resolveApprovalFromContext.
func (r *Registry) SetApprovalPolicy(mode string, policies map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.approvalMode = mode
	r.approval = make(map[string]string, len(policies))
	for name, policy := range policies {
		r.approval[name] = policy
	}
}

// approvalSettings returns the mode and this tool's user policy.
func (r *Registry) approvalSettings(tool string) (string, string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.approvalMode, r.approval[tool]
}

// SetTaskRunner installs the subagent runner behind the task tool. A nil
// runner (the default) makes the tool return an explicit configuration error.
func (r *Registry) SetTaskRunner(runner TaskRunner) {
	r.mu.Lock()
	r.taskRun = runner
	r.mu.Unlock()
}

// TaskRunner returns the installed subagent runner, if any.
func (r *Registry) TaskRunner() TaskRunner {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.taskRun
}

// SetRoot installs the default path sandbox for calls whose Context leaves
// Root empty. The parent registry is unrestricted; a child worktree registry
// sets its assigned tree so absolute paths in the file tools cannot escape it.
// bash is not sandboxed by Root.
func (r *Registry) SetRoot(root string) {
	r.mu.Lock()
	r.root = root
	r.mu.Unlock()
}

// Root returns the default path sandbox ("" = unrestricted).
func (r *Registry) Root() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.root
}

// Lookup returns the handler for name.
func (r *Registry) Lookup(name string) (Handler, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	h, ok := r.byName[name]
	return h, ok
}

// SetPlanMode turns the plan-mode guard on or off. While on, mutating tools
// (write, edit, bash) are refused before approval is requested.
func (r *Registry) SetPlanMode(on bool) {
	r.mu.Lock()
	r.plan = on
	r.mu.Unlock()
}

// PlanMode reports whether the guard is on.
func (r *Registry) PlanMode() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.plan
}

// SetAsker installs the user-question surface used by the ask tool.
func (r *Registry) SetAsker(a Asker) {
	r.mu.Lock()
	r.asker = a
	r.mu.Unlock()
}

// Asker returns the installed user-question surface, if any.
func (r *Registry) Asker() Asker {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.asker
}

// AllowSession records the per-session approval for a tool.
func (r *Registry) AllowSession(sessionID, tool, tier string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	set := r.allowed[sessionID]
	if set == nil {
		set = make(map[string]bool)
		r.allowed[sessionID] = set
	}
	set[approvalKey(tool, normalizeTier(tier))] = true
}

// SessionAllowed reports whether the session already approved the tool.
func (r *Registry) SessionAllowed(sessionID, tool, tier string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.allowed[sessionID][approvalKey(tool, normalizeTier(tier))]
}

// Call validates arguments, applies the plan guard and approval policy, then
// executes the handler. User-visible failures come back as IsError results;
// only internal faults return a non-nil error.
func (r *Registry) Call(ctx context.Context, name string, args json.RawMessage, tc *Context) (agent.ToolResult, error) {
	if tc == nil {
		tc = &Context{}
	}
	if tc.Cwd == "" {
		cwd, err := os.Getwd()
		if err == nil {
			tc.Cwd = cwd
		}
	}
	if tc.Root == "" {
		if root := r.Root(); root != "" {
			copied := *tc
			copied.Root = root
			tc = &copied
		}
	}
	h, ok := r.Lookup(name)
	if !ok {
		return agent.ToolResult{Content: fmt.Sprintf("unknown tool %q", name), IsError: true}, nil
	}
	if r.ToolDenied(name) {
		return agent.ToolResult{
			Content: fmt.Sprintf("tool %q is disabled in this session (policy: read-only tool set)", name),
			IsError: true,
		}, nil
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	if !json.Valid(args) {
		return agent.ToolResult{Content: "invalid tool arguments: not valid JSON", IsError: true}, nil
	}
	tool := h.Tool()
	if _, own := h.(interface{ checksOwnArgs() }); !own {
		args = dropOptionalNulls([]byte(tool.Schema), args)
		if err := Validate([]byte(tool.Schema), args); err != nil {
			return agent.ToolResult{Content: fmt.Sprintf("invalid arguments for %s: %v", tool.Name, err), IsError: true}, nil
		}
	}

	if ic, ok := h.(interface{ intercept(json.RawMessage) string }); ok {
		if message := ic.intercept(args); message != "" {
			return agent.ToolResult{Content: message, IsError: true}, nil
		}
	}

	if r.PlanMode() {
		if blocked, message := planModeBlock(tool.Name, tool.Approval); blocked {
			return agent.ToolResult{Content: message, IsError: true}, nil
		}
	}

	tier := normalizeTier(tool.Approval)
	if perCall, ok := h.(interface{ callTier(json.RawMessage) string }); ok {
		tier = perCall.callTier(args)
	}
	mode, policy := r.approvalSettings(tool.Name)
	if other, ok := h.(interface{ promptsLike(json.RawMessage) string }); ok && normalizeApprovalPolicy(policy) != approvalDeny {
		if _, p := r.approvalSettings(other.promptsLike(args)); normalizeApprovalPolicy(p) == approvalPrompt {
			policy = p
		}
	}
	policyPrompt := false
	switch normalizeApprovalPolicy(policy) {
	case approvalDeny:
		return agent.ToolResult{
			Content: fmt.Sprintf("tool %q is blocked by tools.approval", tool.Name),
			IsError: true,
		}, nil
	case approvalAllow:
		return h.Execute(ctx, args, tc)
	case approvalPrompt:
		policyPrompt = true
	}
	needsPrompt := policyPrompt || !approvalModeAllows(mode, tier)
	if !needsPrompt || (!policyPrompt && r.SessionAllowed(tc.SessionID, tool.Name, tier)) {
		return h.Execute(ctx, args, tc)
	}
	if tc.Approver == nil {
		return agent.ToolResult{
			Content: fmt.Sprintf("%s requires %s approval, but this session has no interactive approver", tool.Name, tier),
			IsError: true,
		}, nil
	}
	decision, err := tc.Approver.Prompt(ctx, ApprovalRequest{
		Tool:    tool.Name,
		Tier:    tier,
		Args:    RenderApprovalArgs(args),
		RawArgs: args,

		ToolCallID: tc.ToolCallID,
	})
	if err != nil {
		if errors.Is(err, ErrApprovalUnavailable) {
			return agent.ToolResult{Content: approvalUnavailableText(tool.Name), IsError: true}, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return agent.ToolResult{Content: tool.Name + ": approval canceled", IsError: true}, nil
		}
		return agent.ToolResult{Content: fmt.Sprintf("%s: approval failed: %v", tool.Name, err), IsError: true}, nil
	}
	switch decision {
	case AllowSession:
		r.AllowSession(tc.SessionID, tool.Name, tier)
	case Allow:
	case Deny:
		return agent.ToolResult{Content: fmt.Sprintf("user denied %s", tool.Name), IsError: true}, nil
	default:
		return agent.ToolResult{Content: fmt.Sprintf("invalid approval decision for %s", tool.Name), IsError: true}, nil
	}
	return h.Execute(ctx, args, tc)
}

// RegisterDefaults registers the native built-ins that exist in the current
// build: read, write, edit, glob, grep, bash, todo, ask, fetch.
func RegisterDefaults(r *Registry) error {
	if r == nil {
		return errors.New("tools: nil registry")
	}
	// One snapshot store is shared by read, write, and edit so a stale write is
	// detected against the last content the model actually saw.
	snapshots := newSnapshotStore()
	todos := newTodoStore()
	r.mu.Lock()
	r.todos = todos
	r.mu.Unlock()

	handlers := []Handler{
		&readHandler{snapshots: snapshots},
		&writeHandler{snapshots: snapshots},
		&editHandler{snapshots: snapshots},
		&globHandler{},
		&grepHandler{},
		&bashHandler{},
		&todoHandler{store: todos},
		&askHandler{registry: r},
		newFetchHandler(nil),
		&taskHandler{registry: r},
	}
	for _, h := range handlers {
		if err := r.Register(h); err != nil {
			return err
		}
	}
	return nil
}

// --- shared path and output helpers -----------------------------------------

// expandHome resolves a leading ~ before joining against the cwd.
func expandHome(raw string) string {
	if raw == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
		return raw
	}
	if strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, raw[2:])
		}
	}
	return raw
}

// resolvePath turns a tool argument into an absolute path, enforces the
// sandbox root, and rejects symlink escapes for existing targets.
func resolvePath(tc *Context, raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("empty path")
	}
	path := expandHome(raw)
	if !filepath.IsAbs(path) {
		base := tc.Cwd
		if base == "" {
			var err error
			base, err = os.Getwd()
			if err != nil {
				return "", err
			}
		}
		path = filepath.Join(base, path)
	}
	path = filepath.Clean(path)
	if tc.Root == "" {
		return path, nil
	}
	root, err := filepath.Abs(expandHome(tc.Root))
	if err != nil {
		return "", err
	}
	root = filepath.Clean(root)
	if !withinRoot(root, path) {
		return "", fmt.Errorf("path %q escapes the allowed root %q", raw, root)
	}
	// An existing symlink could point outside the sandbox; resolve the deepest
	// existing ancestor and re-check.
	// The root may itself sit behind a symlink, so compare resolved forms.
	resolvedRoot := root
	if r, err := filepath.EvalSymlinks(root); err == nil {
		resolvedRoot = r
	}
	if resolved, ok := resolveExisting(path); ok && !withinRoot(resolvedRoot, resolved) {
		return "", fmt.Errorf("path %q resolves outside the allowed root %q", raw, root)
	}
	return path, nil
}

func withinRoot(root, path string) bool {
	if root == "" {
		return true
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// resolveExisting resolves symlinks for path or its deepest existing ancestor,
// appending the non-existent tail unchanged.
func resolveExisting(path string) (string, bool) {
	tail := ""
	current := path
	for {
		if resolved, err := filepath.EvalSymlinks(current); err == nil {
			if tail == "" {
				return resolved, true
			}
			return filepath.Join(resolved, tail), true
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", false
		}
		tail = filepath.Join(filepath.Base(current), tail)
		current = parent
	}
}

// displayPath renders a path relative to the context cwd when possible.
func displayPath(tc *Context, path string) string {
	if tc != nil && tc.Cwd != "" {
		if rel, err := filepath.Rel(tc.Cwd, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(path)
}

// artifactSuffix returns a short unique suffix for artifact names.
func artifactName(prefix string) string {
	return fmt.Sprintf("%s-%d.txt", prefix, nextArtifactID())
}

func nextArtifactID() uint64 {
	return atomic.AddUint64(&artifactCounter, 1)
}

var artifactCounter uint64

// writeArtifact spills content to the session artifact directory when
// available, falling back to a 0600 temp file outside the session.
func writeArtifact(tc *Context, name, content string) (string, error) {
	if tc != nil && tc.Artifacts != nil {
		rel, err := tc.Artifacts.Write(name, content)
		if err != nil {
			return "", err
		}
		return tc.Artifacts.Abs(rel), nil
	}
	dir := os.TempDir()
	path := filepath.Join(dir, "omp-lite-"+sanitizeArtifactName(name))
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func sanitizeArtifactName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "output.txt"
	}
	return b.String()
}

// capOutput keeps head and, when the body exceeds limit, writes the complete
// body to an artifact and appends the artifact path.
func capOutput(tc *Context, name, body string, limit int) string {
	if limit <= 0 || len(body) <= limit {
		return body
	}
	path, err := writeArtifact(tc, name, body)
	note := fmt.Sprintf("\n\n… output truncated at %d bytes; full output is in %s", limit, path)
	if err != nil {
		note = fmt.Sprintf("\n\n… output truncated at %d bytes (could not write artifact: %v)", limit, err)
	}
	head := body[:runeBoundary(body, limit)]
	if cut := strings.LastIndexByte(head, '\n'); cut > limit/2 {
		head = head[:cut]
	}
	return head + note
}
