// Command omp-lite is the native, Bun-free agent host.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/browser"
	"omp-lite/internal/cli"
	"omp-lite/internal/config"
	"omp-lite/internal/extension"
	"omp-lite/internal/line"
	"omp-lite/internal/loop"
	"omp-lite/internal/mcp"
	"omp-lite/internal/memory"
	"omp-lite/internal/provider"
	"omp-lite/internal/rpc"
	"omp-lite/internal/secrets"
	"omp-lite/internal/session"
	"omp-lite/internal/store"
	"omp-lite/internal/subagent"
	"omp-lite/internal/tools"
	"omp-lite/internal/tui"
)

// Version is the native artifact version. The release pipeline overrides it
// with -ldflags "-X main.Version=<tag>".
var Version = "0.1.0"

type configPaths []string

func (c *configPaths) String() string { return strings.Join(*c, ",") }
func (c *configPaths) Set(value string) error {
	*c = append(*c, value)
	return nil
}

func main() {
	code := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = provider.CloseGateway(ctx) // writes the queued call-log lines
	cancel()
	os.Exit(code)
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fs := flag.NewFlagSet("omp-lite", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var paths configPaths
	var preset, modelOverride, prompt, resumeID, mode, provider, sessionDir, toolList string
	var doctor, allow, version, extensions, probe, check, lineMode, plainMode, noSession, noTools, noUI bool
	fs.Var(&paths, "config", "config file; repeatable, later files win")
	fs.StringVar(&preset, "preset", "", "preset name or file applied after --config files")
	fs.StringVar(&modelOverride, "model", "", "provider/model[:effort] override")
	fs.StringVar(&prompt, "p", "", "run one prompt and exit (non-interactive)")
	fs.StringVar(&prompt, "prompt", "", "run one prompt and exit (non-interactive)")
	fs.StringVar(&resumeID, "resume", "", "resume a session by id or directory")
	fs.StringVar(&mode, "mode", "", "text or json: run one prompt and print; rpc or rpc-ui: serve omp's RPC protocol on stdio; acp: serve the Agent Client Protocol on stdio")
	var schema schemaFlags
	schema.register(fs)
	fs.StringVar(&provider, "provider", "", "provider for --model when it names no provider")
	fs.StringVar(&sessionDir, "session-dir", "", "directory that holds the sessions")
	fs.StringVar(&toolList, "tools", "", "comma-separated tools to enable; the rest are disabled")
	fs.BoolVar(&noTools, "no-tools", false, "disable every tool")
	fs.BoolVar(&noUI, "no-ui", false, "with --mode rpc or rpc-ui: no extension UI (approvals fail closed); the rpc-ui ask form stays on")
	fs.BoolVar(&noSession, "no-session", false, "keep the session in a temporary directory removed at exit")
	registerIgnoredFlags(fs)
	fs.BoolVar(&doctor, "doctor", false, "print the resolved configuration report and exit")
	fs.BoolVar(&allow, "y", false, "approve write and shell tools for this session without prompting")
	fs.BoolVar(&version, "version", false, "print the version and exit")
	fs.BoolVar(&extensions, "extensions", false, "print the extension and MCP inventory and exit")
	fs.BoolVar(&probe, "probe", false, "with -extensions: report whether each extension can be loaded")
	fs.BoolVar(&check, "check", false, "with -doctor: report configuration checks and exit")
	fs.BoolVar(&lineMode, "line", false, "start the line interface instead of the TUI")
	fs.BoolVar(&plainMode, "plain", false, "disable ANSI styling in the TUI transcript")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "omp-lite %s\n\nusage: omp-lite [flags]\n       omp-lite models [ls|find|<provider>] [pattern] [--json]\n\n", Version)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if mode != "" && !validMode(mode) {
		fmt.Fprintln(stderr, invalidModeMessage(mode))
		return 2
	}
	if version {
		fmt.Fprintf(stdout, "omp-lite %s %s/%s\n", Version, runtime.GOOS, runtime.GOARCH)
		return 0
	}
	if noUI && mode != "rpc" && mode != "rpc-ui" {
		fmt.Fprintln(stderr, "Error: --no-ui requires --mode rpc or --mode rpc-ui")
		return 1
	}
	if probe && !extensions {
		fmt.Fprintln(stderr, "Error: --probe requires --extensions")
		return 1
	}
	if check && !doctor {
		fmt.Fprintln(stderr, "Error: --check requires --doctor")
		return 1
	}
	if extensions {
		home, _ := os.UserHomeDir()
		return cli.RunExtensions(home, probe, stdout, stderr)
	}
	if doctor {
		var doctorArgs []string
		for _, path := range paths {
			doctorArgs = append(doctorArgs, "-config", path)
		}
		if preset != "" {
			doctorArgs = append(doctorArgs, "-preset", preset)
		}
		if check {
			doctorArgs = append(doctorArgs, "-check")
		}
		return cli.RunDoctor(append(doctorArgs, fs.Args()...), stdout, stderr)
	}
	if args := fs.Args(); prompt == "" && mode == "" && len(args) > 0 && args[0] == "models" {
		var modelsArgs []string
		for _, path := range paths {
			modelsArgs = append(modelsArgs, "-config", path)
		}
		if preset != "" {
			modelsArgs = append(modelsArgs, "-preset", preset)
		}
		return cli.RunModels(append(modelsArgs, args[1:]...), stdout, stderr)
	}

	warnIgnoredFlags(fs, stderr)
	rpcMode := mode == "rpc" || mode == "rpc-ui"
	acpMode := mode == "acp"
	if rpcMode || acpMode {
		// A write to a client that has gone must fail with EPIPE, so the server
		// ends the run and shuts down, instead of killing the process. Unlike
		// Ignore, Notify leaves SIGPIPE at its default in the commands tools run.
		pipe := make(chan os.Signal, 1)
		signal.Notify(pipe, syscall.SIGPIPE)
		defer signal.Stop(pipe)
	}
	if provider != "" && modelOverride != "" && !strings.Contains(modelOverride, "/") {
		modelOverride = provider + "/" + modelOverride
	}
	// A prompt flag or a mode selects print mode: one prompt, no interface.
	printMode := (mode != "" || prompt != "") && !rpcMode && !acpMode
	yield, err := schema.tool(printMode)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 2
	}
	if rest := fs.Args(); !printMode && len(rest) > 0 {
		fmt.Fprintf(stderr, "omp-lite: ignoring unexpected arguments: %s (use -p to run a prompt)\n", strings.Join(rest, " "))
	}
	var cliPrompt bool
	if printMode {
		if prompt, cliPrompt, err = readPrintPrompt(ctx, prompt, fs.Args(), stdin, stderr); err != nil {
			if errors.Is(err, context.Canceled) {
				return 130 // interrupted while waiting for stdin
			}
			fmt.Fprintf(stderr, "omp-lite: read prompt: %v\n", err)
			return 1
		}
		if mode == "" {
			mode = "text"
		}
	}

	app, uiAsker, closeApp, code := newApp(ctx, appOptions{
		mode: mode, preset: preset, modelOverride: modelOverride, sessionDir: sessionDir, toolList: toolList,
		paths: paths, allow: allow, lineMode: lineMode, plainMode: plainMode, printMode: printMode,
		noSession: noSession, noTools: noTools, noUI: noUI,
	}, stdin, stdout, stderr)
	if code != 0 {
		return code
	}
	defer closeApp()
	if yield != nil { // after --no-tools and --tools, which it is exempt from
		if err := app.tools.Register(yield); err != nil {
			fmt.Fprintf(stderr, "omp-lite: tools: %v\n", err)
			return 1
		}
	}
	if acpMode {
		app.retained = true // a protocol session makes no model call at exit
		return runACP(ctx, app, stdin, stdout)
	}
	sess, loop, err := app.session(resumeID)
	if err != nil {
		fmt.Fprintf(stderr, "omp-lite: session: %v\n", err)
		return 1
	}
	app.loop, app.sess = loop, sess
	app.statusDir.Store(sess.Header().Cwd)
	app.turnsAtOpen = userTurns(sess)
	app.events.Emit("session_start", app.metadata())

	if rpcMode {
		app.retained = true // a protocol session makes no model call at exit
		return runRPC(ctx, app, stdin, stdout)
	}
	if printMode {
		app.retained = true // omp's print mode makes no model call at exit
		return runPrint(ctx, app, mode, prompt, cliPrompt, yield)
	}
	if err := runUI(ctx, app, lineMode, uiAsker); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(stderr, "omp-lite: %v\n", err)
		return 1
	}
	if app.ctx.Err() != nil {
		return 130 // stopped by a signal, as the rpc and acp modes report
	}
	return 0
}

type app struct {
	ctx        context.Context // canceled when a signal stopped the run
	cfg        *config.Config
	store      *store.Store
	loop       *loop.Loop
	sess       *session.Session
	tools      *tools.Registry
	home       string
	cwd        string
	out        io.Writer
	err        io.Writer
	input      io.Reader
	override   string
	plain      bool
	approver   tools.Prompter
	dialogs    *rpc.Dialogs // the rpc modes' UI; nil elsewhere
	subagents  *subagent.Runner
	browser    *browser.BrowserTool
	memory     *memory.Store
	secrets    *secrets.Obfuscator
	extensions *extension.Loader
	events     *extension.Dispatcher
	mcp        *mcp.Manager
	retained   bool
	// statusDir is the session's cwd for the statusline command, which runs off
	// the update loop while resumeSession swaps sess.
	statusDir atomic.Value
	// historyWarn logs a failed prompt-history write once per run.
	historyWarn sync.Once
	// turnsAtOpen is the session's user-turn count when it was opened;
	// auto-retain runs only when this process added turns, as omp's does.
	turnsAtOpen int
	// rejected holds provider+"\x00"+key pairs a provider refused this run,
	// so storedCredential moves on to the next stored row.
	rejectedMu sync.Mutex
	rejected   map[string]bool
	// sessionRoot replaces the default session directory when set.
	sessionRoot string
	// allowTool is the --tools or --no-tools list, nil without one;
	// deniedTools are the tools it denied.
	allowTool   func(name string) bool
	deniedTools []string
	// scriptDeps builds the script tool again for a session's own registry;
	// loopTools, when set, is the registry of the loop buildLoop makes.
	scriptDeps tools.ScriptDeps
	loopTools  *tools.Registry
	// doctorArgs name the launch's --config files and --preset for /doctor.
	doctorArgs []string
}

// agentDir is the profile directory: OMP_AGENT_DIR wins, matching the
// inventory command and the shared fixtures.
func agentDir(home string) string {
	if dir := os.Getenv("OMP_AGENT_DIR"); dir != "" {
		return dir
	}
	return config.AgentDir(home)
}

func (a *app) initTools(ctx context.Context) error {
	a.tools = tools.NewRegistry()
	if a.cfg != nil {
		a.tools.SetApprovalPolicy(a.cfg.ApprovalMode(), a.cfg.Approvals())
	}
	if err := tools.RegisterDefaults(a.tools); err != nil {
		return err
	}
	if a.cfg != nil {
		tools.ConfigureBash(a.tools, a.cfg.Bash)
	}
	a.browser = browser.NewBrowserTool()
	if err := a.tools.Register(a.browser); err != nil {
		return err
	}
	if a.cfg == nil {
		return nil
	}
	if err := tools.RegisterImages(a.tools, tools.ImageDeps{Config: a.cfg, KeyFor: a.keyFor}); err != nil {
		return err
	}
	if err := tools.RegisterRankEmbed(a.tools, tools.RankEmbedDeps{Config: a.cfg, KeyFor: a.keyFor}); err != nil {
		return err
	}
	if err := tools.RegisterSearch(a.tools, tools.SearchDeps{Config: a.cfg, KeyFor: a.keyFor, AgentDir: agentDir(a.home)}); err != nil {
		return err
	}
	a.scriptDeps = tools.ScriptDeps{
		Config: a.cfg.Script,
		Exec:   tools.ScriptExec,
		CDP:    a.browser.CallCDP,
		Log: func(message string) {
			slog.Warn("script", "message", message)
		},
	}
	if err := tools.RegisterScript(a.tools, a.scriptDeps); err != nil {
		return err
	}
	if a.memory != nil {
		if err := tools.RegisterMemory(a.tools, tools.MemoryDeps{
			Store:        a.memory,
			Backend:      a.cfg.Memory.Backend,
			RecallBudget: a.cfg.Memory.RecallBudget,
		}); err != nil {
			return err
		}
	}
	runner := &subagent.Runner{
		Config:       a.cfg,
		Cwd:          a.cwd,
		SessionRoot:  a.root(),
		Store:        a.store,
		Approver:     a.approver,
		KeyFor:       a.keyFor,
		KeyRejected:  a.keyRejected,
		Secrets:      a.secrets,
		ApprovalMode: a.cfg.ApprovalMode(),
		Approvals:    a.cfg.Approvals(),
		Timeout:      time.Duration(a.cfg.Task.MaxRuntimeMs) * time.Millisecond,
	}
	a.tools.SetTaskRunner(runner)
	a.subagents = runner

	dir := agentDir(a.home)
	host := &extension.Host{
		Config: a.cfg,
		KeyFor: a.keyFor,
		Artifacts: func(ctx context.Context) *session.Artifacts {
			if s := acpSessionOf(ctx); s != nil {
				return s.sess.Artifacts()
			}
			if a.sess == nil {
				return nil
			}
			return a.sess.Artifacts()
		},
		Metadata: func(ctx context.Context) map[string]any {
			if s := acpSessionOf(ctx); s != nil {
				return s.metadata()
			}
			return a.metadata()
		},
		Notify: func(message string) {
			if a.dialogs != nil && a.dialogs.Notify(message) {
				return
			}
			fmt.Fprintf(a.err, "extension: %s\n", message)
		},
	}
	host.Redactor().Scrub = a.secrets.Obfuscate
	a.extensions = extension.Load(filepath.Join(dir, "extensions"), host, extension.DefaultStartupTimeout)
	liteRoot := liteExtensionRoot(a.home)
	mergeExtensionLoaders(a.extensions, extension.Load(liteRoot, host, extension.DefaultStartupTimeout))
	for _, loadErr := range a.extensions.Errors {
		fmt.Fprintf(a.err, "omp-lite: extension %s: %s\n", loadErr.Path, loadErr.Message)
	}
	a.reportConfiguredExtensions(liteRoot)
	if _, err := extension.RegisterTools(a.tools, a.extensions); err != nil {
		return err
	}
	a.events = extension.NewDispatcher(a.extensions, extension.DefaultStartupTimeout)

	return a.registerMCP(ctx, dir)
}

// registerMCP connects the MCP servers and registers their tools, then prints
// the warn notes, so a tool the registry skipped is reported as well.
func (a *app) registerMCP(ctx context.Context, dir string) error {
	a.mcp = mcp.Open(ctx, mcp.ConfigPath(dir))
	if _, err := a.mcp.Register(a.tools); err != nil {
		return err
	}
	for _, note := range a.mcp.Notes {
		if note.State != "warn" {
			continue
		}
		if note.Server == "" {
			fmt.Fprintf(a.err, "omp-lite: mcp: %s\n", note.Message)
			continue
		}
		fmt.Fprintf(a.err, "omp-lite: mcp %s: %s\n", note.Server, note.Message)
	}
	return nil
}

// metadata is the session metadata an extension may request.
func (a *app) metadata() map[string]any {
	out := map[string]any{"cwd": a.cwd}
	if a.sess != nil {
		header := a.sess.Header()
		out["sessionId"] = header.ID
		out["cwd"] = header.Cwd
	}
	if a.loop != nil {
		model := a.loop.Model()
		out["provider"] = model.Provider
		out["model"] = model.Model
	}
	return out
}

// shutdown delivers session_shutdown, drains delivery briefly, then closes
// every extension and MCP process so no child is orphaned.
func (a *app) shutdown() {
	if a.events != nil {
		a.events.Emit("session_shutdown", a.metadata())
		a.events.Flush(2 * time.Second)
		a.events.Close()
	}
	if a.extensions != nil {
		_ = a.extensions.Close()
	}
	if a.mcp != nil {
		_ = a.mcp.Close()
	}
	if a.browser != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = a.browser.Close(ctx)
		cancel()
	}
	a.autoRetain()
	if a.sess != nil {
		_ = a.sess.Close()
	}
	if a.memory != nil {
		_ = a.memory.Close()
	}
	if a.store != nil {
		_ = a.store.Close()
	}
}

// autoRetain summarizes durable facts at session end when enabled. It stores
// only the model's compact summary; the transcript, tool output and file
// contents never enter the memory database.
func (a *app) autoRetain() {
	if a.retained || a.memory == nil || a.loop == nil || a.sess == nil || a.cfg == nil || !a.cfg.Memory.AutoRetain {
		return
	}
	a.retained = true
	if userTurns(a.sess) <= a.turnsAtOpen || a.ctx.Err() != nil {
		return // a run stopped by a signal exits without another model call
	}
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	// Line mode's a.ctx takes no signals: Ctrl-C still cuts the summary short.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	summary, err := a.loop.Summarize(ctx, "Write the durable memory summary for this session now.")
	if err != nil {
		fmt.Fprintf(a.err, "omp-lite: memory auto-retain skipped: %v\n", err)
		return
	}
	// NONE, or a reply too short to hold a fact, means nothing is durable.
	if len(summary) < 40 {
		return
	}
	_, err = a.memory.Retain(ctx, memory.Fact{
		Scope:   memory.ScopeProject,
		Project: a.sess.Header().Cwd,
		Text:    summary,
		Source:  "auto",
	})
	if err != nil {
		fmt.Fprintf(a.err, "omp-lite: memory auto-retain: %v\n", err)
	}
}

// userTurns counts the user messages in sess's transcript; 0 when it cannot
// be read.
func userTurns(sess *session.Session) int {
	records, err := sess.Snapshot()
	if err != nil {
		return 0
	}
	n := 0
	for _, r := range records {
		if r.Message != nil && r.Message.Role == agent.RoleUser {
			n++
		}
	}
	return n
}

// session opens the requested session, or creates one, and builds its loop.
func (a *app) session(id string) (*session.Session, *loop.Loop, error) {
	return a.sessionAt(a.cwd, id)
}

// sessionAt is session for a new session that works in cwd.
func (a *app) sessionAt(cwd, id string) (*session.Session, *loop.Loop, error) {
	if id == "" {
		initial := a.initialModel()
		sess, err := session.Create(session.Options{
			Root:     a.sessionRoot,
			Cwd:      cwd,
			Provider: initial.Provider,
			Model:    initial.Model,
		})
		if err != nil {
			return nil, nil, err
		}
		loop, err := a.buildLoop(sess)
		if err != nil {
			_ = sess.Close()
			_ = os.RemoveAll(sess.Dir())
			return nil, nil, err
		}
		if a.override != "" {
			recordModel(sess, loop.Model().Key)
		}
		return sess, loop, nil
	}
	dir, err := a.findSession(id)
	if err != nil {
		return nil, nil, err
	}
	sess, err := session.Open(dir)
	if err != nil {
		return nil, nil, err
	}
	loop, err := a.buildLoop(sess)
	if err != nil {
		_ = sess.Close()
		return nil, nil, err
	}
	a.restoreModel(sess, loop)
	if msgs, err := sess.Context(); err == nil {
		a.tools.RestoreTodosFromMessages(sess.Header().ID, msgs)
	}
	return sess, loop, nil
}

// resumeSession is the interactive switch behind /resume and /new. It opens
// the requested session (empty id = fresh) and repoints the app so status,
// events, memory and auto-retain follow the new transcript.
func (a *app) resumeSession(id string) (*session.Session, *loop.Loop, error) {
	sess, turnLoop, err := a.session(id)
	if err != nil {
		return nil, nil, err
	}
	if a.events != nil && a.sess != nil {
		a.events.Emit("session_shutdown", a.metadata())
	}
	if a.sess != nil {
		if a.sess.Header().ID != sess.Header().ID {
			a.tools.DropTodos(a.sess.Header().ID)
		}
		_ = a.sess.Close()
	}
	a.sess, a.loop = sess, turnLoop
	a.statusDir.Store(sess.Header().Cwd)
	a.turnsAtOpen = userTurns(sess)
	if a.events != nil {
		a.events.Emit("session_start", a.metadata())
	}
	return sess, turnLoop, nil
}

func (a *app) initialModel() config.ResolvedModel {
	chain, err := loop.NewModelChain(a.cfg, "default", a.override)
	if err != nil {
		return config.ResolvedModel{Key: "unresolved"}
	}
	return chain.Current()
}

// projectMemory recalls the memory of one project. A loop gets its own, so
// sessions that share the store (ACP) each recall their own project.
type projectMemory struct {
	store   *memory.Store
	project string
}

func (p projectMemory) PromptContext(ctx context.Context, query string, budget int) (string, error) {
	return p.store.PromptContext(ctx, p.project, query, budget)
}

func (a *app) buildLoop(sess *session.Session) (*loop.Loop, error) {
	chain, err := loop.NewModelChain(a.cfg, "default", a.override)
	if err != nil {
		return nil, err
	}
	var memoryContext loop.MemoryContext
	memoryBudget := 0
	if a.memory != nil {
		if a.cfg.Memory.AutoRecall {
			memoryContext = projectMemory{store: a.memory, project: sess.Header().Cwd}
			memoryBudget = a.cfg.Memory.RecallBudget
		}
	}
	registry := a.tools
	if a.loopTools != nil {
		registry = a.loopTools
	}
	return loop.NewLoop(loop.Deps{
		Config:       a.cfg,
		Model:        chain.Current(),
		Session:      sess,
		Store:        a.store,
		Tools:        registry,
		Models:       chain,
		Approver:     a.approver,
		KeyFor:       a.keyFor,
		KeyRejected:  a.keyRejected,
		Events:       a.events,
		Memory:       memoryContext,
		MemoryBudget: memoryBudget,
		Secrets:      a.secrets,
	})
}

// openMemory opens the native SQLite memory store. A shared omp config may
// request a host-only backend (mnemopi or hindsight); that is reported once and
// the host continues on SQLite instead of failing startup. Host-specific
// dbPath values are not reused for the fallback, so a non-SQLite file cannot be
// opened or overwritten by mistake.
func openMemory(cfg *config.Config, home string, stderr io.Writer) *memory.Store {
	backend := strings.ToLower(strings.TrimSpace(cfg.Memory.Backend))
	if backend == "" || backend == "off" {
		return nil
	}
	fallback := false
	if err := memory.ValidateBackend(backend); err != nil {
		fmt.Fprintf(stderr, "omp-lite: memory: %v; continuing with sqlite\n", err)
		cfg.Memory.Backend = "sqlite"
		fallback = true
	}
	path := cfg.Memory.DBPath
	if fallback || path == "" {
		// Native memory is a profile store, not an extension-discovery
		// path: OMP_AGENT_DIR does not move it. Keep it beside the shared
		// native sessions under $HOME/.omp/agent/lite.
		path = filepath.Join(config.LiteDir(home), "memory.db")
	}
	st, err := memory.Open(path)
	if err != nil {
		fmt.Fprintf(stderr, "omp-lite: memory: %v\n", err)
		return nil
	}
	// Keep the effective values visible to doctor and memory tools.
	cfg.Memory.DBPath = path
	return st
}

// keyFor resolves the provider credential from environment, models.yml, then
// the shared agent.db rows. Values never reach an error string.
func (a *app) keyFor(ctx context.Context, providerName string) (string, error) {
	env := envMap()
	var stored config.CredentialResolver
	if a.store != nil {
		stored = a.storedCredential
	}
	key, status, err := a.cfg.APIKeyFor(ctx, providerName, env, stored)
	if err != nil {
		return "", err
	}
	if !status.Available {
		return "", fmt.Errorf("provider %s: %s", providerName, status.Detail)
	}
	return key, nil
}

// storedCredential picks among a provider's stored rows in omp's order
// (packages/ai/src/auth/cascade.ts peek): an unexpired OAuth row, then an
// api_key saved by /login, then any api_key row, each the lowest id first.
// A login key that is the provider's keyless-fallback marker does not count as
// a login key, as in omp. Within a tier a key the provider refused this run
// is skipped while another remains, as omp's selector skips blocked rows.
func (a *app) storedCredential(ctx context.Context, providerName string) (string, bool, error) {
	rows, err := a.store.CredentialRows(ctx, providerName)
	if err != nil {
		return "", false, err
	}
	key, ok := store.PickCredential(rows,
		func(key string) bool { return a.keylessFallback(providerName, key) },
		func(key string) bool { return a.isRejected(providerName, key) })
	return key, ok, nil
}

// keyRejected records that providerName refused key.
func (a *app) keyRejected(providerName, key string) {
	a.rejectedMu.Lock()
	defer a.rejectedMu.Unlock()
	if a.rejected == nil {
		a.rejected = map[string]bool{}
	}
	a.rejected[providerName+"\x00"+key] = true
}

func (a *app) isRejected(providerName, key string) bool {
	a.rejectedMu.Lock()
	defer a.rejectedMu.Unlock()
	return a.rejected[providerName+"\x00"+key]
}

// keylessFallback reports whether key is the provider's /login emptyFallback
// marker (an empty paste at an optional-key prompt), which carries no auth.
func (a *app) keylessFallback(providerName, key string) bool {
	for _, p := range a.cfg.LoginProviders() {
		if p.ID == providerName {
			return p.EmptyFallback != nil && *p.EmptyFallback != "" && *p.EmptyFallback == key
		}
	}
	return false
}

// loadConfig layers models.yml, the discovered settings files (or explicit
// --config paths), then the requested preset, lowest precedence first.
func loadConfig(home, cwd, preset string, explicit []string) (*config.Config, error) {
	return config.LoadProfile(home, cwd, preset, explicit)
}

func envMap() map[string]string { return config.EnvMap() }

// root is the directory that holds the sessions.
func (a *app) root() string {
	if a.sessionRoot != "" {
		return a.sessionRoot
	}
	return session.DefaultRoot(a.home)
}

// sessionDirs lists the session directories root/<cwd-slug>/<name> whose name
// match accepts. It reads the two levels instead of globbing, so metacharacters
// in the root or the id are plain text.
func (a *app) sessionDirs(match func(name string) bool) []string {
	root := a.root()
	slugs, _ := os.ReadDir(root)
	var dirs []string
	for _, slug := range slugs {
		entries, err := os.ReadDir(filepath.Join(root, slug.Name()))
		if err != nil {
			continue
		}
		for _, entry := range entries {
			path := filepath.Join(root, slug.Name(), entry.Name())
			if info, err := os.Stat(path); err == nil && info.IsDir() && match(entry.Name()) {
				dirs = append(dirs, path)
			}
		}
	}
	return dirs
}

func (a *app) findSession(id string) (string, error) {
	root := a.root()
	// Sessions live at root/<cwd-slug>/<session-id>. Accept an exact id, a
	// unique prefix, or a directory path.
	candidates := a.sessionDirs(func(name string) bool { return name == id })
	if len(candidates) == 0 {
		candidates = a.sessionDirs(func(name string) bool { return strings.HasPrefix(name, id) })
	}
	if len(candidates) > 1 {
		return "", fmt.Errorf("session %q is ambiguous: %d matches", id, len(candidates))
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	// A transcript file, as the rpc sessionPath names it, opens the same session.
	if info, err := os.Stat(id); err == nil && (info.IsDir() || info.Mode().IsRegular() && filepath.Ext(id) == ".jsonl") {
		return id, nil
	}
	return "", sessionNotFound{id: id, root: root}
}

// sessionNotFound is findSession's no-match error; it matches rpc.ErrSessionNotFound.
type sessionNotFound struct{ id, root string }

func (e sessionNotFound) Error() string {
	return fmt.Sprintf("session %q not found under %s", e.id, e.root)
}

func (e sessionNotFound) Is(target error) bool { return target == rpc.ErrSessionNotFound }

func (a *app) listSessions() ([]string, error) {
	return session.List(a.root())
}

// agentRows maps live subagent status into the TUI monitor rows. Running
// children come first per Statuses' start order; finished children stay
// visible so a completed batch can still be inspected.
func (a *app) agentRows() []tui.AgentRow {
	if a.subagents == nil {
		return nil
	}
	statuses := a.subagents.Statuses()
	rows := make([]tui.AgentRow, 0, len(statuses))
	for _, st := range statuses {
		state := "done"
		switch {
		case st.Running:
			state = "running"
		case st.Report.Canceled:
			state = "canceled"
		case st.Report.Error != "":
			state = "failed"
		}
		rows = append(rows, tui.AgentRow{
			Description: st.Report.Description,
			Model:       st.Report.Model,
			Session:     st.Report.Session,
			State:       state,
			Elapsed:     st.Elapsed,
			Error:       st.Report.Error,
		})
	}
	return rows
}

func (a *app) modelName() string {
	if a.loop != nil {
		return a.loop.Model().Key
	}
	return a.initialModel().Key
}

// modelDisplay is the catalog's human name for the active model. The status
// line uses it when present so it reads "DeepSeek V4.1 Flash" rather than a
// provider selector.
func (a *app) modelDisplay() string {
	model := a.initialModel()
	if a.loop != nil {
		model = a.loop.Model()
	}
	if model.Name != "" {
		return model.Name
	}
	return model.Model
}

func (a *app) setModel(key string) (string, error) {
	chain, err := loop.NewModelChain(a.cfg, "default", key)
	if err != nil {
		return "", err
	}
	a.loop.SetModels(chain)
	recordModel(a.sess, chain.Current().Key)
	return chain.Current().Key, nil
}

// modelFile, in a session's directory, holds the selector of the model the user
// last chose for it; the transcript header has only the one it was created with.
const modelFile = "model"

func recordModel(sess *session.Session, key string) {
	if err := os.WriteFile(filepath.Join(sess.Dir(), modelFile), []byte(key), 0o600); err != nil {
		slog.Warn("the session's model is not saved", "error", err)
	}
}

// restoreModel puts a reopened session back on the model it last used, as omp's
// switchSession does. --model wins and becomes the session's model.
func (a *app) restoreModel(sess *session.Session, l *loop.Loop) {
	if a.override != "" {
		recordModel(sess, l.Model().Key)
		return
	}
	saved := ""
	if raw, err := os.ReadFile(filepath.Join(sess.Dir(), modelFile)); err == nil {
		saved = string(raw)
	} else if header := sess.Header(); header.Provider != "" && header.Model != "" {
		saved = header.Provider + "/" + header.Model
	}
	current := l.Model()
	// the default role's own model keeps the role's chain and its fallbacks
	if saved == "" || saved == current.Key || saved == current.Provider+"/"+current.Model {
		return
	}
	chain, err := loop.NewModelChain(a.cfg, "default", saved)
	if err == nil && a.hasCredential(chain.Current().Provider) {
		l.SetModels(chain)
		return
	}
	fmt.Fprintf(a.err, "omp-lite: could not restore model %s, using %s\n", saved, current.Key)
}

func (a *app) hasCredential(provider string) bool {
	var stored map[string]bool
	if a.store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		stored, _ = a.store.AvailableProviders(ctx)
	}
	return a.cfg.KeyAvailable(provider, envMap(), stored)
}

func (a *app) compact(ctx context.Context) error {
	_, err := a.compactSession(ctx)
	return err
}

func (a *app) compactSession(ctx context.Context) (session.CompactResult, error) {
	if a.sess == nil {
		return session.CompactResult{}, errors.New("no session")
	}
	result, err := a.sess.Compact(ctx, session.CompactOptions{KeepRecent: 6})
	if err == nil && a.events != nil {
		a.events.Emit("compaction", a.metadata())
	}
	return result, err
}

func (a *app) doctor(args []string, out io.Writer) int {
	return cli.RunDoctor(append(slices.Clone(a.doctorArgs), args...), out, a.err)
}

func statusLineConfig(cfg *config.Config) *config.StatusLineConfig {
	if cfg == nil || !cfg.StatusLine.Configured {
		return nil
	}
	return &cfg.StatusLine
}

func (a *app) runtime() *line.Runtime {
	return &line.Runtime{
		Loop:          a.loop,
		Session:       a.sess,
		Config:        a.cfg,
		ModelName:     a.modelName,
		SetModel:      a.setModel,
		ListSessions:  a.listSessions,
		Resume:        a.resumeSession,
		Compact:       a.compact,
		Doctor:        a.doctor,
		AppendHistory: protectHistory(a.appendPromptHistory, a.secrets),
	}
}

func openStore(home string) (*store.Store, string) {
	base := filepath.Join(home, ".omp", "agent")
	st, err := store.Open(store.Paths{
		Agent:   filepath.Join(base, "agent.db"),
		History: filepath.Join(base, "history.db"),
	})
	if err != nil {
		return nil, fmt.Sprintf("shared stores unavailable (%v); continuing without history or recent models", err)
	}
	var failed []string
	for _, schema := range st.Schemas() {
		if schema.Failed {
			failed = append(failed, schema.Note)
		}
	}
	if len(failed) > 0 {
		return st, "shared store unavailable: " + strings.Join(failed, "; ")
	}
	return st, ""
}

// appOptions are the launch choices newApp builds the app from.
type appOptions struct {
	mode, preset, modelOverride, sessionDir, toolList string
	paths                                             configPaths
	allow, lineMode, plainMode, printMode             bool
	noSession, noTools, noUI                          bool
}

// newApp builds the app of one launch: configuration, store, memory, secrets and
// tools, with no session yet. A non-zero code means it already reported the
// failure; otherwise closeApp releases what it opened.
func newApp(ctx context.Context, o appOptions, stdin io.Reader, stdout, stderr io.Writer) (a *app, uiAsker *tui.Asker, closeApp func(), code int) {
	rpcMode := o.mode == "rpc" || o.mode == "rpc-ui"
	acpMode := o.mode == "acp"
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "omp-lite: %v\n", err)
		return nil, nil, nil, 1
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "omp-lite: cannot resolve the home directory: %v\n", err)
		return nil, nil, nil, 1
	}
	cfg, err := loadConfig(home, cwd, o.preset, o.paths)
	if err != nil {
		fmt.Fprintf(stderr, "omp-lite: config: %v\n", err)
		return nil, nil, nil, 1
	}

	st, warn := openStore(home)
	if warn != "" {
		fmt.Fprintf(stderr, "omp-lite: %s\n", warn)
	}
	catalog, err := config.LoadModelCatalog(config.ModelCatalogPath(home))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stderr, "omp-lite: model catalog unavailable (%v); resolving from models.yml only\n", err)
	}
	cfg.SetCatalog(catalog)
	cli.SetKeyAvailable(cfg, st)
	tui.SetMarkdown(cfg.TUI.Markdown)
	plainMode := o.plainMode || cfg.TUI.Plain
	tui.SetPlain(plainMode)
	mem := openMemory(cfg, home, stderr)
	obfuscator, _, secretWarnings := secrets.Load(secrets.Options{
		Mode:     cfg.Secrets.Enabled,
		Env:      os.Environ(),
		AgentDir: agentDir(home),
		LiteDir:  config.LiteDir(home),
		Cwd:      cwd,
		Warn:     func(w string) { fmt.Fprintf(stderr, "omp-lite: secrets: %s\n", w) },
	})
	for _, warning := range secretWarnings {
		fmt.Fprintf(stderr, "omp-lite: secrets: %s\n", warning)
	}

	if !o.lineMode && !o.printMode && !rpcMode && !acpMode {
		uiAsker = tui.NewAsker()
	}
	a = &app{
		ctx:      ctx,
		cfg:      cfg,
		store:    st,
		memory:   mem,
		secrets:  obfuscator,
		cwd:      cwd,
		home:     home,
		out:      stdout,
		err:      stderr,
		override: o.modelOverride,
		plain:    plainMode,
		approver: makeApprover(o.lineMode || o.printMode, o.allow, stdin, stderr, uiAsker),
		input:    stdin,
	}
	for _, path := range o.paths {
		a.doctorArgs = append(a.doctorArgs, "-config", path)
	}
	if o.preset != "" {
		a.doctorArgs = append(a.doctorArgs, "-preset", o.preset)
	}
	if rpcMode {
		a.dialogs = rpc.NewDialogs(o.mode == "rpc-ui", o.noUI)
		a.approver = rpcApprover{allow: o.allow, ui: a.dialogs.Prompter()}
	} else if acpMode {
		a.approver = rpcApprover{allow: o.allow} // subagents have no session to ask through; each ACP session gets its own approver
	}
	a.sessionRoot = o.sessionDir
	stopDiscovery := a.startDiscovery(ctx)
	removeRoot := func() {}
	if o.noSession {
		dir, err := os.MkdirTemp("", "omp-lite-session-")
		if err != nil {
			stopDiscovery()
			a.shutdown()
			fmt.Fprintf(stderr, "omp-lite: --no-session: %v\n", err)
			return nil, nil, nil, 1
		}
		removeRoot = func() { os.RemoveAll(dir) }
		a.sessionRoot = dir
	}
	if err := a.initTools(ctx); err != nil {
		stopDiscovery()
		a.shutdown()
		removeRoot()
		fmt.Fprintf(stderr, "omp-lite: tools: %v\n", err)
		return nil, nil, nil, 1
	}
	if o.noTools || o.toolList != "" {
		a.restrictTools(strings.Split(o.toolList, ","), o.noTools)
	}
	return a, uiAsker, func() {
		if a.subagents != nil {
			a.subagents.Close()
		}
		stopDiscovery()
		a.shutdown()
		removeRoot()
	}, 0
}
