package subagent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// saveTimeout bounds reading a child's changes out of its worktree.
const saveTimeout = 30 * time.Second

// worktree is one detached git worktree created for a child. Its parent
// temporary directory is owned by us; Remove never touches the repository's
// main worktree or any user file outside that temporary directory. It is a
// separate checkout, not a sandbox: only the child's file tools are confined
// to it, while its bash tool can still reach the parent tree. It is also a
// linked worktree: its .git points at the parent repository's own git
// directory, so a git command the child runs can change that repository's
// shared state (config, hooks, refs).
type worktree struct {
	Repo string // repository top level
	Path string // isolated tree root, the one removed and patched
	Cwd  string // where the child starts: Path plus the parent's subdirectory
	Temp string // our temporary parent directory (contains Path)
	// Dirty is true when the parent tree had uncommitted or untracked files,
	// which the HEAD checkout at Path does not have.
	Dirty bool
	Base  string // commit the worktree started from; patch diffs against it
	gone  atomic.Bool
	// ignored holds the ignored files the tree had before the child ran.
	ignored map[string]fileStamp
	// removed is closed once the child that owns the tree is done with it.
	removed chan struct{}

	mu      sync.Mutex
	holding bool // the child is reading its changes out of the tree
	closing bool // closeAll took the tree for removal
}

// hold marks the tree as being read, so closeAll leaves its removal to the
// child. It is false when closeAll already took the tree.
func (w *worktree) hold() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closing {
		return false
	}
	w.holding = true
	return true
}

func (w *worktree) unhold() {
	w.mu.Lock()
	w.holding = false
	w.mu.Unlock()
}

// takeForClose reports whether closeAll may remove the tree now.
func (w *worktree) takeForClose() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.holding {
		return false
	}
	w.closing = true
	return true
}

// git runs one git command in dir and returns combined output.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// createWorktree isolates a child in `git worktree add --detach <tmp> HEAD`.
// When the cwd is not a git work tree, or git is unavailable, it returns a
// non-empty reason and the child runs in place; the reason is recorded in the
// result text. The returned worktree is nil on fallback.
func createWorktree(ctx context.Context, cwd string) (*worktree, string) {
	inside, err := git(ctx, cwd, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Sprintf("worktree isolation canceled: %v", ctx.Err())
		}
		return nil, fmt.Sprintf("cwd %s is not a git work tree (%v)", cwd, err)
	}
	if inside != "true" {
		return nil, fmt.Sprintf("cwd %s is not a git work tree", cwd)
	}
	root, err := git(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil || root == "" {
		return nil, fmt.Sprintf("cannot resolve the git top level for %s (%v)", cwd, err)
	}
	prefix, err := git(ctx, cwd, "rev-parse", "--show-prefix")
	if err != nil {
		return nil, fmt.Sprintf("cannot resolve the subdirectory of %s in its repository (%v)", cwd, err)
	}
	temp, err := os.MkdirTemp("", "omp-lite-worktree-*")
	if err != nil {
		return nil, fmt.Sprintf("cannot create a temporary worktree directory: %v", err)
	}
	path := filepath.Join(temp, "tree")
	if out, err := git(ctx, root, "worktree", "add", "--detach", path, "HEAD"); err != nil {
		// Remove runs on its own context, so a canceled ctx cannot stop git unregistering the entry.
		(&worktree{Repo: root, Path: path, Temp: temp}).Remove()
		return nil, fmt.Sprintf("git worktree add failed: %v: %s", err, out)
	}
	base, err := git(ctx, path, "rev-parse", "HEAD")
	if err != nil || base == "" {
		(&worktree{Repo: root, Path: path, Temp: temp}).Remove()
		return nil, fmt.Sprintf("cannot resolve the worktree base commit (%v: %s)", err, base)
	}
	status, _ := git(ctx, root, "status", "--porcelain")
	childCwd := filepath.Join(path, filepath.FromSlash(prefix))
	if info, err := os.Stat(childCwd); err != nil || !info.IsDir() {
		childCwd = path // the parent's directory is not in HEAD
	}
	return &worktree{Repo: root, Path: path, Cwd: childCwd, Temp: temp, Dirty: status != "", Base: base,
		ignored: ignoredStamps(ctx, path), removed: make(chan struct{})}, ""
}

// patch returns every change the child made in the tree (new files included)
// as a binary patch against the commit it started from (Base), so commits the
// child made in the tree are included; it is empty when the child changed
// nothing.
func (w *worktree) patch(ctx context.Context) (string, error) {
	if out, err := git(ctx, w.Path, "add", "-A"); err != nil {
		return "", fmt.Errorf("git add: %v: %s", err, out)
	}
	// diff-index is plumbing, so the user's diff settings (external and textconv
	// tools, colour, prefixes) do not reach the patch; GIT_DIFF_OPTS still would.
	cmd := exec.CommandContext(ctx, "git", "diff-index", "-p", "--cached", "--binary",
		"--no-ext-diff", "--no-textconv", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", w.Base)
	cmd.Dir = w.Path
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_DIFF_OPTS=")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git diff: %w", err)
	}
	return string(out), nil
}

// keep leaves the tree on disk: a later Remove does nothing.
func (w *worktree) keep() { w.gone.Store(true) }

// Remove deletes the worktree and its temporary parent. It is safe to call
// more than once and from another goroutine.
func (w *worktree) Remove() {
	if w == nil || w.gone.Swap(true) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := git(ctx, w.Repo, "worktree", "remove", "--force", w.Path); err != nil {
		// Fall back to removing our own temporary directory; never touch the
		// repository root or the parent worktree.
		_ = os.RemoveAll(w.Temp)
		_, _ = git(ctx, w.Repo, "worktree", "prune")
		return
	}
	_ = os.RemoveAll(w.Temp)
}

// worktreeSet tracks every worktree this runner created so Close can remove
// any still present after a stuck child. Normal children remove their own tree
// when their goroutine returns.
type worktreeSet struct {
	mu     sync.Mutex
	trees  map[*worktree]bool
	closed bool // closeAll has run: a tree added later is removed at once
}

func newWorktreeSet() *worktreeSet {
	return &worktreeSet{trees: make(map[*worktree]bool)}
}

// add registers w and reports whether it is still present; it is false when
// the set was already closed and w has been removed.
func (s *worktreeSet) add(w *worktree) bool {
	if w == nil {
		return true
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		w.Remove()
		return false
	}
	s.trees[w] = true
	s.mu.Unlock()
	return true
}

func (s *worktreeSet) remove(w *worktree) {
	if w == nil {
		return
	}
	w.Remove()
	s.mu.Lock()
	delete(s.trees, w)
	s.mu.Unlock()
	close(w.removed)
}

// closeAll removes every tree but those whose child is saving its changes,
// which it returns.
func (s *worktreeSet) closeAll() (saving []*worktree) {
	s.mu.Lock()
	s.closed = true
	trees := make([]*worktree, 0, len(s.trees))
	for w := range s.trees {
		trees = append(trees, w)
	}
	s.trees = make(map[*worktree]bool)
	s.mu.Unlock()
	for _, w := range trees {
		// A tree whose child is saving its patch is removed by that child.
		if w.takeForClose() {
			w.Remove()
		} else {
			saving = append(saving, w)
		}
	}
	return saving
}
