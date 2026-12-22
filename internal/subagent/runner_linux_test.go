package subagent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"omp-lite/internal/config"
	"omp-lite/internal/provider"
	"omp-lite/internal/session"
	"omp-lite/internal/tools"
)

// A child transcript that cannot be synced and closed is reported in the notes.
func TestChildSessionCloseFailureIsNoted(t *testing.T) {
	runner := newTestRunner(t, testConfig(t), func(config.ResolvedModel) (provider.Provider, error) {
		return textStream("done"), nil
	})
	runner.NewSession = func(opts session.Options) (*session.Session, error) {
		sess, err := session.Create(opts)
		if err != nil {
			return nil, err
		}
		fds, _ := os.ReadDir("/proc/self/fd")
		for _, fd := range fds {
			if target, _ := os.Readlink("/proc/self/fd/" + fd.Name()); target == sess.Path() {
				n, _ := strconv.Atoi(fd.Name())
				_ = syscall.Close(n)
			}
		}
		return sess, nil
	}
	report := runner.RunTask(context.Background(), tools.TaskSpec{Task: "inspect"})
	if !strings.Contains(report.Text, "child transcript") {
		t.Fatalf("report text %q does not mention the failed transcript close", report.Text)
	}
}

// A context canceled after `git worktree add` still leaves no worktree entry
// in the repository.
func TestCreateWorktreeRollbackSurvivesACanceledContext(t *testing.T) {
	repo := initRepo(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	// The shim hangs only the base commit lookup inside the new worktree.
	shim := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = rev-parse ] && [ \"$2\" = HEAD ]; then exec sleep 30; fi\n" +
		"exec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	wt, reason := createWorktree(ctx, repo)
	if wt != nil || !strings.Contains(reason, "base commit") {
		t.Fatalf("createWorktree = %v, %q; want the base commit failure", wt, reason)
	}
	if paths := worktreePaths(t, repo); len(paths) != 0 {
		t.Errorf("worktree entry left behind after a canceled create: %v", paths)
	}
}

// Close returns only after a canceled child that outlasted the grace has saved
// its patch and removed its worktree, so the process cannot exit in between.
func TestCloseWaitsForACanceledChildSavingItsPatch(t *testing.T) {
	repo := initRepo(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = add ]; then sleep 1; fi\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := actingRunner(t, repo, func(tree string) {
		writeFile(t, filepath.Join(tree, "child.txt"), "child data\n")
		t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
		cancel()
	})
	runner.CancelGrace = 100 * time.Millisecond
	report := runner.RunTask(ctx, tools.TaskSpec{Task: "edit"})
	if !report.Canceled || report.Session == "" {
		t.Fatalf("report = %+v, want a canceled child", report)
	}
	if err := runner.Close(); err != nil {
		t.Fatal(err)
	}
	patch := filepath.Join(filepath.Dir(report.Session), "artifacts", "changes.patch")
	if data, err := os.ReadFile(patch); err != nil || !strings.Contains(string(data), "child data") {
		t.Errorf("Close returned before the patch was saved: %v", err)
	}
	if paths := worktreePaths(t, repo); len(paths) != 0 {
		t.Errorf("Close returned before the worktree was removed: %v", paths)
	}
}

// A canceled child whose report was already returned can still be on its way
// to save its work: Close gives it the grace too.
func TestCloseWaitsForACanceledChildThatReportedAlready(t *testing.T) {
	repo := initRepo(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := actingRunner(t, repo, func(tree string) {
		writeFile(t, filepath.Join(tree, "child.txt"), "child data\n")
		cancel()
		time.Sleep(900 * time.Millisecond) // a request that is slow to end
	})
	runner.CancelGrace = 600 * time.Millisecond
	report := runner.RunTask(ctx, tools.TaskSpec{Task: "edit"})
	if !report.Canceled || report.Session == "" {
		t.Fatalf("report = %+v, want a canceled child", report)
	}
	if err := runner.Close(); err != nil {
		t.Fatal(err)
	}
	patch := filepath.Join(filepath.Dir(report.Session), "artifacts", "changes.patch")
	if data, err := os.ReadFile(patch); err != nil || !strings.Contains(string(data), "child data") {
		t.Errorf("the child's work was lost: %v", err)
	}
}
