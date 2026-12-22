package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteCreatesParentsAndContent(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	tc.Approver = &countingApprover{decision: Allow}
	path := filepath.Join(tc.Cwd, "deep", "nested", "file.txt")
	result := callTool(t, r, "write", map[string]any{"path": path, "content": "hello\nworld\n"}, tc)
	if result.IsError {
		t.Fatalf("write failed: %s", result.Content)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello\nworld\n" {
		t.Fatalf("content = %q", data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644", info.Mode().Perm())
	}
}

func TestWriteThroughSymlinkUpdatesTarget(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	tc.Approver = &countingApprover{decision: Allow}
	target := filepath.Join(tc.Cwd, "AGENTS.md")
	link := filepath.Join(tc.Cwd, "CLAUDE.md")
	writeFile(t, target, "alpha\n")
	if err := os.Symlink("AGENTS.md", link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	result := callTool(t, r, "write", map[string]any{"path": link, "content": "beta\n"}, tc)
	if result.IsError {
		t.Fatalf("write failed: %s", result.Content)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("link was replaced: %v %v", info, err)
	}
	if data, _ := os.ReadFile(target); string(data) != "beta\n" {
		t.Fatalf("target not updated: %q", data)
	}
}

func TestWritePreservesExistingMode(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	tc.Approver = &countingApprover{decision: Allow}
	path := filepath.Join(tc.Cwd, "script.sh")
	if err := os.WriteFile(path, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	result := callTool(t, r, "write", map[string]any{"path": path, "content": "new"}, tc)
	if result.IsError {
		t.Fatal(result.Content)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v, want 0755", info.Mode().Perm())
	}
}

func TestWriteDetectsStaleSnapshot(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	path := filepath.Join(tc.Cwd, "stale.txt")
	writeFile(t, path, "original\n")
	read := callTool(t, r, "read", map[string]any{"path": path}, tc)
	if read.IsError {
		t.Fatal(read.Content)
	}
	// Someone else changes the file after the model read it.
	if err := os.WriteFile(path, []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tc.Approver = &countingApprover{decision: Allow}
	result := callTool(t, r, "write", map[string]any{"path": path, "content": "mine\n"}, tc)
	if !result.IsError || !strings.Contains(result.Content, "changed since it was read") {
		t.Fatalf("stale write = %+v", result)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "changed\n" {
		t.Fatalf("stale write was not refused: %q", data)
	}
}

func TestWriteDirectoryAndPermissionErrors(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	tc.Approver = &countingApprover{decision: Allow}
	dir := filepath.Join(tc.Cwd, "folder")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	result := callTool(t, r, "write", map[string]any{"path": dir, "content": "x"}, tc)
	if !result.IsError || !strings.Contains(result.Content, "directory") {
		t.Fatalf("directory write = %+v", result)
	}
	// A path under a regular file cannot be created.
	blocker := filepath.Join(tc.Cwd, "blocker")
	writeFile(t, blocker, "x")
	result = callTool(t, r, "write", map[string]any{"path": filepath.Join(blocker, "child"), "content": "x"}, tc)
	if !result.IsError {
		t.Fatalf("write below a file = %+v", result)
	}
}

func TestWriteApprovalScopeNormalizesPath(t *testing.T) {
	r := newRegistry(t)
	r.SetApprovalPolicy("always-ask", nil)
	tc := testContext(t)
	path := filepath.Join(tc.Cwd, "approved.txt")
	approver := &countingApprover{decision: AllowSession}
	tc.Approver = approver
	result := callTool(t, r, "write", map[string]any{"path": "approved.txt", "content": "one"}, tc)
	if result.IsError {
		t.Fatal(result.Content)
	}
	if !strings.Contains(result.Content, "approved.txt") {
		t.Errorf("message lacks normalized path: %q", result.Content)
	}
	result = callTool(t, r, "write", map[string]any{"path": path, "content": "two"}, tc)
	if result.IsError || approver.calls != 1 {
		t.Fatalf("session approval not reused (calls=%d): %+v", approver.calls, result)
	}
}
