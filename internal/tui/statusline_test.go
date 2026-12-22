package tui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
)

func TestRenderStatusLinePresetAndSegmentOptions(t *testing.T) {
	showThinking := false
	cfg := config.StatusLineConfig{
		Configured: true,
		Preset:     "compact",
		SegmentOptions: config.StatusLineOptions{
			Model: config.StatusLineModelOptions{ShowThinkingLevel: &showThinking},
		},
	}
	facts := statusFacts{
		Model:        "acme/custom-model",
		Provider:     "acme",
		Thinking:     "high",
		Role:         "default",
		SessionID:    "2026-12-07-123456-abcd",
		Started:      time.Now().Add(-90 * time.Second),
		Usage:        usageTotals{inputTokens: 1200, outputTokens: 300, cacheReadTokens: 800},
		Cost:         0.0123,
		CostKnown:    true,
		Context:      50000,
		ContextLimit: 100000,
	}
	line := renderStatusLine(cfg, facts, 200)
	for _, want := range []string{"custom-model", "50%", "$0.01"} {
		if !strings.Contains(line, want) {
			t.Fatalf("line %q lacks %q", line, want)
		}
	}
	if strings.Contains(line, "high") {
		t.Fatalf("showThinkingLevel=false leaked thinking: %q", line)
	}
}

func TestRenderStatusLineCustomSegmentsAndGit(t *testing.T) {
	cfg := config.StatusLineConfig{
		Configured:    true,
		Preset:        "custom",
		LeftSegments:  []string{"model", "git", "token_total"},
		RightSegments: []string{"context_total"},
		Separator:     "ascii",
		SegmentOptions: config.StatusLineOptions{
			Git: config.StatusLineGitOptions{
				ShowStaged:    new(true),
				ShowUnstaged:  new(true),
				ShowUntracked: new(false),
			},
		},
	}
	facts := statusFacts{
		Model:        "acme/alpha",
		Git:          &gitFacts{Branch: "main", Staged: 2, Unstaged: 1, Untracked: 3},
		Usage:        usageTotals{inputTokens: 10, outputTokens: 5},
		Context:      1000,
		ContextLimit: 4000,
	}
	line := renderStatusLine(cfg, facts, 200)
	for _, want := range []string{"alpha", "main* +2 ~1", "Σ15", "1k/4k"} {
		if !strings.Contains(line, want) {
			t.Fatalf("line %q lacks %q", line, want)
		}
	}
	if strings.Contains(line, "?3") {
		t.Fatalf("showUntracked=false leaked untracked count: %q", line)
	}
	if !strings.Contains(line, " | ") {
		t.Fatalf("ascii separator missing: %q", line)
	}
}

func TestStatusViewUsesConfiguredStatusLine(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	rt.StatusLine = &config.StatusLineConfig{
		Configured:    true,
		Preset:        "minimal",
		LeftSegments:  []string{"model", "git", "context_pct"},
		RightSegments: []string{"cost"},
		Separator:     "ascii",
	}
	rt.ContextWindow = func() int { return 50000 }
	m := newModel(context.Background(), rt)
	m.width, m.height = 120, 30
	m.contextTokens = 25000
	m.cost, m.costKnown = 0.25, true
	m.git = &gitFacts{Branch: "main", Unstaged: 1}
	m.modelKey = "acme/alpha:high"

	lines := m.statusView(120)
	if len(lines) != 1 {
		t.Fatalf("status lines = %v", lines)
	}
	for _, want := range []string{"alpha", "main* ~1", "50%", "$0.25"} {
		if !strings.Contains(lines[0], want) {
			t.Fatalf("status %q lacks %q", lines[0], want)
		}
	}
}

func TestStatusViewCommandPersistsAcrossTurnBoundary(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	rt.StatusLine = &config.StatusLineConfig{Configured: true, Command: "probe"}
	line := "STLINE-PROBE"
	rt.StatusCommand = func() string { return line }
	m := newModel(context.Background(), rt)
	m.width, m.height = 100, 24

	updated, _ := m.Update(statusRefreshMsg{command: "STLINE-PROBE", session: m.sessionID()})
	m = updated.(*model)
	if got := m.statusView(100); len(got) != 1 || !strings.Contains(got[0], "STLINE-PROBE") {
		t.Fatalf("status after refresh = %v", got)
	}

	updated, _ = m.Update(turnDoneMsg{})
	m = updated.(*model)
	m.addUsage(&agent.Usage{InputTokens: 10, OutputTokens: 2})
	if got := m.statusView(100); len(got) != 1 || !strings.Contains(got[0], "STLINE-PROBE") {
		t.Fatalf("status after turn = %v", got)
	}

	line = ""
	updated, _ = m.Update(statusRefreshMsg{session: m.sessionID()})
	m = updated.(*model)
	if got := m.statusView(100); len(got) != 1 || strings.Contains(got[0], "STLINE-PROBE") || !strings.Contains(got[0], "acme/test") {
		t.Fatalf("status after empty command = %v", got)
	}
}

func TestModelSegmentUsesCatalogNameAndClips(t *testing.T) {
	cfg := config.StatusLineConfig{
		SegmentOptions: config.StatusLineOptions{
			Model: config.StatusLineModelOptions{MaxLength: 26},
		},
	}
	facts := statusFacts{
		Model:     "labs/deepseek-v4.1-flash",
		ModelName: "DeepSeek V4.1 Flash - Labs (acme)",
		Provider:  "acme",
	}
	got := modelSegment(cfg, facts)
	if strings.Contains(got, "labs/") {
		t.Fatalf("model segment used the selector id: %q", got)
	}
	if !strings.Contains(got, "DeepSeek") || !strings.Contains(got, "(acme)") || !strings.Contains(got, "...") {
		t.Fatalf("model segment did not clip the display name: %q", got)
	}
}

func TestCustomStatusShowsWorkingAndFitsWidth(t *testing.T) {
	cfg := config.StatusLineConfig{
		Configured:    true,
		Preset:        "custom",
		LeftSegments:  []string{"mode", "path", "git", "model"},
		RightSegments: []string{"time"},
		Separator:     "pipe",
	}
	facts := statusFacts{
		Model:       "deepseek-v4.1-flash",
		ModelName:   "DeepSeek V4.1 Flash",
		Provider:    "acme",
		Busy:        true,
		TurnStarted: time.Now().Add(-5 * time.Second),
		Cwd:         "/srv/projects/oh-my-pi/native/omp-lite",
		Home:        "/root",
		Git:         &gitFacts{Branch: "feat/native-minimal-core", Unstaged: 32, Untracked: 16},
	}
	line := ellipsizeStyled(renderStatusLine(cfg, facts, 80), 80)
	if !strings.Contains(line, "working") {
		t.Fatalf("busy status lacks the working indicator: %q", line)
	}
	if displayWidth(line) > 80 {
		t.Fatalf("status line is %d cells: %q", displayWidth(line), line)
	}
	for _, want := range []string{"...", "DeepSeek", "feat/"} {
		if !strings.Contains(line, want) {
			t.Fatalf("status line %q lacks %q", line, want)
		}
	}
}

func TestStreamingTextRendersOneRow(t *testing.T) {
	for _, finish := range []string{"done", "turn"} {
		t.Run(finish, func(t *testing.T) {
			rt, _ := newTestRuntime(t, fakeProvider{})
			m := newTestModel(t, rt)
			m.apply(agent.StreamEvent{Type: "text", Delta: "hello"})
			rowsAfterText := len(m.rows)
			if finish == "done" {
				m.apply(agent.StreamEvent{Type: "done"})
			} else {
				send(m, turnDoneMsg{})
			}
			if len(m.rows) != rowsAfterText {
				t.Fatalf("finish duplicated the assistant row: %d -> %d", rowsAfterText, len(m.rows))
			}
			count := 0
			for _, line := range m.bodyLines(80) {
				if strings.Contains(line, "hello") {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("assistant text rendered %d times: %q", count, m.bodyLines(80))
			}
		})
	}
}

func TestStatusLineSkipsEmptySegments(t *testing.T) {
	cfg := config.StatusLineConfig{
		Configured:    true,
		Preset:        "custom",
		LeftSegments:  []string{"model", "git", "context_pct"},
		RightSegments: []string{"cost"},
		Separator:     "ascii",
	}
	facts := statusFacts{Model: "acme/alpha", Context: 10, ContextLimit: 100}
	line := renderStatusLine(cfg, facts, 100)
	if strings.Contains(line, "|  |") {
		t.Fatalf("empty git segment left a blank slot: %q", line)
	}
}

func TestStatusLineSubagentBadge(t *testing.T) {
	cfg := config.StatusLineConfig{
		Configured:    true,
		Preset:        "custom",
		LeftSegments:  []string{"model", "path"},
		RightSegments: []string{"cost"},
		Separator:     "ascii",
	}
	facts := statusFacts{Model: "acme/alpha", Cwd: "/srv/projects/a-long-project-path", Cost: 1.5, CostKnown: true}
	if line := stripANSI(renderStatusLine(cfg, facts, 100)); strings.Contains(line, "👥") {
		t.Fatalf("badge shown with no running subagents: %q", line)
	}
	facts.Subagents = 8
	line := stripANSI(renderStatusLine(cfg, facts, 100))
	if !strings.Contains(line, "👥 8") || strings.Index(line, "👥 8") > strings.Index(line, "$1.50") {
		t.Fatalf("badge missing or not leading the right group: %q", line)
	}
	if narrow := stripANSI(renderStatusLine(cfg, facts, 20)); !strings.Contains(narrow, "👥 8") {
		t.Fatalf("narrow line dropped the badge: %q", narrow)
	}
}

func TestRetryDiscardsPartialAttempt(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.apply(agent.StreamEvent{Type: "text", Delta: "first attempt"})
	m.apply(agent.StreamEvent{Type: "error", Error: "rate limited", Retryable: true})
	m.apply(agent.StreamEvent{Type: "text", Delta: "second attempt"})
	m.apply(agent.StreamEvent{Type: "done"})

	var assistant []string
	for _, row := range m.rows {
		if row.kind == rowAssistant {
			assistant = append(assistant, row.text)
		}
	}
	if len(assistant) != 1 || assistant[0] != "second attempt" {
		t.Fatalf("retry kept the failed attempt: %q", assistant)
	}
}

func TestCustomStatusLineIncludesUsageCluster(t *testing.T) {
	cfg := config.StatusLineConfig{Configured: true, Preset: "custom"}
	facts := statusFacts{
		Model:        "acme/alpha",
		Git:          &gitFacts{Branch: "main", Staged: 2, Unstaged: 1, Untracked: 15, Added: 8245, Removed: 617},
		Thinking:     "high",
		Cwd:          "/srv/projects/oh-my-pi/native/omp-lite",
		Home:         "/root",
		Usage:        usageTotals{inputTokens: 1000, outputTokens: 200, cacheReadTokens: 50},
		Cost:         1,
		CostKnown:    true,
		Context:      5000,
		ContextLimit: 10000,
		Started:      time.Now().Add(-10 * time.Second),
		APIDuration:  10 * time.Second,
	}
	line := stripANSI(renderStatusLine(cfg, facts, 240))
	for _, want := range []string{"native/omp-lite · main*", "acme/alpha ◕", "♨ 50%", "Σ50·1k·200", "$1.00", "⏱ 10s", "⇄ 10s", "✎ +8245·-617"} {
		if !strings.Contains(line, want) {
			t.Fatalf("line %q lacks %q", line, want)
		}
	}
	if strings.Contains(line, "?15") {
		t.Fatalf("custom git segment leaked untracked ? marker: %q", line)
	}
}

// A slow status hook must not get a new process on every tick: one refresh is
// in flight until its result arrives.
func TestStatusRefreshIsSingleFlight(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	if m.refreshStatusCmd() == nil {
		t.Fatal("first refresh was not started")
	}
	if m.refreshStatusCmd() != nil {
		t.Fatal("a second refresh started while one is in flight")
	}
	m.Update(statusRefreshMsg{session: m.sessionID()})
	if m.refreshStatusCmd() == nil {
		t.Fatal("refresh did not restart after the result arrived")
	}
}

func TestPathSegmentAbbreviatesOnlyAtPathBoundary(t *testing.T) {
	for _, tc := range []struct{ cwd, want string }{
		{"/root", "~"},
		{"/root/proj", "~/proj"},
		{"/rootfs/data", "/rootfs/data"},
		{"/rootlab", "/rootlab"},
	} {
		if got := pathSegment(config.StatusLinePathOptions{}, tc.cwd, "/root"); got != tc.want {
			t.Fatalf("pathSegment(%q) = %q, want %q", tc.cwd, got, tc.want)
		}
	}
}

func TestGitFactsBranchOfFreshRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q", "-b", "trunk").CombinedOutput(); err != nil {
		t.Skipf("git init: %v: %s", err, out)
	}
	facts := readGitFacts(dir)
	if facts == nil || facts.Branch != "trunk" {
		t.Fatalf("facts = %+v, want branch trunk", facts)
	}
}

func TestPathSegmentStripsWorkPrefixWithAbbreviate(t *testing.T) {
	strip := true
	options := config.StatusLinePathOptions{StripWorkPrefix: &strip}
	if got := pathSegment(options, "/home/u/work/x/y", "/home/u"); got != "x/y" {
		t.Fatalf("pathSegment = %q, want x/y", got)
	}
	if got := pathSegment(options, "/home/u/other", "/home/u"); got != "~/other" {
		t.Fatalf("pathSegment = %q, want ~/other", got)
	}
}

func TestStatusLineSegmentsStripEscapeSequences(t *testing.T) {
	cfg := config.StatusLineConfig{Configured: true, LeftSegments: []string{"model", "path", "session"}}
	facts := statusFacts{
		Model:     "m",
		ModelName: "evil\x1b]0;owned\x07name",
		Cwd:       "/tmp/a\x1b[2Jb",
		SessionID: "id\x1b]0;x\x07",
	}
	line := renderStatusLine(cfg, facts, 200)
	if strings.Contains(strings.ReplaceAll(line, "\x1b[", ""), "\x1b") || strings.Contains(line, "\x07") || strings.Contains(line, "[2J") {
		t.Fatalf("escape sequence survived: %q", line)
	}
}

func TestAbbreviatePathTruncatesByDisplayWidth(t *testing.T) {
	path := "/" + strings.Repeat("日本語", 6) + "/" + strings.Repeat("中文", 12)
	got := abbreviatePath(path, 36)
	if w := displayWidth(got); w > 36 {
		t.Fatalf("width %d exceeds 36: %q", w, got)
	}
	if strings.ContainsRune(got, 0) || !strings.HasSuffix(got, "…") {
		t.Fatalf("unexpected result %q", got)
	}
}

// A git that hangs, with a child that keeps its output pipe open after the
// kill, must still return at the deadline.
func TestRunGitBoundedEnforcesDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	bin := t.TempDir()
	script := "#!/bin/sh\nsleep 2 &\nexec sleep 3\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	start := time.Now()
	if _, ok := runGitBounded(t.TempDir(), nil, "status"); ok {
		t.Fatal("hung git reported success")
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("runGitBounded took %v, want about 750ms", elapsed)
	}
}

// A finished turn is marked ■ and a running one counts seconds past a minute.
func TestStatusLineTurnTimers(t *testing.T) {
	facts := statusFacts{Started: time.Now(), LastTurn: 125 * time.Second}
	cfg := config.StatusLineConfig{}
	if got := stripANSI(renderSegment("time_spent", cfg, facts)); !strings.HasSuffix(got, " ■2m05s") {
		t.Fatalf("finished turn = %q", got)
	}
	facts.Busy, facts.TurnStarted = true, time.Now().Add(-83*time.Second)
	if got := stripANSI(renderSegment("mode", cfg, facts)); got != "● working 1m23s" {
		t.Fatalf("running turn = %q", got)
	}
	if got := stripANSI(renderSegment("time_spent", cfg, facts)); strings.Contains(got, "■") {
		t.Fatalf("running turn shows the finished marker: %q", got)
	}
}

// A branch named like the directory next to it shows only its dirty mark.
func TestStatusLineBranchNamedLikeDirectory(t *testing.T) {
	cfg := config.StatusLineConfig{Preset: "custom", LeftSegments: []string{"path", "git", "model"}, RightSegments: []string{"pr"}}
	facts := statusFacts{Model: "acme/a", Cwd: "/src/native", Git: &gitFacts{Branch: "native", Unstaged: 1}}
	line := func() string { return stripANSI(renderStatusLine(cfg, facts, 100)) }
	if got := line(); got != "/src/native* | acme/a" {
		t.Fatalf("dirty = %q", got)
	}
	facts.Git = &gitFacts{Branch: "native"}
	if got := line(); got != "/src/native | acme/a" {
		t.Fatalf("clean = %q", got)
	}
	facts.Git = &gitFacts{Branch: "main", Unstaged: 1}
	if got := line(); got != "/src/native · main* | acme/a" {
		t.Fatalf("other branch = %q", got)
	}
	cfg.LeftSegments = []string{"git", "model"}
	facts.Git = &gitFacts{Branch: "native", Unstaged: 1}
	if got := line(); got != "native* | acme/a" {
		t.Fatalf("no path segment = %q", got)
	}
}

func TestAbbreviatePathKeepsTrailingDirsThatFit(t *testing.T) {
	for _, tc := range []struct{ path, want string }{
		{"~/a/b", "~/a/b"},
		{"/srv/projects/oh-my-pi/native/omp-lite", "/…/oh-my-pi/native/omp-lite"},
		{"~/clients/telkom-enterprise/operating-model", "~/…/operating-model"},
		{"~/x/a-very-long-directory-name-that-overflows", "~/…/a-very-long-directory-nam…"},
	} {
		if got := abbreviatePath(tc.path, 30); got != tc.want {
			t.Errorf("abbreviatePath(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestGitFactsDetachedHeadShowsCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	dir := t.TempDir()
	git := func(args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "trunk")
	git("commit", "-q", "--allow-empty", "-m", "one")
	git("checkout", "-q", "--detach")
	want := git("rev-parse", "HEAD")[:7]
	if facts := readGitFacts(dir); facts == nil || facts.Branch != want {
		t.Fatalf("facts = %+v, want commit %s", facts, want)
	}
}

// Without any cached tokens the context glyph does not claim a warm cache.
func TestContextGlyphShowsCacheUse(t *testing.T) {
	facts := statusFacts{Context: 10, ContextLimit: 100}
	if got := stripANSI(renderSegment("context_pct", config.StatusLineConfig{}, facts)); got != "▤ 10%" {
		t.Fatalf("no cache = %q", got)
	}
	facts.Usage.cacheWriteTokens = 5
	if got := stripANSI(renderSegment("context_pct", config.StatusLineConfig{}, facts)); got != "♨ 10%" {
		t.Fatalf("cached = %q", got)
	}
}
