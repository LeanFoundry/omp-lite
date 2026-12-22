// Package script runs model-authored scripts in a small sandbox. Lua is
// embedded (gopher-lua, Lua 5.1 compatible) and confined to one state per
// call. JavaScript and TypeScript are host-runtime capabilities: they run only
// through a bun or node that already exists on PATH and are never installed.
//
// Lua receives omp.fs, omp.json, omp.exec, omp.cdp and omp.log. Filesystem
// paths are canonicalized under the configured root, so traversal outside the
// root fails even through symlinks. omp.exec and omp.cdp calls go through
// injected callbacks owned by the tools package, which keeps shell policy and
// approvals out of this package and avoids an import cycle.
package script

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"omp-lite/internal/config"
)

const (
	// DefaultTimeoutMS bounds one script when neither the config nor the spec
	// sets a timeout.
	DefaultTimeoutMS = 30000
	// MaxTimeoutMS is the hard ceiling for Spec.TimeoutMS.
	MaxTimeoutMS = 3600000
	// DefaultMaxOutputBytes bounds captured script output.
	DefaultMaxOutputBytes = 1 << 20
	// MaxOutputBytesLimit is the hard ceiling for Spec.MaxOutputBytes.
	MaxOutputBytesLimit = 16 << 20
	// DefaultMaxFileBytes bounds one filesystem read or write.
	DefaultMaxFileBytes = 8 << 20
	// DefaultMemoryLimitBytes is the soft Lua heap budget per call.
	DefaultMemoryLimitBytes = 64 << 20
)

// Spec is one script invocation. Code and Path are mutually exclusive; Path
// is read through the same filesystem sandbox as omp.fs. Args is exposed to the
// script as the global `args` (and `omp.args`).
type Spec struct {
	Language       string
	Code           string
	Path           string
	Args           any
	TimeoutMS      int
	MaxOutputBytes int
}

// Result is the outcome of one script call. Error is set for user-visible
// failures (syntax errors, sandbox denials, missing host runtimes, timeouts);
// Run returns a Go error only for internal faults.
type Result struct {
	Language string
	Runtime  string // host runtime description for js/ts; empty for Lua
	Value    any    // JSON-serializable return value (Lua only)
	Output   string // captured omp.log/print/console output
	Error    string
}

// ExecRequest is one omp.exec call. The callback owns shell policy, approvals,
// environment scrubbing and process-tree cancellation.
type ExecRequest struct {
	Command        string
	Dir            string
	Env            []string
	TimeoutMS      int
	MaxOutputBytes int
}

// ExecResult is the callback's normalized process outcome.
type ExecResult struct {
	Stdout    string
	Stderr    string
	ExitCode  int
	Truncated bool
}

// ExecFunc executes a shell command through the host's policy path.
type ExecFunc func(ctx context.Context, req ExecRequest) (ExecResult, error)

// CDPFunc sends one CDP method through an already-connected browser client. It
// must not start a browser.
type CDPFunc func(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error)

// Deps carries the per-session environment. Cwd is the working directory for
// relative paths and processes; Root is the filesystem sandbox and defaults to
// Cwd. Exec and CDP are optional: calling them without a bridge returns an
// explicit capability error. Log receives diagnostic notes (never script
// output); it may be nil.
type Deps struct {
	Cwd          string
	Root         string
	Exec         ExecFunc
	CDP          CDPFunc
	Log          func(string)
	MaxFileBytes int
	// MemoryLimitBytes is a soft per-call Lua heap delta budget. It is
	// measured process-wide, so concurrent script calls share the margin.
	MemoryLimitBytes int
}

// Engine runs scripts with one immutable configuration. It is safe for
// concurrent use; every call gets a fresh interpreter state.
type Engine struct {
	cfg  config.ScriptConfig
	deps Deps
}

type runtimeInfo struct {
	name    string
	path    string
	version string
}

// New returns an engine. A nil or zero config keeps Lua enabled, host runtimes
// on auto, a 10s timeout and a 1 MiB output cap.
func New(cfg config.ScriptConfig, deps Deps) *Engine {
	if cfg == (config.ScriptConfig{}) {
		// The zero value would otherwise disable Lua. The documented native
		// default enables it; the CLI always passes its loaded defaults.
		cfg.Lua = true
	}
	return &Engine{cfg: cfg, deps: deps}
}

type limits struct {
	timeout time.Duration
	output  int
	file    int
	memory  int
}

func (e *Engine) limits(spec Spec) limits {
	cfg := e.cfg
	timeoutMS := cfg.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = DefaultTimeoutMS
	}
	if spec.TimeoutMS > 0 {
		timeoutMS = spec.TimeoutMS
	}
	if timeoutMS > MaxTimeoutMS {
		timeoutMS = MaxTimeoutMS
	}
	out := cfg.MaxOutputBytes
	if out <= 0 {
		out = DefaultMaxOutputBytes
	}
	if spec.MaxOutputBytes > 0 {
		out = spec.MaxOutputBytes
	}
	if out > MaxOutputBytesLimit {
		out = MaxOutputBytesLimit
	}
	file := e.deps.MaxFileBytes
	if file <= 0 {
		file = DefaultMaxFileBytes
	}
	mem := e.deps.MemoryLimitBytes
	if mem <= 0 {
		mem = DefaultMemoryLimitBytes
	}
	return limits{
		timeout: time.Duration(timeoutMS) * time.Millisecond,
		output:  out,
		file:    file,
		memory:  mem,
	}
}

func (e *Engine) root() string {
	root := strings.TrimSpace(e.deps.Root)
	if root == "" {
		root = strings.TrimSpace(e.deps.Cwd)
	}
	if root == "" {
		if cwd, err := os.Getwd(); err == nil {
			root = cwd
		}
	}
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return filepath.Clean(root)
}

func (e *Engine) cwd(root string) string {
	cwd := strings.TrimSpace(e.deps.Cwd)
	if cwd == "" {
		return root
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}
	cwd = filepath.Clean(cwd)
	if !withinRoot(root, cwd) {
		return root
	}
	return cwd
}

func (e *Engine) logf(format string, args ...any) {
	if e.deps.Log != nil {
		e.deps.Log(fmt.Sprintf(format, args...))
	}
}

// Run executes one script. Syntax errors, sandbox denials, timeouts and
// missing host runtimes populate Result.Error with nil Go error; a non-nil Go
// error means the engine itself could not run the call.
func (e *Engine) Run(ctx context.Context, spec Spec) (res Result, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	lang, langErr := Language(spec.Language, spec.Path)
	if langErr != nil {
		return Result{Language: strings.TrimSpace(spec.Language), Error: langErr.Error()}, nil
	}
	res = Result{Language: lang}
	defer func() {
		if r := recover(); r != nil {
			res = Result{Language: lang, Error: fmt.Sprintf("script: internal panic: %v", r)}
		}
	}()

	lim := e.limits(spec)
	root := e.root()
	cwd := e.cwd(root)
	hfs := newHostFS(root, cwd, lim.file)

	code := spec.Code
	if code == "" && spec.Path == "" {
		res.Error = "script: provide code or path"
		return res, nil
	}
	if code != "" && spec.Path != "" {
		res.Error = "script: code and path are mutually exclusive"
		return res, nil
	}
	if spec.Path != "" {
		body, readErr := hfs.read(spec.Path)
		if readErr != nil {
			res.Error = "script: " + readErr.Error()
			return res, nil
		}
		code = body
	}
	if strings.TrimSpace(code) == "" {
		res.Error = "script: code is empty"
		return res, nil
	}

	switch lang {
	case "lua":
		if !e.cfg.Lua {
			res.Error = "script: lua is disabled by script.lua"
			return res, nil
		}
		return e.runLua(ctx, code, spec, lim, hfs)
	case "js", "ts":
		return e.runHost(ctx, lang, code, spec, lim, hfs)
	default:
		res.Error = fmt.Sprintf("script: unsupported language %q", lang)
		return res, nil
	}
}

// Language is the language Run executes a Spec in: the named one, else the one
// the path's extension tells, else lua. The host asks it before the call to
// pick the approval tier.
func Language(language, path string) (string, error) {
	if strings.TrimSpace(language) == "" && path != "" {
		switch strings.ToLower(filepath.Ext(path)) {
		case ".js", ".mjs", ".cjs":
			language = "js"
		case ".ts", ".mts", ".cts":
			language = "ts"
		}
	}
	return normalizeLanguage(language)
}

func normalizeLanguage(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "lua":
		return "lua", nil
	case "js", "javascript", "node":
		return "js", nil
	case "ts", "typescript":
		return "ts", nil
	default:
		return "", fmt.Errorf("script: unsupported language %q (use lua, js or ts)", raw)
	}
}
