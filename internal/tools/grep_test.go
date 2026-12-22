package tools

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"omp-lite/internal/agent"
)

func grepTree(t *testing.T) *Context {
	t.Helper()
	tc := testContext(t)
	writeFile(t, filepath.Join(tc.Cwd, "a.go"), "package a\n\nfunc Alpha() {}\nfunc beta() {}\n")
	writeFile(t, filepath.Join(tc.Cwd, "b.go"), "package b\n\n// Alpha appears here\nvar Beta = 1\n")
	writeFile(t, filepath.Join(tc.Cwd, "notes.md"), "alpha lower\n")
	writeFile(t, filepath.Join(tc.Cwd, "bin.dat"), "Alpha\x00binary")
	writeFile(t, filepath.Join(tc.Cwd, ".hidden.go"), "Alpha hidden\n")
	writeFile(t, filepath.Join(tc.Cwd, ".gitignore"), "ignored/\n")
	writeFile(t, filepath.Join(tc.Cwd, "ignored", "gen.go"), "Alpha generated\n")
	return tc
}

func TestGrepRegexAndLineNumbers(t *testing.T) {
	r := newRegistry(t)
	tc := grepTree(t)
	result := callTool(t, r, "grep", map[string]any{"pattern": "Alpha", "path": tc.Cwd}, tc)
	if result.IsError {
		t.Fatal(result.Content)
	}
	for _, want := range []string{"a.go:3:func Alpha() {}", "b.go:3:// Alpha appears here"} {
		if !strings.Contains(result.Content, want) {
			t.Errorf("missing %q in %q", want, result.Content)
		}
	}
	if strings.Contains(result.Content, "bin.dat") {
		t.Error("binary file searched")
	}
	if strings.Contains(result.Content, "hidden.go") || strings.Contains(result.Content, "gen.go") {
		t.Errorf("hidden/gitignored files searched: %q", result.Content)
	}
}

func TestGrepCaseLiteralAndGlobType(t *testing.T) {
	r := newRegistry(t)
	tc := grepTree(t)
	result := callTool(t, r, "grep", map[string]any{"pattern": "alpha", "path": tc.Cwd}, tc)
	if !strings.Contains(result.Content, "notes.md:1:alpha lower") {
		t.Fatalf("case-insensitive default: %q", result.Content)
	}
	result = callTool(t, r, "grep", map[string]any{"pattern": "Alpha", "path": tc.Cwd, "case": true}, tc)
	if strings.Contains(result.Content, "notes.md") {
		t.Fatalf("case-sensitive search matched: %q", result.Content)
	}
	result = callTool(t, r, "grep", map[string]any{"pattern": "a.b", "path": tc.Cwd, "literal": true}, tc)
	if strings.Contains(result.Content, "a.go") {
		t.Fatalf("literal regex wildcard: %q", result.Content)
	}
	result = callTool(t, r, "grep", map[string]any{"pattern": "Alpha", "path": tc.Cwd, "glob": "*.go", "type": "go"}, tc)
	if !strings.Contains(result.Content, "a.go") {
		t.Fatalf("glob/type filter: %q", result.Content)
	}
}

func TestCollectMatchesHugeContext(t *testing.T) {
	lines := []string{"a", "b", "hit", "d"}
	matches, _ := collectMatches(lines, regexp.MustCompile("hit"), 1<<60, math.MaxInt)
	if len(matches) != len(lines) {
		t.Fatalf("got %d lines, want %d", len(matches), len(lines))
	}
}

func TestGrepContextCountAndFiles(t *testing.T) {
	r := newRegistry(t)
	tc := grepTree(t)
	result := callTool(t, r, "grep", map[string]any{"pattern": "Alpha", "path": filepath.Join(tc.Cwd, "a.go"), "before": 1, "after": 1}, tc)
	if !strings.Contains(result.Content, "a.go-2:") || !strings.Contains(result.Content, "a.go:3:") {
		t.Fatalf("context output: %q", result.Content)
	}
	result = callTool(t, r, "grep", map[string]any{"pattern": "Alpha", "path": tc.Cwd, "count": true}, tc)
	if !strings.Contains(result.Content, "a.go:1") || !strings.Contains(result.Content, "3 matches in 3 files") {
		t.Fatalf("count output: %q", result.Content)
	}
	result = callTool(t, r, "grep", map[string]any{"pattern": "Alpha", "path": tc.Cwd, "files": true}, tc)
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(result.Content), "\n") {
		if line != "" && !strings.HasPrefix(line, "(") {
			lines = append(lines, line)
		}
	}
	if len(lines) != 3 {
		t.Fatalf("files output = %v", result.Content)
	}
	for _, line := range lines {
		if strings.Contains(line, ":") {
			t.Errorf("file-list line contains a match: %q", line)
		}
	}
}

func TestGrepPaginationSkip(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	for i := range 25 {
		writeFile(t, filepath.Join(tc.Cwd, "f"+string(rune('a'+i))+".txt"), "needle\n")
	}
	result := callTool(t, r, "grep", map[string]any{"pattern": "needle", "path": tc.Cwd}, tc)
	if !strings.Contains(result.Content, "use skip=20 for the next page") {
		t.Fatalf("pagination note missing: %q", tail(result.Content, 300))
	}
	result = callTool(t, r, "grep", map[string]any{"pattern": "needle", "path": tc.Cwd, "skip": 24}, tc)
	if !strings.Contains(result.Content, "showing files 25-25 of 25") {
		t.Fatalf("skip page: %q", tail(result.Content, 300))
	}
}

func TestGrepRejectsLookaroundAndBackreferences(t *testing.T) {
	r := newRegistry(t)
	tc := grepTree(t)
	for _, pattern := range []string{"foo(?=bar)", "(?<=x)y", `(a)\1`} {
		result := callTool(t, r, "grep", map[string]any{"pattern": pattern, "path": tc.Cwd}, tc)
		if !result.IsError || !strings.Contains(result.Content, "RE2") {
			t.Errorf("pattern %q = %+v", pattern, result)
		}
	}
}

func TestGrepAllowsEscapedBackslashBeforeDigit(t *testing.T) {
	for _, pattern := range []string{`\\1`, `a\\\\2`} {
		if hasUnsupportedRegex(pattern, false) {
			t.Errorf("hasUnsupportedRegex(%q) = true, want false", pattern)
		}
	}
	for _, pattern := range []string{`(a)\1`, `(a)\\\1`} {
		if !hasUnsupportedRegex(pattern, false) {
			t.Errorf("hasUnsupportedRegex(%q) = false, want true", pattern)
		}
	}
}

func TestGrepReportsUnreadableFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root; permission bits are not enforced")
	}
	r := newRegistry(t)
	tc := grepTree(t)
	locked := filepath.Join(tc.Cwd, "locked.txt")
	writeFile(t, locked, "Alpha secret\n")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o644) })
	result := callTool(t, r, "grep", map[string]any{"pattern": "Alpha", "path": tc.Cwd}, tc)
	if !strings.Contains(result.Content, "(1 files could not be read)") {
		t.Fatalf("unreadable file not reported: %q", result.Content)
	}
}

func TestGrepHonoursGitignoreAboveTheSearchRoot(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	if err := os.Mkdir(filepath.Join(tc.Cwd, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(tc.Cwd, ".gitignore"), "dist/\n")
	writeFile(t, filepath.Join(tc.Cwd, "pkg", "keep.go"), "Alpha\n")
	writeFile(t, filepath.Join(tc.Cwd, "pkg", "dist", "gen.go"), "Alpha\n")
	result := callTool(t, r, "grep", map[string]any{"pattern": "Alpha", "path": filepath.Join(tc.Cwd, "pkg")}, tc)
	if !strings.Contains(result.Content, "keep.go") || strings.Contains(result.Content, "gen.go") {
		t.Fatalf("ancestor .gitignore not applied: %q", result.Content)
	}
}

func TestGrepLargeFileWindowAndInvalidUTF8(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	big := strings.Repeat("filler line\n", grepMaxFileBytes/8)
	big += "needle at the end\n"
	writeFile(t, filepath.Join(tc.Cwd, "big.txt"), big)
	if err := os.WriteFile(filepath.Join(tc.Cwd, "bad.txt"), []byte("needle\xff\xfe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	result := callTool(t, r, "grep", map[string]any{"pattern": "needle", "path": tc.Cwd}, tc)
	if result.IsError {
		t.Fatal(result.Content)
	}
	if strings.Contains(result.Content, "big.txt:") {
		t.Errorf("match beyond the file window reported: %q", result.Content)
	}
	if !strings.Contains(result.Content, "leading window") {
		t.Errorf("large-file note missing: %q", tail(result.Content, 300))
	}
}

func TestGrepSkipsNonRegularFiles(t *testing.T) {
	r := newRegistry(t)
	tc := grepTree(t)
	if err := mkfifo(filepath.Join(tc.Cwd, "pipe.fifo")); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	done := make(chan agent.ToolResult, 1)
	go func() {
		done <- callTool(t, r, "grep", map[string]any{"pattern": "Alpha", "path": tc.Cwd}, tc)
	}()
	select {
	case result := <-done:
		if result.IsError || !strings.Contains(result.Content, "a.go:3:func Alpha() {}") {
			t.Fatalf("grep result: %+v", result)
		}
		if !strings.Contains(result.Content, "1 non-regular files skipped") {
			t.Errorf("skip summary missing: %q", result.Content)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("grep blocked on a FIFO")
	}
}

func TestGrepReportsMatchCaps(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	writeFile(t, filepath.Join(tc.Cwd, "big.txt"), strings.Repeat("needle\n", grepMatchCapPerFile+10))
	result := callTool(t, r, "grep", map[string]any{"pattern": "needle", "path": tc.Cwd}, tc)
	if result.IsError || !strings.Contains(result.Content, "narrow the pattern") {
		t.Fatalf("per-file cap not reported: %q", tail(result.Content, 200))
	}

	tc = testContext(t)
	for i := 0; i < 5; i++ {
		writeFile(t, filepath.Join(tc.Cwd, fmt.Sprintf("f%d.txt", i)), strings.Repeat("needle\n", grepMaxMatches/4))
	}
	result = callTool(t, r, "grep", map[string]any{"pattern": "needle", "path": tc.Cwd}, tc)
	if result.IsError || !strings.Contains(result.Content, "narrow the pattern") {
		t.Fatalf("total cap not reported: %q", tail(result.Content, 200))
	}

	tc = testContext(t)
	writeFile(t, filepath.Join(tc.Cwd, "few.txt"), "needle\nneedle\n")
	result = callTool(t, r, "grep", map[string]any{"pattern": "needle", "path": tc.Cwd}, tc)
	if strings.Contains(result.Content, "narrow the pattern") {
		t.Fatalf("uncapped search reported a cap: %q", result.Content)
	}
}

func TestGrepCountExcludesContextLines(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	writeFile(t, filepath.Join(tc.Cwd, "ctx.txt"), "a\nb\nneedle\nc\nd\n")
	result := callTool(t, r, "grep", map[string]any{"pattern": "needle", "path": tc.Cwd, "count": true, "before": 2, "after": 2}, tc)
	if !strings.Contains(result.Content, "ctx.txt:1\n") || !strings.Contains(result.Content, "1 matches in 1 files") {
		t.Fatalf("count output: %q", result.Content)
	}
	result = callTool(t, r, "grep", map[string]any{"pattern": "needle", "path": tc.Cwd, "before": 2, "after": 2}, tc)
	if !strings.Contains(result.Content, "1 matches in 1 files") {
		t.Fatalf("summary: %q", result.Content)
	}
}

func TestGrepHidesContextOfMatchesBeyondDisplayCap(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	writeFile(t, filepath.Join(tc.Cwd, "many.txt"), strings.Repeat("needle\nfiller\n", 30))
	result := callTool(t, r, "grep", map[string]any{"pattern": "needle", "path": tc.Cwd, "after": 1}, tc)
	if result.IsError {
		t.Fatal(result.Content)
	}
	// Ten matches are shown (lines 1, 3, ... 19) plus the context line after the last one.
	if !strings.Contains(result.Content, "many.txt-20:filler") {
		t.Fatalf("context of the last shown match missing: %q", result.Content)
	}
	for _, hidden := range []string{"many.txt-22:", "many.txt-24:", "many.txt-60:"} {
		if strings.Contains(result.Content, hidden) {
			t.Fatalf("context of a hidden match printed (%s): %q", hidden, result.Content)
		}
	}
}

func TestGrepDoesNotFollowSymlinksOutOfRoot(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	tc.Root = tc.Cwd
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.txt"), "needle secret\n")
	writeFile(t, filepath.Join(tc.Cwd, "inside.txt"), "needle inside\n")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(tc.Cwd, "link.txt")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(tc.Cwd, "linkdir")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	result := callTool(t, r, "grep", map[string]any{"pattern": "needle", "path": tc.Cwd}, tc)
	if result.IsError || !strings.Contains(result.Content, "inside.txt:1:needle inside") {
		t.Fatalf("grep result: %+v", result)
	}
	if strings.Contains(result.Content, "secret") {
		t.Fatalf("grep followed a symlink out of the root: %q", result.Content)
	}
}

// A long line is cut to a window around its match, so one minified file cannot
// fill the result.
func TestGrepCutsLongLines(t *testing.T) {
	root := t.TempDir()
	long := strings.Repeat("é", 4000) + "needle" + strings.Repeat("y", 8000)
	writeFile(t, filepath.Join(root, "app.min.js"), strings.Repeat("c", 3000)+"\n"+long+"\nneedle\n")
	result := callTool(t, newRegistry(t), "grep", map[string]any{"pattern": "needle", "before": 1, "after": 1, "path": "app.min.js"}, &Context{Cwd: root, Root: root})
	if result.IsError || !utf8.ValidString(result.Content) || len(result.Content) > 3*600 {
		t.Fatalf("error=%v, %d bytes", result.IsError, len(result.Content))
	}
	for _, want := range []string{"app.min.js-1:ccc", "ccc…\n", "app.min.js:2:…é", "éneedley", "yyy…\n", "app.min.js:3:needle\n"} {
		if !strings.Contains(result.Content, want) {
			t.Errorf("no %q in %q", want, result.Content)
		}
	}
}

// The line is redacted before it is cut: a cut key has lost the prefix that
// marks it as one.
func TestGrepRedactsBeforeCutting(t *testing.T) {
	root := t.TempDir()
	key := "sk-ant-api03-" + strings.Repeat("aB3dE6gH", 12)
	writeFile(t, filepath.Join(root, "app.log"), strings.Repeat("x", 2000)+" "+key+strings.Repeat(" ", 70)+"needle"+strings.Repeat(" y", 1000)+"\n")
	tc := &Context{Cwd: root, Root: root, Redact: func(text string) string { return strings.ReplaceAll(text, key, "<hidden>") }}
	result := callTool(t, newRegistry(t), "grep", map[string]any{"pattern": "needle", "path": "app.log"}, tc)
	if strings.Contains(result.Content, "aB3dE6gH") || !strings.Contains(result.Content, "needle") {
		t.Fatalf("content = %q", result.Content)
	}
}
