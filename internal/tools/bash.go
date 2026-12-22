package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
)

const (
	defaultBashTimeout = 300 * time.Second // omp's TOOL_TIMEOUTS.bash
	maxBashTimeout     = time.Hour
	maxBashRetained    = 128 << 10
	maxBashArtifact    = 32 << 20
)

// bashHandler runs model shell calls. Zero timeout and cap use the defaults.
type bashHandler struct {
	timeout time.Duration
	cap     int
	rules   []bashInterceptRule
}

// ConfigureBash applies the bash settings to a registry built by
// RegisterDefaults. bash.enabled false hides and refuses the tool;
// timeoutSeconds sets the timeout of a call that names none, and
// maxOutputBytes the output kept inline before the rest spills to an artifact.
// The interceptor refuses commands a dedicated tool should handle.
func ConfigureBash(r *Registry, cfg config.BashConfig) {
	if !cfg.Enabled {
		r.SetDeniedTools("bash")
		return
	}
	r.mu.RLock()
	h, _ := r.byName["bash"].(*bashHandler)
	r.mu.RUnlock()
	if h == nil {
		return
	}
	if cfg.TimeoutSeconds > 0 {
		h.timeout = min(time.Duration(cfg.TimeoutSeconds)*time.Second, maxBashTimeout)
	}
	if cfg.MaxOutputBytes > 0 {
		h.cap = cfg.MaxOutputBytes
	}
	h.rules = compileBashInterceptRules(cfg.Interceptor, func(name string) bool {
		_, ok := r.Lookup(name)
		return ok && !r.ToolDenied(name)
	})
}

// intercept refuses a command a dedicated tool should handle, before any
// approval prompt.
func (h *bashHandler) intercept(raw json.RawMessage) string {
	if len(h.rules) == 0 {
		return ""
	}
	var args bashArgs
	if json.Unmarshal(raw, &args) != nil {
		return ""
	}
	return interceptBash(args.Command, h.rules)
}

type bashArgs struct {
	Command string  `json:"command"`
	Timeout float64 `json:"timeout"`
}

const bashSchema = `{
  "type": "object",
  "properties": {
    "command": {"type": "string"},
    "description": {"type": "string", "description": "Short label for the command, shown to the user, e.g. \"Run the tui tests\""},
    "timeout": {"type": "number", "minimum": 0.1, "maximum": 3600}
  },
  "required": ["command"],
  "additionalProperties": false
}`

func (h *bashHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:        "bash",
		Label:       "Bash",
		Description: "Run a shell command in the session working directory with a scrubbed environment, a timeout, and process-tree cancellation. Use it for builds, tests, git, and other programs. Do not use it to read, list, or search files (cat, head, tail, sed -n, ls, find, grep); use the read, glob, and grep tools.",
		Schema:      bashSchema,
		Approval:    "shell",
	}
}

func (h *bashHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args bashArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("bash: invalid arguments: %v", err), IsError: true}, nil
	}
	if strings.TrimSpace(args.Command) == "" {
		return agent.ToolResult{Content: "bash: command must not be empty", IsError: true}, nil
	}
	timeout := defaultBashTimeout
	if h.timeout > 0 {
		timeout = h.timeout
	}
	if args.Timeout > 0 {
		timeout = time.Duration(args.Timeout * float64(time.Second))
		if timeout > maxBashTimeout {
			timeout = maxBashTimeout
		}
	}
	cwd := tc.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	var live *liveOutput
	if tc.Progress != nil {
		live = startLiveOutput(tc.Progress, liveOutputInterval)
	}
	outcome, err := runProcess(ctx, execSpec{
		Command: args.Command,
		Dir:     cwd,
		Env:     withHelperDir(scrubbedEnv(tc.Env, cwd), resolveHelperDir()),
		Timeout: timeout,
		Cap:     cmp.Or(h.cap, maxBashRetained),
		Full:    true,
		Live:    live,
	})
	live.stop()
	if err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("bash: %v", err), IsError: true}, nil
	}
	defer func() {
		if outcome.FullPath != "" {
			_ = os.Remove(outcome.FullPath)
		}
	}()

	var body strings.Builder
	body.WriteString(outcome.Retained)
	if outcome.Truncated {
		artifact := ""
		if outcome.FullPath != "" && outcome.SpoolErr == nil {
			if content, readErr := readCapped(outcome.FullPath, maxBashArtifact); readErr == nil {
				if path, writeErr := writeArtifact(tc, artifactName("bash-output"), content); writeErr == nil {
					artifact = path
				}
			}
		}
		fmt.Fprintf(&body, "\n… output truncated: kept %d of %d bytes", len(outcome.Retained), outcome.Total)
		if artifact != "" {
			if outcome.Total > maxBashArtifact {
				fmt.Fprintf(&body, "; first %d of %d bytes is in %s", int64(maxBashArtifact), outcome.Total, artifact)
			} else {
				fmt.Fprintf(&body, "; full output is in %s", artifact)
			}
		}
		if outcome.SpoolErr != nil {
			fmt.Fprintf(&body, "; full output unavailable: %v", outcome.SpoolErr)
		}
		body.WriteByte('\n')
	}
	if outcome.TimedOut {
		fmt.Fprintf(&body, "\n[timed out after %s; process group killed]\n", timeout)
	}
	if outcome.Canceled {
		body.WriteString("\n[canceled; process group killed]\n")
	}
	fmt.Fprintf(&body, "[exit %d in %s]\n", outcome.ExitCode, outcome.Duration.Round(time.Millisecond))
	isError := outcome.ExitCode != 0 || outcome.TimedOut || outcome.Canceled
	return agent.ToolResult{Content: body.String(), IsError: isError}, nil
}

// RunUserShell executes a user-initiated `!` command with the same scrubbed
// environment, process-tree cancellation and output cap as the bash tool, but
// outside the tool approval path. It returns the retained output and whether
// the command failed; a host error is separate from a non-zero exit.
func RunUserShell(ctx context.Context, command, cwd string) (string, bool, error) {
	res, err := RunShell(ctx, command, cwd)
	if err != nil {
		return "", true, err
	}
	var body strings.Builder
	body.WriteString(res.Output)
	if res.Truncated {
		fmt.Fprintf(&body, "\n… output truncated: kept %d of %d bytes\n", len(res.Output), res.TotalBytes)
	}
	if res.TimedOut {
		fmt.Fprintf(&body, "\n[timed out after %s; process group killed]\n", maxBashTimeout)
	}
	if res.Canceled {
		body.WriteString("\n[canceled; process group killed]\n")
	}
	fmt.Fprintf(&body, "[exit %d in %s]\n", res.ExitCode, res.Duration.Round(time.Millisecond))
	return body.String(), res.ExitCode != 0 || res.TimedOut || res.Canceled, nil
}

// ShellResult is the outcome of RunShell.
type ShellResult struct {
	Output     string // retained output
	ExitCode   int
	TimedOut   bool
	Canceled   bool
	Truncated  bool
	TotalBytes int64
	TotalLines int64 // lines of the whole output, retained or not
	Duration   time.Duration
}

// RunShell runs command as RunUserShell does and returns the structured outcome.
func RunShell(ctx context.Context, command, cwd string) (ShellResult, error) {
	if strings.TrimSpace(command) == "" {
		return ShellResult{}, errors.New("empty command")
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	outcome, err := runProcess(ctx, execSpec{
		Command: command,
		Dir:     cwd,
		Env:     withHelperDir(scrubbedEnv(nil, cwd), resolveHelperDir()),
		Timeout: maxBashTimeout,
		Cap:     maxBashRetained,
	})
	if err != nil {
		return ShellResult{}, err
	}
	return ShellResult{
		Output: outcome.Retained, ExitCode: outcome.ExitCode, TimedOut: outcome.TimedOut, Canceled: outcome.Canceled,
		Truncated: outcome.Truncated, TotalBytes: outcome.Total, TotalLines: outcome.TotalLines, Duration: outcome.Duration,
	}, nil
}

func readCapped(path string, limit int64) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// --- process execution ------------------------------------------------------

type execSpec struct {
	Command string
	Dir     string
	Env     []string
	Timeout time.Duration
	Cap     int
	// Full writes the complete output to a temp file so a capped result can
	// still be spilled to an artifact. The caller removes FullPath.
	Full bool
	// Live, when set, receives the output as it arrives.
	Live *liveOutput
}

type execOutcome struct {
	PID       int
	ExitCode  int
	TimedOut  bool
	Canceled  bool
	Truncated bool
	Retained  string
	Total     int64
	// TotalLines counts every line of the output, as Total counts every byte.
	TotalLines int64
	Duration   time.Duration
	FullPath   string
	// SpoolErr is why the full-output spool file could not be created or written.
	SpoolErr  error
	GroupGone bool
}

// runProcess starts command through the platform shell, streams stdout and
// stderr through one pipe, enforces the timeout and caller cancellation, caps
// retained output, and kills the whole process tree on exit.
func runProcess(ctx context.Context, spec execSpec) (*execOutcome, error) {
	if spec.Timeout <= 0 {
		spec.Timeout = defaultBashTimeout
	}
	if spec.Cap <= 0 {
		spec.Cap = maxBashRetained
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd := shellCommand(spec.Command)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.Stdout = writer
	cmd.Stderr = writer

	started := time.Now()
	group, err := startProcessGroup(cmd)
	if err != nil && shellFallbackPossible(cmd) {
		// A selected helper can fail before it starts (for example a dynamic
		// loader miss on an older host). Keep the command usable with the
		// host shell instead of turning every bash call into an error.
		cmd = fallbackShellCommand(spec.Command)
		cmd.Dir = spec.Dir
		cmd.Env = spec.Env
		cmd.Stdout = writer
		cmd.Stderr = writer
		group, err = startProcessGroup(cmd)
	}
	if err != nil {
		reader.Close()
		writer.Close()
		return nil, err
	}
	pid := cmd.Process.Pid
	_ = writer.Close()

	collector := &pipeCollector{cap: spec.Cap}
	var full *os.File
	var spoolErr error
	if spec.Full {
		if file, createErr := os.CreateTemp("", "omp-bash-*.log"); createErr == nil {
			full = file
		} else {
			spoolErr = createErr
		}
	}
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 32*1024)
		var spooled int64
		for {
			n, readErr := reader.Read(buf)
			if n > 0 {
				collector.write(buf[:n])
				if full != nil && spoolErr == nil && spooled < maxBashArtifact {
					// Only maxBashArtifact bytes are ever read back.
					chunk := buf[:n]
					if room := maxBashArtifact - spooled; int64(len(chunk)) > room {
						chunk = chunk[:room]
					}
					written, writeErr := full.Write(chunk)
					spooled += int64(written)
					spoolErr = writeErr
				}
				spec.Live.write(buf[:n])
			}
			if readErr != nil {
				return
			}
		}
	}()

	runCtx, cancel := context.WithTimeout(ctx, spec.Timeout)
	defer cancel()
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	outcome := &execOutcome{PID: pid}
	select {
	case waitErr := <-waitCh:
		outcome.ExitCode = exitCodeOf(waitErr)
	case <-runCtx.Done():
		outcome.TimedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		outcome.Canceled = ctx.Err() != nil
		group.kill()
		<-waitCh
		outcome.ExitCode = -1
	}
	// A shell can leave grandchildren behind after its leader exits; always
	// reap the tree and bound the wait for the kernel to drop it. The reader
	// then drains the pipe to EOF; closing the read end first could drop
	// output still buffered in the pipe. A process that escaped the group and
	// keeps the pipe open is cut off after a bounded wait.
	group.kill()
	outcome.GroupGone = group.waitGone(2 * time.Second)
	group.close()
	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
		reader.Close()
		<-readDone
	}
	reader.Close()
	outcome.SpoolErr = spoolErr
	if full != nil {
		outcome.FullPath = full.Name()
		_ = full.Close()
	}
	outcome.Duration = time.Since(started)
	outcome.Retained = collector.content()
	outcome.Total = collector.total
	outcome.TotalLines = collector.lines()
	outcome.Truncated = collector.truncated || collector.total > int64(len(outcome.Retained))
	return outcome, nil
}

// liveOutputInterval is how often running bash output is forwarded, so a
// chatty command cannot flood the UI with one event per pipe read.
const liveOutputInterval = 100 * time.Millisecond

// maxLivePending bounds output buffered between two forwards.
const maxLivePending = 64 << 10

// liveOutput batches command output and forwards it to a progress callback
// from one goroutine. A nil *liveOutput ignores writes and stop.
type liveOutput struct {
	mu      sync.Mutex
	pending []byte
	done    chan struct{}
	exited  chan struct{}
}

func startLiveOutput(send func(string), interval time.Duration) *liveOutput {
	l := &liveOutput{done: make(chan struct{}), exited: make(chan struct{})}
	go func() {
		defer close(l.exited)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-l.done:
				return
			case <-ticker.C:
				l.mu.Lock()
				chunk := l.pending
				l.pending = nil
				l.mu.Unlock()
				if len(chunk) > 0 {
					send(string(chunk))
				}
			}
		}
	}()
	return l
}

func (l *liveOutput) write(p []byte) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.pending = append(l.pending, p...)
	if extra := len(l.pending) - maxLivePending; extra > 0 {
		l.pending = l.pending[extra:] // the UI shows only the tail
	}
	l.mu.Unlock()
}

// stop ends forwarding and waits for the last send to return, so no update
// can arrive after the tool result. Unsent output is dropped; the result
// carries it.
func (l *liveOutput) stop() {
	if l == nil {
		return
	}
	close(l.done)
	<-l.exited
}

type pipeCollector struct {
	mu        sync.Mutex
	buf       []byte
	cap       int
	total     int64
	newlines  int64
	last      byte
	truncated bool
}

func (c *pipeCollector) write(p []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.total += int64(len(p))
	if len(p) > 0 {
		c.newlines += int64(bytes.Count(p, []byte{'\n'}))
		c.last = p[len(p)-1]
	}
	room := c.cap - len(c.buf)
	if room <= 0 {
		if len(p) > 0 {
			c.truncated = true
		}
		return
	}
	if len(p) > room {
		c.buf = append(c.buf, p[:room]...)
		c.truncated = true
		return
	}
	c.buf = append(c.buf, p...)
}

// lines is the number of lines written so far, counting an unterminated last line.
func (c *pipeCollector) lines() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.total > 0 && c.last != '\n' {
		return c.newlines + 1
	}
	return c.newlines
}

func (c *pipeCollector) content() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(c.buf)
}

func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// scrubbedEnv passes an explicit environment through, otherwise builds one
// from an allowlist so provider keys and other secrets never reach the shell.
func scrubbedEnv(explicit []string, cwd string) []string {
	if explicit != nil {
		return explicit
	}
	allowed := map[string]bool{
		"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true,
		"TERM": true, "LANG": true, "LC_ALL": true, "LC_CTYPE": true,
		"TMPDIR": true, "TMP": true, "TEMP": true, "PWD": true,
		"SYSTEMROOT": true, "WINDIR": true, "COMSPEC": true, "PATHEXT": true,
		"USERPROFILE": true, "HOMEDRIVE": true, "HOMEPATH": true,
	}
	var env []string
	havePWD := false
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(key)
		if !allowed[upper] {
			continue
		}
		if upper == "PWD" {
			havePWD = true
		}
		env = append(env, entry)
	}
	if !havePWD && cwd != "" {
		env = append(env, "PWD="+cwd)
	}
	sort.Strings(env)
	return env
}
