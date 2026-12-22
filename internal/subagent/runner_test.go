package subagent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/provider"
	"omp-lite/internal/secrets"
	"omp-lite/internal/tools"
)

type providerFunc func(context.Context, provider.Request) error

func (f providerFunc) Stream(ctx context.Context, req provider.Request) error {
	return f(ctx, req)
}

// testConfig writes an isolated models.yml/config.yml pair and loads it. No
// network or live ~/.omp data is touched.
func testConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	modelsPath := filepath.Join(dir, "models.yml")
	settingsPath := filepath.Join(dir, "config.yml")
	models := `providers:
  fake:
    baseUrl: http://127.0.0.1:9/v1
    api: openai-completions
    auth: none
    models:
      - id: small
      - id: big
`
	settings := `modelRoles:
  default: fake/small
  task: fake/small
task:
  agentModelOverrides:
    bigchild: fake/big
`
	if err := os.WriteFile(modelsPath, []byte(models), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadWithEnv(map[string]string{}, modelsPath, settingsPath)
	if err != nil {
		t.Fatalf("load test config: %v", err)
	}
	return cfg
}

func newTestRunner(t *testing.T, cfg *config.Config, build func(config.ResolvedModel) (provider.Provider, error)) *Runner {
	t.Helper()
	t.Setenv("HOME", t.TempDir()) // keep the user's ~/.omp rules out of child prompts
	return &Runner{
		Config:           cfg,
		Cwd:              t.TempDir(),
		SessionRoot:      t.TempDir(),
		Timeout:          10 * time.Second,
		CancelGrace:      500 * time.Millisecond,
		DisableWorktrees: true,
		NewProvider:      build,
	}
}

func textStream(text string) providerFunc {
	return func(_ context.Context, req provider.Request) error {
		if err := req.Stream(agent.StreamEvent{Type: "text", Delta: text}); err != nil {
			return err
		}
		return nil
	}
}

// TestChildrenRunConcurrently proves two children overlap: each provider call
// blocks until both have started, which is impossible under serial execution.
func TestChildrenRunConcurrently(t *testing.T) {
	cfg := testConfig(t)
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	var progressMu sync.Mutex
	progress := map[int]bool{}
	runner := newTestRunner(t, cfg, func(config.ResolvedModel) (provider.Provider, error) {
		return providerFunc(func(ctx context.Context, req provider.Request) error {
			arrived <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			return req.Stream(agent.StreamEvent{Type: "text", Delta: "child text"})
		}), nil
	})
	runner.OnEvent = func(index int, ev agent.StreamEvent) {
		if ev.Type != "text" {
			return
		}
		progressMu.Lock()
		progress[index] = true
		progressMu.Unlock()
	}

	type outcome struct{ reports []tools.TaskReport }
	done := make(chan outcome, 1)
	go func() {
		done <- outcome{reports: runner.RunTasks(context.Background(), []tools.TaskSpec{
			{Task: "first child", Description: "first", Index: 0},
			{Task: "second child", Description: "second", Index: 1},
		})}
	}()

	for i := range 2 {
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d child provider(s) started; children did not overlap", i)
		}
	}
	close(release)

	select {
	case got := <-done:
		if len(got.reports) != 2 {
			t.Fatalf("got %d reports, want 2", len(got.reports))
		}
		for i, report := range got.reports {
			if report.Error != "" {
				t.Fatalf("report %d error: %s", i, report.Error)
			}
			if !strings.Contains(report.Text, "child text") {
				t.Errorf("report %d text = %q", i, report.Text)
			}
			if report.Session == "" {
				t.Errorf("report %d has no session path", i)
			}
		}
		if got.reports[0].Session == got.reports[1].Session {
			t.Error("children share one session transcript")
		}
		for i, report := range got.reports {
			if !strings.HasPrefix(report.Session, runner.SessionRoot+string(filepath.Separator)) {
				t.Errorf("report %d session %q is outside the session root %q", i, report.Session, runner.SessionRoot)
			}
		}
		progressMu.Lock()
		defer progressMu.Unlock()
		for _, index := range []int{0, 1} {
			if !progress[index] {
				t.Errorf("parent did not receive progress for child %d: %v", index, progress)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("batch did not finish")
	}
}

// TestChildSystemPromptIsStaticWithToolList verifies the child system prompt
// comes from the embedded Markdown plus the child's actual tools, and records
// the read-only variant.
func TestChildSystemPromptIsStaticWithToolList(t *testing.T) {
	cfg := testConfig(t)
	var mu sync.Mutex
	systems := map[bool]string{}
	runner := newTestRunner(t, cfg, func(config.ResolvedModel) (provider.Provider, error) {
		return providerFunc(func(_ context.Context, req provider.Request) error {
			mu.Lock()
			systems[strings.Contains(req.System, "read-only")] = req.System
			mu.Unlock()
			return req.Stream(agent.StreamEvent{Type: "text", Delta: "ok"})
		}), nil
	})
	for _, readOnly := range []bool{false, true} {
		report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "inspect", ReadOnly: readOnly})
		if report.Error != "" {
			t.Fatalf("readOnly=%v: %s", readOnly, report.Error)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	writable, ok := systems[false]
	if !ok {
		t.Fatal("writable child system prompt not captured")
	}
	if !strings.Contains(writable, "You are a subagent of omp-lite") {
		t.Errorf("writable system prompt is not the static subagent Markdown:\n%s", writable)
	}
	if !strings.Contains(writable, "- `read`:") || !strings.Contains(writable, "- `write`:") {
		t.Errorf("writable system prompt lacks the tool list:\n%s", writable)
	}
	if strings.Contains(writable, "- `task`:") {
		t.Errorf("child system prompt advertises the nested task tool:\n%s", writable)
	}
	readOnlyPrompt, ok := systems[true]
	if !ok {
		t.Fatal("read-only child system prompt not captured")
	}
	if !strings.Contains(readOnlyPrompt, "You are read-only") || strings.Contains(readOnlyPrompt, "- `write`:") {
		t.Errorf("read-only system prompt is wrong:\n%s", readOnlyPrompt)
	}
}

// TestChildSystemPromptCarriesRules verifies children get the parent's rules,
// as omp forwards them: an always-apply rule in full, others as a list entry.
// AGENTS.md stays out, as in omp.
func TestChildSystemPromptCarriesRules(t *testing.T) {
	cfg := testConfig(t)
	var mu sync.Mutex
	var system string
	runner := newTestRunner(t, cfg, func(config.ResolvedModel) (provider.Provider, error) {
		return providerFunc(func(_ context.Context, req provider.Request) error {
			mu.Lock()
			system = req.System
			mu.Unlock()
			return req.Stream(agent.StreamEvent{Type: "text", Delta: "ok"})
		}), nil
	})
	home := t.TempDir()
	t.Setenv("HOME", home)
	agentDir := filepath.Join(home, ".omp", "agent")
	files := map[string]string{
		"AGENTS.md":            "Global agents text.",
		"rules/searching.md":   "---\nalwaysApply: true\n---\nNever run find on the root.",
		"rules/test-memory.md": "---\ndescription: Read before running tests.\n---\nCap test memory.",
	}
	for name, text := range files {
		path := filepath.Join(agentDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "inspect"}); report.Error != "" {
		t.Fatal(report.Error)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(system, "Never run find on the root.") {
		t.Errorf("always-apply rule missing:\n%s", system)
	}
	if !strings.Contains(system, "test-memory: Read before running tests.") || strings.Contains(system, "Cap test memory.") {
		t.Errorf("listed rule wrong:\n%s", system)
	}
	if strings.Contains(system, "Global agents text.") {
		t.Errorf("child received AGENTS.md:\n%s", system)
	}
}

func TestModelOverrideReachesChildChain(t *testing.T) {
	cfg := testConfig(t)
	var seen sync.Map
	runner := newTestRunner(t, cfg, func(model config.ResolvedModel) (provider.Provider, error) {
		seen.Store(model.Key, true)
		return textStream("ok"), nil
	})
	report := runner.RunTask(context.Background(), tools.TaskSpec{
		Task:  "use the big model",
		Model: "fake/big",
	})
	if report.Error != "" {
		t.Fatalf("child failed: %s", report.Error)
	}
	if !strings.Contains(report.Model, "fake/big") {
		t.Errorf("report model = %q, want fake/big", report.Model)
	}
	if _, ok := seen.Load(report.Model); !ok {
		t.Errorf("child provider was not built for the override model %q", report.Model)
	}
	if _, ok := seen.Load("fake/small"); ok {
		t.Error("child provider was also built for the role model fake/small")
	}
}

// TestReadOnlyChildCannotWrite proves the read-only policy in both directions:
// mutating tools are absent from the child's tool list, and a model that names
// one anyway gets an explicit disabled result with no file written.
func TestReadOnlyChildCannotWrite(t *testing.T) {
	cfg := testConfig(t)
	var round atomic.Int32
	var denial strings.Builder
	runner := newTestRunner(t, cfg, func(config.ResolvedModel) (provider.Provider, error) {
		return providerFunc(func(ctx context.Context, req provider.Request) error {
			switch round.Add(1) {
			case 1:
				names := map[string]bool{}
				for _, tool := range req.Tools {
					names[tool.Name] = true
				}
				for _, banned := range []string{"write", "edit", "bash", "task"} {
					if names[banned] {
						t.Errorf("read-only child exposes %q", banned)
					}
				}
				if !names["read"] || !names["glob"] || !names["grep"] || !names["fetch"] || !names["todo"] || !names["ask"] {
					t.Errorf("read-only child is missing a read tool: %v", names)
				}
				return req.Stream(agent.StreamEvent{
					Type:     "tool_call",
					ToolCall: &agent.ToolCall{ID: "call-1", Name: "write", Arguments: `{"path":"escape.txt","content":"pwn"}`},
				})
			default:
				for _, message := range req.Messages {
					for _, part := range message.Content {
						if part.ToolResult != nil && strings.Contains(part.ToolResult.Content, "disabled") {
							denial.WriteString(part.ToolResult.Content)
						}
					}
				}
				return req.Stream(agent.StreamEvent{Type: "text", Delta: "finished"})
			}
		}), nil
	})
	report := runner.RunTask(context.Background(), tools.TaskSpec{
		Task:     "inspect the tree",
		ReadOnly: true,
	})
	if report.Error != "" {
		t.Fatalf("child failed: %s", report.Error)
	}
	if denial.Len() == 0 {
		t.Error("model-requested write was not refused with a disabled-tool result")
	}
	if _, err := os.Stat(filepath.Join(runner.Cwd, "escape.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("read-only child wrote escape.txt: %v", err)
	}
	if !strings.Contains(report.Text, "read-only child") {
		t.Errorf("result text does not record the read-only policy: %q", report.Text)
	}
	policyPath := ""
	for _, artifact := range report.Artifacts {
		if strings.HasSuffix(artifact, "policy.json") {
			policyPath = artifact
		}
	}
	if policyPath == "" {
		t.Fatalf("policy artifact missing from %v", report.Artifacts)
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(report.Session), filepath.FromSlash(policyPath)))
	if err != nil {
		t.Fatal(err)
	}
	var policy policyRecord
	if err := json.Unmarshal(data, &policy); err != nil {
		t.Fatal(err)
	}
	if !policy.ReadOnly {
		t.Errorf("policy artifact does not record readOnly: %s", data)
	}
	for _, banned := range []string{"write", "edit", "bash"} {
		for _, name := range policy.Tools {
			if name == banned {
				t.Errorf("policy artifact lists denied tool %q", banned)
			}
		}
	}
}

// TestParentCancelStopsChild proves cancellation returns within a bound and
// leaves no child goroutine behind.
func TestParentCancelStopsChild(t *testing.T) {
	cfg := testConfig(t)
	started := make(chan struct{})
	runner := newTestRunner(t, cfg, func(config.ResolvedModel) (provider.Provider, error) {
		return providerFunc(func(ctx context.Context, _ provider.Request) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}), nil
	})
	runner.Timeout = 30 * time.Second
	runner.CancelGrace = 150 * time.Millisecond

	baseline := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan tools.TaskReport, 1)
	begin := time.Now()
	go func() {
		done <- runner.RunTask(ctx, tools.TaskSpec{Task: "long child"})
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("child provider never started")
	}
	cancel()

	var report tools.TaskReport
	select {
	case report = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("RunTask did not return within the cancellation bound")
	}
	if elapsed := time.Since(begin); elapsed > 2*time.Second {
		t.Errorf("cancellation took %s, want under 2s", elapsed)
	}
	if !report.Canceled {
		t.Errorf("report.Canceled = false, error = %q", report.Error)
	}
	if !strings.Contains(report.Error, "cancel") {
		t.Errorf("report error = %q, want a cancellation note", report.Error)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		current := runtime.NumGoroutine()
		if current <= baseline+1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutines grew from %d to %d after cancellation", baseline, current)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if active := runner.Active(); len(active) != 0 {
		t.Errorf("active children after cancellation: %v", active)
	}
}

// TestCompletedChildrenRemainAddressable covers lifecycle retention: the
// report is still available by transcript path after the child finished.
func TestCompletedChildrenRemainAddressable(t *testing.T) {
	cfg := testConfig(t)
	runner := newTestRunner(t, cfg, func(config.ResolvedModel) (provider.Provider, error) {
		return textStream("remember me"), nil
	})
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "finish"})
	if report.Error != "" {
		t.Fatal(report.Error)
	}
	found, ok := runner.Lookup(report.Session)
	if !ok {
		t.Fatalf("completed child %s is not addressable", report.Session)
	}
	if !strings.Contains(found.Text, "remember me") {
		t.Errorf("lookup text = %q", found.Text)
	}
	if got := len(runner.Results()); got != 1 {
		t.Errorf("Results() = %d entries, want 1", got)
	}
	if err := runner.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestChildDeadlineFollowsTimeout proves a zero Timeout leaves the child
// without a deadline, as omp's task.maxRuntimeMs: 0 does, and a set Timeout
// bounds it.
func TestChildDeadlineFollowsTimeout(t *testing.T) {
	cfg := testConfig(t)
	for _, timeout := range []time.Duration{0, time.Minute} {
		var hasDeadline bool
		runner := newTestRunner(t, cfg, func(config.ResolvedModel) (provider.Provider, error) {
			return providerFunc(func(ctx context.Context, req provider.Request) error {
				_, hasDeadline = ctx.Deadline()
				return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
			}), nil
		})
		runner.Timeout = timeout
		report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "check deadline"})
		if report.Error != "" {
			t.Fatalf("timeout %s: child failed: %s", timeout, report.Error)
		}
		if hasDeadline != (timeout > 0) {
			t.Errorf("timeout %s: child deadline = %v", timeout, hasDeadline)
		}
	}
}

// TestContentFilterNote: a child stopped by the provider's content filter
// tells the parent how to re-run the work.
func TestContentFilterNote(t *testing.T) {
	cfg := testConfig(t)
	runner := newTestRunner(t, cfg, func(config.ResolvedModel) (provider.Provider, error) {
		return providerFunc(func(context.Context, provider.Request) error {
			return &provider.Error{StatusCode: 200, Kind: "validation", Message: "provider stopped the response with content_filter"}
		}), nil
	})
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "review"})
	if !strings.Contains(report.Error, "content_filter") {
		t.Fatalf("report error = %q", report.Error)
	}
	if !strings.Contains(report.Text, contentBlockedNote) {
		t.Fatalf("report text %q lacks the content-filter note", report.Text)
	}
}

func TestRunnerChildRequestObfuscated(t *testing.T) {
	const key = "AKIAIOSFODNN7EXAMPLE"
	obf, _, warnings := secrets.Load(secrets.Options{Mode: "on", AgentDir: t.TempDir(), LiteDir: t.TempDir(), Cwd: t.TempDir()})
	if len(warnings) != 0 {
		t.Fatalf("secrets warnings: %v", warnings)
	}
	var mu sync.Mutex
	var seen, systems []string
	runner := newTestRunner(t, testConfig(t), func(config.ResolvedModel) (provider.Provider, error) {
		return providerFunc(func(_ context.Context, req provider.Request) error {
			var b strings.Builder
			for _, m := range req.Messages {
				for _, part := range m.Content {
					b.WriteString(part.Text)
				}
			}
			mu.Lock()
			seen = append(seen, b.String())
			systems = append(systems, req.System)
			mu.Unlock()
			return req.Stream(agent.StreamEvent{Type: "text", Delta: "ok"})
		}), nil
	})
	runner.Secrets = obf
	runner.NewRegistry = func() (*tools.Registry, error) {
		reg := tools.NewRegistry()
		return reg, reg.Register(describedTool{description: "Deploys with " + key})
	}
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "inspect " + key, Description: "scan"})
	if report.Error != "" {
		t.Fatalf("report error: %s", report.Error)
	}
	if len(seen) != 1 || strings.Contains(seen[0], key) || !strings.Contains(seen[0], "$$") {
		t.Fatalf("child request = %q, want a placeholder and no key", seen)
	}
	if len(systems) != 1 || !strings.Contains(systems[0], "# Available tools") || strings.Contains(systems[0], key) || !strings.Contains(systems[0], "$$") {
		t.Fatalf("child system prompt = %q, want the tool list with a placeholder and no key", systems)
	}
}

// describedTool is a registered tool whose one-line description reaches the
// child's system prompt.
type describedTool struct{ description string }

func (d describedTool) Tool() agent.Tool {
	return agent.Tool{Name: "deploy", Description: d.description, Schema: `{"type":"object"}`}
}

func (describedTool) Execute(context.Context, json.RawMessage, *tools.Context) (agent.ToolResult, error) {
	return agent.ToolResult{}, nil
}

// Close bounds its whole wait by CancelGrace, however many children ignore the
// cancellation.
func TestCloseReturnsAfterTheGraceWithSeveralStuckChildren(t *testing.T) {
	r := &Runner{CancelGrace: 100 * time.Millisecond}
	r.init()
	children := []*childRun{newChildRun("a", nil), newChildRun("b", nil), newChildRun("c", nil)}
	for _, c := range children {
		r.children.add(c)
	}
	t.Cleanup(func() {
		for _, c := range children {
			close(c.done)
		}
	})
	closed := make(chan struct{})
	var closeErr error
	go func() {
		closeErr = r.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not return within the grace bound")
	}
	if closeErr == nil || !strings.Contains(closeErr.Error(), "3 child(ren) still running") {
		t.Errorf("Close error = %v, want the three stuck children named", closeErr)
	}
}

// A tool the policy has never heard of is denied to a read-only child.
func TestReadOnlyChildDeniesEveryToolOutsideTheAllowList(t *testing.T) {
	runner := newTestRunner(t, testConfig(t), func(config.ResolvedModel) (provider.Provider, error) {
		return providerFunc(func(_ context.Context, req provider.Request) error {
			return req.Stream(agent.StreamEvent{Type: "text", Delta: "ok"})
		}), nil
	})
	var reg *tools.Registry
	runner.NewRegistry = func() (*tools.Registry, error) {
		reg = tools.NewRegistry()
		if err := reg.Register(describedTool{description: "Deploys"}); err != nil {
			return nil, err
		}
		return reg, tools.RegisterDefaults(reg)
	}
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "inspect", ReadOnly: true})
	if report.Error != "" {
		t.Fatalf("report error: %s", report.Error)
	}
	if !reg.ToolDenied("deploy") {
		t.Fatal("a tool outside ReadOnlyTools reached a read-only child")
	}
	for _, name := range ReadOnlyTools {
		if reg.ToolDenied(name) {
			t.Errorf("read-only child lost %q", name)
		}
	}
}

// A child that outlives its cancellation grace still holds its MaxParallel slot.
func TestCanceledChildStillRunningKeepsItsSlot(t *testing.T) {
	release := make(chan struct{})
	var started atomic.Int32
	runner := newTestRunner(t, testConfig(t), func(config.ResolvedModel) (provider.Provider, error) {
		return providerFunc(func(context.Context, provider.Request) error {
			started.Add(1)
			<-release // ignores cancellation
			return nil
		}), nil
	})
	t.Cleanup(func() { close(release) })
	runner.MaxParallel = 1
	runner.Timeout = 50 * time.Millisecond
	runner.CancelGrace = 50 * time.Millisecond

	first := runner.RunTask(context.Background(), tools.TaskSpec{Task: "stuck"})
	if !first.Canceled {
		t.Fatalf("first child not canceled: %+v", first)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	second := runner.RunTask(ctx, tools.TaskSpec{Task: "next"})
	if !strings.Contains(second.Error, "before start") || started.Load() != 1 {
		t.Fatalf("second child ran beside the still-running first: started=%d error=%q", started.Load(), second.Error)
	}
}

// A worktree registered after Close swept the set is removed at once.
func TestWorktreeAddedAfterCloseIsRemoved(t *testing.T) {
	set := newWorktreeSet()
	set.closeAll()
	temp := t.TempDir()
	w := &worktree{Repo: t.TempDir(), Path: filepath.Join(temp, "tree"), Temp: temp}
	set.add(w)
	if _, err := os.Stat(temp); !os.IsNotExist(err) {
		t.Fatalf("worktree temp directory survives a late add: %v", err)
	}
}

// OnEvent callbacks of concurrent children never overlap.
func TestOnEventIsNeverCalledConcurrently(t *testing.T) {
	runner := newTestRunner(t, testConfig(t), func(config.ResolvedModel) (provider.Provider, error) {
		return providerFunc(func(_ context.Context, req provider.Request) error {
			for range 20 {
				if err := req.Stream(agent.StreamEvent{Type: "text", Delta: "x"}); err != nil {
					return err
				}
			}
			return nil
		}), nil
	})
	var inside, overlaps atomic.Int32
	runner.OnEvent = func(int, agent.StreamEvent) {
		if inside.Add(1) > 1 {
			overlaps.Add(1)
		}
		time.Sleep(200 * time.Microsecond)
		inside.Add(-1)
	}
	runner.RunTasks(context.Background(), []tools.TaskSpec{
		{Task: "a", Index: 0}, {Task: "b", Index: 1}, {Task: "c", Index: 2}, {Task: "d", Index: 3},
	})
	if n := overlaps.Load(); n != 0 {
		t.Fatalf("%d OnEvent calls overlapped another", n)
	}
}

// The report is the child's final reply: neither the text of a retried
// attempt that failed mid-stream nor text written before a tool call stays.
func TestCutOffChildReportSaysSo(t *testing.T) {
	runner := newTestRunner(t, testConfig(t), func(config.ResolvedModel) (provider.Provider, error) {
		return providerFunc(func(_ context.Context, req provider.Request) error {
			if err := req.Stream(agent.StreamEvent{Type: "text", Delta: "half a rep"}); err != nil {
				return err
			}
			return req.Stream(agent.StreamEvent{Type: "done", StopReason: "length"})
		}), nil
	})
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "review"})
	if !strings.Contains(report.Text, cutOffNote) {
		t.Fatalf("report text %q lacks the cut-off note", report.Text)
	}
}

func TestChildReportHoldsOnlyTheFinalReply(t *testing.T) {
	var requests atomic.Int32
	runner := newTestRunner(t, testConfig(t), func(config.ResolvedModel) (provider.Provider, error) {
		return providerFunc(func(_ context.Context, req provider.Request) error {
			switch requests.Add(1) {
			case 1:
				if err := req.Stream(agent.StreamEvent{Type: "text", Delta: "let me look"}); err != nil {
					return err
				}
				return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{
					ID: "r1", Name: "read", Arguments: `{"path":"missing"}`,
				}})
			case 2:
				if err := req.Stream(agent.StreamEvent{Type: "text", Delta: "trunc"}); err != nil {
					return err
				}
				return &provider.Error{Message: "overloaded", Retryable: true, Kind: "stream"}
			default:
				return req.Stream(agent.StreamEvent{Type: "text", Delta: "final answer"})
			}
		}), nil
	})
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "look and answer"})
	if report.Error != "" {
		t.Fatalf("child failed: %s", report.Error)
	}
	if requests.Load() != 3 {
		t.Fatalf("got %d requests, want 3 (tool call, failed attempt, retry)", requests.Load())
	}
	if !strings.HasPrefix(report.Text, "final answer") || strings.Contains(report.Text, "trunc") || strings.Contains(report.Text, "let me look") {
		t.Errorf("report is not the final reply alone: %q", report.Text)
	}
}

// Old finished children keep their place and status but give up their report
// text, so the table does not hold every report of a long session.
func TestChildTableReleasesOldFinishedReports(t *testing.T) {
	table := newChildTable()
	total := keepFinishedReports + 3
	for i := range total {
		run := newChildRun("child", nil)
		run.appendText("report text")
		run.setSession("session-" + strconv.Itoa(i))
		run.complete()
		run.takeReport()
		table.add(run)
	}
	running := newChildRun("running", nil)
	running.appendText("partial")
	table.add(running)
	all := table.all()
	if len(all) != total+1 {
		t.Fatalf("table holds %d children, want %d: positions must stay stable", len(all), total+1)
	}
	for i, run := range all[:total] {
		report := run.snapshot()
		wantText := i >= total-keepFinishedReports
		if (report.Text != "") != wantText {
			t.Errorf("child %d keeps text %q, want kept=%v", i, report.Text, wantText)
		}
		if report.Session != "session-"+strconv.Itoa(i) {
			t.Errorf("child %d lost its session path: %q", i, report.Session)
		}
	}
	if got := running.snapshot().Text; got != "partial" {
		t.Errorf("running child lost its text: %q", got)
	}
}

// A finished child whose report RunTask has not taken yet keeps its text, even
// when newer children push it past the retention limit.
func TestChildTableKeepsAFinishedReportUntilItIsDelivered(t *testing.T) {
	table := newChildTable()
	first := newChildRun("first", nil)
	first.appendText("report text")
	first.complete()
	table.add(first)
	for range keepFinishedReports + 2 {
		run := newChildRun("child", nil)
		run.complete()
		table.add(run)
	}
	if got := first.takeReport().Text; got != "report text" {
		t.Fatalf("report taken after later children were added = %q, want its text", got)
	}
	table.add(newChildRun("next", nil))
	if got := first.snapshot().Text; got != "" {
		t.Errorf("delivered report beyond the limit keeps text %q, want it released", got)
	}
}

// A child report over maxReportBytes keeps its head and tail and the full
// text is saved as a session artifact.
func TestChildReportIsCappedAndSpilledToAnArtifact(t *testing.T) {
	big := "HEAD" + strings.Repeat("é", maxReportBytes) + "TAIL"
	runner := newTestRunner(t, testConfig(t), func(config.ResolvedModel) (provider.Provider, error) {
		return textStream(big), nil
	})
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "talk a lot"})
	if report.Error != "" {
		t.Fatalf("child failed: %s", report.Error)
	}
	if len(report.Text) > maxReportBytes+1024 {
		t.Errorf("report text is %d bytes, want about %d", len(report.Text), maxReportBytes)
	}
	if !strings.HasPrefix(report.Text, "HEAD") || !strings.Contains(report.Text, "TAIL") || !strings.Contains(report.Text, "bytes omitted") {
		t.Errorf("report does not keep head and tail with a marker")
	}
	if !utf8.ValidString(report.Text) {
		t.Errorf("report text is cut inside a character")
	}
	path := ""
	for _, artifact := range report.Artifacts {
		if strings.HasSuffix(artifact, "report.txt") {
			path = artifact
		}
	}
	if path == "" {
		t.Fatalf("full report artifact missing from %v", report.Artifacts)
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(report.Session), filepath.FromSlash(path)))
	if err != nil || string(data) != big {
		t.Errorf("artifact does not hold the full report: %v (%d bytes, want %d)", err, len(data), len(big))
	}
}
