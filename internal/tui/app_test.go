package tui

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/loop"
	"omp-lite/internal/provider"
	"omp-lite/internal/secrets"
	"omp-lite/internal/session"
	"omp-lite/internal/tools"
)

// --- helpers ----------------------------------------------------------------

type fakeProvider struct {
	text   string
	chunks int
	usage  *agent.Usage
}

func (p fakeProvider) Stream(ctx context.Context, req provider.Request) error {
	chunks := p.chunks
	if chunks < 1 {
		chunks = 1
	}
	for range chunks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if p.text != "" {
			if err := req.Stream(agent.StreamEvent{Type: "text", Delta: p.text}); err != nil {
				return err
			}
		}
	}
	if p.usage != nil {
		return req.Stream(agent.StreamEvent{Type: "usage", Usage: p.usage})
	}
	return nil
}

func newTestRuntime(t *testing.T, p provider.Provider) (*Runtime, *session.Session) {
	t.Helper()
	sess, err := session.Create(session.Options{Root: t.TempDir(), Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	model := config.ResolvedModel{Key: "acme/test", Provider: "acme", Model: "test"}
	turnLoop, err := loop.NewLoop(loop.Deps{
		Config:  &config.Config{},
		Model:   model,
		Session: sess,
		Tools:   tools.NewRegistry(),
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) {
			return p, nil
		},
	})
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	return &Runtime{
		Loop:      turnLoop,
		Session:   sess,
		ModelName: func() string { return model.Key },
		SetModel:  func(key string) (string, error) { return key, nil },
	}, sess
}

func newTestModel(t *testing.T, rt *Runtime) *model {
	t.Helper()
	m := newModel(context.Background(), rt)
	m.width, m.height = 80, 24
	return m
}

func send(m *model, msg tea.Msg) {
	m.Update(msg)
}

// sendCmd also runs the command a handler returns, for synchronous test
// messages such as history results. Never used for turn commands.
func sendCmd(m *model, msg tea.Msg) {
	_, cmd := m.Update(msg)
	if cmd == nil {
		return
	}
	if next := cmd(); next != nil {
		m.Update(next)
	}
}

func typeText(m *model, text string) {
	for _, r := range text {
		if r == '\n' {
			send(m, tea.KeyMsg{Type: tea.KeyCtrlJ})
			continue
		}
		if r == ' ' {
			send(m, tea.KeyMsg{Type: tea.KeySpace})
			continue
		}
		send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
}

func press(m *model, kind tea.KeyType) { send(m, tea.KeyMsg{Type: kind}) }

func drainTurn(t *testing.T, m *model) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg := <-m.events:
			m.Update(msg)
			if _, ok := msg.(turnDoneMsg); ok {
				return
			}
		case <-deadline:
			t.Fatal("turn did not finish")
		}
	}
}

func userMessages(t *testing.T, sess *session.Session) []string {
	t.Helper()
	records, err := sess.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	var out []string
	for _, record := range records {
		if record.Message == nil || record.Message.Role != agent.RoleUser {
			continue
		}
		for _, part := range record.Message.Content {
			if part.Type == "text" {
				out = append(out, part.Text)
			}
		}
	}
	return out
}

func plainView(m *model) []string {
	return strings.Split(stripANSI(m.View()), "\n")
}

// --- TUI-01 -----------------------------------------------------------------

func TestMultilineSubmitSendsBothLines(t *testing.T) {
	rt, sess := newTestRuntime(t, fakeProvider{text: "streamed answer"})
	m := newTestModel(t, rt)

	typeText(m, "line one")
	press(m, tea.KeyCtrlJ)
	typeText(m, "line two")
	press(m, tea.KeyEnter)
	drainTurn(t, m)

	got := userMessages(t, sess)
	if len(got) != 1 || got[0] != "line one\nline two" {
		t.Fatalf("user prompt = %q", got)
	}
	view := stripANSI(m.View())
	if !strings.Contains(view, "line one") || !strings.Contains(view, "line two") {
		t.Fatalf("committed prompt missing from view:\n%s", view)
	}
	if !strings.Contains(view, "streamed answer") {
		t.Fatalf("assistant text missing from view:\n%s", view)
	}
}

func runBang(t *testing.T, m *model, text string) {
	t.Helper()
	typeText(m, text)
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("bang command did not return a command")
	}
	msg := cmd()
	if msg == nil {
		t.Fatal("bang command returned no message")
	}
	m.Update(msg)
}

func TestBangCommandRunsLocallyAndEntersContext(t *testing.T) {
	rt, sess := newTestRuntime(t, fakeProvider{text: "MODEL-TURN"})
	m := newTestModel(t, rt)
	runBang(t, m, "!printf 'bang-output\\n'")
	if m.busy {
		t.Fatal("bang command left the TUI busy")
	}
	view := stripANSI(m.View())
	if !strings.Contains(view, "bang-output") {
		t.Fatalf("bang output missing from view:\n%s", view)
	}
	if strings.Contains(view, "MODEL-TURN") {
		t.Fatalf("bang command started a model turn:\n%s", view)
	}
	got := userMessages(t, sess)
	if len(got) != 1 || !strings.Contains(got[0], "!printf") || !strings.Contains(got[0], "bang-output") {
		t.Fatalf("recorded context = %q", got)
	}
}

func TestBangBangCommandStaysOutOfContext(t *testing.T) {
	rt, sess := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	runBang(t, m, "!!printf 'hidden-output\\n'")
	if !strings.Contains(stripANSI(m.View()), "hidden-output") {
		t.Fatal("excluded bang output missing from view")
	}
	if got := userMessages(t, sess); len(got) != 0 {
		t.Fatalf("excluded command entered context: %q", got)
	}
}

func TestCursorEditing(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)

	typeText(m, "abc")
	press(m, tea.KeyLeft)
	press(m, tea.KeyLeft)
	press(m, tea.KeyBackspace) // remove 'a'
	press(m, tea.KeyDelete)    // remove 'b'
	typeText(m, "X")
	if got := m.editor.String(); got != "Xc" {
		t.Fatalf("after editing = %q, want Xc", got)
	}
	press(m, tea.KeyHome)
	typeText(m, "!")
	press(m, tea.KeyEnd)
	typeText(m, "?")
	if got := m.editor.String(); got != "!Xc?" {
		t.Fatalf("after home/end = %q, want !Xc?", got)
	}
	if line, col := m.editor.position(); line != 1 || col != 5 {
		t.Fatalf("position = %d:%d, want 1:5", line, col)
	}
	if !strings.Contains(stripANSI(m.View()), "!Xc?") {
		t.Fatalf("editor contents missing from view")
	}
}

func TestMultilineCursorUpDown(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	typeText(m, "one")
	press(m, tea.KeyCtrlJ)
	typeText(m, "two")
	press(m, tea.KeyUp)
	if line, col := m.editor.position(); line != 1 || col != 4 {
		t.Fatalf("after up = %d:%d, want 1:4", line, col)
	}
	press(m, tea.KeyDown)
	if line, col := m.editor.position(); line != 2 || col != 4 {
		t.Fatalf("after down = %d:%d, want 2:4", line, col)
	}
}

func TestHistoryRecall(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	for _, prompt := range []string{"first prompt", "second prompt"} {
		typeText(m, prompt)
		press(m, tea.KeyEnter)
		drainTurn(t, m)
	}
	press(m, tea.KeyUp)
	if got := m.editor.String(); got != "second prompt" {
		t.Fatalf("first up = %q", got)
	}
	press(m, tea.KeyUp)
	if got := m.editor.String(); got != "first prompt" {
		t.Fatalf("second up = %q", got)
	}
	press(m, tea.KeyDown)
	if got := m.editor.String(); got != "second prompt" {
		t.Fatalf("down = %q", got)
	}
	press(m, tea.KeyDown)
	if got := m.editor.String(); got != "" {
		t.Fatalf("draft restore = %q", got)
	}
}

func TestHistorySearchInserts(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	var queries []string
	rt.History = func(query string) ([]string, error) {
		queries = append(queries, query)
		if strings.Contains("shared one", strings.ToLower(query)) {
			return []string{"shared one"}, nil
		}
		return nil, nil
	}
	m := newTestModel(t, rt)

	sendCmd(m, tea.KeyMsg{Type: tea.KeyCtrlR})
	if !m.search.active {
		t.Fatal("ctrl+r did not open search")
	}
	// Each rune dispatches a hook query; execute them synchronously.
	for _, r := range "sh" {
		sendCmd(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	m.search.sel = 0
	send(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.search.active {
		t.Fatal("enter did not close search")
	}
	if got := m.editor.String(); got != "shared one" {
		t.Fatalf("inserted = %q, queries = %v", got, queries)
	}
}

func TestSlashMenuFiltersAndCompletes(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	typeText(m, "/")
	view := stripANSI(m.View())
	for _, want := range []string{"/model", "/preview", "/help", "/quit"} {
		if !strings.Contains(view, want) {
			t.Fatalf("slash menu missing %q:\n%s", want, view)
		}
	}

	typeText(m, "mo")
	matches := m.slashMatches()
	if len(matches) != 1 || matches[0].name != "/model" {
		t.Fatalf("prefix matches = %#v", matches)
	}
	press(m, tea.KeyTab)
	if got := m.editor.String(); got != "/model " {
		t.Fatalf("tab = %q, want /model ", got)
	}
	if strings.Contains(stripANSI(m.View()), "Switch the active model") {
		t.Fatal("menu stayed open after accepting a command with a space")
	}
}

func TestSlashMenuArrowAndExactEnter(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	typeText(m, "/")
	press(m, tea.KeyDown)
	press(m, tea.KeyEnter)
	if got := m.editor.String(); got != "/sessions " {
		t.Fatalf("down+enter = %q, want /sessions ", got)
	}

	m.editor.reset()
	typeText(m, "/help")
	press(m, tea.KeyEnter)
	if len(m.rows) == 0 || !strings.Contains(m.rows[len(m.rows)-1].text, "ctrl+j") {
		t.Fatalf("exact /help did not run: %#v", m.rows)
	}
}

func TestSlashMenuEscDismissesAndKeepsText(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	typeText(m, "/ag")
	if !m.slashOpen() {
		t.Fatal("slash menu did not open")
	}
	press(m, tea.KeyEsc)
	if m.slashOpen() {
		t.Fatal("esc did not dismiss the slash menu")
	}
	if got := m.editor.String(); got != "/ag" {
		t.Fatalf("esc changed the draft to %q", got)
	}
	// Editing reopens the menu; Tab completes and Enter runs the command.
	press(m, tea.KeyBackspace)
	send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'g'}})
	if !m.slashOpen() {
		t.Fatal("typing did not reopen the slash menu")
	}
	press(m, tea.KeyTab)
	press(m, tea.KeyEnter)
	if m.agents == nil {
		t.Fatal("completed /agents command did not run")
	}
}

func TestEscapeInterruptsTurnAndKeepsDraft(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.busy = true
	m.cancel = cancel
	typeText(m, "next prompt")
	press(m, tea.KeyEsc)
	if ctx.Err() == nil {
		t.Fatal("esc did not cancel the turn")
	}
	if m.quit {
		t.Fatal("esc quit while a turn was running")
	}
	if got := m.editor.String(); got != "next prompt" {
		t.Fatalf("esc cleared the draft during a turn: %q", got)
	}

	// Idle esc is inert: omp keeps the draft it did not submit.
	m.busy = false
	m.cancel = nil
	press(m, tea.KeyEsc)
	if got := m.editor.String(); got != "next prompt" {
		t.Fatalf("idle esc changed the editor to %q", got)
	}
	if m.quit {
		t.Fatal("idle esc quit the shell")
	}
}

func TestCtrlCClearsDraftAndSecondPressQuits(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.busy = true
	m.cancel = cancel
	typeText(m, "draft")
	press(m, tea.KeyCtrlC)
	if ctx.Err() != nil {
		t.Fatal("ctrl+c canceled the turn; omp uses esc for that")
	}
	if m.quit {
		t.Fatal("first ctrl+c quit the shell")
	}
	if got := m.editor.String(); got != "" {
		t.Fatalf("ctrl+c did not clear the draft: %q", got)
	}
	press(m, tea.KeyCtrlC)
	if !m.quit {
		t.Fatal("second ctrl+c did not quit")
	}
	if ctx.Err() == nil {
		t.Fatal("quit did not stop the running turn")
	}
}

func TestCtrlDDeletesForwardWithTextAndExitsEmpty(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.editor.set("abc")
	press(m, tea.KeyLeft)
	press(m, tea.KeyCtrlD)
	if got := m.editor.String(); got != "ab" {
		t.Fatalf("ctrl+d with text = %q, want ab", got)
	}
	if m.quit {
		t.Fatal("ctrl+d quit while the draft had text")
	}
	m.editor.reset()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.busy = true
	m.cancel = cancel
	press(m, tea.KeyCtrlD)
	if !m.quit {
		t.Fatal("ctrl+d on an empty editor did not quit")
	}
	if ctx.Err() == nil {
		t.Fatal("ctrl+d quit did not stop the running turn")
	}
}

func TestDoubleLeftArrowOpensAgents(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	rows := []AgentRow{
		{Description: "scout the repo", Model: "acme/test", Session: "/tmp/sess", State: "running", Elapsed: 1500 * time.Millisecond},
		{Description: "write the report", Model: "acme/test", State: "done", Elapsed: 2 * time.Second},
	}
	rt.Agents = func() []AgentRow { return rows }
	m := newTestModel(t, rt)

	press(m, tea.KeyLeft)
	if m.agents != nil {
		t.Fatal("a single left arrow opened the agents view")
	}
	time.Sleep(leftTapMinGap + 10*time.Millisecond)
	press(m, tea.KeyLeft)
	if m.agents == nil {
		t.Fatal("double left arrow did not open the agents view")
	}
	view := stripANSI(m.View())
	if !strings.Contains(view, "scout the repo") || !strings.Contains(view, "running") {
		t.Fatalf("agents view missing the running child:\n%s", view)
	}
	press(m, tea.KeyEsc)
	if m.agents != nil {
		t.Fatal("esc did not close the agents view")
	}

	// The gesture stays inert with no subagents, while /agents still opens.
	rt.Agents = func() []AgentRow { return nil }
	m.lastLeftTap = time.Time{}
	m.leftTaps = 0
	press(m, tea.KeyLeft)
	time.Sleep(leftTapMinGap + 10*time.Millisecond)
	press(m, tea.KeyLeft)
	if m.agents != nil {
		t.Fatal("double left opened an empty agents view")
	}
	typeText(m, "/agents")
	press(m, tea.KeyEnter)
	if m.agents == nil {
		t.Fatal("/agents did not open the empty roster")
	}
}

func TestAgentsEnterShowsChildTranscriptReadOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	lines := []string{
		`{"type":"header","id":"r1","header":{"version":1,"id":"child","createdAt":"2026-12-07T11:38:00Z","cwd":"/gone/worktree"},"time":"2026-12-07T11:38:00Z"}`,
		`{"type":"message","id":"r2","message":{"role":"user","content":[{"type":"text","text":"summarise the tui"}]},"time":"2026-12-07T11:38:01Z"}`,
		`{"type":"message","id":"r3","message":{"role":"assistant","content":[{"type":"tool_call","toolCall":{"id":"c1","name":"bash","arguments":"{\"command\":\"go test ./internal/tui\"}"}}]},"time":"2026-12-07T11:38:02Z"}`,
		`{"type":"message","id":"r4","message":{"role":"tool","content":[{"type":"tool_result","toolResult":{"toolCallId":"c1","content":"ok tui\n[exit 0 in 1s]\n"}}]},"time":"2026-12-07T11:38:03Z"}`,
		`{"type":"message","id":"r5","message":{"role":"assistant","content":[{"type":"text","text":"child final answer"}]},"time":"2026-12-07T11:38:04Z"}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt, _ := newTestRuntime(t, fakeProvider{})
	rt.Agents = func() []AgentRow {
		return []AgentRow{{Description: "scout the tui", Session: path, State: "done"}}
	}
	m := newTestModel(t, rt)
	m.height = 40
	mainSession := rt.Session
	m.rows = append(m.rows, row{kind: rowUser, text: "main prompt"})

	typeText(m, "/agents")
	press(m, tea.KeyEnter)
	press(m, tea.KeyEnter)
	if m.focus == nil || rt.Session != mainSession {
		t.Fatalf("enter did not focus the child read-only (focus %v)", m.focus)
	}
	view := stripANSI(m.View())
	for _, want := range []string{"subagent · scout the tui", "summarise the tui", "╭─ bash", "ok tui", "child final answer"} {
		if !strings.Contains(view, want) {
			t.Fatalf("focused view missing %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "main prompt") || strings.Contains(view, "not found") {
		t.Fatalf("focused view shows the main transcript or an error:\n%s", view)
	}

	typeText(m, "x")
	if m.editor.String() != "" {
		t.Fatal("typing while focused reached the main editor")
	}
	press(m, tea.KeyLeft)
	time.Sleep(leftTapMinGap + 10*time.Millisecond)
	press(m, tea.KeyLeft)
	if m.focus != nil {
		t.Fatal("double left did not return to the main session")
	}
	if view := stripANSI(m.View()); !strings.Contains(view, "main prompt") {
		t.Fatalf("main transcript not restored:\n%s", view)
	}
}

func TestResizeKeepsViewInsideTerminal(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	typeText(m, strings.Repeat("wide input ", 20))
	send(m, tea.WindowSizeMsg{Width: 40, Height: 12})
	lines := strings.Split(m.View(), "\n")
	if len(lines) > 12 {
		t.Fatalf("view has %d lines, terminal is 12", len(lines))
	}
	for _, line := range lines {
		if displayWidth(line) > 40 {
			t.Fatalf("line wider than 40 columns: %q", line)
		}
		if strings.Contains(line, "\t") {
			t.Fatalf("raw tab reached the view: %q", line)
		}
	}
}

// --- TUI-02 -----------------------------------------------------------------

func TestDiffsCarryNoANSIInPlainMode(t *testing.T) {
	SetPlain(true)
	t.Cleanup(func() { SetPlain(false) })
	lines := renderDiff("@@ -1 +1 @@\n-old\n+new\n", 80)
	lines = append(lines, renderEditDiff(&editDiff{lines: []diffLine{{kind: '-', num: 1, text: "old"}, {kind: '+', num: 1, text: "new"}}}, 40, 0)...)
	if len(lines) != 5 {
		t.Fatalf("diff lines = %d: %q", len(lines), lines)
	}
	for _, line := range lines {
		if strings.Contains(line, "\x1b") {
			t.Fatalf("plain diff row carries ANSI: %q", line)
		}
	}
}

func TestDiffColorsAndTabExpansion(t *testing.T) {
	diff := "@@ -1,2 +1,2 @@\n context line\n-old\tline\n+new\tline\n"
	lines := renderDiff(diff, 80)
	if len(lines) != 4 {
		t.Fatalf("diff lines = %d: %#v", len(lines), lines)
	}
	if !strings.HasPrefix(lines[0], ansiDim+"@@") {
		t.Fatalf("hunk header not dim: %q", lines[0])
	}
	if lines[1] != " context line" {
		t.Fatalf("context changed: %q", lines[1])
	}
	if !strings.HasPrefix(lines[2], ansiRed+"-old") || !strings.Contains(lines[2], "    ") {
		t.Fatalf("removal not red/expanded: %q", lines[2])
	}
	if !strings.HasPrefix(lines[3], ansiGreen+"+new") {
		t.Fatalf("addition not green: %q", lines[3])
	}
	for _, line := range lines {
		if strings.Contains(line, "\t") {
			t.Fatalf("raw tab in %q", line)
		}
	}
}

func TestAssistantWrapsLongTextAndCodeAndStripsANSI(t *testing.T) {
	text := "\x1b[31mred\x1b[0m text\n```go\n" + strings.Repeat("x", 120) + "\n```\n" + strings.Repeat("word ", 40)
	lines := markdownLines(text, 30)
	if strings.Contains(strings.Join(lines, "\n"), "\x1b[31mred") {
		t.Fatal("provider ANSI survived sanitizing")
	}
	if strings.Contains(strings.Join(lines, "\n"), "\t") {
		t.Fatal("raw tab survived")
	}
	for _, line := range lines {
		if displayWidth(line) > 30 {
			t.Fatalf("line over width: %q", line)
		}
	}
}

func TestToolBoxSanitizesToolName(t *testing.T) {
	r := &row{kind: rowToolCall, name: "x\x1b]0;pwn\x07y" + strings.Repeat("n", 500), args: `{}`}
	for _, lines := range [][]string{renderToolBox(r, 80), renderToolBox(r, 10)} {
		out := strings.Join(lines, "\n")
		if strings.Contains(out, "\x1b]") || strings.Contains(out, "pwn\x07") {
			t.Fatalf("escape sequence survived: %q", out)
		}
		for _, line := range lines {
			if displayWidth(line) > 80 {
				t.Fatalf("line over width: %q", line)
			}
		}
	}
}

func TestTaskBoxListsAgents(t *testing.T) {
	r := &row{kind: rowToolCall, name: "task", args: `{"tasks":[{"agent":"general","description":"Review shard 1: tools core","task":"long brief"},{"agent":"scout","description":"Review shard 2","task":"x"}]}`}
	view := stripANSI(strings.Join(renderToolBox(r, 80), "\n"))
	for _, want := range []string{"╭─ task · 2 agents", "│ • Review shard 1: tools core · general", "│ • Review shard 2 · scout", "running…"} {
		if !strings.Contains(view, want) {
			t.Fatalf("task box missing %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "long brief") {
		t.Fatalf("task box shows the raw brief:\n%s", view)
	}
}

func TestRunningBashBoxShowsLiveOutputTail(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.height = 60
	call := &agent.ToolCall{ID: "c1", Name: "bash", Arguments: `{"command":"make"}`}
	send(m, streamMsg{ev: agent.StreamEvent{Type: "tool_call", ToolCall: call}})
	for i := range 15 {
		send(m, streamMsg{ev: agent.StreamEvent{Type: "tool_update", ToolCall: call, Delta: fmt.Sprintf("step %d\n", i)}})
	}
	view := stripANSI(m.View())
	for _, want := range []string{"├─ Output", "│ step 5 ", "│ step 14 ", "╰─ running…"} {
		if !strings.Contains(view, want) {
			t.Fatalf("running box missing %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "│ step 4 ") {
		t.Fatalf("running box shows more than the last %d lines:\n%s", toolOutputLines, view)
	}
	send(m, streamMsg{ev: agent.StreamEvent{Type: "tool_result", ToolCall: call, Delta: "done\n[exit 0 in 2s]\n"}})
	view = stripANSI(m.View())
	if strings.Contains(view, "step 14") || !strings.Contains(view, "│ done ") {
		t.Fatalf("result did not replace live output:\n%s", view)
	}
}

func TestToolCallRowAndResultTruncation(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	call := &agent.ToolCall{ID: "c1", Name: "bash", Arguments: `{"command":"echo hello`}
	send(m, streamMsg{ev: agent.StreamEvent{Type: "tool_call", ToolCall: call}})
	call = &agent.ToolCall{ID: "c1", Name: "bash", Arguments: `{"command":"cd x && echo hello world","description":"Say hello"}`}
	var output strings.Builder
	for i := range 30 {
		fmt.Fprintf(&output, "line %d\n", i)
	}
	output.WriteString("[exit 0 in 112ms]\n")
	send(m, streamMsg{ev: agent.StreamEvent{Type: "tool_result", ToolCall: call, Delta: output.String()}})
	callRows := 0
	for _, r := range m.rows {
		if r.kind == rowToolResult {
			t.Fatalf("result rendered as a separate row: %#v", r)
		}
		if r.kind == rowToolCall && r.callID == "c1" {
			callRows++
			if r.name != "bash" || !strings.Contains(r.args, "hello world") {
				t.Fatalf("call row not accumulated: %#v", r)
			}
		}
	}
	if callRows != 1 {
		t.Fatalf("tool call rows = %d, want 1", callRows)
	}
	m.height = 60
	view := stripANSI(m.View())
	for _, want := range []string{"╭─ bash · Say hello", "│ cd x", "│   && echo hello world", "├─ Output", "line 9", "20 more lines · ctrl+o expand", "╰─ 112ms"} {
		if !strings.Contains(view, want) {
			t.Fatalf("box missing %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "line 10 ") || strings.Contains(view, "[exit 0") {
		t.Fatalf("collapsed box shows too much:\n%s", view)
	}
	press(m, tea.KeyCtrlO)
	if view := stripANSI(m.View()); !strings.Contains(view, "line 29") || strings.Contains(view, "more lines") {
		t.Fatalf("ctrl+o did not expand:\n%s", view)
	}
}

func TestToolDetailRowsReportUnavailableUsage(t *testing.T) {
	rt, sess := newTestRuntime(t, fakeProvider{})
	if err := os.WriteFile(sess.Path(), []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, r := range toolDetailRows(rt) {
		texts = append(texts, r.text)
	}
	if !strings.Contains(strings.Join(texts, "\n"), "usage unavailable: ") {
		t.Fatalf("details hide the usage failure: %q", texts)
	}
}

func TestResumePickerStripsEscapeSequencesFromSessionIDs(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.resumePick = &resumePickState{ids: []string{"ok", "bad\x1b]0;owned\x07id"}}
	for _, line := range m.resumePickView(80) {
		if strings.Contains(strings.ReplaceAll(line, "\x1b[", ""), "\x1b") || strings.Contains(line, "\x07") {
			t.Fatalf("escape sequence survived: %q", line)
		}
	}
}

func TestToggleToolExpansionInFocusAlsoUpdatesMainRows(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.rows = append(m.rows, row{kind: rowToolCall, name: "bash"})
	m.focus = &focusState{rows: []row{{kind: rowToolCall, name: "bash"}}}
	m.toggleToolExpansion()
	if !m.rows[len(m.rows)-1].expanded || !m.focus.rows[0].expanded {
		t.Fatal("ctrl+o in the focused view left the main transcript rows behind")
	}
}

func TestToolResultFailureFollowsIsErrorFlag(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	ok := &agent.ToolCall{ID: "r1", Name: "bash", Arguments: `{"command":"cat read.go"}`}
	send(m, streamMsg{ev: agent.StreamEvent{Type: "tool_result", ToolCall: ok, Delta: "bash: not found; refusing to; canceled"}})
	bad := &agent.ToolCall{ID: "r2", Name: "bash", Arguments: `{"command":"false"}`}
	send(m, streamMsg{ev: agent.StreamEvent{Type: "tool_result", ToolCall: bad, Delta: "exit 1", IsError: true}})
	var failed []bool
	for _, r := range m.rows {
		if r.kind == rowToolCall {
			failed = append(failed, r.failed)
		}
	}
	if len(failed) != 2 || failed[0] || !failed[1] {
		t.Fatalf("failed flags = %v, want [false true]", failed)
	}
}

func TestEditResultShowsNumberedDiff(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	file := "a\nb\nc\nnew value\nd\n"
	if err := os.WriteFile(filepath.Join(m.workingDir(), "a.go"), []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	call := &agent.ToolCall{ID: "e1", Name: "edit", Arguments: `{"path":"a.go","old_string":"old value","new_string":"new value"}`}
	send(m, streamMsg{ev: agent.StreamEvent{Type: "tool_call", ToolCall: call}})
	send(m, streamMsg{ev: agent.StreamEvent{Type: "tool_result", ToolCall: call, Delta: "edited a.go (1 replacement, first changed line 4, snapshot #abc)"}})
	view := stripANSI(m.View())
	for _, want := range []string{"edit a.go +1 -1", "3   c", "4 - old value", "4 + new value", "5   d"} {
		if !strings.Contains(view, want) {
			t.Fatalf("diff missing %q:\n%s", want, view)
		}
	}
	if from, to := changedSpan("old value", "new value"); from != 0 || to != 3 {
		t.Fatalf("changed span = %d,%d, want 0,3", from, to)
	}
}

func TestErrorMarkupAndScrolling(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	for i := range 50 {
		m.rows = append(m.rows, row{kind: rowInfo, text: "row " + formatTokens(int64(i))})
	}
	m.height = 10
	view := plainView(m)
	if !strings.Contains(strings.Join(view, "\n"), "row 49") {
		t.Fatalf("tail not visible:\n%s", strings.Join(view, "\n"))
	}
	press(m, tea.KeyPgUp)
	if m.scroll == 0 {
		t.Fatal("pgup did not scroll")
	}
	if strings.Contains(strings.Join(plainView(m), "\n"), "row 49") {
		t.Fatal("tail still visible after pgup")
	}
	press(m, tea.KeyPgDown)
	if m.scroll != 0 {
		t.Fatalf("pgdown did not return to tail: %d", m.scroll)
	}
	m.rows = append(m.rows, row{kind: rowError, text: "boom"})
	if !strings.Contains(m.View(), ansiRed+"! boom") {
		t.Fatal("error row is not red")
	}
}

// --- TUI-03 -----------------------------------------------------------------

func TestStatusAccumulatesUsageAndCost(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	rt.RoleName = func() string { return "default" }
	rt.Cost = func(_ string, usage agent.Usage) float64 {
		return float64(usage.InputTokens) * 0.001
	}
	m := newTestModel(t, rt)
	send(m, streamMsg{ev: agent.StreamEvent{Type: "usage", Usage: &agent.Usage{
		InputTokens: 1000, OutputTokens: 200, CacheReadTokens: 50, CacheWriteTokens: 10,
	}}})
	if m.usage.inputTokens != 1000 || m.usage.outputTokens != 200 ||
		m.usage.cacheReadTokens != 50 || m.usage.cacheWriteTokens != 10 {
		t.Fatalf("usage totals = %#v", m.usage)
	}
	if m.cost != 1.0 {
		t.Fatalf("cost = %v, want 1.0", m.cost)
	}
	view := stripANSI(m.View())
	for _, want := range []string{"acme/test", "Σ50·1.0k·200", "$1.00", "1:1"} {
		if !strings.Contains(view, want) {
			t.Fatalf("status missing %q:\n%s", want, view)
		}
	}
	m.busy = true
	if !strings.Contains(stripANSI(m.View()), "●") {
		t.Fatal("busy state missing")
	}
}

func TestStatusNarrowKeepsModelAndPosition(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.width = 30
	typeText(m, "abcd")
	line := strings.Split(m.View(), "\n")
	status := line[len(line)-1]
	if displayWidth(status) > 30 {
		t.Fatalf("status wider than terminal: %q", status)
	}
	plain := stripANSI(status)
	if !strings.Contains(plain, "acme/test") || !strings.Contains(plain, "1:5") {
		t.Fatalf("narrow status lost controls: %q", plain)
	}
}

func TestUsageDoneOnlyCountsOnce(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	usage := &agent.Usage{InputTokens: 10, OutputTokens: 5}
	send(m, streamMsg{ev: agent.StreamEvent{Type: "usage", Usage: usage}})
	send(m, streamMsg{ev: agent.StreamEvent{Type: "done", Usage: usage}})
	if m.usage.inputTokens != 10 || m.usage.outputTokens != 5 {
		t.Fatalf("double-counted usage: %#v", m.usage)
	}
}

// --- TUI-04 -----------------------------------------------------------------

func writeImage(t *testing.T, dir, name string, width, height int, encode func(io.Writer, image.Image) error) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.Set(x, y, color.RGBA{R: uint8(x * 20), G: uint8(y * 20), B: 128, A: 255})
		}
	}
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create image: %v", err)
	}
	if err := encode(f, img); err != nil {
		f.Close()
		t.Fatalf("encode: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return path
}

func TestImagePreviewHalfBlocksAndCaps(t *testing.T) {
	dir := t.TempDir()
	path := writeImage(t, dir, "small.png", 4, 3, png.Encode)
	lines, err := renderImageFile(path)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want 2 (3 pixel rows)", len(lines))
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "\x1b[38;2;") || !strings.Contains(joined, "▀") {
		t.Fatalf("missing truecolor half blocks: %q", joined)
	}
	if got := strings.Count(joined, "▀"); got != 4*2 {
		t.Fatalf("cells = %d, want 8", got)
	}

	big := writeImage(t, dir, "big.png", 400, 300, png.Encode)
	lines, err = renderImageFile(big)
	if err != nil {
		t.Fatalf("render big: %v", err)
	}
	if len(lines) > previewMaxRows {
		t.Fatalf("rows = %d over cap %d", len(lines), previewMaxRows)
	}
	for _, line := range lines {
		if got := strings.Count(line, "▀"); got > previewMaxCols {
			t.Fatalf("cols = %d over cap %d", got, previewMaxCols)
		}
	}
}

func TestJPEGPreviewAndRejections(t *testing.T) {
	dir := t.TempDir()
	jpg := writeImage(t, dir, "photo.jpg", 2, 2, func(w io.Writer, img image.Image) error {
		return jpeg.Encode(w, img, nil)
	})
	if lines, err := renderImageFile(jpg); err != nil || len(lines) == 0 {
		t.Fatalf("jpeg preview = %v, %v", lines, err)
	}

	fake := filepath.Join(dir, "fake.png")
	if err := os.WriteFile(fake, []byte("not an image"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := renderImageFile(fake); err == nil || !strings.Contains(err.Error(), "not PNG or JPEG") {
		t.Fatalf("garbage png error = %v", err)
	}

	huge := filepath.Join(dir, "huge.png")
	data := append([]byte{}, pngSignature...)
	data = append(data, make([]byte, previewMaxBytes+1)...)
	if err := os.WriteFile(huge, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := renderImageFile(huge); err == nil || !strings.Contains(err.Error(), "preview cap") {
		t.Fatalf("oversize error = %v", err)
	}
}

// loadPreviews runs the queued image decodes, as the program would.
func loadPreviews(m *model) {
	queued := m.queued
	m.queued = nil
	for _, cmd := range queued {
		m.Update(cmd())
	}
}

func TestPreviewCommandAndAutoPreview(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.height = 40
	path := writeImage(t, t.TempDir(), "shot.png", 2, 2, png.Encode)

	m.previewCommand(path)
	loadPreviews(m)
	if !strings.Contains(m.View(), "▀") {
		t.Fatal("/preview did not render an image")
	}
	missing := filepath.Join(t.TempDir(), "missing.png")
	m.previewCommand(missing)
	if !strings.Contains(stripANSI(m.View()), "missing.png") || !strings.Contains(stripANSI(m.View()), "preview:") {
		t.Fatalf("/preview missing file did not report an error:\n%s", stripANSI(m.View()))
	}

	before := len(m.rows)
	m.apply(agent.StreamEvent{
		Type:     "tool_result",
		ToolCall: &agent.ToolCall{ID: "r1", Name: "read"},
		Delta:    "[image " + path + " (image/png, 44 bytes; base64)]\n" + strings.Repeat("A", 500),
	})
	loadPreviews(m)
	found := false
	for _, r := range m.rows[before:] {
		if r.kind == rowImage && len(r.image) > 0 {
			found = true
		}
	}
	if !found {
		t.Fatal("read tool result did not trigger image preview")
	}
	if joined := m.View(); strings.Contains(joined, strings.Repeat("A", 400)) {
		t.Fatal("base64 payload reached the transcript")
	}
}

func TestCompactToolResultHidesBase64(t *testing.T) {
	content := "[image x.png (image/png; base64)]\n" + strings.Repeat("A", 500)
	got := compactToolResult(content)
	if !strings.Contains(got, "[base64 500 bytes]") {
		t.Fatalf("compacted = %q", got)
	}
	if strings.Contains(got, strings.Repeat("A", 400)) {
		t.Fatal("base64 survived compaction")
	}
	rows := toolDetailRows(&Runtime{Session: nil})
	if len(rows) == 0 {
		t.Fatal("tool details empty")
	}
}

func TestFileCompletion(t *testing.T) {
	rt, sess := newTestRuntime(t, fakeProvider{})
	cwd := sess.Header().Cwd
	if err := os.WriteFile(filepath.Join(cwd, "alpha.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(cwd, "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, rt)
	typeText(m, "@al")
	press(m, tea.KeyTab)
	if got := m.editor.String(); got != "@alpha.txt" {
		t.Fatalf("@file completion = %q", got)
	}
	m.editor.reset()
	typeText(m, "see @su")
	press(m, tea.KeyTab)
	if got := m.editor.String(); got != "see @subdir/" {
		t.Fatalf("directory completion = %q", got)
	}
}

func TestFileCompletionTabCyclesEveryMatchOfTheOriginalPrefix(t *testing.T) {
	rt, sess := newTestRuntime(t, fakeProvider{})
	for _, name := range []string{"alpha.go", "apple.go"} {
		if err := os.WriteFile(filepath.Join(sess.Header().Cwd, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m := newTestModel(t, rt)
	typeText(m, "@a")
	for _, want := range []string{"@alpha.go", "@apple.go", "@alpha.go"} {
		press(m, tea.KeyTab)
		if got := m.editor.String(); got != want {
			t.Fatalf("tab completion = %q, want %q", got, want)
		}
	}
}

func TestPreviewFallsBackToMetadata(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	rt.PreviewImages = func() bool { return false }
	m := newTestModel(t, rt)
	m.width = 140
	path := writeImage(t, t.TempDir(), "plain.png", 2, 2, png.Encode)
	m.previewCommand(path)
	loadPreviews(m)
	view := stripANSI(m.View())
	if strings.Contains(view, "▀") {
		t.Fatal("fallback path emitted half blocks")
	}
	if !strings.Contains(view, "2x2") || !strings.Contains(view, path) {
		t.Fatalf("fallback metadata missing:\n%s", view)
	}
}

func TestQuitCommandRequestsProgramQuit(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	typeText(m, "/quit")
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !m.quit {
		t.Fatal("/quit did not mark the model quit")
	}
	if cmd == nil {
		t.Fatal("/quit did not return a Bubble Tea quit command")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("/quit command is not tea.Quit")
	}
}

func TestBangCommandRunsLocally(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	typeText(m, "!printf bang")
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("bang command returned no command")
	}
	if msg := cmd(); msg != nil {
		m.Update(msg)
	}
	view := stripANSI(m.View())
	if !strings.Contains(view, "bang") {
		t.Fatalf("bang output missing from the view:\n%s", view)
	}
	if m.busy {
		t.Fatal("bang command left the model busy")
	}
}

func TestStatusDiffIsSessionScoped(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	first := &gitFacts{Branch: "main", Added: 1944, Removed: 536}
	send(m, statusRefreshMsg{git: first, session: m.sessionID()})
	if facts := m.statusFacts(); facts.Git == nil || facts.Git.Added != 0 || facts.Git.Removed != 0 {
		t.Fatalf("new session baseline diff = %#v, want zero", facts.Git)
	}
	send(m, statusRefreshMsg{git: &gitFacts{Branch: "main", Added: 1950, Removed: 540}, session: m.sessionID()})
	send(m, statusRefreshMsg{git: &gitFacts{Branch: "other", Added: 1, Removed: 1}, session: "stale"})
	if facts := m.statusFacts(); facts.Git == nil || facts.Git.Added != 6 || facts.Git.Removed != 4 {
		t.Fatalf("session diff = %#v, want +6/-4", facts.Git)
	}
}

func TestThinkingRendersBeforeAssistantText(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.apply(agent.StreamEvent{Type: "thinking", Delta: "reasoning block"})
	m.apply(agent.StreamEvent{Type: "text", Delta: "visible answer"})
	view := stripANSI(m.View())
	think := strings.Index(view, "reasoning block")
	answer := strings.Index(view, "visible answer")
	if think < 0 || answer < 0 || think > answer {
		t.Fatalf("thinking/answer order: thinking=%d answer=%d\n%s", think, answer, view)
	}
}

func TestPersistentHistorySeedsNavigation(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.seedHistoryReady(historySeedMsg{items: []string{"newest prompt", "older prompt"}})
	press(m, tea.KeyUp)
	if got := m.editor.String(); got != "newest prompt" {
		t.Fatalf("first up = %q", got)
	}
	press(m, tea.KeyUp)
	if got := m.editor.String(); got != "older prompt" {
		t.Fatalf("second up = %q", got)
	}
	press(m, tea.KeyDown)
	if got := m.editor.String(); got != "newest prompt" {
		t.Fatalf("down = %q", got)
	}
}

func TestHistorySeedPreservesLocalPrompt(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.history = []string{"local draft prompt"}
	m.seedHistoryReady(historySeedMsg{items: []string{"newest shared", "older shared"}})
	press(m, tea.KeyUp)
	if got := m.editor.String(); got != "local draft prompt" {
		t.Fatalf("newest prompt after seed = %q", got)
	}
	press(m, tea.KeyUp)
	if got := m.editor.String(); got != "newest shared" {
		t.Fatalf("second prompt after seed = %q", got)
	}
	press(m, tea.KeyUp)
	if got := m.editor.String(); got != "older shared" {
		t.Fatalf("third prompt after seed = %q", got)
	}
}

func TestThinkingRendersBeforeAssistantAfterToolCall(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.apply(agent.StreamEvent{Type: "text", Delta: "visible answer"})
	m.apply(agent.StreamEvent{Type: "thinking", Delta: "late reasoning"})
	view := stripANSI(m.View())
	think := strings.Index(view, "late reasoning")
	answer := strings.Index(view, "visible answer")
	if think < 0 || answer < 0 || think > answer {
		t.Fatalf("live thinking/answer order: thinking=%d answer=%d\n%s", think, answer, view)
	}
	m.apply(agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "call-1", Name: "read"}})
	view = stripANSI(m.View())
	think = strings.Index(view, "late reasoning")
	answer = strings.Index(view, "visible answer")
	if think < 0 || answer < 0 || think > answer {
		t.Fatalf("flushed thinking/answer order: thinking=%d answer=%d\n%s", think, answer, view)
	}
}

func TestMouseWheelScrollsTranscriptNotHistory(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.history = []string{"old prompt"}
	m.histIdx = -1
	for i := 0; i < 40; i++ {
		m.rows = append(m.rows, row{kind: rowInfo, text: "line"})
	}
	m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonWheelUp})
	if m.scroll != wheelScrollLines {
		t.Fatalf("wheel up scroll = %d, want %d", m.scroll, wheelScrollLines)
	}
	if got := m.editor.String(); got != "" {
		t.Fatalf("wheel changed the prompt editor: %q", got)
	}
	if m.histIdx != -1 {
		t.Fatalf("wheel changed history index: %d", m.histIdx)
	}
	m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonWheelDown})
	if m.scroll != 0 {
		t.Fatalf("wheel down did not return to the tail: %d", m.scroll)
	}
}

func TestResumeCommandAdoptsSession(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	next, err := session.Create(session.Options{Root: t.TempDir(), Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	t.Cleanup(func() { next.Close() })
	nextLoop, err := loop.NewLoop(loop.Deps{
		Config:  &config.Config{},
		Model:   config.ResolvedModel{Key: "acme/next", Provider: "acme", Model: "next"},
		Session: next,
		Tools:   tools.NewRegistry(),
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) {
			return fakeProvider{}, nil
		},
	})
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	rt.ListSessions = func() ([]string, error) { return []string{next.Header().ID}, nil }
	rt.Resume = func(id string) (*session.Session, *loop.Loop, error) {
		if id != next.Header().ID {
			t.Fatalf("resume id = %q", id)
		}
		return next, nextLoop, nil
	}
	m := newTestModel(t, rt)
	m.command("/resume " + next.Header().ID)
	if m.rt.Session != next || m.rt.Loop != nextLoop {
		t.Fatal("runtime did not adopt the resumed session")
	}
	if m.modelKey != "acme/next" {
		t.Fatalf("model key = %q", m.modelKey)
	}
	found := false
	for _, row := range m.rows {
		if strings.Contains(row.text, "resumed "+next.Header().ID) {
			found = true
		}
	}
	if !found {
		t.Fatalf("resume note missing: %#v", m.rows)
	}
}

func TestResumePickerSelectsSession(t *testing.T) {
	rt, first := newTestRuntime(t, fakeProvider{})
	next, err := session.Create(session.Options{Root: t.TempDir(), Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	t.Cleanup(func() { next.Close() })
	nextLoop, err := loop.NewLoop(loop.Deps{
		Config:  &config.Config{},
		Model:   config.ResolvedModel{Key: "acme/next", Provider: "acme", Model: "next"},
		Session: next,
		Tools:   tools.NewRegistry(),
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) {
			return fakeProvider{}, nil
		},
	})
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	rt.ListSessions = func() ([]string, error) { return []string{first.Header().ID, next.Header().ID}, nil }
	rt.Resume = func(id string) (*session.Session, *loop.Loop, error) {
		if id == next.Header().ID {
			return next, nextLoop, nil
		}
		return first, rt.Loop, nil
	}
	m := newTestModel(t, rt)
	m.command("/resume")
	if m.resumePick == nil || len(m.resumePick.ids) != 2 {
		t.Fatalf("picker = %#v", m.resumePick)
	}
	if got := m.resumePick.ids[0]; got != next.Header().ID {
		t.Fatalf("picker first = %q, want newest %q", got, next.Header().ID)
	}
	press(m, tea.KeyEnter)
	if m.resumePick != nil {
		t.Fatal("picker did not close")
	}
	if m.rt.Session != next || m.rt.Loop != nextLoop {
		t.Fatal("picker did not adopt the selected session")
	}
}

func TestEnterDuringTurnQueuesSteer(t *testing.T) {
	rt, sess := newTestRuntime(t, fakeProvider{text: "ok"})
	m := newTestModel(t, rt)
	m.busy, m.inTurn = true, true
	typeText(m, "steer me")
	press(m, tea.KeyEnter)
	if got := m.editor.String(); got != "" {
		t.Fatalf("editor kept %q after queueing", got)
	}
	if !strings.Contains(strings.Join(plainView(m), "\n"), "queued: steer me") {
		t.Fatalf("queued line missing:\n%s", strings.Join(plainView(m), "\n"))
	}
	if got := rt.Loop.TakeSteers(); len(got) != 1 || got[0] != "steer me" {
		t.Fatalf("loop queue = %q", got)
	}
	send(m, streamMsg{ev: agent.StreamEvent{Type: "steer", Delta: "steer me"}})
	if len(m.pending) != 0 {
		t.Fatalf("pending after delivery = %q", m.pending)
	}
	last := m.rows[len(m.rows)-1]
	if last.kind != rowUser || last.text != "steer me" {
		t.Fatalf("delivered steer row = %#v", last)
	}
	// The loop never saw this one: a clean finish runs it as the next turn.
	rt.Loop.Steer("late")
	m.Update(turnDoneMsg{})
	if !m.busy {
		t.Fatal("late steer did not start a turn")
	}
	drainTurn(t, m)
	if got := userMessages(t, sess); len(got) != 1 || got[0] != "late" {
		t.Fatalf("user messages = %q", got)
	}
}

func TestAbortReturnsQueuedSteerToEditor(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.busy, m.inTurn = true, true
	typeText(m, "queued")
	press(m, tea.KeyEnter)
	typeText(m, "draft")
	m.Update(turnDoneMsg{err: context.Canceled})
	if got := m.editor.String(); got != "queued\n\ndraft" {
		t.Fatalf("editor = %q", got)
	}
}

// Enter on an empty editor while steers are queued stops the turn and sends
// them at once, as omp's empty submit aborts with deliverQueuedMessages.
func TestEmptyEnterForceSendsQueuedSteer(t *testing.T) {
	rt, sess := newTestRuntime(t, fakeProvider{text: "ok"})
	m := newTestModel(t, rt)
	ctx, cancel := context.WithCancel(context.Background())
	m.busy, m.inTurn, m.cancel = true, true, cancel
	typeText(m, "now please")
	press(m, tea.KeyEnter)
	if !strings.Contains(strings.Join(plainView(m), "\n"), "enter on empty: send now") {
		t.Fatalf("send-now hint missing:\n%s", strings.Join(plainView(m), "\n"))
	}
	press(m, tea.KeyEnter)
	if ctx.Err() == nil {
		t.Fatal("empty enter with a queued steer did not stop the turn")
	}
	m.Update(turnDoneMsg{err: context.Canceled})
	if !m.busy {
		t.Fatal("the queued steer was not sent as the next turn")
	}
	if got := m.editor.String(); got != "" {
		t.Fatalf("editor = %q, want the steer sent, not restored", got)
	}
	drainTurn(t, m)
	if got := userMessages(t, sess); len(got) != 1 || got[0] != "now please" {
		t.Fatalf("user messages = %q", got)
	}
}

// Without a queued steer an empty Enter mid-turn changes nothing.
func TestEmptyEnterWithoutQueueKeepsTurn(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.busy, m.inTurn, m.cancel = true, true, cancel
	press(m, tea.KeyEnter)
	if ctx.Err() != nil {
		t.Fatal("empty enter without a queue stopped the turn")
	}
}

func TestToolCallWithFullArgumentsIsNotDoubled(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	args := `{"pattern":"*.go"}`
	send(m, streamMsg{ev: agent.StreamEvent{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c1", Name: "glob", Arguments: args}}})
	if got := m.rows[len(m.rows)-1].args; got != args {
		t.Fatalf("args = %q, want %q", got, args)
	}
}

func TestWordMovementAndDeletion(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	typeText(m, "foo bar.baz qux")
	cursor := func() int { return m.editor.cur }

	send(m, tea.KeyMsg{Type: tea.KeyLeft, Alt: true})
	if cursor() != 12 {
		t.Fatalf("alt+left cursor = %d, want 12", cursor())
	}
	press(m, tea.KeyCtrlLeft)
	if cursor() != 8 {
		t.Fatalf("ctrl+left cursor = %d, want 8", cursor())
	}
	send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'b'}, Alt: true})
	if cursor() != 4 {
		t.Fatalf("alt+b cursor = %d, want 4", cursor())
	}
	send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'f'}, Alt: true})
	press(m, tea.KeyCtrlRight)
	if cursor() != 11 || m.editor.String() != "foo bar.baz qux" {
		t.Fatalf("word right cursor = %d text %q", cursor(), m.editor.String())
	}

	press(m, tea.KeyCtrlW)
	if got := m.editor.String(); got != "foo bar. qux" || cursor() != 8 {
		t.Fatalf("ctrl+w = %q cursor %d", got, cursor())
	}
	send(m, tea.KeyMsg{Type: tea.KeyBackspace, Alt: true})
	if got := m.editor.String(); got != "foo  qux" {
		t.Fatalf("alt+backspace = %q", got)
	}
	send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}, Alt: true})
	if got := m.editor.String(); got != "foo " {
		t.Fatalf("alt+d = %q", got)
	}
	press(m, tea.KeyCtrlH)
	if got := m.editor.String(); got != "" {
		t.Fatalf("ctrl+backspace = %q", got)
	}

	typeText(m, "one two")
	m.editor.cur = 3
	press(m, tea.KeyCtrlK)
	if got := m.editor.String(); got != "one" {
		t.Fatalf("ctrl+k = %q", got)
	}
}

func TestMouseDragCopiesTranscriptText(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	var clip strings.Builder
	m.clipboard = &clip
	m.width, m.height = 60, 20
	call := &agent.ToolCall{ID: "c1", Name: "bash", Arguments: `{"command":"ls"}`}
	send(m, streamMsg{ev: agent.StreamEvent{Type: "tool_result", ToolCall: call, Delta: "alpha.go\nbeta.go\n[exit 0 in 1ms]\n"}})
	view := plainView(m)
	first := -1
	for i, line := range view {
		if strings.Contains(line, "alpha.go") {
			first = i
		}
	}
	if first < 0 {
		t.Fatalf("output not on screen:\n%s", strings.Join(view, "\n"))
	}

	sendCmd(m, tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 0, Y: first})
	m.Update(tea.MouseMsg{Action: tea.MouseActionMotion, Button: tea.MouseButtonLeft, X: 59, Y: first + 1})
	if !strings.Contains(m.View(), ansiInv+"│") {
		t.Fatal("selection is not highlighted")
	}
	sendCmd(m, tea.MouseMsg{Action: tea.MouseActionRelease, Button: tea.MouseButtonLeft, X: 59, Y: first + 1})
	got := clip.String()
	if !strings.HasPrefix(got, "\x1b]52;c;") || !strings.HasSuffix(got, "\a") {
		t.Fatalf("clipboard sequence = %q", got)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(strings.TrimPrefix(got, "\x1b]52;c;"), "\a"))
	if err != nil || string(decoded) != "alpha.go\nbeta.go" {
		t.Fatalf("copied %q (err %v), want box text without borders", decoded, err)
	}

	clip.Reset()
	sendCmd(m, tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 3, Y: first})
	sendCmd(m, tea.MouseMsg{Action: tea.MouseActionRelease, Button: tea.MouseButtonLeft, X: 3, Y: first})
	if clip.Len() != 0 || m.sel.active {
		t.Fatalf("a plain click copied %q or left a selection", clip.String())
	}
}

func TestMouseClickMovesEditorCursor(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.width, m.height = 40, 20
	typeText(m, "hello world\nsecond line")
	view := plainView(m)
	row := -1
	for i, line := range view {
		if strings.HasPrefix(line, "> hello world") {
			row = i
		}
	}
	if row < 0 {
		t.Fatalf("editor not on screen:\n%s", strings.Join(view, "\n"))
	}
	m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 2 + 6, Y: row})
	if m.editor.cur != 6 {
		t.Fatalf("cursor = %d, want 6", m.editor.cur)
	}
	m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 30, Y: row + 1})
	if want := len([]rune("hello world\nsecond line")); m.editor.cur != want {
		t.Fatalf("cursor = %d, want end %d", m.editor.cur, want)
	}
}

func TestHighlightColumnsSurvivesReset(t *testing.T) {
	got := highlightColumns("ab"+ansiRed+"cd"+ansiReset+"ef", 1, 5)
	want := "a" + ansiInv + "b" + ansiRed + ansiInv + "cd" + ansiReset + ansiInv + "e\x1b[27mf"
	if got != want {
		t.Fatalf("highlight = %q, want %q", got, want)
	}
}

func TestBashCommandIsObfuscatedInStoredMessage(t *testing.T) {
	const token = "abcdefghijklmnopqrstuvwxyz"
	rt, sess := newTestRuntime(t, fakeProvider{})
	for _, mode := range []string{"on", "auto"} {
		obf, _, _ := secrets.Load(secrets.Options{Mode: mode, AgentDir: t.TempDir(), LiteDir: t.TempDir(), Cwd: t.TempDir()})
		rt.Secrets = obf
		m := newTestModel(t, rt)
		raw := "!echo Authorization: Bearer " + token
		cmd := m.bashPrompt(raw)
		if cmd == nil {
			t.Fatal("no command")
		}
		m.Update(cmd())
		var shown bool
		for _, r := range m.rows {
			shown = shown || strings.Contains(r.text, token)
		}
		if !shown {
			t.Errorf("%s: the screen must keep the typed command and its output", mode)
		}
		records, err := sess.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		last := records[len(records)-1].Message.Content[0].Text
		if strings.Contains(last, token) || !strings.Contains(last, "$$") || !strings.Contains(last, "The user ran this shell command locally") {
			t.Errorf("%s: stored message = %q", mode, last)
		}
	}
}

func TestSlashCommandsDuringTurn(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{text: "ok"})
	m := newTestModel(t, rt)
	m.busy, m.inTurn = true, true
	typeText(m, "/model other")
	press(m, tea.KeyEnter)
	if m.modelKey != "other" || m.editor.String() != "" {
		t.Fatalf("/model mid-turn: key %q, editor %q", m.modelKey, m.editor.String())
	}
	typeText(m, "/new")
	press(m, tea.KeyEnter)
	if got := m.editor.String(); got != "/new" {
		t.Fatalf("refused /new should keep the draft, editor = %q", got)
	}
	if last := m.rows[len(m.rows)-1]; last.kind != rowError || !strings.Contains(last.text, "/new is unavailable while working") {
		t.Fatalf("last row = %#v", last)
	}
	if got := rt.Loop.TakeSteers(); len(got) != 0 {
		t.Fatalf("commands were steered: %q", got)
	}
}

// A tall prompt with wrapped lines scrolls so the cursor row stays visible:
// the window counts screen rows, not logical lines.
func TestTallWrappedPromptKeepsCursorVisible(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	long := strings.Repeat("word ", 12) // wraps at width 30
	for i := 0; i < 5; i++ {
		typeText(m, long+fmt.Sprint(i))
		press(m, tea.KeyCtrlJ)
	}
	typeText(m, "lastline")
	rows := m.inputView(30)
	if len(rows) != 6 {
		t.Fatalf("rows = %d, want 6", len(rows))
	}
	if last := rows[len(rows)-1]; !strings.Contains(last, "lastline") || !strings.Contains(last, ansiInv) {
		t.Fatalf("bottom row %q does not hold the cursor line", last)
	}
}

// Calls without an ID are not matched to results, so one call's cached diff is
// never shown on another.
func TestFocusEmptyCallIDsShareNoDiff(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\nnew\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "transcript.jsonl")
	call := func(id, old string) string {
		return `{"type":"message","id":"` + id + `","message":{"role":"assistant","content":[{"type":"tool_call","toolCall":{"id":"","name":"edit","arguments":"{\"path\":\"a.txt\",\"old_string\":\"` + old + `\",\"new_string\":\"new\"}"}}]},"time":"2026-12-07T11:38:02Z"}`
	}
	result := func(id string) string {
		return `{"type":"message","id":"` + id + `","message":{"role":"tool","content":[{"type":"tool_result","toolResult":{"toolCallId":"","content":"edited"}}]},"time":"2026-12-07T11:38:03Z"}`
	}
	lines := []string{
		`{"type":"header","id":"r1","header":{"version":1,"id":"child","createdAt":"2026-12-07T11:38:00Z","cwd":"` + dir + `"},"time":"2026-12-07T11:38:00Z"}`,
		call("r2", "one"), result("r2r"), call("r3", "zero"), result("r3r"),
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &focusState{title: "t", path: path}
	if err := f.load(false); err != nil {
		t.Fatal(err)
	}
	for _, r := range f.rows {
		if r.kind == rowToolCall && r.diff != nil {
			t.Fatal("a call without an ID got a result and diff by the empty key")
		}
	}
}

// A growing subagent transcript is reloaded, but an edit diff already built
// for a finished call is kept, not rebuilt against whatever is on disk now.
func TestFocusReloadKeepsExistingEditDiffs(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(target, []byte("one\nnew\nthree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "transcript.jsonl")
	lines := []string{
		`{"type":"header","id":"r1","header":{"version":1,"id":"child","createdAt":"2026-12-07T11:38:00Z","cwd":"` + dir + `"},"time":"2026-12-07T11:38:00Z"}`,
		`{"type":"message","id":"r3","message":{"role":"assistant","content":[{"type":"tool_call","toolCall":{"id":"c1","name":"edit","arguments":"{\"path\":\"a.txt\",\"old_string\":\"old\",\"new_string\":\"new\"}"}}]},"time":"2026-12-07T11:38:02Z"}`,
		`{"type":"message","id":"r4","message":{"role":"tool","content":[{"type":"tool_result","toolResult":{"toolCallId":"c1","content":"edited"}}]},"time":"2026-12-07T11:38:03Z"}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &focusState{title: "t", path: path}
	if err := f.load(false); err != nil {
		t.Fatal(err)
	}
	var first *editDiff
	for _, r := range f.rows {
		if r.kind == rowToolCall {
			first = r.diff
		}
	}
	if first == nil {
		t.Fatal("edit call carries no diff")
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	more := `{"type":"message","id":"r5","message":{"role":"assistant","content":[{"type":"text","text":"later"}]},"time":"2026-12-07T11:38:04Z"}` + "\n"
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.WriteString(more); err != nil {
		t.Fatal(err)
	}
	fh.Close()
	if err := f.load(false); err != nil {
		t.Fatal(err)
	}
	for _, r := range f.rows {
		if r.kind == rowToolCall && r.diff != first {
			t.Fatal("reload rebuilt the diff of a finished edit")
		}
	}
}

func TestBashPromptDoesNotInheritPreviousTurnOutputForTokenRate(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.usage.outputTokens = 5000 // produced by an earlier model turn
	m.turnOutputStart = 0
	if cmd := m.bashPrompt("!true"); cmd == nil {
		t.Fatal("no command")
	}
	if rate := m.tokenRate(); rate != 0 {
		t.Fatalf("tokenRate during a shell command = %v, want 0 (no samples)", rate)
	}
}

func TestFollowTailWhileFocusedKeepsSavedMainScroll(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	header := `{"type":"header","id":"r1","header":{"version":1,"id":"child","createdAt":"2026-12-07T11:38:00Z","cwd":"/gone"},"time":"2026-12-07T11:38:00Z"}`
	if err := os.WriteFile(path, []byte(header+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.scroll = 7
	m.focusAgent(AgentRow{Description: "child", Session: path})
	if m.focus == nil {
		t.Fatal("agent not focused")
	}
	m.followTail() // a turn ended while the child is focused
	m.unfocus()
	if m.scroll != 7 {
		t.Fatalf("main scroll after unfocus = %d, want the saved 7", m.scroll)
	}
}

func TestFinishedTurnAndShellCommandReleaseTheirContext(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	for name, msg := range map[string]tea.Msg{"turn": turnDoneMsg{}, "bash": bashDoneMsg{excluded: true}} {
		m := newTestModel(t, rt)
		released := false
		m.cancel = func() { released = true }
		m.Update(msg)
		if !released || m.cancel != nil {
			t.Errorf("%s done: context released = %v, cancel cleared = %v", name, released, m.cancel == nil)
		}
	}
}

func TestBashDisplayCapKeepsValidUTF8(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	// The 16 KiB cap lands on the second byte of the é.
	m.bashDone(bashDoneMsg{raw: "!x", output: strings.Repeat("a", 16<<10-1) + "é" + "tail", excluded: true})
	last := m.rows[len(m.rows)-1].text
	if !utf8.ValidString(last) || !strings.Contains(last, "display truncated") {
		t.Fatalf("display cap: valid = %v, tail %q", utf8.ValidString(last), last[len(last)-40:])
	}

	m.rows = append(m.rows, row{kind: rowToolCall, name: "bash"})
	m.calls = map[string]int{"c1": len(m.rows) - 1}
	m.addToolUpdate(&agent.ToolCall{ID: "c1", Name: "bash"}, strings.Repeat("é", maxLiveOutput)+"y")
	if live := m.rows[len(m.rows)-1].live; !utf8.ValidString(live) || !strings.HasSuffix(live, "y") {
		t.Fatalf("live tail not valid UTF-8 (%d bytes)", len(live))
	}
}

func TestFailedShellCommandIsShownAsError(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	for failed, want := range map[bool]rowKind{true: rowError, false: rowInfo} {
		m := newTestModel(t, rt)
		m.bashDone(bashDoneMsg{raw: "!x", output: "out\n[exit 1 in 1s]\n", failed: failed, excluded: true})
		if got := m.rows[len(m.rows)-1].kind; got != want {
			t.Errorf("failed=%v: row kind %v, want %v", failed, got, want)
		}
	}
}

func TestNewAndResumeCloseTheReplacedSession(t *testing.T) {
	rt, old := newTestRuntime(t, fakeProvider{})
	next, err := session.Create(session.Options{Root: t.TempDir(), Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	t.Cleanup(func() { next.Close() })
	lp := rt.Loop
	rt.Resume = func(string) (*session.Session, *loop.Loop, error) { return next, lp, nil }
	m := newTestModel(t, rt)
	m.command("/new")
	if m.rt.Session != next {
		t.Fatal("runtime did not adopt the new session")
	}
	if err := old.AppendEvent(agent.StreamEvent{Type: "done"}); !errors.Is(err, session.ErrClosed) {
		t.Fatalf("replaced session still open: append err = %v", err)
	}
	if err := next.AppendEvent(agent.StreamEvent{Type: "done"}); err != nil {
		t.Fatalf("adopted session unusable: %v", err)
	}
	// Resuming into the session already in use must not close it.
	m.rt.Resume = func(string) (*session.Session, *loop.Loop, error) { return next, lp, nil }
	m.command("/new")
	if err := next.AppendEvent(agent.StreamEvent{Type: "done"}); err != nil {
		t.Fatalf("same session was closed: %v", err)
	}
}

func TestAutoPreviewIgnoresTextResultsNamingImages(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	path := writeImage(t, t.TempDir(), "shot.png", 2, 2, png.Encode)
	before := len(m.rows)
	m.previewFromToolResult("# README\n![x](" + path + ")\n")
	m.previewFromToolResult("see " + path + " for details")
	if len(m.rows) != before {
		t.Fatalf("text read result added %d rows", len(m.rows)-before)
	}
}

// Below 24 columns there is no position marker, and a cursor at the end of a
// full row still needs its own cell inside the width.
func TestNarrowPromptKeepsCursorCellInsideWidth(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	typeText(m, "abcdefgh")
	for _, row := range m.inputView(10) {
		if w := displayWidth(stripANSI(row)); w > 10 {
			t.Fatalf("row %q is %d columns, want at most 10", stripANSI(row), w)
		}
	}
}

// Recalled history and completed file names reach the editor without raw
// tabs or escape sequences, as typed text does.
func TestEditorSanitizesHistoryAndFileCompletion(t *testing.T) {
	rt, sess := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.history = []string{"a\tb\x1b[31mc"}
	press(m, tea.KeyUp)
	if got := m.editor.String(); got != "a    bc" {
		t.Fatalf("recalled history = %q", got)
	}
	m.editor.reset()
	if err := os.WriteFile(filepath.Join(sess.Header().Cwd, "x\x1b[2Jy.txt"), []byte("x"), 0o600); err != nil {
		t.Skipf("file name with ESC not supported: %v", err)
	}
	typeText(m, "@x")
	press(m, tea.KeyTab)
	if got := m.editor.String(); got != "@xy.txt" {
		t.Fatalf("completed name = %q", got)
	}
}

func TestEditorPositionCountsDisplayColumns(t *testing.T) {
	e := &editor{}
	e.insert("a世b")
	if line, col := e.position(); line != 1 || col != 5 {
		t.Fatalf("position = %d:%d, want 1:5", line, col)
	}
}

func TestColumnSliceKeepsWideRuneStartingInRange(t *testing.T) {
	if got := columnSlice("ab世界", 0, 3); got != "ab世" {
		t.Fatalf("columnSlice = %q, want ab世", got)
	}
	if got := columnSlice("ab世界", 2, 4); got != "世" {
		t.Fatalf("columnSlice = %q, want 世", got)
	}
}

func TestCutOffResponseShowsNotice(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.apply(agent.StreamEvent{Type: "text", Delta: "half an ans"})
	m.apply(agent.StreamEvent{Type: "done", StopReason: "length"})
	last := m.rows[len(m.rows)-1]
	if last.kind != rowInfo || last.text != cutOffNotice {
		t.Fatalf("last row = %+v", last)
	}
}

// A provider that restarts its call ids per response reuses one: the second
// call gets its own box and the first keeps its command and output.
func TestRepeatedToolCallIDAddsANewBox(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.height = 60
	run := func(command, output string) {
		call := &agent.ToolCall{ID: "bash:0", Name: "bash", Arguments: `{"command":"` + command + `"}`}
		send(m, streamMsg{ev: agent.StreamEvent{Type: "tool_call", ToolCall: call}})
		send(m, streamMsg{ev: agent.StreamEvent{Type: "tool_update", ToolCall: call, Delta: "live " + output}})
		send(m, streamMsg{ev: agent.StreamEvent{Type: "tool_result", ToolCall: call, Delta: output}})
	}
	run("first-command", "first-output")
	run("second-command", "second-output")
	view := stripANSI(m.View())
	for _, want := range []string{"first-command", "first-output", "second-command", "second-output"} {
		if !strings.Contains(view, want) {
			t.Fatalf("view lost %q:\n%s", want, view)
		}
	}

	// A call cut off without a result does not lend its box to the next turn.
	open := &agent.ToolCall{ID: "bash:0", Name: "bash", Arguments: `{"command":"cut-off"}`}
	send(m, streamMsg{ev: agent.StreamEvent{Type: "tool_call", ToolCall: open}})
	send(m, turnDoneMsg{err: context.Canceled})
	run("third-command", "third-output")
	view = stripANSI(m.View())
	for _, want := range []string{"cut-off", "third-command", "third-output"} {
		if !strings.Contains(view, want) {
			t.Fatalf("view lost %q:\n%s", want, view)
		}
	}
}

// While the reader is scrolled back, output arriving below leaves the lines on
// screen where they are.
func TestScrolledViewStaysPutWhileOutputStreams(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	for i := range 100 {
		m.rows = append(m.rows, row{kind: rowInfo, text: fmt.Sprintf("line-%03d", i)})
	}
	top := func() string {
		view := stripANSI(m.View())
		return strings.Join(strings.Split(view, "\n")[:10], "\n")
	}
	m.View()
	press(m, tea.KeyPgUp)
	press(m, tea.KeyPgUp)
	before := top()
	check := func(step string) {
		t.Helper()
		if after := top(); after != before {
			t.Fatalf("%s moved the text:\n%s\nwas:\n%s", step, after, before)
		}
	}
	for i := range 30 {
		send(m, streamMsg{ev: agent.StreamEvent{Type: "thinking", Delta: "thought\n"}})
		check(fmt.Sprintf("thinking delta %d", i))
	}
	for i := range 30 {
		send(m, streamMsg{ev: agent.StreamEvent{Type: "text", Delta: "paragraph\n\n"}})
		check(fmt.Sprintf("text delta %d", i))
	}
	send(m, streamMsg{ev: agent.StreamEvent{Type: "error", Error: "rate limited", Retryable: true}})
	check("a retry that drops the live answer")
	send(m, turnDoneMsg{})
	check("the end of the turn")

	// Back at the tail, new lines scroll in as before.
	for range 20 {
		press(m, tea.KeyPgDown)
	}
	m.rows = append(m.rows, row{kind: rowInfo, text: "newest"})
	if !strings.Contains(stripANSI(m.View()), "newest") {
		t.Fatal("the view no longer follows the tail")
	}

	// Scrolling inside a subagent view and returning keeps the main position.
	press(m, tea.KeyPgUp)
	before = top()
	m.focus = &focusState{mainScroll: m.scroll, mainLines: m.bodyLen, mainWidth: m.bodyWidth}
	m.scroll, m.bodyLen = 0, 0
	for range 5 {
		send(m, streamMsg{ev: agent.StreamEvent{Type: "text", Delta: "while away\n\n"}})
		m.View()
	}
	m.unfocus()
	check("returning from a subagent")
}

// A label shown on one row must not carry a line break into the frame.
func TestLabelsWithLineBreaksStayOnOneRow(t *testing.T) {
	two := "first\nsecond"
	m := &model{agents: &agentsState{rows: []AgentRow{{Description: two, Model: two, Error: two, State: "failed"}}}}
	lines := m.agentsView(80)
	for _, r := range []*row{
		{kind: rowToolCall, name: "bash", args: `{"description":"first\nsecond","command":"ls"}`, complete: true},
		{kind: rowToolCall, name: "task", args: `{"tasks":[{"description":"first\nsecond","agent":"first\nsecond"}]}`, complete: true},
		{kind: rowToolCall, name: "grep", args: `{"pattern":"first\nsecond","path":"first\nsecond"}`, complete: true},
		{kind: rowToolCall, name: "edit", args: `{"path":"x"}`, diff: &editDiff{path: two}, complete: true},
	} {
		lines = append(lines, renderToolBox(r, 80)...)
	}
	for _, line := range lines {
		if strings.Contains(line, "\n") {
			t.Errorf("one row holds a line break: %q", stripANSI(line))
		}
	}
}

// A model id may hold ':'; only a known level name after the last one is a
// thinking level.
func TestSplitModelKeyKeepsColonInModelID(t *testing.T) {
	for key, want := range map[string][3]string{
		"ollama/qwen3:8b":        {"ollama", "ollama/qwen3:8b", ""},
		"openrouter/x:free:high": {"openrouter", "openrouter/x:free", "high"},
		"acme/test:low":          {"acme", "acme/test", "low"},
		"plain":                  {"", "plain", ""},
	} {
		provider, model, thinking := splitModelKey(key)
		if got := [3]string{provider, model, thinking}; got != want {
			t.Errorf("splitModelKey(%q) = %q, want %q", key, got, want)
		}
	}
}

type panicProvider struct{}

func (panicProvider) Stream(context.Context, provider.Request) error { panic("boom") }

// Bubble Tea restores the terminal after a panic on its own goroutines only, so
// a turn has to report one instead of ending the process.
func TestPanicInATurnIsReported(t *testing.T) {
	rt, _ := newTestRuntime(t, panicProvider{})
	m := newTestModel(t, rt)
	wait := m.startTurn("hello")
	for {
		msg := wait()
		m.Update(msg)
		if _, done := msg.(turnDoneMsg); done {
			break
		}
	}
	if view := stripANSI(m.View()); !strings.Contains(view, "boom") || m.busy {
		t.Fatalf("the panic is not reported (busy %v):\n%s", m.busy, view)
	}
}

type failingProvider struct {
	err    error
	during func()
}

func (p failingProvider) Stream(context.Context, provider.Request) error {
	if p.during != nil {
		p.during()
	}
	return p.err
}

// The loop emits a final error as an event and returns it as well; the
// transcript says it once.
func TestFailedTurnIsReportedOnce(t *testing.T) {
	for _, c := range []struct {
		err          error
		word, report string
	}{
		{errors.New("key rejected"), "key rejected", "! key rejected"},
		{context.Canceled, "aborted", "[aborted]"},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		failing := failingProvider{err: c.err}
		if errors.Is(c.err, context.Canceled) {
			failing.during = cancel // as Esc during the request does
		}
		rt, _ := newTestRuntime(t, failing)
		m := newTestModel(t, rt)
		m.baseCtx = ctx
		wait := m.startTurn("hello")
		for {
			msg := wait()
			m.Update(msg)
			if _, done := msg.(turnDoneMsg); done {
				break
			}
		}
		view := stripANSI(m.View())
		if strings.Count(view, c.word) != 1 || !strings.Contains(view, c.report) {
			t.Fatalf("want one %q:\n%s", c.report, view)
		}
	}
}

// A resumed session already fills part of the context window: the status line
// takes that from the last response the transcript recorded.
func TestResumedSessionShowsItsRecordedContext(t *testing.T) {
	rt, sess := newTestRuntime(t, fakeProvider{})
	record := func(s *session.Session, u agent.Usage) {
		t.Helper()
		if err := s.AppendEvent(agent.StreamEvent{Type: "usage", Usage: &u}); err != nil {
			t.Fatal(err)
		}
	}
	record(sess, agent.Usage{InputTokens: 10})
	record(sess, agent.Usage{InputTokens: 1000, CacheReadTokens: 140000, CacheWriteTokens: 9000, OutputTokens: 5})
	m := newTestModel(t, rt)
	if m.contextTokens != 150000 {
		t.Fatalf("at startup contextTokens = %d, want 150000", m.contextTokens)
	}
	next, err := session.Create(session.Options{Root: t.TempDir(), Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	record(next, agent.Usage{InputTokens: 70})
	m.adoptSession(next, rt.Loop, "resumed")
	if m.contextTokens != 70 {
		t.Fatalf("after /resume contextTokens = %d, want 70", m.contextTokens)
	}

	// Compaction keeps the usage events, but they describe the longer history.
	for i := range 6 {
		role := agent.RoleUser
		if i%2 == 1 {
			role = agent.RoleAssistant
		}
		if err := next.AppendMessage(agent.Message{Role: role, Content: []agent.ContentPart{{Type: "text", Text: strings.Repeat("words ", 2000)}}}); err != nil {
			t.Fatal(err)
		}
	}
	record(next, agent.Usage{InputTokens: 9000})
	if _, err := next.Compact(context.Background(), session.CompactOptions{KeepRecent: 2}); err != nil {
		t.Fatal(err)
	}
	if got := lastContextTokens(next); got != 0 {
		t.Fatalf("after compaction context = %d, want 0", got)
	}
	record(next, agent.Usage{InputTokens: 300})
	if got := lastContextTokens(next); got != 300 {
		t.Fatalf("after the next reply context = %d, want 300", got)
	}
}

// Decoding a large image takes long enough to freeze keys and redraws, so the
// update loop only queues it.
func TestPreviewDecodesOffTheUpdateLoop(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.height = 40
	path := writeImage(t, t.TempDir(), "shot.png", 2, 2, png.Encode)
	enter := func() tea.Cmd {
		t.Helper()
		m.editor.reset()
		typeText(m, "/preview "+path)
		_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
		if strings.Contains(m.View(), "▀") {
			t.Fatal("the image was decoded inside Update")
		}
		if cmd == nil {
			t.Fatal("no command decodes the image")
		}
		return cmd
	}
	done := enter()()
	m.Update(done)
	if !strings.Contains(m.View(), "▀") {
		t.Fatalf("the decoded image is missing:\n%s", stripANSI(m.View()))
	}

	m.command("/clear")
	cmd := enter()
	m.command("/clear")
	m.Update(cmd())
	if strings.Contains(m.View(), "▀") {
		t.Fatal("an image for a cleared transcript came back")
	}
}
