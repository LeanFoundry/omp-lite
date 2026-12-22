// Package subagent implements the native subagent scheduler: child sessions,
// tool filtering, model overrides, cancellation and worktree isolation.
//
// A child is a separate session.Session transcript under the parent's
// session root and its own loop.Loop with a fresh tools.Registry. The
// parent's registry instance is never reused. Child failures are returned as
// data (tools.TaskReport.Error), never as Go errors, so one failed child does
// not fail a parallel batch.
package subagent

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/loop"
	"omp-lite/internal/prompts"
	"omp-lite/internal/provider"
	"omp-lite/internal/secrets"
	"omp-lite/internal/session"
	"omp-lite/internal/store"
	"omp-lite/internal/tools"
)

//go:embed system.md
var subagentSystemPrompt string

const (
	// DefaultCancelGrace bounds how long a canceled parent waits for partial
	// child text before returning. The child goroutine is not leaked on
	// purpose; it is expected to observe ctx and exit.
	DefaultCancelGrace = 2 * time.Second

	// maxReportBytes bounds the child text handed to the parent; the full
	// text is saved as a session artifact when it is cut.
	maxReportBytes = 64 << 10
)

// Runner creates and runs child agents. Its zero value is not usable: Config
// must be set. All function fields are test or host seams; nil selects the
// production implementation.
type Runner struct {
	Config      *config.Config
	Cwd         string // parent working directory
	SessionRoot string // session root; empty = session.DefaultRoot("")
	Store       *store.Store
	Approver    tools.Prompter
	Asker       tools.Asker
	// ApprovalMode and Approvals are the parent's tools.approvalMode and
	// tools.approval settings; child registries inherit them.
	ApprovalMode string
	Approvals    map[string]string
	// DeniedTools are the tools the parent may not use (--tools, --no-tools);
	// no child gets one.
	DeniedTools []string
	// KeyFor resolves a provider credential. nil uses the model's configured
	// APIKey verbatim.
	KeyFor func(ctx context.Context, provider string) (string, error)
	// KeyRejected records a key the provider refused; see loop.Deps.
	KeyRejected func(provider, key string)
	// NewProvider overrides transport construction (nil = provider.New).
	NewProvider func(config.ResolvedModel) (provider.Provider, error)
	// NewLoop overrides loop construction (nil = loop.NewLoop).
	NewLoop func(loop.Deps) (*loop.Loop, error)
	// RunTurn overrides the child turn (nil = loop.Turn).
	RunTurn func(ctx context.Context, l *loop.Loop, prompt string) error
	// NewSession overrides child session creation (nil = session.Create).
	NewSession func(session.Options) (*session.Session, error)
	// NewRegistry overrides child tool registry construction (nil = a fresh
	// registry with RegisterDefaults).
	NewRegistry func() (*tools.Registry, error)
	// Secrets is the parent's obfuscator; every child shares it, so a
	// placeholder means the same value in both transcripts. Nil disables it.
	Secrets *secrets.Obfuscator
	// OnEvent observes each child's stream events (progress reporting). The
	// runner serializes the calls across children.
	OnEvent func(index int, ev agent.StreamEvent)

	Timeout          time.Duration // per child; <= 0 = no limit
	CancelGrace      time.Duration // bounded wait after cancellation
	MaxParallel      int           // <= 0 = no semaphore (all children run at once)
	DisableWorktrees bool          // true = never create git worktrees

	mu        sync.Mutex
	closed    bool
	children  *childTable
	worktrees *worktreeSet
	semOnce   sync.Once
	sem       chan struct{}
	eventMu   sync.Mutex // serializes OnEvent across children
	applyMu   sync.Mutex // serializes patch application to the parent tree
}

// init prepares the lazily allocated state. It is safe to call per run and
// from concurrent RunTask calls.
func (r *Runner) init() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.children == nil {
		r.children = newChildTable()
	}
	if r.worktrees == nil {
		r.worktrees = newWorktreeSet()
	}
}

func (r *Runner) cancelGrace() time.Duration {
	if r.CancelGrace > 0 {
		return r.CancelGrace
	}
	return DefaultCancelGrace
}

// semaphore returns the concurrency semaphore, or nil when MaxParallel does
// not bound the batch.
func (r *Runner) semaphore() chan struct{} {
	r.semOnce.Do(func() {
		if r.MaxParallel > 0 {
			r.sem = make(chan struct{}, r.MaxParallel)
		}
	})
	return r.sem
}

func (r *Runner) begin() error {
	if r.Config == nil {
		return errors.New("subagent: no configuration")
	}
	r.init()
	if r.isClosed() {
		return errors.New("subagent: runner is closed")
	}
	return nil
}

// RunTask implements tools.TaskRunner. It runs one child with its own timeout
// and returns a report; child errors are data. When the parent context is
// canceled (or the child times out), it waits CancelGrace for partial text and
// returns a canceled report rather than blocking indefinitely.
func (r *Runner) RunTask(ctx context.Context, spec tools.TaskSpec) tools.TaskReport {
	if ctx == nil {
		ctx = context.Background()
	}
	report := tools.TaskReport{Description: spec.Description}
	if err := r.begin(); err != nil {
		report.Error = err.Error()
		return report
	}

	releaseSlot := func() {}
	if sem := r.semaphore(); sem != nil {
		select {
		case sem <- struct{}{}:
			// held until the child goroutine ends, which can be after RunTask returns
			releaseSlot = func() { <-sem }
		case <-ctx.Done():
			report.Canceled = true
			report.Error = "child canceled before start: " + ctx.Err().Error()
			return report
		}
	}

	var childCtx context.Context
	var cancel context.CancelFunc
	if r.Timeout > 0 {
		childCtx, cancel = context.WithTimeout(ctx, r.Timeout)
	} else {
		childCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()
	run := newChildRun(spec.Description, cancel)
	r.children.add(run)

	go func() {
		defer releaseSlot()
		defer close(run.exited)
		r.execute(childCtx, spec, run)
	}()

	select {
	case <-run.done:
	case <-childCtx.Done():
		// Bound the wait; snapshot whatever the child streamed so far.
		timer := time.NewTimer(r.cancelGrace())
		select {
		case <-run.done:
		case <-timer.C:
			report = run.takeReport()
			report.Description = fallbackDescription(report.Description, spec)
			report.Canceled = true
			if errors.Is(childCtx.Err(), context.DeadlineExceeded) {
				report.Error = fmt.Sprintf("child timed out after %s", r.Timeout)
			} else {
				report.Error = "child canceled: " + childCtx.Err().Error()
			}
			run.setCanceled(true)
			run.setError(report.Error)
			run.complete()
			return report
		}
		timer.Stop()
	}
	report = run.takeReport()
	report.Description = fallbackDescription(report.Description, spec)
	return report
}

// RunTasks runs every spec concurrently through RunTask and returns reports in
// input order. It is the batch entry point for hosts that do not go through the
// task tool.
func (r *Runner) RunTasks(ctx context.Context, specs []tools.TaskSpec) []tools.TaskReport {
	reports := make([]tools.TaskReport, len(specs))
	var wg sync.WaitGroup
	for i, spec := range specs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reports[i] = r.RunTask(ctx, spec)
		}()
	}
	wg.Wait()
	return reports
}

func fallbackDescription(got string, spec tools.TaskSpec) string {
	if got != "" {
		return got
	}
	if spec.Description != "" {
		return spec.Description
	}
	return ""
}

// execute is the child goroutine. It never panics out: a panic becomes a
// failed report so one child cannot take down the parent.
func (r *Runner) execute(ctx context.Context, spec tools.TaskSpec, run *childRun) {
	defer func() {
		if recovered := recover(); recovered != nil {
			run.setError(fmt.Sprintf("child panicked: %v", recovered))
		}
		r.appendNotes(spec, run)
		run.complete()
	}()

	if strings.TrimSpace(spec.Task) == "" {
		run.setError("task text is empty")
		return
	}
	chain, role, source, err := r.resolveModel(spec)
	if err != nil {
		run.setError(err.Error())
		return
	}
	model := chain.Current()
	run.setModel(modelKey(model))

	parentCwd := strings.TrimSpace(spec.Cwd)
	if parentCwd == "" {
		parentCwd = r.Cwd
	}
	if parentCwd == "" {
		parentCwd, _ = os.Getwd()
	}
	if abs, err := filepath.Abs(parentCwd); err == nil {
		parentCwd = abs
	}
	childCwd := parentCwd
	root := parentCwd

	if r.isClosed() {
		run.setError("subagent runner closed before the child started")
		return
	}

	var wt *worktree
	// A read-only child cannot write, so a checkout would only show it the
	// committed HEAD instead of the parent's working tree.
	if !r.DisableWorktrees && !spec.ReadOnly {
		var reason string
		wt, reason = createWorktree(ctx, parentCwd)
		if wt != nil {
			if !r.worktrees.add(wt) {
				run.setError("subagent runner closed before the child started")
				return
			}
			run.setWorktree(wt.Path)
			childCwd, root = wt.Cwd, wt.Path
			if wt.Dirty {
				run.setNote("worktree: the child saw the committed HEAD only, not the uncommitted or untracked files in " + parentCwd)
			}
			defer r.worktrees.remove(wt)
		} else {
			run.setNote("worktree unavailable: " + reason)
		}
	} else if spec.ReadOnly {
		// Reads the parent's own tree, so its root is the repository top
		// level, as the worktree root was, not the subdirectory it starts in.
		if top, err := git(ctx, parentCwd, "rev-parse", "--show-toplevel"); err == nil && top != "" {
			root = top
		}
	}

	sess, err := r.newSession(session.Options{
		Root:     r.SessionRoot,
		Cwd:      childCwd,
		Provider: model.Provider,
		Model:    model.Model,
	})
	if err != nil {
		run.setError("create child session: " + err.Error())
		return
	}
	defer func() {
		if err := sess.Close(); err != nil {
			run.setNote("child transcript may be incomplete: " + err.Error())
		}
	}()
	run.setSession(sess.Path())

	registry, err := r.newRegistry()
	if err != nil {
		run.setError("create child tools: " + err.Error())
		return
	}
	// Children do not get a task runner of their own, so nested batches would
	// advertise a tool that cannot run. Deny it for every child; read-only
	// children additionally lose the mutating tools.
	registry.SetDeniedTools("task")
	registry.SetDeniedTools(r.DeniedTools...)
	if spec.ReadOnly {
		denyOutsideReadOnly(registry)
	}
	registry.SetAsker(r.Asker)
	// The child's file tools are confined to its own tree; bash is not, so a
	// command can still reach the parent tree by absolute path. The loop passes
	// an empty Root, so the registry supplies this default in Call.
	registry.SetRoot(root)

	if _, err := writePolicy(registry, policyRecord{
		Agent:       spec.Agent,
		Role:        role,
		Model:       modelKey(model),
		ModelSource: source,
		ReadOnly:    spec.ReadOnly,
		Worktree:    run.worktreePath(),
	}, sess.Artifacts()); err != nil {
		run.setNote("policy artifact not written: " + err.Error())
	}

	system := r.systemPrompt(registry, spec.ReadOnly, parentCwd)
	guard := &budgetGuard{
		budget: resolveSoftRequestBudget(spec.Agent, r.Config.Task.SoftRequestBudget),
		notice: r.Config.Task.SoftRequestBudgetNotice,
	}
	// The soft request budget, not maxToolRounds, bounds a child, as in omp.
	childCfg := *r.Config
	childCfg.MaxToolRounds = 0
	cutOff := false // the last response was cut at the output limit
	deps := loop.Deps{
		Config:      &childCfg,
		Model:       model,
		Session:     sess,
		Store:       r.Store,
		Tools:       registry,
		Models:      chain,
		Approver:    r.Approver,
		KeyFor:      r.KeyFor,
		KeyRejected: r.KeyRejected,
		Secrets:     r.Secrets,
		NewProvider: func(m config.ResolvedModel) (provider.Provider, error) {
			return r.provider(m, system, guard, run.beginRequest)
		},
		Out: func(ev agent.StreamEvent) {
			switch ev.Type {
			case "text":
				run.streamText(ev.Delta)
			case "done":
				cutOff = ev.StopReason == "length"
			}
			if r.OnEvent != nil {
				r.eventMu.Lock()
				r.OnEvent(spec.Index, ev)
				r.eventMu.Unlock()
			}
		},
	}
	childLoop, err := r.newLoop(deps)
	if err != nil {
		run.setError("create child loop: " + err.Error())
		return
	}
	guard.steer = childLoop.Steer
	err = r.runTurn(guard.startTurn(ctx), childLoop, spec.Task)
	if stopped, _ := guard.state(); err != nil && stopped && ctx.Err() == nil {
		// The budget stopped the turn: ask for the final report with no tools.
		childLoop.TakeSteers()
		for _, tool := range registry.Tools() {
			registry.SetDeniedTools(tool.Name)
		}
		err = r.runTurn(guard.startTurn(ctx), childLoop, budgetStopPrompt)
		if _, aborted := guard.state(); err != nil && aborted && ctx.Err() == nil {
			run.setCanceled(true)
			err = errors.New("aborted: request budget exhausted")
		}
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			run.setCanceled(true)
		}
		run.setError("child turn: " + err.Error())
		if contentBlocked(err) {
			run.setNote(contentBlockedNote)
		}
	} else if cutOff {
		run.setNote(cutOffNote)
	}
	if model := childLoop.Model(); model.Key != "" {
		run.setModel(model.Key)
	}
	if wt != nil && !spec.ReadOnly {
		// A budget stop leaves unfinished edits even when the forced report
		// then succeeds, so such a child's patch is only kept.
		stopped, _ := guard.state()
		r.keepChanges(wt, sess, run, err == nil && !stopped)
	}
	if full, cut := run.capText(maxReportBytes); cut {
		if rel, err := sess.Artifacts().Write("report.txt", full); err != nil {
			run.setNote(fmt.Sprintf("child report cut to %d bytes; the full text could not be saved: %v", maxReportBytes, err))
		} else {
			run.setNote(fmt.Sprintf("child report cut to %d bytes; the full text is saved as %s in the child session", maxReportBytes, rel))
		}
	}
	run.setArtifacts(listArtifacts(sess))
}

// keepChanges saves the edits a child made in its worktree as an artifact
// before the worktree is removed, and applies them to the parent tree when the
// child succeeded. A failed or canceled child's patch is only kept; when a
// patch does not apply, the note says so and the artifact is the only copy.
// When the patch cannot be read or saved, the worktree stays. Ignored files
// the child wrote are not in the patch; see keepIgnored.
func (r *Runner) keepChanges(wt *worktree, sess *session.Session, run *childRun, apply bool) {
	if !wt.hold() {
		run.setNote("child changes could not be saved: the worktree was removed first")
		return
	}
	defer wt.unhold()
	ctx, cancel := context.WithTimeout(context.Background(), saveTimeout)
	defer cancel()
	patch, err := wt.patch(ctx)
	if err != nil {
		keepTree(wt, run, "child changes could not be read from the worktree: "+err.Error())
		return
	}
	if patch == "" {
		keepIgnored(ctx, wt, run, apply)
		return
	}
	rel, err := sess.Artifacts().Write("changes.patch", patch)
	if err != nil {
		keepTree(wt, run, "child changes could not be saved: "+err.Error())
		return
	}
	// After the patch, which may remove a file the child only stopped tracking.
	defer keepIgnored(ctx, wt, run, apply)
	if !apply {
		run.setNote("child did not finish; its changes were not applied to " + wt.Repo + " and are saved as " + rel + " in the child session")
		return
	}
	file := filepath.Join(sess.Dir(), filepath.FromSlash(rel))
	r.applyMu.Lock()
	out, err := git(ctx, wt.Repo, "-c", "apply.ignoreWhitespace=no", "apply", "--whitespace=nowarn", file)
	r.applyMu.Unlock()
	if err != nil {
		run.setNote(fmt.Sprintf("child changes did not apply to %s (%v: %s); they are saved as %s in the child session", wt.Repo, err, out, rel))
		return
	}
	run.setNote("child changes applied to " + wt.Repo + "; patch saved as " + rel)
}

// keepTree leaves the worktree, the only copy of the child's work, and names it.
func keepTree(wt *worktree, run *childRun, problem string) {
	wt.keep()
	run.setWorktree("") // the result must not say it was removed
	run.setNote(problem + "; the worktree is kept at " + wt.Path)
}

// keepIgnored copies back the ignored files the child wrote and notes what
// happened to each. An unfinished child's files are only named.
func keepIgnored(ctx context.Context, wt *worktree, run *childRun, apply bool) {
	copied, skipped, err := wt.copyIgnored(ctx, apply)
	if err != nil {
		keepTree(wt, run, "ignored files could not be read from the worktree: "+err.Error())
		return
	}
	if len(copied) > 0 {
		run.setNote("ignored files, not part of the patch, copied to " + wt.Repo + ": " + nameList(copied))
	}
	if len(skipped) > 0 {
		reason := ""
		if !apply {
			reason = " because the child did not finish"
		}
		run.setNote("ignored files not copied" + reason + " and deleted with the worktree: " + nameList(skipped))
	}
}

const cutOffNote = "the reply was cut off at the output token limit; the report is incomplete"

// contentBlockedNote tells the parent how to recover from a provider content
// filter, which never says what triggered it.
const contentBlockedNote = "The provider's content filter blocked this child's reply; it does not say what triggered it. Re-run the work in a new task with a narrower scope, and tell the child to cite credential-shaped strings by file:line instead of quoting them."

// contentBlocked reports a provider content-filter stop or refusal.
func contentBlocked(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "content_filter") || strings.Contains(msg, "provider refused the request")
}

// appendNotes adds worktree and read-only decisions to the result text so the
// parent sees them even when the child produced no prose.
func (r *Runner) appendNotes(spec tools.TaskSpec, run *childRun) {
	if path := run.worktreePath(); path != "" {
		run.appendText("\n\n[worktree: " + path + "; removed after child finished]")
	}
	for _, note := range run.notesSnapshot() {
		run.appendText("\n\n[" + note + "]")
	}
	if spec.ReadOnly {
		run.appendText("\n\n[read-only child: write, edit, bash, and task disabled]")
	}
}

func (r *Runner) newSession(opts session.Options) (*session.Session, error) {
	if r.NewSession != nil {
		return r.NewSession(opts)
	}
	return session.Create(opts)
}

func (r *Runner) newRegistry() (*tools.Registry, error) {
	if r.NewRegistry != nil {
		return r.NewRegistry()
	}
	registry := tools.NewRegistry()
	registry.SetApprovalPolicy(r.ApprovalMode, r.Approvals)
	if err := tools.RegisterDefaults(registry); err != nil {
		return nil, err
	}
	if r.Config != nil {
		tools.ConfigureBash(registry, r.Config.Bash)
	}
	return registry, nil
}

func (r *Runner) newLoop(deps loop.Deps) (*loop.Loop, error) {
	if r.NewLoop != nil {
		return r.NewLoop(deps)
	}
	return loop.NewLoop(deps)
}

func (r *Runner) runTurn(ctx context.Context, l *loop.Loop, prompt string) error {
	if r.RunTurn != nil {
		return r.RunTurn(ctx, l, prompt)
	}
	return l.Turn(ctx, prompt)
}

func (r *Runner) provider(model config.ResolvedModel, system string, guard *budgetGuard, onRequest func()) (provider.Provider, error) {
	var inner provider.Provider
	var err error
	if r.NewProvider != nil {
		inner, err = r.NewProvider(model)
	} else {
		inner, err = provider.New(model)
	}
	if err != nil {
		return nil, err
	}
	return systemProvider{inner: inner, system: system, guard: guard, onRequest: onRequest, secrets: r.Secrets}, nil
}

// systemProvider replaces the request system prompt with the subagent prompt
// plus the child's actual tool list. loop.Deps has no system-prompt field, so
// wrapping the transport is the seam that keeps the loop untouched. It also
// counts requests for the soft request budget.
type systemProvider struct {
	inner  provider.Provider
	system string
	guard  *budgetGuard
	// onRequest runs as each request starts, including loop retries.
	onRequest func()
	// secrets keeps the system prompt, which this wrapper sets after the
	// loop's own wrapper has run, behind placeholders.
	secrets *secrets.Obfuscator
}

func (p systemProvider) Stream(ctx context.Context, req provider.Request) error {
	req.System = p.secrets.Obfuscate(p.system)
	p.onRequest()
	err := p.inner.Stream(ctx, req)
	if p.guard != nil && p.guard.budget > 0 {
		p.guard.after()
	}
	return err
}

// systemPrompt loads the static Markdown subagent prompt and appends the
// supported tool list for this child and the parent's rules. As in omp, a
// child gets the rules but not AGENTS.md.
func (r *Runner) systemPrompt(reg *tools.Registry, readOnly bool, parentCwd string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(subagentSystemPrompt))
	b.WriteString("\n\n# Available tools\n")
	registered := reg.Tools()
	if len(registered) == 0 {
		b.WriteString("(none)\n")
	}
	for _, tool := range registered {
		description := strings.TrimSpace(tool.Description)
		if cut := strings.IndexByte(description, '\n'); cut >= 0 {
			description = strings.TrimSpace(description[:cut])
		}
		fmt.Fprintf(&b, "- `%s`: %s\n", tool.Name, description)
	}
	if readOnly {
		b.WriteString("\nYou are read-only: you cannot write files, edit files, or run shell commands. Report what you found and what the parent should change.\n")
	}
	return prompts.Render(b.String(), prompts.Context{Rules: prompts.Discover(parentCwd).Rules})
}

// listArtifacts lists session-relative artifact paths after a child run.
func listArtifacts(sess *session.Session) []string {
	dir := filepath.Join(sess.Dir(), "artifacts")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		paths = append(paths, filepath.ToSlash(filepath.Join("artifacts", entry.Name())))
	}
	sort.Strings(paths)
	return paths
}
