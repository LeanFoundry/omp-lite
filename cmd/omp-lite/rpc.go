package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/loop"
	"omp-lite/internal/ompwire"
	"omp-lite/internal/rpc"
	"omp-lite/internal/session"
	"omp-lite/internal/tools"
)

// rpcApprover answers an approval the way omp's rpc modes do: with -y it allows
// the tool for the session; otherwise it asks the client, or fails closed when
// there is no client UI (--no-ui).
type rpcApprover struct {
	allow bool
	ui    tools.Prompter
}

func (r rpcApprover) Prompt(ctx context.Context, req tools.ApprovalRequest) (tools.ApprovalDecision, error) {
	if r.allow {
		return tools.AllowSession, nil
	}
	if r.ui == nil {
		return tools.Deny, tools.ErrApprovalUnavailable
	}
	return r.ui.Prompt(ctx, req)
}

// runRPC serves omp's rpc protocol on stdin and stdout until stdin ends.
func runRPC(ctx context.Context, a *app, stdin io.Reader, stdout io.Writer) int {
	if asker := a.dialogs.Asker(); asker != nil {
		a.tools.SetAsker(protectAnswers(asker, a.secrets))
	}
	b := &rpcBackend{a: a}
	defer b.flushBash() // Serve returns once every bash command has ended
	return rpc.Serve(ctx, stdin, stdout, b, rpc.Options{Dialogs: a.dialogs})
}

// setSessionRoot moves the sessions, the subagents' included, under dir.
func (a *app) setSessionRoot(dir string) {
	a.sessionRoot = dir
	if a.subagents != nil {
		a.subagents.SessionRoot = a.root()
	}
}

// restrictTools denies every registered tool the --tools list leaves out;
// none denies them all (--no-tools).
func (a *app) restrictTools(keep []string, none bool) {
	allowed := map[string]bool{}
	for _, name := range keep {
		allowed[strings.TrimSpace(name)] = true
	}
	a.allowTool = func(name string) bool { return !none && allowed[name] }
	for _, tool := range a.tools.Tools() {
		if !a.allowTool(tool.Name) {
			a.tools.SetDeniedTools(tool.Name)
			a.deniedTools = append(a.deniedTools, tool.Name)
		}
	}
	if a.subagents != nil {
		a.subagents.DeniedTools = a.deniedTools
	}
}

// rpcBackend is the rpc server's view of the app. The session and loop swap
// when the client opens another session; mu guards the swap against the bash
// command, which runs beside the serial commands.
type rpcBackend struct {
	a         *app
	mu        sync.RWMutex
	hostNames []string

	// A bash command that ends while a run is live is held, so its message never
	// comes between a tool call and its result. It joins the session before the
	// next prompt or session change, and at exit (bash-runner.ts flushPending).
	bashMu  sync.Mutex
	inRun   bool
	pending []pendingBash
}

type pendingBash struct {
	sess *session.Session
	msg  agent.Message
}

// recordBash appends a bash message to sess, or holds it while a run is live.
func (b *rpcBackend) recordBash(sess *session.Session, msg agent.Message) error {
	b.bashMu.Lock()
	defer b.bashMu.Unlock()
	if b.inRun {
		b.pending = append(b.pending, pendingBash{sess, msg})
		return nil
	}
	b.flushBashLocked()
	return sess.AppendMessage(msg)
}

func (b *rpcBackend) flushBash() {
	b.bashMu.Lock()
	defer b.bashMu.Unlock()
	b.flushBashLocked()
}

func (b *rpcBackend) flushBashLocked() {
	for _, p := range b.pending {
		// a closed session is one a switch left while it aborted the command
		if err := p.sess.AppendMessage(p.msg); err != nil && !errors.Is(err, session.ErrClosed) {
			fmt.Fprintf(b.a.err, "omp-lite: record bash output: %v\n", err)
		}
	}
	b.pending = nil
}

// holdBash flushes what was held and holds what ends from now until the run
// that is starting returns.
func (b *rpcBackend) holdBash() (release func()) {
	b.bashMu.Lock()
	defer b.bashMu.Unlock()
	b.flushBashLocked()
	b.inRun = true
	return func() {
		b.bashMu.Lock()
		b.inRun = false
		b.bashMu.Unlock()
	}
}

func (b *rpcBackend) current() (*loop.Loop, *session.Session) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.a.loop, b.a.sess
}

func (b *rpcBackend) Run(ctx context.Context, prompt string, emit func(ompwire.Event)) {
	l, _ := b.current()
	defer b.holdBash()()
	runWire(ctx, b.a, l, prompt, emit)
}

// runWire runs one turn of l and reports it to emit as omp's events, scrubbed
// of secrets. It returns the turn's error.
func runWire(ctx context.Context, a *app, l *loop.Loop, prompt string, emit func(ompwire.Event)) error {
	adapter := ompwire.NewAdapter(func() ompwire.Meta { return wireMetaOf(l) }, emit)
	adapter.SetScrub(a.secrets.Obfuscate)
	adapter.SetHold(a.secrets.PartialSecretLen)
	l.SetOut(adapter.Handle)
	a.secrets.ScanPrompt(prompt)
	adapter.Begin(a.secrets.Obfuscate(prompt))
	err := l.Turn(ctx, prompt)
	adapter.End(err)
	return err
}

func (b *rpcBackend) Steer(text string) {
	l, _ := b.current()
	l.Steer(text)
}

// DropSteers discards the steering the turn left undelivered; the server
// re-queues the client's own.
func (b *rpcBackend) DropSteers() {
	l, _ := b.current()
	l.TakeSteers()
}

func (b *rpcBackend) Compact(ctx context.Context) (rpc.Compaction, error) {
	result, err := b.a.compactSession(ctx)
	// the local summary counts records, not tokens, so tokensBefore stays 0
	return rpc.Compaction{Summary: result.Summary}, err
}

func (b *rpcBackend) Session() rpc.SessionInfo {
	l, sess := b.current()
	model := l.Model()
	info := rpc.SessionInfo{ID: sess.Header().ID, File: sess.Path(), Model: modelInfo(model), Thinking: model.Thinking}
	if info.Efforts, info.RequiresEffort = b.a.modelEfforts(model); len(info.Efforts) == 0 && model.Thinking != "" {
		info.Efforts = []string{model.Thinking}
	}
	if records, err := sess.Snapshot(); err == nil && len(records) > 0 {
		info.LeafID = records[len(records)-1].ID
	}
	return info
}

// modelEfforts is the thinking ladder of m, what the model picker lists for it,
// and whether m has no "off".
func (a *app) modelEfforts(m config.ResolvedModel) (efforts []string, requiresEffort bool) {
	if a.cfg == nil {
		return nil, false
	}
	for _, p := range a.cfg.PickerModels(func(provider string) bool { return provider == m.Provider }) {
		if p.Provider == m.Provider && p.Model == m.Model {
			return p.Efforts, p.RequiresEffort
		}
	}
	return nil, false
}

func modelInfo(m config.ResolvedModel) *rpc.ModelInfo {
	info := &rpc.ModelInfo{
		ID: m.Model, Name: m.Name, API: m.API, Provider: m.Provider, BaseURL: m.BaseURL, Reasoning: m.Reasoning,
		Input: m.Input, Cost: rpc.ModelCost{Input: m.Cost.Input, Output: m.Cost.Output, CacheRead: m.Cost.CacheRead, CacheWrite: m.Cost.CacheWrite},
	}
	if info.Name == "" {
		info.Name = m.Model
	}
	if len(info.Input) == 0 {
		info.Input = []string{"text"}
	}
	if m.ContextWindow > 0 {
		info.ContextWindow = &m.ContextWindow
	}
	if m.MaxTokens > 0 {
		info.MaxTokens = &m.MaxTokens
	}
	return info
}

func (b *rpcBackend) Messages() ([]ompwire.Message, error) {
	_, sess := b.current()
	records, err := sess.Snapshot()
	if err != nil {
		return nil, err
	}
	return ompwire.Messages(records, b.a.wireMeta()), nil
}

// Entries are the transcript's messages as omp's message entries, each carrying
// the id of the record it came from (a tool message with several results gets
// a numbered id per result) and chained to the one before.
func (b *rpcBackend) Entries(since string, hasSince bool) (rpc.Entries, error) {
	_, sess := b.current()
	records, err := sess.Snapshot()
	if err != nil {
		return rpc.Entries{}, err
	}
	messages := ompwire.Messages(records, b.a.wireMeta())
	entries := []json.RawMessage{}
	var parent *string
	var leaf *string
	found := !hasSince
	next := 0
	for _, rec := range records {
		count := 0
		if rec.Message != nil {
			switch rec.Message.Role {
			case agent.RoleUser, agent.RoleAssistant, agent.RoleSystem:
				count = 1
			case agent.RoleTool:
				for _, part := range rec.Message.Content {
					if part.ToolResult != nil {
						count++
					}
				}
			}
		}
		for i := 0; i < count && next < len(messages); i, next = i+1, next+1 {
			id := rec.ID
			if count > 1 {
				id = fmt.Sprintf("%s.%d", rec.ID, i+1)
			}
			if found {
				entry, err := json.Marshal(map[string]any{
					"type": "message", "id": id, "parentId": parent,
					"timestamp": rec.Time.UTC().Format("2006-01-02T15:04:05.000Z"), "message": messages[next],
				})
				if err != nil {
					return rpc.Entries{}, err
				}
				entries = append(entries, entry)
			}
			if hasSince && id == since {
				found = true
			}
			parent, leaf = &id, &id
		}
	}
	if !found {
		return rpc.Entries{}, &rpc.UnknownSinceError{Since: since}
	}
	return rpc.Entries{Entries: entries, LeafID: leaf}, nil
}

func (b *rpcBackend) Usage() (rpc.Usage, error) {
	_, sess := b.current()
	totals, err := sess.Usage()
	return rpc.Usage{Input: totals.InputTokens, Output: totals.OutputTokens, CacheRead: totals.CacheReadTokens, CacheWrite: totals.CacheWriteTokens}, err
}

func (b *rpcBackend) NewSession() error {
	b.flushBash()
	b.mu.Lock()
	defer b.mu.Unlock()
	_, _, err := b.a.resumeSession("")
	return err
}

func (b *rpcBackend) FindSession(target string) error {
	b.mu.RLock()
	defer b.mu.RUnlock()
	dir, err := b.a.findSession(target)
	if err != nil {
		return err
	}
	return session.CheckOpenable(dir)
}

func (b *rpcBackend) OpenSession(sessionDir, id string) (resumed bool, err error) {
	b.flushBash()
	b.mu.Lock()
	defer b.mu.Unlock()
	if sessionDir != "" {
		previous := b.a.sessionRoot
		b.a.setSessionRoot(sessionDir)
		defer func() {
			if err != nil {
				b.a.setSessionRoot(previous)
			}
		}()
	}
	if id == "" && sessionDir != "" {
		if names, err := session.List(b.a.root()); err == nil && len(names) > 0 {
			id = names[len(names)-1] // ids start with their creation time
		}
	}
	if id != "" {
		if _, err := b.a.findSession(id); err == nil {
			_, _, err := b.a.resumeSession(id)
			return err == nil, err
		}
	}
	_, _, err = b.a.resumeSession("")
	return false, err
}

func (b *rpcBackend) Models() []rpc.ModelInfo {
	a := b.a
	if a.cfg == nil {
		return nil
	}
	var stored map[string]bool
	if a.store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var err error
		if stored, err = a.store.AvailableProviders(ctx); err != nil {
			fmt.Fprintf(a.err, "omp-lite: get_available_models: stored credentials unavailable: %v\n", err)
		}
	}
	env := envMap()
	var out []rpc.ModelInfo
	for _, m := range a.cfg.PickerModels(func(provider string) bool { return a.cfg.KeyAvailable(provider, env, stored) }) {
		if resolved, err := a.cfg.Resolve(m.Provider + "/" + m.Model); err == nil {
			out = append(out, *modelInfo(resolved))
		}
	}
	return out
}

func (b *rpcBackend) SetModel(provider, modelID string) (rpc.ModelInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, err := b.a.setModel(provider + "/" + modelID); err != nil {
		return rpc.ModelInfo{}, err
	}
	return *modelInfo(b.a.loop.Model()), nil
}

// Bash runs the command as the user. Unless excluded, it joins the session as
// the TUI's !command does.
func (b *rpcBackend) Bash(ctx context.Context, command string, exclude bool) (rpc.BashResult, error) {
	_, sess := b.current()
	res, err := tools.RunShell(ctx, command, sess.Header().Cwd)
	if err != nil {
		return rpc.BashResult{}, err
	}
	if !exclude {
		b.a.secrets.ScanPrompt("!" + command)
		text := b.a.secrets.Obfuscate("The user ran this shell command locally:\n!" + command + "\n" + res.Output)
		if err := b.recordBash(sess, agent.Message{
			Role: agent.RoleUser, Content: []agent.ContentPart{{Type: "text", Text: text}}, Time: time.Now().UTC(),
		}); err != nil && !(res.Canceled && errors.Is(err, session.ErrClosed)) { // a session switch aborted it
			return rpc.BashResult{}, fmt.Errorf("record bash output: %w", err)
		}
	}
	lines := strings.Count(res.Output, "\n")
	if res.Output != "" && !strings.HasSuffix(res.Output, "\n") {
		lines++
	}
	out := rpc.BashResult{
		Output: res.Output, Cancelled: res.Canceled, Truncated: res.Truncated,
		TotalLines: int(res.TotalLines), TotalBytes: res.TotalBytes, OutputLines: lines, OutputBytes: len(res.Output),
	}
	if res.TimedOut {
		out.TimedOut = true
	}
	if !res.Canceled && !res.TimedOut {
		out.ExitCode = &res.ExitCode
	}
	return out, nil
}

func (b *rpcBackend) Subagents() []rpc.Subagent {
	if b.a.subagents == nil {
		return []rpc.Subagent{}
	}
	statuses := b.a.subagents.Statuses()
	out := make([]rpc.Subagent, len(statuses))
	for i, st := range statuses {
		state := "completed"
		switch {
		case st.Running:
			state = "running"
		case st.Report.Canceled:
			state = "aborted"
		case st.Report.Error != "":
			state = "failed"
		}
		out[i] = rpc.Subagent{
			ID: fmt.Sprintf("sub-%d", i+1), Status: state, Description: st.Report.Description,
			SessionFile: st.Report.Session, LastUpdate: st.Started.Add(st.Elapsed).UnixMilli(),
		}
	}
	return out
}

// SetHostTools swaps the client's tools in the registry. A name that clashes
// with another tool fails the call and keeps the previous host tools.
func (b *rpcBackend) SetHostTools(handlers []tools.Handler, hidden []string) error {
	reg := b.a.tools
	if err := reg.Replace(b.hostNames, handlers); err != nil {
		return err
	}
	b.hostNames = b.hostNames[:0:0]
	for _, h := range handlers {
		b.hostNames = append(b.hostNames, h.Tool().Name)
	}
	reg.SetDeniedTools(hidden...)
	return nil
}

func (b *rpcBackend) Scrub(text string) string { return b.a.secrets.Obfuscate(text) }

func (b *rpcBackend) ScrubJSON(raw string) string { return b.a.secrets.ObfuscateJSON(raw) }

// Launch flags omp-lite accepts and ignores: the value flags and the switches.
var (
	ignoredValueFlags  = []string{"thinking", "append-system-prompt", "provider-session-id", "session-id"}
	ignoredSwitchFlags = []string{"no-skills", "no-rules", "no-title"}
)

func registerIgnoredFlags(fs *flag.FlagSet) {
	for _, name := range ignoredValueFlags {
		fs.String(name, "", "accepted for omp compatibility and ignored")
	}
	for _, name := range ignoredSwitchFlags {
		fs.Bool(name, false, "accepted for omp compatibility and ignored")
	}
}

// warnIgnoredFlags reports once which of the ignored launch flags were given.
func warnIgnoredFlags(fs *flag.FlagSet, stderr io.Writer) {
	ignored := append(append([]string(nil), ignoredValueFlags...), ignoredSwitchFlags...)
	var given []string
	fs.Visit(func(f *flag.Flag) {
		for _, name := range ignored {
			if f.Name == name {
				given = append(given, "--"+name)
			}
		}
	})
	if len(given) > 0 {
		fmt.Fprintf(stderr, "omp-lite: ignoring %s (not supported)\n", strings.Join(given, ", "))
	}
}
