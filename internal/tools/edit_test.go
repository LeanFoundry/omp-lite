package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEditExactReplacement(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	tc.Approver = &countingApprover{decision: Allow}
	path := filepath.Join(tc.Cwd, "code.go")
	writeFile(t, path, "package main\n\nfunc old() {}\n")
	result := callTool(t, r, "edit", map[string]any{
		"path":       path,
		"old_string": "func old() {}",
		"new_string": "func fresh() {}",
	}, tc)
	if result.IsError {
		t.Fatalf("edit failed: %s", result.Content)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "func fresh() {}") {
		t.Fatalf("edit not applied: %q", data)
	}
	if !strings.Contains(result.Content, "first changed line 3") {
		t.Errorf("result lacks line context: %q", result.Content)
	}
}

func TestEditExactReplacementErrors(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	tc.Approver = &countingApprover{decision: Allow}
	path := filepath.Join(tc.Cwd, "dup.txt")
	writeFile(t, path, "same line\nmiddle\nsame line\n")
	result := callTool(t, r, "edit", map[string]any{"path": path, "old_string": "same line", "new_string": "new"}, tc)
	if !result.IsError || !strings.Contains(result.Content, "occurs 2 times") || !strings.Contains(result.Content, "lines 1, 3") {
		t.Fatalf("ambiguous edit = %+v", result)
	}
	result = callTool(t, r, "edit", map[string]any{"path": path, "old_string": "same line", "new_string": "new", "replace_all": true}, tc)
	if result.IsError {
		t.Fatal(result.Content)
	}
	data, _ := os.ReadFile(path)
	if strings.Count(string(data), "new") != 2 {
		t.Fatalf("replace_all = %q", data)
	}
	result = callTool(t, r, "edit", map[string]any{"path": path, "old_string": "absent text", "new_string": "x"}, tc)
	if !result.IsError || !strings.Contains(result.Content, "not found") {
		t.Fatalf("absent edit = %+v", result)
	}
	result = callTool(t, r, "edit", map[string]any{"path": path, "old_string": "x", "new_string": "x"}, tc)
	if !result.IsError || !strings.Contains(result.Content, "identical") {
		t.Fatalf("no-op edit = %+v", result)
	}
}

func TestEditHashlineTool(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	tc.Approver = &countingApprover{decision: Allow}
	path := filepath.Join(tc.Cwd, "one.txt")
	writeFile(t, path, "aaa\nbbb\nccc\n")
	tag := SnapshotTag("aaa\nbbb\nccc\n")
	input := "[" + path + "#" + tag + "]\nPUT 2:\n+BBB\nPUT >3:\n+tail\n"
	result := callTool(t, r, "edit", map[string]any{"input": input}, tc)
	if result.IsError {
		t.Fatalf("hashline edit: %s", result.Content)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "aaa\nBBB\nccc\ntail\n" {
		t.Fatalf("applied = %q", data)
	}
}

func TestEditHashlineStaleTag(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	tc.Approver = &countingApprover{decision: Allow}
	path := filepath.Join(tc.Cwd, "stale.txt")
	writeFile(t, path, "aaa\nbbb\n")
	if result := callTool(t, r, "read", map[string]any{"path": path}, tc); result.IsError {
		t.Fatal(result.Content)
	}
	if err := os.WriteFile(path, []byte("aaa\nZZZ\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTag := SnapshotTag("aaa\nbbb\n")
	input := "[" + path + "#" + oldTag + "]\nPUT 2:\n+new\n"
	result := callTool(t, r, "edit", map[string]any{"input": input}, tc)
	if !result.IsError || !strings.Contains(result.Content, "stale") {
		t.Fatalf("stale tag = %+v", result)
	}
}

func TestEditHashlineOverlapRejected(t *testing.T) {
	_, err := ParseHashlinePatch("PUT 2-4:\n+NEW1\nPUT 3-5:\n+NEW2")
	if err == nil {
		t.Fatal("overlap accepted")
	}
	want := "line 3: anchor line 3 is already targeted by another hunk on line 1."
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("overlap error = %q, want %q", err, want)
	}
}

func TestEditHashlineRejectsOverlapAcrossSections(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	tc.Approver = &countingApprover{decision: Allow}
	path := filepath.Join(tc.Cwd, "two-headers.txt")
	writeFile(t, path, "aaa\nbbb\nccc\n")
	tag := SnapshotTag("aaa\nbbb\nccc\n")
	input := "[" + path + "#" + tag + "]\nPUT 2:\n+X\n[" + path + "#" + tag + "]\nPUT 2:\n+Y\n"
	result := callTool(t, r, "edit", map[string]any{"input": input}, tc)
	if !result.IsError || !strings.Contains(result.Content, "already targeted by another hunk") {
		t.Fatalf("overlap across sections = %+v", result)
	}
	if data, _ := os.ReadFile(path); string(data) != "aaa\nbbb\nccc\n" {
		t.Fatalf("file changed despite the overlap: %q", data)
	}
}

func TestEditHashlineReportsBodyWarnings(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	tc.Approver = &countingApprover{decision: Allow}
	one := filepath.Join(tc.Cwd, "warn-one.txt")
	two := filepath.Join(tc.Cwd, "warn-two.txt")
	writeFile(t, one, "aaa\nbbb\n")
	writeFile(t, two, "ccc\nddd\n")
	input := "[" + one + "#" + SnapshotTag("aaa\nbbb\n") + "]\nPUT 2:\nBBB\n" +
		"[" + two + "#" + SnapshotTag("ccc\nddd\n") + "]\nPUT 2:\nDDD\n"
	result := callTool(t, r, "edit", map[string]any{"input": input}, tc)
	if result.IsError {
		t.Fatalf("hashline edit: %s", result.Content)
	}
	if n := strings.Count(result.Content, bareBodyWarn); n != 1 {
		t.Fatalf("warning appears %d times, want once: %q", n, result.Content)
	}
}

func TestEditMultiFilePreflightIsAtomic(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	tc.Approver = &countingApprover{decision: Allow}
	one := filepath.Join(tc.Cwd, "one.txt")
	two := filepath.Join(tc.Cwd, "two.txt")
	writeFile(t, one, "aaa\n")
	writeFile(t, two, "bbb\n")
	input := "[" + one + "#" + SnapshotTag("aaa\n") + "]\nPUT 1:\n+AAA\n" +
		"[" + two + "#" + SnapshotTag("bbb\n") + "]\nPUT 9:\n+X\n"
	result := callTool(t, r, "edit", map[string]any{"input": input}, tc)
	if !result.IsError || !strings.Contains(result.Content, "outside the file") {
		t.Fatalf("preflight result = %+v", result)
	}
	data, _ := os.ReadFile(one)
	if string(data) != "aaa\n" {
		t.Fatalf("first file changed despite failed preflight: %q", data)
	}
	data, _ = os.ReadFile(two)
	if string(data) != "bbb\n" {
		t.Fatalf("second file changed: %q", data)
	}
}

func TestEditHashlineAbortAndBlankRows(t *testing.T) {
	patch, err := ParseHashlinePatch("PUT 2-2:\n+\n+\n*** Abort\nPUT 9:\n+never")
	if err != nil {
		t.Fatal(err)
	}
	if !patch.Aborted {
		t.Fatal("abort not recorded")
	}
	result, err := ApplyHashlineText("a\nb\nc\n", patch)
	if err != nil {
		t.Fatal(err)
	}
	if result.Text != "a\n\n\nc\n" {
		t.Fatalf("blank rows = %q", result.Text)
	}
}

func TestEditRejectsUnsupportedHashlineSyntaxWithClearError(t *testing.T) {
	cases := []string{"PUT 2*:\n+X", "CUT 2 @a", "2.=2=replacement\n"}
	for _, input := range cases {
		_, err := ParseHashlinePatch(input)
		if err == nil {
			t.Errorf("%q: expected an error", input)
			continue
		}
		if !strings.Contains(err.Error(), "line 1") {
			t.Errorf("%q: error lacks line context: %v", input, err)
		}
	}
}

func TestEditThroughSymlinkUpdatesTarget(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	tc.Approver = &countingApprover{decision: Allow}
	target := filepath.Join(tc.Cwd, "AGENTS.md")
	link := filepath.Join(tc.Cwd, "CLAUDE.md")
	writeFile(t, target, "alpha\n")
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("AGENTS.md", link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	result := callTool(t, r, "edit", map[string]any{"path": link, "old_string": "alpha", "new_string": "beta"}, tc)
	if result.IsError {
		t.Fatalf("edit failed: %s", result.Content)
	}
	info, err := os.Lstat(link)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("link was replaced: %v %v", info, err)
	}
	data, _ := os.ReadFile(target)
	if string(data) != "beta\n" {
		t.Fatalf("target not updated: %q", data)
	}
	if info, _ := os.Stat(target); info.Mode().Perm() != 0o755 {
		t.Fatalf("target mode = %v", info.Mode().Perm())
	}
}

func TestCheckUnchangedRefusesAChangedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.txt")
	writeFile(t, path, "read\n")
	if err := checkUnchanged(path, "read\n"); err != nil {
		t.Fatalf("unchanged file refused: %v", err)
	}
	writeFile(t, path, "someone else\n")
	if err := checkUnchanged(path, "read\n"); err == nil || !strings.Contains(err.Error(), "changed since it was read") {
		t.Fatalf("changed file: err = %v", err)
	}
	if err := checkUnchanged(filepath.Join(t.TempDir(), "gone"), "read\n"); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestEditBatchFailureRestoresEarlierFiles(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	tc.Approver = &countingApprover{decision: Allow}
	a := filepath.Join(tc.Cwd, "a.txt")
	link := filepath.Join(tc.Cwd, "z-link.txt")
	writeFile(t, a, "aaa\n")
	// The link reads a's content, so once a is written the link's commit
	// sees a change and fails.
	if err := os.Symlink(a, link); err != nil {
		t.Skip(err)
	}
	tag := SnapshotTag("aaa\n")
	input := "[" + a + "#" + tag + "]\nPUT 1:\n+AAA\n[" + link + "#" + tag + "]\nPUT 1:\n+BBB\n"
	result := callTool(t, r, "edit", map[string]any{"input": input}, tc)
	if !result.IsError || !strings.Contains(result.Content, "changed since it was read") || !strings.Contains(result.Content, "earlier files in the batch were restored") {
		t.Fatalf("batch failure = %+v", result)
	}
	if data, _ := os.ReadFile(a); string(data) != "aaa\n" {
		t.Fatalf("earlier file not restored: %q", data)
	}
}

func TestRestoreWrittenSkipsFilesChangedByAnotherWriter(t *testing.T) {
	dir := t.TempDir()
	mine := &editTarget{path: filepath.Join(dir, "mine.txt"), display: "mine.txt", original: "old\n", updated: "new\n"}
	theirs := &editTarget{path: filepath.Join(dir, "theirs.txt"), display: "theirs.txt", original: "old\n", updated: "new\n"}
	writeFile(t, mine.path, "new\n")
	writeFile(t, theirs.path, "another writer\n")
	skipped := restoreWritten([]*editTarget{mine, theirs})
	if len(skipped) != 1 || skipped[0] != "theirs.txt" {
		t.Fatalf("skipped = %q", skipped)
	}
	if data, _ := os.ReadFile(mine.path); string(data) != "old\n" {
		t.Fatalf("own write not restored: %q", data)
	}
	if data, _ := os.ReadFile(theirs.path); string(data) != "another writer\n" {
		t.Fatalf("another writer's content clobbered: %q", data)
	}
}

// An old_string written with LF matches a CRLF file, and the new lines take
// the file's ending.
func TestEditReplaceOnCRLFFile(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	path := filepath.Join(tc.Cwd, "dos.bat")
	for _, tt := range []struct {
		old, new, want string
	}{
		{"one\ntwo\n", "1\n2\n", "1\r\n2\r\nthree\r\n"},
		{"two", "2\n2b", "one\r\n2\r\n2b\r\nthree\r\n"},
		{"one\r\ntwo", "1\ntwo", "1\ntwo\r\nthree\r\n"}, // explicit endings are taken as given
	} {
		writeFile(t, path, "one\r\ntwo\r\nthree\r\n")
		r = newRegistry(t)
		result := callTool(t, r, "edit", map[string]any{"path": "dos.bat", "old_string": tt.old, "new_string": tt.new}, tc)
		data, err := os.ReadFile(path)
		if result.IsError || err != nil || string(data) != tt.want {
			t.Errorf("%q -> %q: file = %q, result = %q", tt.old, tt.new, data, result.Content)
		}
	}
}
