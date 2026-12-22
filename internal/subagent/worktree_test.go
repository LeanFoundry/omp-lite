package subagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/loop"
	"omp-lite/internal/provider"
	"omp-lite/internal/session"
	"omp-lite/internal/tools"
)

type allowApprover struct{}

func (allowApprover) Prompt(context.Context, tools.ApprovalRequest) (tools.ApprovalDecision, error) {
	return tools.Allow, nil
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func initRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "test@example.invalid")
	runGit(t, dir, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-q", "-m", "init")
	return dir
}

// worktreePaths lists the git worktrees of repo besides the main tree.
func worktreePaths(t *testing.T, repo string) []string {
	t.Helper()
	out := runGit(t, repo, "worktree", "list", "--porcelain")
	var paths []string
	for _, line := range strings.Split(out, "\n") {
		path, ok := strings.CutPrefix(line, "worktree ")
		if !ok {
			continue
		}
		if filepath.Clean(path) != filepath.Clean(repo) {
			paths = append(paths, path)
		}
	}
	return paths
}

// TestWorktreeFallbackRecordsReason covers the non-git case: the child runs in
// place and the result text says why isolation was unavailable.
func TestWorktreeFallbackRecordsReason(t *testing.T) {
	cfg := testConfig(t)
	cwd := t.TempDir()
	runner := &Runner{
		Config:      cfg,
		Cwd:         cwd,
		SessionRoot: t.TempDir(),
		Timeout:     10 * time.Second,
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) {
			return textStream("in place"), nil
		},
	}
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "look around"})
	if report.Error != "" {
		t.Fatalf("child failed: %s", report.Error)
	}
	if !strings.Contains(report.Text, "worktree unavailable") {
		t.Errorf("result text does not record the fallback: %q", report.Text)
	}
	if !strings.Contains(report.Text, "not a git work tree") {
		t.Errorf("result text does not record the reason: %q", report.Text)
	}
}

// TestWorktreeCleanupOnChildFailure proves a failed child removes only its own
// worktree and leaves the parent tree and user files intact.
func TestWorktreeCleanupOnChildFailure(t *testing.T) {
	cfg := testConfig(t)
	repo := initRepo(t)
	runner := &Runner{
		Config:      cfg,
		Cwd:         repo,
		SessionRoot: t.TempDir(),
		Timeout:     10 * time.Second,
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) {
			return providerFunc(func(context.Context, provider.Request) error {
				return errors.New("provider exploded")
			}), nil
		},
	}
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "fail in isolation"})
	if report.Error == "" {
		t.Fatal("child did not report a failure")
	}
	start := strings.Index(report.Text, "[worktree: ")
	if start < 0 {
		t.Fatalf("failed child result does not name its worktree: %q", report.Text)
	}
	rest := report.Text[start+len("[worktree: "):]
	end := strings.Index(rest, ";")
	if end < 0 {
		t.Fatalf("malformed worktree note: %q", report.Text)
	}
	tree := rest[:end]
	if _, err := os.Stat(tree); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("failed child worktree still exists: %v", err)
	}
	if paths := worktreePaths(t, repo); len(paths) != 0 {
		t.Errorf("worktree metadata left behind after failure: %v", paths)
	}
	if data, err := os.ReadFile(filepath.Join(repo, "base.txt")); err != nil || string(data) != "base\n" {
		t.Errorf("parent worktree changed after failure: %v %q", err, data)
	}
}

func TestWorktreeIsolationAndCleanup(t *testing.T) {
	cfg := testConfig(t)
	repo := initRepo(t)
	secondRound := make(chan struct{})
	release := make(chan struct{})
	var round atomic.Int32
	runner := &Runner{
		Config:      cfg,
		Cwd:         repo,
		SessionRoot: t.TempDir(),
		Timeout:     10 * time.Second,
		Approver:    allowApprover{},
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) {
			return providerFunc(func(ctx context.Context, req provider.Request) error {
				switch round.Add(1) {
				case 1:
					return req.Stream(agent.StreamEvent{
						Type:     "tool_call",
						ToolCall: &agent.ToolCall{ID: "w1", Name: "write", Arguments: `{"path":"child.txt","content":"child data\n"}`},
					})
				default:
					close(secondRound)
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
					return req.Stream(agent.StreamEvent{Type: "text", Delta: "wrote child.txt"})
				}
			}), nil
		},
	}

	done := make(chan tools.TaskReport, 1)
	go func() { done <- runner.RunTask(context.Background(), tools.TaskSpec{Task: "edit in isolation"}) }()

	select {
	case <-secondRound:
	case <-time.After(10 * time.Second):
		t.Fatal("child never reached its second provider round")
	}
	paths := worktreePaths(t, repo)
	if len(paths) != 1 {
		t.Fatalf("git worktrees during child = %v, want exactly one", paths)
	}
	childTree := paths[0]
	if data, err := os.ReadFile(filepath.Join(childTree, "child.txt")); err != nil || string(data) != "child data\n" {
		t.Errorf("child edit is not inside its worktree: %v %q", err, data)
	}
	if _, err := os.Stat(filepath.Join(repo, "child.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("child edit leaked into the parent worktree: %v", err)
	}
	close(release)

	var report tools.TaskReport
	select {
	case report = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("child did not finish")
	}
	if report.Error != "" {
		t.Fatalf("child failed: %s", report.Error)
	}
	if !strings.Contains(report.Text, "worktree: "+childTree) {
		t.Errorf("result text does not carry the worktree path %q: %q", childTree, report.Text)
	}
	if _, err := os.Stat(childTree); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("worktree still exists after the child: %v", err)
	}
	if paths := worktreePaths(t, repo); len(paths) != 0 {
		t.Errorf("worktree metadata left behind: %v", paths)
	}
	if data, err := os.ReadFile(filepath.Join(repo, "base.txt")); err != nil || string(data) != "base\n" {
		t.Errorf("parent worktree changed: %v %q", err, data)
	}
	if _, err := os.Stat(filepath.Join(repo, ".git")); err != nil {
		t.Errorf("parent .git is gone: %v", err)
	}
}

// writeChildRunner returns a Runner in repo whose child writes child.txt and
// then answers.
func writeChildRunner(t *testing.T, repo string) *Runner {
	t.Helper()
	var round atomic.Int32
	return &Runner{
		Config:      testConfig(t),
		Cwd:         repo,
		SessionRoot: t.TempDir(),
		Timeout:     10 * time.Second,
		Approver:    allowApprover{},
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) {
			return providerFunc(func(ctx context.Context, req provider.Request) error {
				if round.Add(1) == 1 {
					return req.Stream(agent.StreamEvent{
						Type:     "tool_call",
						ToolCall: &agent.ToolCall{ID: "w1", Name: "write", Arguments: `{"path":"child.txt","content":"child data\n"}`},
					})
				}
				return req.Stream(agent.StreamEvent{Type: "text", Delta: "wrote child.txt"})
			}), nil
		},
	}
}

func TestWorktreeChildEditsLandInTheParentTree(t *testing.T) {
	repo := initRepo(t)
	report := writeChildRunner(t, repo).RunTask(context.Background(), tools.TaskSpec{Task: "edit in isolation"})
	if report.Error != "" {
		t.Fatalf("child failed: %s", report.Error)
	}
	if data, err := os.ReadFile(filepath.Join(repo, "child.txt")); err != nil || string(data) != "child data\n" {
		t.Fatalf("child edit did not reach the parent tree: %v %q (result %q)", err, data, report.Text)
	}
	if paths := worktreePaths(t, repo); len(paths) != 0 {
		t.Errorf("worktree metadata left behind: %v", paths)
	}
}

// A child whose worktree is added after Close swept the set stops instead of
// running in the deleted tree.
func TestChildStopsWhenItsWorktreeIsRemovedByClose(t *testing.T) {
	repo := initRepo(t)
	runner := writeChildRunner(t, repo)
	runner.init()
	runner.worktrees.closeAll()
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "edit in isolation"})
	if !strings.Contains(report.Error, "closed before the child started") {
		t.Fatalf("child ran in a removed worktree: error %q text %q", report.Error, report.Text)
	}
	if report.Session != "" {
		t.Errorf("child created a session after its worktree was removed: %q", report.Session)
	}
	if paths := worktreePaths(t, repo); len(paths) != 0 {
		t.Errorf("worktree metadata left behind: %v", paths)
	}
}

// closeAll leaves a tree alone while its child saves the patch, and a tree it
// already removed cannot be held.
func TestCloseAllSkipsAWorktreeBeingPatched(t *testing.T) {
	repo := initRepo(t)
	held, reason := createWorktree(context.Background(), repo)
	if held == nil {
		t.Fatalf("no worktree: %s", reason)
	}
	defer held.Remove()
	taken, reason := createWorktree(context.Background(), repo)
	if taken == nil {
		t.Fatalf("no worktree: %s", reason)
	}
	set := newWorktreeSet()
	set.add(held)
	set.add(taken)
	if !held.hold() {
		t.Fatal("a fresh worktree cannot be held")
	}
	set.closeAll()
	if _, err := os.Stat(held.Path); err != nil {
		t.Errorf("closeAll removed a worktree whose patch is being read: %v", err)
	}
	if _, err := os.Stat(taken.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("closeAll left an idle worktree: %v", err)
	}
	if taken.hold() {
		t.Error("a worktree closeAll removed can still be held")
	}
}

// A task started in a repository subdirectory runs in the same subdirectory of
// its worktree, so relative paths land where the parent expects.
func TestWorktreeChildStartsInTheParentsSubdirectory(t *testing.T) {
	repo := initRepo(t)
	sub := filepath.Join(repo, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "keep.txt"), []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-q", "-m", "sub")
	runner := writeChildRunner(t, repo)
	runner.Cwd = sub
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "edit in isolation"})
	if report.Error != "" {
		t.Fatalf("child failed: %s", report.Error)
	}
	if data, err := os.ReadFile(filepath.Join(sub, "child.txt")); err != nil || string(data) != "child data\n" {
		t.Fatalf("child edit did not land in the subdirectory: %v %q (result %q)", err, data, report.Text)
	}
	if _, err := os.Stat(filepath.Join(repo, "child.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("child created child.txt at the repository top level: %v", err)
	}
}

func TestWorktreeChildEditsThatDoNotApplyAreSavedAsAPatch(t *testing.T) {
	repo := initRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "child.txt"), []byte("parent data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	report := writeChildRunner(t, repo).RunTask(context.Background(), tools.TaskSpec{Task: "edit in isolation"})
	if report.Error != "" {
		t.Fatalf("child failed: %s", report.Error)
	}
	if data, _ := os.ReadFile(filepath.Join(repo, "child.txt")); string(data) != "parent data\n" {
		t.Errorf("a conflicting patch changed the parent file: %q", data)
	}
	if !strings.Contains(report.Text, "changes.patch") || len(report.Artifacts) == 0 {
		t.Fatalf("result does not point at the saved patch: %q artifacts %v", report.Text, report.Artifacts)
	}
}

// A child stopped by the request budget that then reports cleanly still has
// unfinished edits: they are saved as a patch, not applied to the parent.
func TestWorktreeBudgetStoppedChildEditsAreNotAppliedToTheParent(t *testing.T) {
	repo := initRepo(t)
	cfg := testConfig(t)
	cfg.Task.SoftRequestBudget = 4
	var requests atomic.Int32
	runner := &Runner{
		Config:      cfg,
		Cwd:         repo,
		SessionRoot: t.TempDir(),
		Timeout:     10 * time.Second,
		Approver:    allowApprover{},
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) {
			return providerFunc(func(_ context.Context, req provider.Request) error {
				n := requests.Add(1)
				switch {
				case len(req.Tools) == 0:
					return req.Stream(agent.StreamEvent{Type: "text", Delta: "final report"})
				case n == 1:
					return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{
						ID: "w1", Name: "write", Arguments: `{"path":"partial.txt","content":"half done\n"}`,
					}})
				default:
					return req.Stream(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{
						ID: fmt.Sprintf("r%d", n), Name: "read", Arguments: fmt.Sprintf(`{"path":"missing-%d"}`, n),
					}})
				}
			}), nil
		},
	}
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "never finishes"})
	if report.Error != "" {
		t.Fatalf("child failed: %s", report.Error)
	}
	if _, err := os.Stat(filepath.Join(repo, "partial.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("budget-stopped child's edit reached the parent tree: %v", err)
	}
	if !strings.Contains(report.Text, "did not finish") || !strings.Contains(report.Text, "changes.patch") {
		t.Errorf("result does not say the changes were kept as a patch: %q", report.Text)
	}
}

func TestWorktreeResultSaysWhenTheParentHasUncommittedWork(t *testing.T) {
	repo := initRepo(t)
	clean := writeChildRunner(t, repo).RunTask(context.Background(), tools.TaskSpec{Task: "clean tree"})
	if clean.Error != "" || strings.Contains(clean.Text, "uncommitted") {
		t.Fatalf("clean parent: error %q, text %q", clean.Error, clean.Text)
	}

	if err := os.WriteFile(filepath.Join(repo, "wip.txt"), []byte("not committed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirty := writeChildRunner(t, repo).RunTask(context.Background(), tools.TaskSpec{Task: "dirty tree"})
	if dirty.Error != "" || !strings.Contains(dirty.Text, "uncommitted") {
		t.Fatalf("dirty parent: error %q, text %q, want a note that the child saw HEAD only", dirty.Error, dirty.Text)
	}
}

func TestWorktreePatchIncludesCommitsTheChildMade(t *testing.T) {
	repo := initRepo(t)
	wt, reason := createWorktree(context.Background(), repo)
	if wt == nil {
		t.Fatalf("no worktree: %s", reason)
	}
	defer wt.Remove()
	if err := os.WriteFile(filepath.Join(wt.Path, "committed.txt"), []byte("c\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, wt.Path, "add", "committed.txt")
	runGit(t, wt.Path, "-c", "user.email=t@example.invalid", "-c", "user.name=T", "commit", "-q", "-m", "child commit")
	if err := os.WriteFile(filepath.Join(wt.Path, "loose.txt"), []byte("l\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	patch, err := wt.patch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(patch, "committed.txt") || !strings.Contains(patch, "loose.txt") {
		t.Fatalf("patch misses committed or uncommitted work:\n%s", patch)
	}
}

func TestWorktreeFailedChildEditsAreNotAppliedToTheParent(t *testing.T) {
	repo := initRepo(t)
	var round atomic.Int32
	runner := &Runner{
		Config:      testConfig(t),
		Cwd:         repo,
		SessionRoot: t.TempDir(),
		Timeout:     10 * time.Second,
		Approver:    allowApprover{},
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) {
			return providerFunc(func(ctx context.Context, req provider.Request) error {
				if round.Add(1) == 1 {
					return req.Stream(agent.StreamEvent{
						Type:     "tool_call",
						ToolCall: &agent.ToolCall{ID: "w1", Name: "write", Arguments: `{"path":"child.txt","content":"child data\n"}`},
					})
				}
				return errors.New("provider exploded")
			}), nil
		},
	}
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "fail after writing"})
	if report.Error == "" {
		t.Fatal("child did not report a failure")
	}
	if _, err := os.Stat(filepath.Join(repo, "child.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a failed child's edit reached the parent tree: %v", err)
	}
	if !strings.Contains(report.Text, "changes.patch") || len(report.Artifacts) == 0 {
		t.Fatalf("result does not point at the kept patch: %q artifacts %v", report.Text, report.Artifacts)
	}
}

func TestKeepChangesAppliesOneAtATime(t *testing.T) {
	repo := initRepo(t)
	wt, reason := createWorktree(context.Background(), repo)
	if wt == nil {
		t.Fatalf("no worktree: %s", reason)
	}
	defer wt.Remove()
	if err := os.WriteFile(filepath.Join(wt.Path, "child.txt"), []byte("c\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sess, err := session.Create(session.Options{Root: t.TempDir(), Cwd: wt.Path})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	runner := &Runner{}
	run := newChildRun("apply", func() {})

	runner.applyMu.Lock()
	done := make(chan struct{})
	go func() {
		runner.keepChanges(wt, sess, run, true)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("keepChanges applied while another apply held the lock")
	case <-time.After(300 * time.Millisecond):
	}
	runner.applyMu.Unlock()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("keepChanges did not finish after the lock was released")
	}
	if _, err := os.Stat(filepath.Join(repo, "child.txt")); err != nil {
		t.Errorf("patch was not applied: %v", err)
	}
}

// A read-only child reads the parent's working tree, uncommitted files
// included, instead of a HEAD checkout.
func TestReadOnlyChildReadsTheParentTreeWithoutAWorktree(t *testing.T) {
	repo := initRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("uncommitted work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var round atomic.Int32
	var seen strings.Builder
	runner := &Runner{
		Config:      testConfig(t),
		Cwd:         repo,
		SessionRoot: t.TempDir(),
		Timeout:     10 * time.Second,
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) {
			return providerFunc(func(ctx context.Context, req provider.Request) error {
				if round.Add(1) == 1 {
					return req.Stream(agent.StreamEvent{
						Type:     "tool_call",
						ToolCall: &agent.ToolCall{ID: "r1", Name: "read", Arguments: `{"path":"dirty.txt"}`},
					})
				}
				for _, message := range req.Messages {
					for _, part := range message.Content {
						if part.ToolResult != nil {
							seen.WriteString(part.ToolResult.Content)
						}
					}
				}
				return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
			}), nil
		},
	}
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "inspect", ReadOnly: true})
	if report.Error != "" {
		t.Fatalf("child failed: %s", report.Error)
	}
	if !strings.Contains(seen.String(), "uncommitted work") {
		t.Errorf("read-only child did not see the parent's uncommitted file: %q", seen.String())
	}
	if strings.Contains(report.Text, "[worktree:") {
		t.Errorf("read-only child got a worktree: %q", report.Text)
	}
}

// A child started in a repository subdirectory keeps the whole tree as its
// file-tool root, isolated or read-only, so it can read the top level.
func TestChildStartedInASubdirectoryCanReadTheTopLevel(t *testing.T) {
	for _, readOnly := range []bool{false, true} {
		repo := initRepo(t)
		sub := filepath.Join(repo, "sub")
		if err := os.Mkdir(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, "keep.txt"), []byte("keep\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "top.txt"), []byte("top level data\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-q", "-m", "sub")
		var round atomic.Int32
		var seen strings.Builder
		runner := &Runner{
			Config:      testConfig(t),
			Cwd:         sub,
			SessionRoot: t.TempDir(),
			Timeout:     10 * time.Second,
			Approver:    allowApprover{},
			NewProvider: func(config.ResolvedModel) (provider.Provider, error) {
				return providerFunc(func(ctx context.Context, req provider.Request) error {
					if round.Add(1) == 1 {
						return req.Stream(agent.StreamEvent{
							Type:     "tool_call",
							ToolCall: &agent.ToolCall{ID: "r1", Name: "read", Arguments: `{"path":"../top.txt"}`},
						})
					}
					for _, message := range req.Messages {
						for _, part := range message.Content {
							if part.ToolResult != nil {
								seen.WriteString(part.ToolResult.Content)
							}
						}
					}
					return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
				}), nil
			},
		}
		report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "inspect", ReadOnly: readOnly})
		if report.Error != "" {
			t.Fatalf("readOnly=%v: child failed: %s", readOnly, report.Error)
		}
		if !strings.Contains(seen.String(), "top level data") {
			t.Errorf("readOnly=%v: child could not read the top-level file: %q", readOnly, seen.String())
		}
	}
}

// gitUserConfig replaces the user's and the system's git configuration with
// content for the rest of the test.
func gitUserConfig(t *testing.T, content string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", path)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

// actingRunner returns a Runner in repo whose child changes its worktree
// through act and then answers.
func actingRunner(t *testing.T, repo string, act func(tree string)) *Runner {
	t.Helper()
	return &Runner{
		Config:      testConfig(t),
		Cwd:         repo,
		SessionRoot: t.TempDir(),
		Timeout:     10 * time.Second,
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) {
			return providerFunc(func(_ context.Context, req provider.Request) error {
				trees := worktreePaths(t, repo)
				if len(trees) != 1 {
					return fmt.Errorf("git worktrees during child = %v, want one", trees)
				}
				act(trees[0])
				return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
			}), nil
		},
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Error(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Error(err)
	}
}

const numbered = "1\n2\n3\n4\n5\n6\n7\n8\n9\n"

func TestWorktreeChildEditsLandWhateverTheGitConfigSays(t *testing.T) {
	for name, set := range map[string]func(t *testing.T){
		"diff.external": func(t *testing.T) { gitUserConfig(t, "[diff]\n\texternal = echo\n") },
		"color.ui":      func(t *testing.T) { gitUserConfig(t, "[color]\n\tui = always\n") },
		"diff.noprefix": func(t *testing.T) { gitUserConfig(t, "[diff]\n\tnoprefix = true\n") },
		"GIT_DIFF_OPTS": func(t *testing.T) { gitUserConfig(t, ""); t.Setenv("GIT_DIFF_OPTS", "-u0") },
	} {
		t.Run(name, func(t *testing.T) {
			repo := initRepo(t)
			writeFile(t, filepath.Join(repo, "n.txt"), numbered)
			runGit(t, repo, "add", ".")
			runGit(t, repo, "commit", "-q", "-m", "numbers")
			set(t)
			want := strings.Replace(numbered, "5\n", "five\n", 1)
			report := actingRunner(t, repo, func(tree string) {
				writeFile(t, filepath.Join(tree, "n.txt"), want)
			}).RunTask(context.Background(), tools.TaskSpec{Task: "edit"})
			if report.Error != "" {
				t.Fatalf("child failed: %s", report.Error)
			}
			if data, _ := os.ReadFile(filepath.Join(repo, "n.txt")); string(data) != want {
				t.Fatalf("child edit did not reach the parent tree: %q (result %q)", data, report.Text)
			}
		})
	}
}

// apply.ignoreWhitespace would land a child's patch on lines the parent has
// changed in whitespace only.
func TestWorktreePatchDoesNotApplyOverParentWhitespaceChanges(t *testing.T) {
	repo := initRepo(t)
	writeFile(t, filepath.Join(repo, "n.txt"), "a b\nx\nc\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-q", "-m", "lines")
	gitUserConfig(t, "[apply]\n\tignoreWhitespace = change\n")
	mine := "a    b\nx\nc\n"
	writeFile(t, filepath.Join(repo, "n.txt"), mine)
	report := actingRunner(t, repo, func(tree string) {
		writeFile(t, filepath.Join(tree, "n.txt"), "a b\ny\nc\n")
	}).RunTask(context.Background(), tools.TaskSpec{Task: "edit"})
	if data, _ := os.ReadFile(filepath.Join(repo, "n.txt")); string(data) != mine {
		t.Errorf("the patch was applied over the parent's change: %q", data)
	}
	if !strings.Contains(report.Text, "did not apply") {
		t.Errorf("result does not say the patch did not apply: %q", report.Text)
	}
}

// The worktree is the only copy of the child's work when the patch cannot be
// read or saved, so it stays.
func TestWorktreeIsKeptWhenThePatchCannotBeSaved(t *testing.T) {
	repo := initRepo(t)
	gitUserConfig(t, "[core]\n\tattributesFile = "+filepath.Join(t.TempDir(), "attributes")+"\n")
	var tree string
	runner := actingRunner(t, repo, func(path string) {
		tree = path
		writeFile(t, filepath.Join(path, "child.txt"), "child data\n")
		writeFile(t, filepath.Join(path, ".gitattributes"), "child.txt filter=broken\n")
		runGit(t, path, "config", "filter.broken.clean", "false")
		runGit(t, path, "config", "filter.broken.required", "true")
	})
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "edit"})
	defer func() { _ = os.RemoveAll(filepath.Dir(tree)) }()
	if err := runner.Close(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(tree, "child.txt")); err != nil || string(data) != "child data\n" {
		t.Fatalf("the only copy of the child's work is gone: %v (result %q)", err, report.Text)
	}
	if !strings.Contains(report.Text, "kept at "+tree) || strings.Contains(report.Text, "removed after child finished") {
		t.Errorf("result does not say where the work is: %q", report.Text)
	}
}

// ignoringRepo is a repository that ignores local/, node_modules/, deps and
// *.log.
func ignoringRepo(t *testing.T) string {
	t.Helper()
	repo := initRepo(t)
	gitUserConfig(t, "")
	writeFile(t, filepath.Join(repo, ".gitignore"), "local/\nnode_modules/\ndeps\n*.log\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-q", "-m", "ignore")
	return repo
}

func wantContent(t *testing.T, path, want string) {
	t.Helper()
	if data, err := os.ReadFile(path); err != nil || string(data) != want {
		t.Errorf("%s = %q, %v; want %q", path, data, err, want)
	}
}

func wantAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s exists (%v)", path, err)
	}
}

func TestWorktreeChildIgnoredFilesReachTheParent(t *testing.T) {
	repo := ignoringRepo(t)
	report := actingRunner(t, repo, func(tree string) {
		writeFile(t, filepath.Join(tree, "local", "deep", "report.md"), "findings\n")
		writeFile(t, filepath.Join(tree, "build.log"), "log\n")
		writeFile(t, filepath.Join(tree, "tracked.txt"), "in the patch\n")
	}).RunTask(context.Background(), tools.TaskSpec{Task: "report"})
	if report.Error != "" {
		t.Fatalf("child failed: %s", report.Error)
	}
	wantContent(t, filepath.Join(repo, "local", "deep", "report.md"), "findings\n")
	wantContent(t, filepath.Join(repo, "build.log"), "log\n")
	wantContent(t, filepath.Join(repo, "tracked.txt"), "in the patch\n")
	for _, name := range []string{"local/deep/report.md", "build.log"} {
		if !strings.Contains(report.Text, name) {
			t.Errorf("result does not name %s: %q", name, report.Text)
		}
	}
}

func TestWorktreeChildIgnoredFilesNeverOverwriteOrLeaveTheTree(t *testing.T) {
	repo := ignoringRepo(t)
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret"), "secret\n")
	writeFile(t, filepath.Join(repo, "local", "report.md"), "mine\n")
	// The parent's deps leads out of the tree; the child's is a directory.
	if err := os.Symlink(outside, filepath.Join(repo, "deps")); err != nil {
		t.Fatal(err)
	}
	report := actingRunner(t, repo, func(tree string) {
		writeFile(t, filepath.Join(tree, "local", "report.md"), "theirs\n")
		writeFile(t, filepath.Join(tree, "deps", "planted"), "planted\n")
		for link, target := range map[string]string{"file.log": filepath.Join(outside, "secret"), "dir.log": outside} {
			if err := os.Symlink(target, filepath.Join(tree, link)); err != nil {
				t.Error(err)
			}
		}
	}).RunTask(context.Background(), tools.TaskSpec{Task: "report"})
	wantContent(t, filepath.Join(repo, "local", "report.md"), "mine\n")
	wantAbsent(t, filepath.Join(outside, "planted"))
	wantAbsent(t, filepath.Join(repo, "file.log"))
	wantAbsent(t, filepath.Join(repo, "dir.log"))
	for _, name := range []string{"local/report.md (already exists)", "deps/planted", "file.log", "dir.log"} {
		if !strings.Contains(report.Text, name) {
			t.Errorf("result does not name %s: %q", name, report.Text)
		}
	}
}

func TestWorktreeChildDependencyTreesAreNotCopied(t *testing.T) {
	repo := ignoringRepo(t)
	report := actingRunner(t, repo, func(tree string) {
		writeFile(t, filepath.Join(tree, "local", "report.md"), "findings\n")
		for i := range maxIgnoredFiles + 1 {
			writeFile(t, filepath.Join(tree, "node_modules", "pkg", fmt.Sprintf("%d.js", i)), "x\n")
		}
		writeFile(t, filepath.Join(tree, "big.log"), strings.Repeat("x", maxIgnoredBytes+1))
	}).RunTask(context.Background(), tools.TaskSpec{Task: "install"})
	wantContent(t, filepath.Join(repo, "local", "report.md"), "findings\n")
	wantAbsent(t, filepath.Join(repo, "node_modules"))
	wantAbsent(t, filepath.Join(repo, "big.log"))
	for _, name := range []string{"node_modules/ (over the copy limit)", "big.log (over the copy limit)"} {
		if !strings.Contains(report.Text, name) {
			t.Errorf("result does not name %s: %q", name, report.Text)
		}
	}
}

func TestWorktreeFailedChildIgnoredFilesAreNamedNotCopied(t *testing.T) {
	repo := ignoringRepo(t)
	runner := actingRunner(t, repo, func(tree string) {
		writeFile(t, filepath.Join(tree, "local", "report.md"), "half\n")
	})
	runner.RunTurn = func(ctx context.Context, l *loop.Loop, prompt string) error {
		return errors.Join(l.Turn(ctx, prompt), errors.New("failed late"))
	}
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "report"})
	wantAbsent(t, filepath.Join(repo, "local"))
	if !strings.Contains(report.Text, "not copied") || !strings.Contains(report.Text, "local/report.md") {
		t.Errorf("result does not name the dropped file: %q", report.Text)
	}
}

// What a checkout hook leaves in a new worktree is not the child's work.
func TestWorktreeHookFilesAreNotCopiedBack(t *testing.T) {
	repo := ignoringRepo(t)
	hook := filepath.Join(repo, ".git", "hooks", "post-checkout")
	writeFile(t, hook, "#!/bin/sh\necho hook > hook.log\n")
	if err := os.Chmod(hook, 0o700); err != nil {
		t.Fatal(err)
	}
	report := actingRunner(t, repo, func(tree string) {
		wantContent(t, filepath.Join(tree, "hook.log"), "hook\n")
	}).RunTask(context.Background(), tools.TaskSpec{Task: "look"})
	wantAbsent(t, filepath.Join(repo, "hook.log"))
	if strings.Contains(report.Text, "hook.log") {
		t.Errorf("result names a file the child did not write: %q", report.Text)
	}
}
