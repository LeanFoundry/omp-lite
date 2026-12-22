// Package tui implements the interactive terminal shell, omp-lite's default
// interface; -line selects the line interface instead.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/loop"
	"omp-lite/internal/secrets"
	"omp-lite/internal/session"
	"omp-lite/internal/tools"
	"omp-lite/internal/usage"
)

// Runtime is the session state the shell drives. Every optional hook may be
// nil; the shell degrades to the information it already has.
type Runtime struct {
	Loop      *loop.Loop
	Session   *session.Session
	ModelName func() string
	// ModelDisplay is the model catalog's human name for the status line.
	// It falls back to ModelName when nil or empty.
	ModelDisplay func() string
	SetModel     func(key string) (string, error)
	// Logins lists the providers /login can store an API key for, in picker
	// order. Login validates and stores a key and returns the lines to print;
	// it runs off the update loop and stops when ctx is cancelled. Either
	// being nil makes /login report that it is unavailable.
	Logins func() []LoginOption
	Login  func(ctx context.Context, id, key string) ([]string, error)
	// LoginBlocked says why no key can be stored here and what to do instead,
	// or returns "". Nil means /login works.
	LoginBlocked func() string
	// Models lists the models the Alt+P picker offers. Nil keeps a bare /model
	// printing the active model and disables Alt+P.
	Models func() []ModelOption
	// ListSessions lists resumable native session ids under the agent dir.
	ListSessions func() ([]string, error)
	// Resume opens an existing session by id, or creates a new one when id is
	// empty. It returns the fresh loop; the shell rebinds its event sink.
	Resume func(id string) (*session.Session, *loop.Loop, error)
	// RoleName is the active model role, shown in the status line.
	RoleName func() string
	// History searches the shared prompt store. It is queried with the
	// filter text from the ctrl+r overlay; an empty query asks for recents.
	History func(query string) ([]string, error)
	// Agents snapshots subagent state for the agents overlay, opened by ←← on
	// an empty draft or /agents. Nil opens an empty roster.
	Agents func() []AgentRow
	// AppendHistory records one submitted prompt in the shared store.
	AppendHistory func(prompt string)
	// Cost prices one provider usage record for the status line. Nil hides
	// the cost field.
	Cost func(modelKey string, usage agent.Usage) float64
	// PreviewImages reports whether the terminal can render ANSI truecolor
	// half blocks. Nil assumes it can.
	PreviewImages func() bool
	// Asker renders tool questions as a modal. Nil keeps the non-interactive
	// fallback used by headless runs.
	Asker *Asker
	// StatusLine is the parsed statusLine.* configuration. Nil keeps the
	// built-in status row.
	StatusLine *config.StatusLineConfig
	// StatusCommand runs the legacy statusline.command hook. It is called at
	// most every two seconds from a Bubble Tea command and must return one line.
	StatusCommand func() string
	// ContextWindow reports the active model's window for context segments.
	ContextWindow func() int
	// Usage fetches the provider quota for a model key. A nil report hides
	// the quota item; an error keeps the last one. Nil disables it.
	Usage func(ctx context.Context, modelKey string) (*usage.Report, error)
	// Secrets obfuscates what the TUI stores as user text itself: a `!command`
	// and its output. Nil disables it.
	Secrets *secrets.Obfuscator
	// Plain disables ANSI styling in the transcript. It is the embedded
	// equivalent of the --plain CLI switch; NO_COLOR still applies.
	Plain bool
}

// AgentRow is one subagent's state for the agents overlay.
type AgentRow struct {
	Description string
	Model       string
	Session     string // session directory, resumable through Resume
	State       string // running | done | failed | canceled
	Elapsed     time.Duration
	Error       string
}

type streamMsg struct{ ev agent.StreamEvent }
type turnDoneMsg struct{ err error }
type bashDoneMsg struct {
	raw      string
	output   string
	failed   bool
	excluded bool
	err      error
}
type statusTickMsg struct{}
type statusRefreshMsg struct {
	git     *gitFacts
	command string
	session string // session ID the refresh ran for; a result for another session is dropped
}
type historyMsg struct {
	query string
	items []string
	err   error
}

type historySeedMsg struct {
	items []string
	err   error
}

type rateSample struct {
	output  int64
	elapsed time.Duration
}

type model struct {
	rt      *Runtime
	baseCtx context.Context
	done    chan struct{}
	events  chan tea.Msg

	editor  editor
	history []string // submitted prompts, oldest first
	histIdx int      // -1 while editing a fresh draft
	draft   string

	search     searchState
	slashIndex int
	slashOff   bool
	resumePick *resumePickState
	modelPick  *modelPickState
	login      *loginState
	agents     *agentsState
	focus      *focusState // subagent transcript shown instead of the main one

	// Key chords that share state, mirroring omp: ←← opens the agents view,
	// and a second ctrl+c inside 500ms exits.
	lastLeftTap time.Time
	leftTaps    int
	lastCtrlC   time.Time

	rows      []row
	liveText  strings.Builder
	liveThink strings.Builder
	// thinkStream holds the rendered part of liveThink.
	thinkStream streamRender
	liveRow     int            // assistant row being streamed, -1 when none
	calls       map[string]int // tool call id -> row index

	busy        bool
	inTurn      bool     // a model turn (not a ! command) is running
	pending     []string // steering messages the loop has not delivered yet
	forceSend   bool     // an empty Enter stopped the turn to send pending now
	turnStarted time.Time
	cancel      context.CancelFunc

	width, height int
	scroll        int // lines above the tail; 0 follows the tail
	// bodyLen and bodyWidth are the body's length and width when scroll was
	// last applied, to tell growth below a scrolled-back reader.
	bodyLen, bodyWidth int

	usage           usageTotals
	turnUsageStart  usageTotals
	rateSamples     []rateSample
	turnOutputStart int64
	lastTurn        time.Duration
	cost            float64
	costKnown       bool
	sawUsage        bool
	modelKey        string
	role            string
	started         time.Time
	contextTokens   int
	git             *gitFacts
	gitBaseline     *gitFacts
	gitBaselineSet  bool
	statusRunning   bool // a statusRefreshCmd is in flight; its result clears this
	gitSessionID    string
	commandLine     string
	fileCycle       struct{ token, orig string }
	usageState

	quit bool
	ask  *askState
	// queued holds the commands the next Update returns, and previews numbers
	// the image rows waiting for one.
	queued   []tea.Cmd
	previews int
	now      func() time.Time // the clock of the approval guard; nil is time.Now

	expandTools bool // ctrl+o: tool boxes show full output

	// Mouse: a drag selects transcript text and copies it on release; a click
	// in the editor moves the cursor. layout and inputRows describe the last
	// frame; clipboard receives the OSC 52 sequence (nil disables copying).
	sel       selection
	layout    screenLayout
	inputRows []inputRow
	clipboard io.Writer
}

// Run starts the interactive shell and blocks until it exits. Terminal state
// is restored by Bubble Tea on normal exit, interrupt, and panic.
func Run(ctx context.Context, rt *Runtime) (err error) {
	if rt == nil || rt.Loop == nil || rt.Session == nil {
		return errors.New("tui: incomplete runtime")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	SetPlain(rt.Plain)
	m := newModel(ctx, rt)

	defer close(m.done)
	defer m.cancelTurn()
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("tui: recovered panic: %v", r)
		}
	}()

	out := &lockedOutput{f: os.Stdout}
	m.clipboard = out
	program := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion(), tea.WithOutput(out))
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-ctx.Done():
			program.Send(tea.QuitMsg{})
		case <-stopWatch:
		}
	}()
	_, err = program.Run()
	return err
}

func newModel(ctx context.Context, rt *Runtime) *model {
	m := &model{
		rt:        rt,
		baseCtx:   ctx,
		done:      make(chan struct{}),
		events:    make(chan tea.Msg, 256),
		histIdx:   -1,
		liveRow:   -1,
		calls:     make(map[string]int),
		costKnown: rt.Cost != nil,
		started:   time.Now(),
	}
	m.contextTokens = lastContextTokens(rt.Session)
	m.modelKey = m.currentModel()
	// Stream events originate on the turn goroutine; the channel keeps all
	// model mutation on the Bubble Tea update loop.
	m.bindLoop(rt.Loop)
	if rt.RoleName != nil {
		m.role = strings.TrimSpace(rt.RoleName())
	}
	m.rows = append(m.rows, row{kind: rowInfo, text: "omp-lite · " + m.modelKey + " · /help for commands"})
	return m
}

// resumePickState is the session picker opened by a bare /resume.
type resumePickState struct {
	ids   []string
	index int
}

func (m *model) resumePickView(width int) []string {
	p := m.resumePick
	if p == nil || len(p.ids) == 0 {
		return nil
	}
	if width < 16 {
		width = 16
	}
	const visible = 10
	start := 0
	if p.index >= visible {
		start = p.index - visible + 1
	}
	end := start + visible
	if end > len(p.ids) {
		end = len(p.ids)
	}
	out := []string{ansiDim + "Resume a session · ↑/↓ select · Enter open · Esc cancel" + ansiReset}
	for i := start; i < end; i++ {
		prefix := "  "
		style := ansiDim
		if i == p.index {
			prefix = "> "
			style = ansiAccent
		}
		out = append(out, trimStyled(prefix+style+sanitize(p.ids[i])+ansiReset, width))
	}
	return out
}

func (m *model) resumePickKey(key tea.KeyMsg) tea.Cmd {
	p := m.resumePick
	if p == nil {
		return nil
	}
	switch key.Type {
	case tea.KeyUp:
		if p.index > 0 {
			p.index--
		}
	case tea.KeyDown:
		if p.index+1 < len(p.ids) {
			p.index++
		}
	case tea.KeyEnter:
		m.resumePick = nil
		m.switchSession(p.ids[p.index])
	case tea.KeyEsc, tea.KeyCtrlC:
		m.resumePick = nil
	}
	return nil
}

// agentsState is the subagent monitor opened by ←← on an empty draft or
// /agents.
type agentsState struct {
	rows  []AgentRow
	index int
}

// openAgents snapshots the runtime's subagent rows. requireContent keeps the
// double-left gesture inert until a subagent exists, matching omp's Agent Hub
// from the main session; an explicit /agents still opens the empty roster.
func (m *model) openAgents(requireContent bool) {
	var rows []AgentRow
	if m.rt != nil && m.rt.Agents != nil {
		rows = m.rt.Agents()
	}
	if requireContent && len(rows) == 0 {
		return
	}
	m.agents = &agentsState{rows: rows}
}

// refreshAgents re-reads the subagent snapshot for the open overlay, keeping
// the selected row addressable.
func (m *model) refreshAgents() {
	if m.agents == nil || m.rt == nil || m.rt.Agents == nil {
		return
	}
	m.agents.rows = m.rt.Agents()
	if m.agents.index >= len(m.agents.rows) {
		m.agents.index = len(m.agents.rows) - 1
	}
	if m.agents.index < 0 {
		m.agents.index = 0
	}
}

// agentsKey drives the monitor: arrows select, Enter views the child's
// transcript, Esc/ctrl+c close.
func (m *model) agentsKey(key tea.KeyMsg) tea.Cmd {
	a := m.agents
	switch key.Type {
	case tea.KeyEsc, tea.KeyCtrlC:
		m.agents = nil
	case tea.KeyUp:
		if a.index > 0 {
			a.index--
		}
	case tea.KeyDown:
		if a.index+1 < len(a.rows) {
			a.index++
		}
	case tea.KeyPgUp:
		a.index -= agentsVisible
		if a.index < 0 {
			a.index = 0
		}
	case tea.KeyPgDown:
		a.index += agentsVisible
		if a.index >= len(a.rows) {
			a.index = len(a.rows) - 1
		}
		if a.index < 0 {
			a.index = 0
		}
	case tea.KeyEnter:
		if len(a.rows) == 0 || a.rows[a.index].Session == "" {
			return nil
		}
		agent := a.rows[a.index]
		m.agents = nil
		m.focusAgent(agent)
	}
	return nil
}

const agentsVisible = 8

func (m *model) agentsView(width int) []string {
	a := m.agents
	if a == nil {
		return nil
	}
	if width < 20 {
		width = 20
	}
	out := []string{ansiAccent + "Agents" + ansiReset + ansiDim + "  ↑/↓ select · Enter view transcript · Esc close" + ansiReset}
	if len(a.rows) == 0 {
		return append(out, ansiDim+"  no subagents yet"+ansiReset)
	}
	start := 0
	if a.index >= agentsVisible {
		start = a.index - agentsVisible + 1
	}
	end := minInt(start+agentsVisible, len(a.rows))
	for i := start; i < end; i++ {
		agent := a.rows[i]
		prefix, style := "  ", ansiDim
		if i == a.index {
			prefix, style = "> ", ansiAccent
		}
		glyph, glyphStyle := "✔", ansiDim
		switch agent.State {
		case "running":
			glyph, glyphStyle = "●", ansiCyan
		case "failed":
			glyph, glyphStyle = "✖", ansiRed
		case "canceled":
			glyph, glyphStyle = "⊘", ansiDim
		}
		line := prefix + glyphStyle + glyph + ansiReset + " "
		label := segmentText(agent.Description)
		if label == "" {
			label = "(no description)"
		}
		line += style + label + ansiReset
		if agent.State != "" && agent.State != "done" {
			line += ansiDim + " · " + agent.State + ansiReset
		}
		if agent.Model != "" {
			line += ansiDim + " · " + segmentText(agent.Model) + ansiReset
		}
		if agent.Elapsed > 0 {
			line += ansiDim + " · " + formatAgentElapsed(agent.Elapsed) + ansiReset
		}
		if agent.State == "failed" && agent.Error != "" {
			line += ansiDim + " · " + segmentText(agent.Error) + ansiReset
		}
		out = append(out, trimStyled(line, width))
	}
	return out
}

// formatAgentElapsed keeps the monitor row short: seconds under a minute,
// then minutes and hours.
func formatAgentElapsed(d time.Duration) string {
	secs := int(d.Seconds())
	switch {
	case secs < 60:
		return fmt.Sprintf("%ds", secs)
	case secs < 3600:
		return fmt.Sprintf("%dm%02ds", secs/60, secs%60)
	default:
		return fmt.Sprintf("%dh%02dm", secs/3600, secs%3600/60)
	}
}

// omp's agent-hub gesture timings: a second ← lands at least 40ms and under
// 500ms after the first; closer taps are a terminal burst and never fire.
const (
	leftTapMinGap = 40 * time.Millisecond
	leftTapMaxGap = 500 * time.Millisecond
)

// detectLeftDoubleTap reports whether this ← completes a deliberate double
// tap. Bursts (a third tap before a quiet gap) stay inert.
func (m *model) detectLeftDoubleTap() bool {
	now := time.Now()
	sinceLast := now.Sub(m.lastLeftTap)
	m.lastLeftTap = now
	if sinceLast >= leftTapMaxGap {
		m.leftTaps = 1
		return false
	}
	m.leftTaps++
	if m.leftTaps == 2 && sinceLast >= leftTapMinGap {
		m.leftTaps = 0
		m.lastLeftTap = time.Time{}
		return true
	}
	return false
}

// switchSession opens id through the runtime and adopts the returned loop.
func (m *model) switchSession(id string) {
	if m.rt == nil || m.rt.Resume == nil {
		m.rows = append(m.rows, row{kind: rowError, text: "resume is unavailable in this build"})
		return
	}
	sess, lp, err := m.rt.Resume(id)
	if err != nil {
		m.rows = append(m.rows, row{kind: rowError, text: err.Error()})
		return
	}
	m.adoptSession(sess, lp, "resumed "+sess.Header().ID)
}

// bindLoop points a loop at the shell's event channel. Called for the initial
// loop and again after /resume or /new replaces it.
func (m *model) bindLoop(lp *loop.Loop) {
	if lp == nil {
		return
	}
	lp.SetOut(func(ev agent.StreamEvent) {
		select {
		case m.events <- streamMsg{ev}:
		case <-m.done:
		}
	})
}

// adoptSession swaps the active session and clears per-session view state.
func (m *model) adoptSession(sess *session.Session, lp *loop.Loop, note string) {
	m.cancelTurn()
	for {
		select {
		case <-m.events:
			continue
		default:
		}
		break
	}
	if old := m.rt.Session; old != nil && old != sess {
		_ = old.Close() // releases the transcript handle once the replacement is open
	}
	m.rt.Session, m.rt.Loop = sess, lp
	m.bindLoop(lp)
	m.busy = false
	m.inTurn = false
	m.pending = nil
	m.scroll = 0
	m.calls = make(map[string]int)
	m.costKnown = m.rt.Cost != nil
	m.usage = usageTotals{}
	m.turnUsageStart = usageTotals{}
	m.turnOutputStart = 0
	m.rateSamples = nil
	m.cost = 0
	m.contextTokens = lastContextTokens(sess)
	m.lastTurn = 0
	m.started = time.Now()
	m.turnStarted = time.Time{}
	m.git = nil
	m.gitBaseline = nil
	m.gitBaselineSet = false
	m.gitSessionID = ""
	m.liveText.Reset()
	m.resetThinking()
	m.liveRow = -1
	m.modelKey = m.currentModel()
	m.resumePick = nil
	m.modelPick = nil
	m.focus = nil
	if m.rt.RoleName != nil {
		m.role = strings.TrimSpace(m.rt.RoleName())
	}
	m.rows = append(m.rows[:0], row{kind: rowInfo, text: "omp-lite · " + m.modelKey + " · /help for commands"})
	if note != "" {
		m.rows = append(m.rows, row{kind: rowInfo, text: note})
	}
}

func (m *model) currentModel() string {
	if m.rt != nil && m.rt.Loop != nil {
		if key := m.rt.Loop.Model().Key; key != "" {
			return key
		}
	}
	if m.rt != nil && m.rt.ModelName != nil {
		if name := strings.TrimSpace(m.rt.ModelName()); name != "" {
			return name
		}
	}
	return "unknown"
}

func (m *model) Init() tea.Cmd {
	var cmds []tea.Cmd
	if m.rt != nil && m.rt.Asker != nil {
		cmds = append(cmds, waitAsk(m.rt.Asker))
	}
	if m.rt != nil {
		cmds = append(cmds, statusTick(), m.refreshStatusCmd(), m.syncUsage(false))
		if m.rt.History != nil {
			cmds = append(cmds, m.seedHistoryCmd())
		}
	}
	return tea.Batch(cmds...)
}

// statusRefreshCmd runs git and the legacy command off the update loop. Bubble
// Tea runs Cmd values in their own goroutine, so a slow status script cannot
// block typing.
func statusRefreshCmd(rt *Runtime) tea.Cmd {
	if rt == nil {
		return nil
	}
	cwd, sessionID := "", ""
	if rt.Session != nil {
		header := rt.Session.Header()
		cwd, sessionID = header.Cwd, header.ID
	}
	return func() tea.Msg {
		git := readGitFacts(cwd)
		command := ""
		if rt.StatusCommand != nil {
			command = strings.TrimSpace(rt.StatusCommand())
		}
		return statusRefreshMsg{git: git, command: command, session: sessionID}
	}
}

// refreshStatusCmd starts a status refresh unless one is still running, so a
// slow statusline hook never has more than one process per shell.
func (m *model) refreshStatusCmd() tea.Cmd {
	if m.statusRunning {
		return nil
	}
	cmd := statusRefreshCmd(m.rt)
	m.statusRunning = cmd != nil
	return cmd
}

// statusTick refreshes time, git and the legacy command at the documented
// two-second cadence without re-reading git on every keystroke.
func statusTick() tea.Cmd {
	return tea.Tick(2*time.Second, func(time.Time) tea.Msg { return statusTickMsg{} })
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.update(msg)
	if len(m.queued) > 0 {
		cmd = tea.Batch(append(m.queued, cmd)...)
		m.queued = nil
	}
	return next, cmd
}

// update applies msg; its handlers may also add to queued.
func (m *model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var usageCmd tea.Cmd
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.sel = selection{}
	case tea.KeyMsg:
		return m.handleKey(msg)
	case tea.MouseMsg:
		return m.handleMouse(msg)
	case askMsg:
		// No ask reader is armed until this question is answered or closed, so
		// a second request waits in the asker channel instead of replacing it.
		// The turn's event reader is already armed; a second one would race it
		// and apply stream events out of order.
		m.beginAsk(msg.delivery)
		return m, nil
	case previewMsg:
		m.finishPreview(msg)
		return m, nil
	case streamMsg:
		m.apply(msg.ev)
		return m, waitEvent(m.events)
	case statusRefreshMsg:
		m.statusRunning = false
		sessionID := m.sessionID()
		if msg.session != sessionID {
			return m, nil
		}
		if !m.gitBaselineSet || sessionID != m.gitSessionID {
			m.gitBaseline = cloneGitFacts(msg.git)
			m.gitBaselineSet = true
			m.gitSessionID = sessionID
		}
		m.git = msg.git
		m.commandLine = msg.command
		return m, nil
	case statusTickMsg:
		m.refreshAgents()
		m.refreshFocus()
		cmds := []tea.Cmd{statusTick(), m.syncUsage(false), m.closeExpiredAsk()}
		if !m.busy {
			cmds = append(cmds, m.refreshStatusCmd())
		}
		return m, tea.Batch(cmds...)
	case turnDoneMsg:
		if !m.turnStarted.IsZero() {
			elapsed := time.Since(m.turnStarted)
			m.lastTurn = elapsed
			output := m.usage.outputTokens - m.turnOutputStart
			if output > 0 && elapsed > 0 {
				m.rateSamples = append(m.rateSamples, rateSample{output: output, elapsed: elapsed})
				if len(m.rateSamples) > 3 {
					m.rateSamples = m.rateSamples[len(m.rateSamples)-3:]
				}
			}
		}
		m.busy = false
		m.inTurn = false
		m.turnStarted = time.Time{}
		m.cancelTurn()
		m.cancel = nil
		var askCmd tea.Cmd
		if m.ask != nil {
			m.ask = nil
			askCmd = waitAskCmd(m)
		}
		m.flush()
		clear(m.calls) // ids are only unique within a turn
		m.modelKey = m.currentModel()
		left := m.rt.Loop.TakeSteers()
		m.pending = nil
		forced := m.forceSend
		m.forceSend = false
		switch {
		case msg.err == nil:
		case errors.Is(msg.err, context.Canceled):
			m.rows = append(m.rows, row{kind: rowInfo, text: "[aborted]"})
		case errors.As(msg.err, new(*loop.RoundLimitError)):
			m.rows = append(m.rows, row{kind: rowInfo, text: msg.err.Error()})
		default:
			m.rows = append(m.rows, row{kind: rowError, text: msg.err.Error()})
			usageCmd = m.syncUsage(true)
		}
		if m.scroll == 0 {
			m.followTail()
		}
		if len(left) > 0 {
			// A message queued after the loop's last check runs as the next
			// turn; after an abort or error it returns to the editor instead.
			if msg.err == nil || (forced && errors.Is(msg.err, context.Canceled)) {
				return m, tea.Batch(m.startTurn(strings.Join(left, "\n\n")), askCmd)
			}
			if draft := m.editor.String(); draft != "" {
				left = append(left, draft)
			}
			m.editor.reset()
			m.editor.insert(strings.Join(left, "\n\n"))
		}
		usageCmd = tea.Batch(usageCmd, askCmd)
	case bashDoneMsg:
		m.bashDone(msg)
		if m.scroll == 0 {
			m.followTail()
		}
	case loginDoneMsg:
		m.loginDone(msg)
		if msg.err == nil {
			usageCmd = m.syncUsage(true) // a new key can change the quota
		}
	case historyMsg:
		m.historyReady(msg)
	case historySeedMsg:
		m.seedHistoryReady(msg)
	case usageStartMsg, usageDeadlineMsg, usageMsg:
		return m, m.handleUsage(msg)
	}
	return m, usageCmd
}

// bashDone shows a finished user shell command and, unless `!!` was used,
// records its command and output as a user message for later turns.
func (m *model) bashDone(msg bashDoneMsg) {
	m.busy = false
	m.turnStarted = time.Time{}
	m.cancelTurn()
	m.cancel = nil
	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) {
			m.rows = append(m.rows, row{kind: rowInfo, text: "[aborted]"})
			return
		}
		m.rows = append(m.rows, row{kind: rowError, text: "bash: " + msg.err.Error()})
		return
	}
	display := msg.output
	if len(display) > 16<<10 {
		note := "\n… display truncated"
		if !msg.excluded {
			note += "; output is still recorded in context"
		}
		cut := 16 << 10
		for cut > 0 && !utf8.RuneStart(display[cut]) {
			cut--
		}
		display = display[:cut] + note
	}
	if strings.TrimSpace(display) == "" {
		display = "[no output]"
	}
	kind := rowInfo
	if msg.failed {
		kind = rowError
	}
	m.rows = append(m.rows, row{kind: kind, text: display})
	if msg.excluded || m.rt.Session == nil {
		return
	}
	m.rt.Secrets.ScanPrompt(msg.raw)
	text := m.rt.Secrets.Obfuscate("The user ran this shell command locally:\n" + msg.raw + "\n" + msg.output)
	err := m.rt.Session.AppendMessage(agent.Message{
		Role:    agent.RoleUser,
		Content: []agent.ContentPart{{Type: "text", Text: text}},
		Time:    time.Now().UTC(),
	})
	if err != nil {
		m.rows = append(m.rows, row{kind: rowError, text: "record bash output: " + err.Error()})
	}
}

func (m *model) handleKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	if !m.sel.dragging {
		m.sel = selection{}
	}
	if m.login != nil {
		return m, m.loginKey(key)
	}
	if m.ask != nil {
		handled, cmd := m.askKey(key)
		if handled {
			return m, cmd
		}
	}
	if m.resumePick != nil {
		return m, m.resumePickKey(key)
	}
	if m.modelPick != nil {
		return m, m.modelPickKey(key)
	}
	if m.agents != nil {
		return m, m.agentsKey(key)
	}
	if m.focus != nil && m.focusKey(key) {
		return m, nil
	}
	if m.search.active {
		return m, m.handleSearchKey(key)
	}
	if key.Alt && key.Type == tea.KeyRunes && string(key.Runes) == "p" {
		if !m.openModelPick() {
			m.rows = append(m.rows, row{kind: rowError, text: "the model picker is unavailable in this build"})
		}
		return m, nil
	}
	if m.wordKey(key) {
		return m, nil
	}
	switch key.Type {
	case tea.KeyCtrlC:
		// omp's app.clear: the first press clears the draft and arms the exit
		// chord; a second press inside 500ms quits, even mid-turn.
		now := time.Now()
		if !m.lastCtrlC.IsZero() && now.Sub(m.lastCtrlC) < 500*time.Millisecond {
			m.lastCtrlC = time.Time{}
			m.cancelTurn()
			m.quit = true
			return m, tea.Quit
		}
		m.lastCtrlC = now
		m.editor.reset()
		m.histIdx = -1
		m.slashIndex = 0
		m.slashOff = false
	case tea.KeyCtrlD:
		// omp's app.exit doubles as forward-delete while the draft has text.
		if m.editor.String() != "" {
			m.editor.delete()
			m.histIdx = -1
			m.slashIndex = 0
			m.slashOff = false
			return m, nil
		}
		m.cancelTurn()
		m.quit = true
		return m, tea.Quit
	case tea.KeyCtrlR:
		return m, m.openSearch()
	case tea.KeyCtrlO:
		m.toggleToolExpansion()
	case tea.KeyCtrlA:
		m.editor.home()
	case tea.KeyCtrlE:
		m.editor.end()
	case tea.KeyCtrlU:
		m.editor.reset()
		m.histIdx = -1
		m.slashIndex = 0
		m.slashOff = false
	case tea.KeyEsc:
		// omp's app.interrupt: stop in-flight work and keep the draft. An open
		// completion menu consumes Esc first, as omp's composer does, and the
		// typed text survives the dismissal.
		if m.slashOpen() {
			m.slashOff = true
			return m, nil
		}
		m.cancelTurn()
		return m, nil
	case tea.KeyEnter:
		if m.slashOpen() && m.slashAccept() {
			m.slashOff = false
			return m, nil
		}
		return m, m.submit()
	case tea.KeyCtrlJ:
		m.editor.insert("\n")
		m.histIdx = -1
		m.slashOff = false
	case tea.KeyTab:
		m.slashOff = false
		if !m.slashAccept() {
			m.completeFile()
		}
	case tea.KeyUp:
		if m.slashOpen() {
			m.slashMove(-1)
		} else {
			m.navUp()
			m.slashOff = false
		}
	case tea.KeyDown:
		if m.slashOpen() {
			m.slashMove(1)
		} else {
			m.navDown()
			m.slashOff = false
		}
	case tea.KeyLeft:
		// omp's agent-hub gesture: a second ← from an empty draft opens the
		// agents view. A lone ← (or a burst) stays inert.
		if strings.TrimSpace(m.editor.String()) == "" && m.detectLeftDoubleTap() {
			m.openAgents(true)
			return m, nil
		}
		m.editor.left()
	case tea.KeyRight:
		m.editor.right()
	case tea.KeyHome:
		m.editor.home()
	case tea.KeyEnd:
		m.editor.end()
	case tea.KeyBackspace:
		m.editor.backspace()
		m.histIdx = -1
		m.slashIndex = 0
		m.slashOff = false
	case tea.KeyDelete:
		m.editor.delete()
		m.histIdx = -1
		m.slashIndex = 0
		m.slashOff = false
	case tea.KeyPgUp:
		m.scrollBy(m.pageSize())
	case tea.KeyPgDown:
		m.scrollBy(-m.pageSize())
	case tea.KeySpace:
		m.editor.insert(" ")
		m.histIdx = -1
		m.slashOff = false
	case tea.KeyRunes:
		m.editor.insert(sanitize(string(key.Runes)))
		m.histIdx = -1
		m.slashIndex = 0
		m.slashOff = false
	}
	return m, nil
}

// toggleToolExpansion flips every tool box between collapsed and full output.
func (m *model) toggleToolExpansion() {
	m.expandTools = !m.expandTools
	// Boxes change height all over the transcript: that is not new output.
	m.bodyLen = 0
	if m.focus != nil {
		m.focus.mainLines = 0
	}
	sets := [][]row{m.rows}
	if m.focus != nil {
		sets = append(sets, m.focus.rows)
	}
	for _, rows := range sets {
		for i := range rows {
			if rows[i].kind == rowToolCall {
				rows[i].expanded = m.expandTools
				rows[i].lines = nil
			}
		}
	}
}

// wordKey handles word movement and deletion: alt/ctrl+arrows and alt+b/f
// move by word; ctrl+w, alt+backspace and ctrl+backspace delete the previous
// word, alt+d the next one, and ctrl+k the rest of the line.
func (m *model) wordKey(key tea.KeyMsg) bool {
	altRune := func(r rune) bool {
		return key.Alt && key.Type == tea.KeyRunes && len(key.Runes) == 1 && key.Runes[0] == r
	}
	switch {
	case key.Type == tea.KeyCtrlLeft, key.Alt && key.Type == tea.KeyLeft, altRune('b'):
		m.editor.wordLeft()
		return true
	case key.Type == tea.KeyCtrlRight, key.Alt && key.Type == tea.KeyRight, altRune('f'):
		m.editor.wordRight()
		return true
	case key.Type == tea.KeyCtrlW, key.Type == tea.KeyCtrlH, key.Alt && key.Type == tea.KeyBackspace:
		m.editor.deleteWordBack()
	case altRune('d'):
		m.editor.deleteWordForward()
	case key.Type == tea.KeyCtrlK:
		m.editor.killToEnd()
	default:
		return false
	}
	m.histIdx = -1
	m.slashIndex = 0
	m.slashOff = false
	return true
}

// wheelScrollLines is how far one wheel notch moves the transcript, matching
// omp's viewer instead of letting the terminal translate the wheel into
// editor arrow keys (which changed prompt history).
const wheelScrollLines = 3

// submit sends the current editor contents as either a slash command or a
// turn. Enter inside a multiline prompt submits; ctrl+j inserts a newline.
func (m *model) submit() tea.Cmd {
	prompt := strings.TrimSpace(m.editor.String())
	if m.busy {
		// Plain text typed during a model turn steers it. Commands run now,
		// as in omp, except those that replace the transcript; ! escapes and
		// input during a ! command wait for the idle prompt.
		if strings.HasPrefix(prompt, "/") {
			if name := strings.Fields(prompt)[0]; busyBlocked[name] {
				m.rows = append(m.rows, row{kind: rowError, text: name + " is unavailable while working; press esc to stop first"})
				return nil
			}
			m.editor.reset()
			m.histIdx = -1
			m.draft = ""
			m.command(prompt)
			if m.quit {
				return tea.Quit
			}
			return nil
		}
		if strings.HasPrefix(prompt, "!") {
			m.rows = append(m.rows, row{kind: rowError, text: "!commands run at the idle prompt; press esc to stop first"})
			return nil
		}
		if m.inTurn && prompt == "" && len(m.pending) > 0 {
			// An empty Enter sends the queued steers now: stop the turn and
			// run them as the next one, as omp's empty submit does.
			m.forceSend = true
			m.cancelTurn()
			return nil
		}
		if !m.inTurn || prompt == "" {
			return nil
		}
		m.editor.reset()
		m.histIdx = -1
		m.draft = ""
		m.history = append(m.history, prompt)
		if m.rt.AppendHistory != nil {
			m.rt.AppendHistory(prompt)
		}
		m.pending = append(m.pending, prompt)
		m.rt.Loop.Steer(prompt)
		return nil
	}
	if prompt == "" {
		return nil
	}
	m.editor.reset()
	m.histIdx = -1
	m.slashOff = false
	m.draft = ""
	if strings.HasPrefix(prompt, "/") {
		m.command(prompt)
		if m.quit {
			return tea.Quit
		}
		return nil
	}
	if strings.HasPrefix(prompt, "!") {
		return m.bashPrompt(prompt)
	}
	m.history = append(m.history, prompt)
	if m.rt.AppendHistory != nil {
		m.rt.AppendHistory(prompt)
	}
	return m.startTurn(prompt)
}

// busyBlocked lists the commands that replace the transcript a running turn
// is still writing to.
var busyBlocked = map[string]bool{"/resume": true, "/new": true, "/clear": true}

// startTurn shows the prompt and runs it as one model turn.
func (m *model) startTurn(prompt string) tea.Cmd {
	m.rows = append(m.rows, row{kind: rowUser, text: prompt})
	m.busy = true
	m.inTurn = true
	m.turnStarted = time.Now()
	m.turnOutputStart = m.usage.outputTokens
	m.scroll = 0
	ctx, cancel := context.WithCancel(m.baseCtx)
	m.cancel = cancel
	go func() {
		var err error
		defer func() {
			// Bubble Tea restores the terminal after a panic on its own
			// goroutines only, so one here would leave the terminal raw.
			if r := recover(); r != nil {
				slog.Error("turn panicked", "panic", r, "stack", string(debug.Stack()))
				err = fmt.Errorf("turn crashed: %v", r)
			}
			select {
			case m.events <- turnDoneMsg{err: err}:
			case <-m.done:
			}
		}()
		err = m.rt.Loop.Turn(ctx, prompt)
	}()
	return waitEvent(m.events)
}

// bashPrompt runs a user `!command` locally, as omp does. `!!command` keeps the
// output out of the model context; `!command` records a user message so the
// next turn can see what ran. A bang command never starts a model turn itself.
func (m *model) bashPrompt(raw string) tea.Cmd {
	excluded := strings.HasPrefix(raw, "!!")
	command := strings.TrimSpace(strings.TrimPrefix(raw, "!!"))
	if !excluded {
		command = strings.TrimSpace(strings.TrimPrefix(raw, "!"))
	}
	if command == "" {
		m.rows = append(m.rows, row{kind: rowInfo, text: "usage: !command (!!command excludes output from context)"})
		return nil
	}
	m.history = append(m.history, raw)
	if m.rt.AppendHistory != nil {
		m.rt.AppendHistory(raw)
	}
	m.rows = append(m.rows, row{kind: rowUser, text: raw})
	m.busy = true
	m.turnStarted = time.Now()
	m.turnOutputStart = m.usage.outputTokens
	m.scroll = 0
	ctx, cancel := context.WithCancel(m.baseCtx)
	m.cancel = cancel
	cwd := ""
	if m.rt.Session != nil {
		cwd = m.rt.Session.Header().Cwd
	}
	return func() tea.Msg {
		output, failed, err := tools.RunUserShell(ctx, command, cwd)
		return bashDoneMsg{raw: raw, output: output, failed: failed, err: err, excluded: excluded}
	}
}

// cancelTurn stops an in-flight turn so its event sender always unblocks.
func (m *model) cancelTurn() {
	if m.cancel != nil {
		m.cancel()
	}
}

func (m *model) command(input string) {
	fields := strings.Fields(input)
	if len(fields) == 0 {
		return
	}
	cmd := strings.TrimPrefix(fields[0], "/")
	args := fields[1:]
	switch cmd {
	case "quit", "exit", "q":
		m.cancelTurn()
		m.quit = true
	case "help":
		m.rows = append(m.rows, row{kind: rowInfo, text: helpText})
	case "agents":
		m.openAgents(false)
	case "sessions":
		if m.rt.ListSessions == nil {
			m.rows = append(m.rows, row{kind: rowError, text: "/sessions is unavailable in this build"})
			return
		}
		ids, err := m.rt.ListSessions()
		if err != nil {
			m.rows = append(m.rows, row{kind: rowError, text: err.Error()})
			return
		}
		if len(ids) == 0 {
			m.rows = append(m.rows, row{kind: rowInfo, text: "no native sessions"})
			return
		}
		for _, id := range ids {
			m.rows = append(m.rows, row{kind: rowInfo, text: id})
		}
	case "resume":
		if m.rt.Resume == nil {
			m.rows = append(m.rows, row{kind: rowError, text: "/resume is unavailable in this build"})
			return
		}
		if len(args) == 0 {
			if m.rt.ListSessions == nil {
				m.rows = append(m.rows, row{kind: rowError, text: "usage: /resume <session-id>"})
				return
			}
			ids, err := m.rt.ListSessions()
			if err != nil {
				m.rows = append(m.rows, row{kind: rowError, text: err.Error()})
				return
			}
			if len(ids) == 0 {
				m.rows = append(m.rows, row{kind: rowInfo, text: "no native sessions to resume"})
				return
			}
			// session.List is oldest-first; the picker opens on the most
			// recent session and keeps it first when the list is longer than
			// the visible window.
			for i, j := 0, len(ids)-1; i < j; i, j = i+1, j-1 {
				ids[i], ids[j] = ids[j], ids[i]
			}
			m.resumePick = &resumePickState{ids: ids}
			return
		}
		m.switchSession(args[0])
	case "new":
		if m.rt.Resume == nil {
			m.rows = append(m.rows, row{kind: rowError, text: "/new is unavailable in this build"})
			return
		}
		sess, lp, err := m.rt.Resume("")
		if err != nil {
			m.rows = append(m.rows, row{kind: rowError, text: err.Error()})
			return
		}
		m.adoptSession(sess, lp, "new session "+sess.Header().ID)
	case "login":
		m.openLogin(args)
	case "model":
		if len(args) == 0 {
			if !m.openModelPick() {
				m.rows = append(m.rows, row{kind: rowInfo, text: "model " + m.modelKey})
			}
			return
		}
		m.switchModel(args[0])
	case "preview":
		m.previewCommand(strings.TrimSpace(strings.TrimPrefix(input, fields[0])))
	case "details":
		m.rows = append(m.rows, toolDetailRows(m.rt)...)
	case "clear":
		m.rows = m.rows[:0]
		m.liveText.Reset()
		m.resetThinking()
		m.liveRow = -1
		m.calls = make(map[string]int)
		m.scroll = 0
	default:
		m.rows = append(m.rows, row{kind: rowError, text: "unknown command " + fields[0] + " (try /help)"})
	}
}

// switchModel applies a model for this session; the loop uses it from the next
// turn.
func (m *model) switchModel(key string) {
	if m.rt.SetModel == nil {
		m.rows = append(m.rows, row{kind: rowError, text: "/model is unavailable in this build"})
		return
	}
	resolved, err := m.rt.SetModel(key)
	if err != nil {
		m.rows = append(m.rows, row{kind: rowError, text: err.Error()})
		return
	}
	m.modelKey = resolved
	m.rows = append(m.rows, row{kind: rowInfo, text: "model " + resolved})
}

const helpText = "/resume <id> · /sessions · /new · /agents · /login [provider] · /model [key] · /preview <path> · /details · /clear · /help · /quit · enter mid-turn steers · enter on empty sends queued now · esc stops a turn · ctrl+c clears draft · ctrl+d exits · ←← agents · ctrl+j newline · ↑/↓ history · ctrl+r history search · alt/ctrl+←→ word · ctrl+w word delete · ctrl+k delete to end · ctrl+o expand tool output · alt+p model picker · PgUp/PgDn scroll"

func (m *model) previewCommand(spec string) {
	spec = strings.Trim(spec, "\"' ")
	if spec == "" {
		m.rows = append(m.rows, row{kind: rowError, text: "usage: /preview <path>"})
		return
	}
	path, err := m.resolveImagePath(spec)
	if err != nil {
		m.rows = append(m.rows, row{kind: rowError, text: err.Error()})
		return
	}
	m.rows = append(m.rows, row{kind: rowInfo, text: "preview " + path})
	m.queuePreview(path, rowError)
	m.followTail()
}

// cutOffNotice marks an answer the model did not finish.
const cutOffNotice = "response cut off at the output token limit"

func (m *model) apply(ev agent.StreamEvent) {
	switch ev.Type {
	case "text":
		if ev.Delta == "" {
			return
		}
		if m.liveText.Len() == 0 {
			// Some providers emit reasoning before the first content delta. Put
			// that block above the assistant row instead of leaving it at the
			// bottom of the viewport after the answer.
			m.flushThinking()
			m.rows = append(m.rows, row{kind: rowAssistant, stream: &streamRender{answer: true}})
			m.liveRow = len(m.rows) - 1
		}
		m.liveText.WriteString(ev.Delta)
		if m.liveRow >= 0 && m.liveRow < len(m.rows) {
			m.rows[m.liveRow].text = m.liveText.String()
		}
	case "thinking":
		m.liveThink.WriteString(ev.Delta)
	case "tool_call":
		m.flush()
		m.upsertCall(ev.ToolCall, false)
	case "tool_update":
		m.addToolUpdate(ev.ToolCall, ev.Delta)
	case "tool_result":
		m.flush()
		// A tool result closes one round; a later done event reports the final
		// round's usage and must not be suppressed by an earlier round's count.
		m.sawUsage = false
		index := m.upsertCall(ev.ToolCall, true)
		m.addToolResult(ev.ToolCall, ev.Delta, ev.IsError || ev.Error != "", index)
	case "steer":
		m.flush()
		m.rows = append(m.rows, row{kind: rowUser, text: ev.Delta})
		if len(m.pending) > 0 {
			m.pending = m.pending[1:]
		}
	case "usage":
		m.addUsage(ev.Usage)
	case "done":
		// A provider that reports usage only on the terminal event must not be
		// counted twice when explicit usage events already arrived.
		if ev.Usage != nil && !m.sawUsage {
			m.addUsage(ev.Usage)
		}
		m.sawUsage = false
		m.flush()
		if ev.StopReason == "length" {
			m.rows = append(m.rows, row{kind: rowInfo, text: cutOffNotice})
		}
	case "error":
		// A final error also ends the turn with it, and turnDoneMsg reports it.
		if ev.Error != "" && ev.Retryable {
			// A retry restarts the assistant stream. Drop the failed attempt's
			// uncommitted text so the retry cannot append to it.
			m.discardLive()
			m.rows = append(m.rows, row{kind: rowInfo, text: "retrying: " + ev.Error})
		}
	}
}

func (m *model) addUsage(u *agent.Usage) {
	if u == nil {
		return
	}
	m.usage.add(*u)
	m.contextTokens = contextSize(*u)
	m.sawUsage = true
	if m.rt.Cost != nil {
		m.cost += m.rt.Cost(m.currentModel(), *u)
	}
}

// contextSize is the part of the context window one response reports as used.
func contextSize(u agent.Usage) int {
	return u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
}

// lastContextTokens is the context size the session's latest response
// reported, or 0 when the transcript has none since its last compaction. A
// compaction keeps older usage events behind its newer summary.
func lastContextTokens(sess *session.Session) int {
	records, err := sess.Snapshot()
	if err != nil {
		return 0
	}
	for i := len(records) - 1; i >= 0; i-- {
		if ev := records[i].Event; ev != nil && ev.Type == "usage" && ev.Usage != nil {
			if slices.ContainsFunc(records[:i], func(r agent.TranscriptRecord) bool { return r.Time.After(records[i].Time) }) {
				return 0
			}
			return contextSize(*ev.Usage)
		}
	}
	return 0
}

// upsertCall accumulates a streaming tool call and returns its row index. A
// result event carries the complete argument text and marks the row final.
func (m *model) upsertCall(call *agent.ToolCall, complete bool) int {
	if call == nil {
		return -1
	}
	index, ok := m.calls[call.ID]
	// Some providers reuse call ids, so a finished box only takes a result: a
	// new call under its id gets a box of its own.
	if !ok || index < 0 || index >= len(m.rows) || m.rows[index].complete && !complete {
		m.rows = append(m.rows, row{
			kind:     rowToolCall,
			name:     call.Name,
			callID:   call.ID,
			expanded: m.expandTools,
		})
		index = len(m.rows) - 1
		if call.ID != "" {
			m.calls[call.ID] = index
		}
	}
	r := &m.rows[index]
	if call.Name != "" {
		r.name = call.Name
	}
	if complete {
		if call.Arguments != "" {
			r.args = call.Arguments
		}
		r.complete = true
	} else {
		r.args += call.Arguments
	}
	r.lines = nil
	r.width = 0
	return index
}

// maxLiveOutput bounds the running output a bash box keeps; it shows the tail.
const maxLiveOutput = 32 << 10

// addToolUpdate appends streamed output to a running bash call's box.
func (m *model) addToolUpdate(call *agent.ToolCall, delta string) {
	if call == nil || call.Name != "bash" || delta == "" {
		return
	}
	index, ok := m.calls[call.ID]
	if !ok || index < 0 || index >= len(m.rows) || m.rows[index].complete {
		return
	}
	r := &m.rows[index]
	r.live += delta
	if extra := len(r.live) - maxLiveOutput; extra > 0 {
		for extra < len(r.live) && !utf8.RuneStart(r.live[extra]) {
			extra++
		}
		r.live = r.live[extra:]
	}
	r.lines = nil
	r.width = 0
}

func (m *model) addToolResult(call *agent.ToolCall, content string, failed bool, callIndex int) {
	name := ""
	if call != nil {
		name = call.Name
	}
	if name == "read" {
		m.previewFromToolResult(content)
	}
	content = compactToolResult(content)
	if callIndex >= 0 && callIndex < len(m.rows) && m.rows[callIndex].complete {
		// The result joins its call row, which renders both as one box.
		r := &m.rows[callIndex]
		r.result = content
		r.failed = failed
		r.live = ""
		if !failed {
			r.diff = toolDiff(name, r.args, content, m.workingDir())
		}
		r.lines = nil
		r.width = 0
		return
	}
	m.rows = append(m.rows, row{kind: rowToolResult, text: content, failed: failed, name: name})
}

// resetThinking drops the reasoning being streamed.
func (m *model) resetThinking() {
	m.liveThink.Reset()
	m.thinkStream = streamRender{}
}

// discardLive drops the assistant row and thinking text of an attempt that
// the loop is about to retry. A row that already closed (a tool-call round)
// stays in the transcript.
func (m *model) discardLive() {
	m.resetThinking()
	if m.liveText.Len() > 0 && m.liveRow >= 0 && m.liveRow < len(m.rows) &&
		m.rows[m.liveRow].kind == rowAssistant && m.liveRow == len(m.rows)-1 {
		m.rows = m.rows[:m.liveRow]
	}
	m.liveText.Reset()
	m.liveRow = -1
}

func (m *model) flushThinking() {
	if m.liveThink.Len() == 0 {
		return
	}
	entry := row{kind: rowThinking, text: m.liveThink.String()}
	if m.liveText.Len() > 0 && m.liveRow >= 0 && m.liveRow < len(m.rows) && m.rows[m.liveRow].kind == rowAssistant {
		m.rows = append(m.rows, row{})
		copy(m.rows[m.liveRow+1:], m.rows[m.liveRow:])
		m.rows[m.liveRow] = entry
		m.liveRow++
	} else {
		m.rows = append(m.rows, entry)
	}
	m.resetThinking()
}

func (m *model) flush() {
	m.flushThinking()
	if m.liveText.Len() > 0 {
		if m.liveRow >= 0 && m.liveRow < len(m.rows) && m.rows[m.liveRow].kind == rowAssistant {
			m.rows[m.liveRow].text = m.liveText.String()
			m.rows[m.liveRow].stream = nil
		} else {
			m.rows = append(m.rows, row{kind: rowAssistant, text: m.liveText.String()})
		}
		m.liveText.Reset()
	}
	m.liveRow = -1
}

// scrollBy moves the viewport; positive means further back in history.
func (m *model) scrollBy(lines int) {
	total := len(m.bodyLines(m.contentWidth()))
	m.holdScroll(total, m.contentWidth())
	body := m.bodyHeight()
	maxOffset := total - body
	if maxOffset < 0 {
		maxOffset = 0
	}
	m.scroll += lines
	if m.scroll < 0 {
		m.scroll = 0
	}
	if m.scroll > maxOffset {
		m.scroll = maxOffset
	}
}

// holdScroll keeps the same lines on screen while the reader is scrolled back:
// scroll counts from the tail, so it follows the length of the body.
func (m *model) holdScroll(total, width int) {
	if m.scroll > 0 && m.bodyLen > 0 && width == m.bodyWidth {
		m.scroll = maxInt(m.scroll+total-m.bodyLen, 0)
	}
	m.bodyLen, m.bodyWidth = total, width
}

// followTail pins the main transcript to its newest line; while a subagent
// is focused it leaves the main view's saved position for unfocus to restore.
func (m *model) followTail() {
	if m.focus != nil {
		return
	}
	m.scroll = 0
}

func (m *model) contentWidth() int {
	if m.width > 0 {
		return m.width
	}
	return 100
}

func (m *model) bodyHeight() int {
	height := m.height
	if height <= 0 {
		height = 30
	}
	reserve := len(m.pendingView(m.contentWidth())) + len(m.inputView(m.contentWidth())) + 1 + len(m.overlayLines(m.contentWidth()))
	body := height - reserve
	if body < 1 {
		body = 1
	}
	return body
}

func (m *model) pageSize() int {
	page := m.bodyHeight() - 1
	if page < 1 {
		page = 1
	}
	return page
}

func (m *model) bodyLines(width int) []string {
	if m.focus != nil {
		var out []string
		for i := range m.focus.rows {
			out = append(out, m.focus.rows[i].render(width)...)
		}
		return out
	}
	out := make([]string, 0, len(m.rows)*2+8)
	thinkRendered := false
	for i := range m.rows {
		if i == m.liveRow && m.liveThink.Len() > 0 {
			out = append(out, m.thinkStream.lines(m.liveThink.String(), width)...)
			thinkRendered = true
		}
		out = append(out, m.rows[i].render(width)...)
	}
	if m.liveThink.Len() > 0 && !thinkRendered {
		out = append(out, m.thinkStream.lines(m.liveThink.String(), width)...)
	}
	if m.liveText.Len() > 0 && (m.liveRow < 0 || m.liveRow >= len(m.rows)) {
		out = append(out, renderAssistant(m.liveText.String(), width)...)
	}
	return out
}

// pendingView lists queued steering messages above the editor.
func (m *model) pendingView(width int) []string {
	out := make([]string, 0, len(m.pending))
	for _, text := range m.pending {
		line := strings.Join(strings.Fields(sanitize(text)), " ")
		out = append(out, ansiDim+truncatePlain("↳ queued: "+line, width)+ansiReset)
	}
	if len(out) > 0 && m.inTurn {
		out = append(out, ansiDim+truncatePlain("  enter on empty: send now · esc: stop and edit", width)+ansiReset)
	}
	return out
}

// overlayLines lists every open modal and menu above the input, in draw order.
func (m *model) overlayLines(width int) []string {
	var overlay []string
	if m.ask != nil {
		overlay = m.askView(width)
	}
	overlay = append(overlay, m.loginView(width)...)
	// An open question takes the keys, so the menus behind it wait: drawn, they
	// would push its first rows off the screen.
	if m.ask != nil && !m.askExpired() {
		return overlay
	}
	if m.search.active {
		overlay = append(overlay, m.searchView(width)...)
	}
	overlay = append(overlay, m.resumePickView(width)...)
	overlay = append(overlay, m.modelPickView(width)...)
	overlay = append(overlay, m.agentsView(width)...)
	overlay = append(overlay, m.slashView(width)...)
	return overlay
}

func (m *model) View() string {
	if m.quit {
		return ""
	}
	width := m.contentWidth()
	height := m.height
	if height <= 0 {
		height = 30
	}
	input := append(m.pendingView(width), m.inputView(width)...)
	status := m.statusView(width)
	reserve := len(input) + len(status)
	overlay := m.overlayLines(width)
	reserve += len(overlay)
	bodyH := height - reserve
	if bodyH < 1 {
		bodyH = 1
	}
	body := m.bodyLines(width)
	m.holdScroll(len(body), width)
	start := 0
	if len(body) > bodyH {
		maxOffset := len(body) - bodyH
		if m.scroll > maxOffset {
			m.scroll = maxOffset
		}
		if m.scroll < 0 {
			m.scroll = 0
		}
		start = len(body) - bodyH - m.scroll
		if start < 0 {
			start = 0
		}
		body = body[start : start+bodyH]
	} else {
		m.scroll = 0
	}
	for i := range body {
		if from, to, ok := m.sel.columns(start + i); ok {
			body[i] = highlightColumns(body[i], from, to)
		}
	}
	m.layout = screenLayout{bodyStart: start, bodyRows: bodyH, bodyLen: start + len(body), inputTop: bodyH + len(overlay) + len(m.pendingView(width))}
	for len(body) < bodyH {
		body = append(body, "")
	}
	lines := make([]string, 0, height)
	lines = append(lines, body...)
	lines = append(lines, overlay...)
	lines = append(lines, input...)
	lines = append(lines, status...)
	if len(lines) > height {
		m.layout.shift = len(lines) - height
		lines = lines[len(lines)-height:]
	}
	for i, line := range lines {
		lines[i] = trimStyled(line, width)
	}
	return strings.Join(lines, "\n")
}

// customStatusView renders the configured statusLine preset or the legacy
// command output. An empty configured line falls back to the built-in row.
func (m *model) customStatusView(width int) string {
	cfg := m.rt.StatusLine
	if cfg == nil || !cfg.Configured {
		return ""
	}
	if cfg.Command != "" {
		if m.commandLine == "" {
			return ""
		}
		return trimStyled(sanitize(m.commandLine), width)
	}
	facts := m.statusFacts()
	line := renderStatusLine(*cfg, facts, width)
	if line == "" {
		return ""
	}
	return ellipsizeStyled(line, width)
}

func (m *model) statusFacts() statusFacts {
	facts := statusFacts{
		Model:       m.modelKey,
		Role:        m.role,
		Busy:        m.busy,
		TurnStarted: m.turnStarted,
		SessionID:   m.sessionID(),
		Started:     m.started,
		Usage:       m.usage,
		TokenRate:   m.tokenRate(),
		APIDuration: m.apiDuration(),
		LastTurn:    m.lastTurn,
		Cost:        m.cost,
		CostKnown:   m.costKnown,
		Context:     m.contextTokens,
		Git:         m.sessionGit(),
		Quota:       m.quota,
	}
	if m.rt != nil && m.rt.Agents != nil {
		for _, agent := range m.rt.Agents() {
			if agent.State == "running" {
				facts.Subagents++
			}
		}
	}
	if m.rt != nil && m.rt.Session != nil {
		header := m.rt.Session.Header()
		facts.Cwd = header.Cwd
	}
	if home, err := os.UserHomeDir(); err == nil {
		facts.Home = home
	}
	if m.rt != nil && m.rt.ContextWindow != nil {
		facts.ContextLimit = m.rt.ContextWindow()
	} else if m.rt != nil && m.rt.Loop != nil {
		facts.ContextLimit = m.rt.Loop.Model().ContextWindow
	}
	provider, model, thinking := splitModelKey(m.modelKey)
	facts.Provider = provider
	facts.Model = model
	facts.Thinking = thinking
	facts.ModelName = model
	if m.rt != nil && m.rt.ModelDisplay != nil {
		if name := strings.TrimSpace(m.rt.ModelDisplay()); name != "" {
			facts.ModelName = name
		}
	}
	return facts
}

// apiDuration returns the loop's cumulative provider wait time.
func (m *model) apiDuration() time.Duration {
	if m.rt == nil || m.rt.Loop == nil {
		return 0
	}
	return m.rt.Loop.APIDuration()
}

// tokenRate returns the rolling output-token rate over the last three model
// turns, or the live rate while the first turn is still running.
func (m *model) tokenRate() float64 {
	if m.busy && !m.turnStarted.IsZero() {
		elapsed := time.Since(m.turnStarted)
		output := m.usage.outputTokens - m.turnOutputStart
		if elapsed > 0 && output > 0 {
			return float64(output) / elapsed.Seconds()
		}
	}
	if len(m.rateSamples) == 0 {
		return 0
	}
	var output int64
	var elapsed time.Duration
	for _, sample := range m.rateSamples {
		output += sample.output
		elapsed += sample.elapsed
	}
	if elapsed <= 0 {
		return 0
	}
	return float64(output) / elapsed.Seconds()
}

// sessionGit returns the working-tree diff since this TUI session started.
// The branch and status counts stay current; added/removed are the delta
// against the first status refresh, so a new session starts with no diff.
func (m *model) sessionGit() *gitFacts {
	if m.git == nil {
		return nil
	}
	out := *m.git
	if m.gitBaselineSet && m.gitBaseline != nil {
		out.Added = max(0, out.Added-m.gitBaseline.Added)
		out.Removed = max(0, out.Removed-m.gitBaseline.Removed)
	}
	return &out
}

func cloneGitFacts(git *gitFacts) *gitFacts {
	if git == nil {
		return nil
	}
	copy := *git
	return &copy
}

func (m *model) sessionID() string {
	if m.rt == nil || m.rt.Session == nil {
		return ""
	}
	return m.rt.Session.Header().ID
}

func splitModelKey(key string) (provider, model, thinking string) {
	model, thinking = splitThinkingSuffix(key)
	if idx := strings.IndexByte(model, '/'); idx >= 0 {
		provider = model[:idx]
	}
	return provider, model, thinking
}

func waitEvent(ch <-chan tea.Msg) tea.Cmd {
	return func() tea.Msg { return <-ch }
}
