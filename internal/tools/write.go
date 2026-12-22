package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"omp-lite/internal/agent"
)

// --- snapshots --------------------------------------------------------------

// fileSnapshot is the last content the model saw (or wrote) for one path.
type fileSnapshot struct {
	Hash     string
	Tag      string
	Complete bool
}

// snapshotStore keeps a short per-session history per path so stale writes are
// detected and an older tag can be named in the error.
type snapshotStore struct {
	mu     sync.Mutex
	byPath map[string][]fileSnapshot
}

const snapshotHistory = 8

func newSnapshotStore() *snapshotStore {
	return &snapshotStore{byPath: make(map[string][]fileSnapshot)}
}

func (s *snapshotStore) record(path, text string) fileSnapshot {
	snap := fileSnapshot{Hash: hashText(text), Tag: SnapshotTag(text), Complete: true}
	s.mu.Lock()
	defer s.mu.Unlock()
	history := append(s.byPath[path], snap)
	if len(history) > snapshotHistory {
		history = history[len(history)-snapshotHistory:]
	}
	s.byPath[path] = history
	return snap
}

func (s *snapshotStore) latest(path string) (fileSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	history := s.byPath[path]
	if len(history) == 0 {
		return fileSnapshot{}, false
	}
	return history[len(history)-1], true
}

func (s *snapshotStore) findTag(path, tag string) (fileSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	history := s.byPath[path]
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Tag == tag {
			return history[i], true
		}
	}
	return fileSnapshot{}, false
}

func hashText(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// --- atomic writes ----------------------------------------------------------

// writeAtomic writes data through a sibling temp file and rename, creating
// parent directories and preserving an existing file's mode and, best effort,
// its owner and group. A new file gets mode less the umask. A symlink is
// followed so the rename updates its target instead of replacing the link.
func writeAtomic(path string, data []byte, mode os.FileMode) error {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			path = resolved
		}
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var existing os.FileInfo
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
		mode = info.Mode().Perm()
		existing = info
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if existing != nil {
		keepOwner(tmp, existing) // before Chmod: a chown may change mode bits
		if err := tmp.Chmod(mode); err != nil {
			tmp.Close()
			return err
		}
	} else {
		// Chmod ignores the umask; creating the file with the mode does not.
		tmp.Close()
		if err := os.Remove(tmpName); err != nil {
			return err
		}
		if tmp, err = os.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode); err != nil {
			return err
		}
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// --- write tool -------------------------------------------------------------

type writeHandler struct {
	snapshots *snapshotStore
}

type writeArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func (h *writeHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:        "write",
		Label:       "Write",
		Description: "Create or replace a file atomically.",
		Schema:      writeSchema,
		Approval:    "write",
	}
}

const writeSchema = `{
  "type": "object",
  "properties": {
    "path": {"type": "string"},
    "content": {"type": "string"}
  },
  "required": ["path", "content"],
  "additionalProperties": false
}`

func (h *writeHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args writeArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("write: invalid arguments: %v", err), IsError: true}, nil
	}
	path, err := resolvePath(tc, args.Path)
	if err != nil {
		return agent.ToolResult{Content: "write: " + err.Error(), IsError: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return agent.ToolResult{Content: "write: canceled", IsError: true}, nil
	}
	if info, statErr := os.Stat(path); statErr == nil {
		if info.IsDir() {
			return agent.ToolResult{Content: fmt.Sprintf("write: %s is a directory", displayPath(tc, path)), IsError: true}, nil
		}
		if !info.Mode().IsRegular() {
			return agent.ToolResult{Content: fmt.Sprintf("write: refusing to replace special file %s", displayPath(tc, path)), IsError: true}, nil
		}
	}
	// Stale guard: if the model saw this file and it changed underneath, make
	// the change visible instead of silently overwriting someone else's edit.
	if previous, ok := h.snapshots.latest(path); ok && previous.Complete {
		current, readErr := os.ReadFile(path)
		if readErr == nil && hashText(string(current)) != previous.Hash {
			return agent.ToolResult{
				Content: fmt.Sprintf("write: %s changed since it was read (snapshot #%s, current #%s); re-read the file before writing",
					displayPath(tc, path), previous.Tag, SnapshotTag(string(current))),
				IsError: true,
			}, nil
		}
	}
	mode := os.FileMode(0o644)
	if err := writeAtomic(path, []byte(args.Content), mode); err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("write: %s: %v", displayPath(tc, path), err), IsError: true}, nil
	}
	snap := h.snapshots.record(path, args.Content)
	lines := strings.Count(args.Content, "\n")
	if args.Content != "" && !strings.HasSuffix(args.Content, "\n") {
		lines++
	}
	return agent.ToolResult{
		Content: fmt.Sprintf("wrote %s (%d bytes, %d lines, snapshot #%s)", displayPath(tc, path), len(args.Content), lines, snap.Tag),
	}, nil
}
