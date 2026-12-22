package tools

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func setupGlobTree(t *testing.T) *Context {
	t.Helper()
	tc := testContext(t)
	files := []string{
		"src/main.go",
		"src/util/helpers.go",
		"src/util/helpers_test.go",
		"docs/readme.md",
		".hidden/secret.go",
		"ignored/generated.go",
	}
	for _, file := range files {
		writeFile(t, filepath.Join(tc.Cwd, filepath.FromSlash(file)), "x")
	}
	writeFile(t, filepath.Join(tc.Cwd, ".gitignore"), "ignored/\n")
	return tc
}

func TestGlobPatternsAndOrdering(t *testing.T) {
	r := newRegistry(t)
	tc := setupGlobTree(t)
	result := callTool(t, r, "glob", map[string]any{"pattern": "**/*.go"}, tc)
	if result.IsError {
		t.Fatal(result.Content)
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(result.Content), "\n") {
		if line != "" && !strings.HasPrefix(line, "(") {
			lines = append(lines, line)
		}
	}
	if !strings.Contains(result.Content, "src/main.go") {
		t.Fatalf("src/main.go missing: %v", lines)
	}
	for i := 1; i < len(lines); i++ {
		if lines[i] < lines[i-1] {
			t.Fatalf("results are not sorted: %v", lines)
		}
	}
	if strings.Contains(result.Content, "ignored/generated.go") {
		t.Errorf(".gitignore not honoured: %v", lines)
	}
	if !strings.Contains(result.Content, ".hidden/secret.go") {
		t.Errorf("glob should include hidden files by default: %v", lines)
	}
	if !strings.Contains(result.Content, "helpers_test.go") {
		t.Errorf("test file missing: %v", lines)
	}
}

func TestGlobHiddenAndLimit(t *testing.T) {
	r := newRegistry(t)
	tc := setupGlobTree(t)
	result := callTool(t, r, "glob", map[string]any{"pattern": "**/*.go", "hidden": true, "gitignore": false}, tc)
	if !strings.Contains(result.Content, ".hidden/secret.go") || !strings.Contains(result.Content, "ignored/generated.go") {
		t.Fatalf("hidden/gitignore toggles: %v", result.Content)
	}
	result = callTool(t, r, "glob", map[string]any{"pattern": "**/*.go", "hidden": false}, tc)
	if strings.Contains(result.Content, ".hidden") {
		t.Fatalf("hidden=false still listed dotfiles: %v", result.Content)
	}
	result = callTool(t, r, "glob", map[string]any{"pattern": "**/*.go", "limit": 2}, tc)
	if !strings.Contains(result.Content, "more matches") {
		t.Fatalf("limit note missing: %v", result.Content)
	}
}

func TestGlobBasenameAndDirectory(t *testing.T) {
	r := newRegistry(t)
	tc := setupGlobTree(t)
	result := callTool(t, r, "glob", map[string]any{"pattern": "*.md"}, tc)
	if !strings.Contains(result.Content, "docs/readme.md") {
		t.Fatalf("basename pattern: %v", result.Content)
	}
	result = callTool(t, r, "glob", map[string]any{"pattern": "src"}, tc)
	if !strings.Contains(result.Content, "src") {
		t.Fatalf("directory match: %v", result.Content)
	}
	result = callTool(t, r, "glob", map[string]any{"pattern": "*.go", "path": filepath.Join(tc.Cwd, "src")}, tc)
	if !strings.Contains(result.Content, "src/main.go") {
		t.Fatalf("scoped walk: %v", result.Content)
	}
}

func TestGlobFileRootReportsTheFileItself(t *testing.T) {
	r := newRegistry(t)
	tc := setupGlobTree(t)
	result := callTool(t, r, "glob", map[string]any{"pattern": "main.go", "path": filepath.Join(tc.Cwd, "src", "main.go")}, tc)
	if got := strings.TrimSpace(result.Content); got != "src/main.go" {
		t.Fatalf("file root result = %q, want src/main.go", got)
	}
}

func TestGlobNestedGitignoreDoesNotHideItsOwnDirectory(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	writeFile(t, filepath.Join(tc.Cwd, "sub", ".gitignore"), "*\n!README.md\n")
	writeFile(t, filepath.Join(tc.Cwd, "sub", "README.md"), "x")
	writeFile(t, filepath.Join(tc.Cwd, "sub", "other.txt"), "x")
	result := callTool(t, r, "glob", map[string]any{"pattern": "sub/*"}, tc)
	if !strings.Contains(result.Content, "sub/README.md") || strings.Contains(result.Content, "sub/other.txt") {
		t.Fatalf("nested .gitignore result = %q", result.Content)
	}
}

func TestMatchSegmentManyStarsStaysFast(t *testing.T) {
	pattern := strings.Repeat("a*", 11) + "b"
	name := strings.Repeat("a", 40)
	start := time.Now()
	if matchSegment(pattern, name) {
		t.Fatal("pattern without a matching tail matched")
	}
	if !matchSegment(pattern, name+"b") {
		t.Fatal("pattern with a matching tail did not match")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("matching took %s", elapsed)
	}
}

func TestMatchGlobSegmentsManyDoubleStarsStaysFast(t *testing.T) {
	pattern := strings.Split(strings.Repeat("**/", 9)+"b", "/")
	deep := strings.Split(strings.TrimSuffix(strings.Repeat("a/", 40), "/"), "/")
	start := time.Now()
	if matchGlobSegments(pattern, deep) {
		t.Fatal("pattern without a matching tail matched")
	}
	if !matchGlobSegments(pattern, append(deep, "b")) {
		t.Fatal("pattern with a matching tail did not match")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("matching took %s", elapsed)
	}
}

func TestGlobTrailingSlashMatchesDirectoriesOnly(t *testing.T) {
	r := newRegistry(t)
	tc := setupGlobTree(t)
	result := callTool(t, r, "glob", map[string]any{"pattern": "src/"}, tc)
	if !strings.HasPrefix(result.Content, "src\n") || strings.Contains(result.Content, "src/") {
		t.Fatalf("src/ result = %q, want just the src directory", result.Content)
	}
	result = callTool(t, r, "glob", map[string]any{"pattern": "**/"}, tc)
	for _, want := range []string{"docs", "src", "src/util"} {
		if !strings.Contains(result.Content, want+"\n") {
			t.Errorf("**/ result misses %s: %q", want, result.Content)
		}
	}
	if strings.Contains(result.Content, ".go") || strings.Contains(result.Content, ".md") {
		t.Errorf("**/ listed files: %q", result.Content)
	}
}

func TestGlobHonoursGitignoreAboveTheSearchRoot(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	if err := os.Mkdir(filepath.Join(tc.Cwd, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(tc.Cwd, ".gitignore"), "dist/\n*.log\n")
	writeFile(t, filepath.Join(tc.Cwd, "pkg", "keep.go"), "x")
	writeFile(t, filepath.Join(tc.Cwd, "pkg", "dist", "gen.go"), "x")
	writeFile(t, filepath.Join(tc.Cwd, "pkg", "run.log"), "x")
	pkg := filepath.Join(tc.Cwd, "pkg")
	result := callTool(t, r, "glob", map[string]any{"pattern": "**/*", "path": pkg}, tc)
	if !strings.Contains(result.Content, "keep.go") || strings.Contains(result.Content, "gen.go") || strings.Contains(result.Content, "run.log") {
		t.Fatalf("ancestor .gitignore not applied: %q", result.Content)
	}
	// A root the ancestor rules ignore was asked for by name and is searched.
	result = callTool(t, r, "glob", map[string]any{"pattern": "*.go", "path": filepath.Join(pkg, "dist")}, tc)
	if !strings.Contains(result.Content, "gen.go") {
		t.Fatalf("explicit ignored root hidden: %q", result.Content)
	}
}

func TestGlobPermissionErrorDoesNotAbortScan(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root; permission bits are not enforced")
	}
	r := newRegistry(t)
	tc := setupGlobTree(t)
	locked := filepath.Join(tc.Cwd, "locked")
	if err := os.Mkdir(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	result := callTool(t, r, "glob", map[string]any{"pattern": "**/*.go"}, tc)
	if result.IsError || !strings.Contains(result.Content, "src/main.go") {
		t.Fatalf("scan aborted on permission error: %+v", result)
	}
}

// A root that is a symlink to a directory (a $PWD reached through a link, or
// such a path argument) is searched like the directory itself.
func TestSearchThroughSymlinkedRoot(t *testing.T) {
	base := t.TempDir()
	writeFile(t, filepath.Join(base, "real", "sub", "a.go"), "needle\n")
	writeFile(t, filepath.Join(base, "real", "skip", "b.go"), "needle\n")
	writeFile(t, filepath.Join(base, "real", ".gitignore"), "skip/\n")
	link := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(base, "real"), link); err != nil {
		t.Skip("symlinks unavailable: ", err)
	}
	r := newRegistry(t)
	for _, tt := range []struct {
		cwd, path, prefix string
	}{
		{link, "", ""},
		{base, "link", "link/"},
	} {
		tc := &Context{Cwd: tt.cwd, Root: tt.cwd}
		args := func(pattern string) map[string]any {
			m := map[string]any{"pattern": pattern}
			if tt.path != "" {
				m["path"] = tt.path
			}
			return m
		}
		found := callTool(t, r, "grep", args("needle"), tc)
		if found.IsError || !strings.Contains(found.Content, tt.prefix+"sub/a.go:1:needle\n") || strings.Contains(found.Content, "b.go") {
			t.Errorf("grep path=%q: %q", tt.path, found.Content)
		}
		listed := callTool(t, r, "glob", args("**/*.go"), tc)
		if listed.IsError || !strings.HasPrefix(listed.Content, tt.prefix+"sub/a.go\n") || strings.Contains(listed.Content, "b.go") {
			t.Errorf("glob path=%q: %q", tt.path, listed.Content)
		}
	}
}

// {a,b} alternatives match in the glob pattern and in grep's glob filter.
func TestGlobBraces(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a.ts", "b.tsx", "c.go", "src/d.ts", "lib/e.go", "{x}.md", "f.md"} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("needle\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		pattern string
		want    []string
	}{
		{"*.{ts,tsx}", []string{"a.ts", "b.tsx", "src/d.ts"}},
		{"{src,lib}/*", []string{"lib/e.go", "src/d.ts"}},
		{"*.{t{s,sx},md}", []string{"a.ts", "b.tsx", "f.md", "src/d.ts", "{x}.md"}},
		{"{x}.md", []string{"{x}.md"}},
		{"[{]x}.md", []string{"{x}.md"}},
	} {
		matcher, err := newGlobMatcher(tt.pattern)
		if err != nil {
			t.Fatalf("%q: %v", tt.pattern, err)
		}
		var got []string
		for _, name := range []string{"a.ts", "b.tsx", "c.go", "f.md", "lib/e.go", "src/d.ts", "{x}.md"} {
			if matcher.match(name, false) {
				got = append(got, name)
			}
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("%q matched %q, want %q", tt.pattern, got, tt.want)
		}
	}
	if _, err := newGlobMatcher(strings.Repeat("{a,b}", 20)); err == nil {
		t.Error("a pattern with a million alternatives was accepted")
	}
	tc := &Context{Cwd: root}
	for _, call := range []struct {
		handler Handler
		args    string
	}{
		{&globHandler{}, `{"pattern":"*.{ts,tsx}"}`},
		{&grepHandler{}, `{"pattern":"needle","glob":"*.{ts,tsx}"}`},
	} {
		result, err := call.handler.Execute(context.Background(), []byte(call.args), tc)
		if err != nil || !strings.Contains(result.Content, "b.tsx") || strings.Contains(result.Content, "c.go") {
			t.Errorf("%s = %q, %v", call.args, result.Content, err)
		}
	}
}

// As in git, `dir/**` ignores the contents of dir, not dir itself, so a later
// `!` rule still applies; a search that names dir still searches it.
func TestGitignoreTrailingDoubleStar(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, ".git", "HEAD"), "ref\n")
	writeFile(t, filepath.Join(root, ".gitignore"), "logs/**\n!logs/README.md\n")
	writeFile(t, filepath.Join(root, "logs", "README.md"), "needle\n")
	writeFile(t, filepath.Join(root, "logs", "app.log"), "needle\n")
	writeFile(t, filepath.Join(root, "logs", "old", "app.log"), "needle\n")
	r := newRegistry(t)
	tc := &Context{Cwd: root, Root: root}
	found := callTool(t, r, "grep", map[string]any{"pattern": "needle"}, tc)
	if found.IsError || !strings.Contains(found.Content, "logs/README.md:1:needle") || strings.Contains(found.Content, "app.log") {
		t.Errorf("grep = %q", found.Content)
	}
	files := callTool(t, r, "glob", map[string]any{"pattern": "**/*.*"}, tc)
	if files.IsError || !strings.Contains(files.Content, "logs/README.md") || strings.Contains(files.Content, "app.log") {
		t.Errorf("glob = %q", files.Content)
	}
	named := callTool(t, r, "grep", map[string]any{"pattern": "needle", "path": "logs"}, tc)
	if named.IsError || !strings.Contains(named.Content, "app.log") {
		t.Errorf("grep logs = %q", named.Content)
	}
}
