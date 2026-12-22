package extension

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Default timeouts. They bound a hung extension without hiding a slow one:
// startup (handshake) and shutdown are short, one tool call may run for the
// configured call timeout.
const (
	DefaultStartupTimeout = 5 * time.Second
	DefaultCallTimeout    = 2 * time.Minute
	cancelGrace           = 2 * time.Second
	shutdownGrace         = 2 * time.Second
	exitGrace             = 500 * time.Millisecond
)

// maxHostRequests caps the host_requests answered at once for one extension.
const maxHostRequests = 32

// process is one running extension child.
type process struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	writeSem chan struct{} // one token: orders whole lines on stdin
	hostSem  chan struct{} // one token per host_request being answered
	mu       sync.Mutex
	pending  map[string]chan Frame
	calls    map[string]chan Frame
	updates  map[string]func(string)
	callCtx  map[string]context.Context // in-flight tool calls' contexts
	logs     []string
	closed   chan struct{}
	waitDone chan struct{}
	reaped   chan struct{} // closed once an exited process's group is killed too
	waitErr  error
	err      error
	stderr   *lineRing
	host     *Host
	extName  string
	manifest *Manifest
	onLog    func(string)
	// hostCtx bounds host services answered for the child; fail cancels it.
	stdinDone  bool // set under the write token once stdin is closed
	hostCtx    context.Context
	hostCancel context.CancelFunc
}

// lineRing is a bounded FIFO of stderr or log lines.
type lineRing struct {
	mu    sync.Mutex
	lines []string
	limit int
}

func newLineRing(limit int) *lineRing { return &lineRing{limit: limit} }

func (r *lineRing) add(line string) {
	line = strings.TrimRight(line, "\r\n")
	if strings.TrimSpace(line) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.lines) == r.limit {
		r.lines = r.lines[1:]
	}
	r.lines = append(r.lines, line)
}

func (r *lineRing) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.lines...)
}

// startProcess spawns the manifest command in its directory, performs the
// initialize handshake, and returns the live process.
func startProcess(ctx context.Context, dir string, manifest *Manifest, host *Host, timeout time.Duration) (*process, error) {
	command := filepath.Join(dir, manifest.Command)
	info, err := os.Stat(command)
	if err != nil || info.IsDir() || !executableFor(runtime.GOOS, info.Mode(), command) {
		return nil, fmt.Errorf("extension %q: %s is not an executable file", manifest.Name, manifest.Command)
	}
	if timeout <= 0 {
		timeout = DefaultStartupTimeout
	}
	cmd := exec.Command(command)
	cmd.Dir = dir
	cmd.Env = childEnv()
	setProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("extension %q: stdin: %w", manifest.Name, err)
	}
	// The child writes to pipes this process owns, not to cmd.StdoutPipe:
	// Wait closes those, and the reaper below runs while the readers drain.
	stdout, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("extension %q: stdout: %w", manifest.Name, err)
	}
	stderr, stderrW, err := os.Pipe()
	if err != nil {
		stdout.Close()
		stdoutW.Close()
		return nil, fmt.Errorf("extension %q: stderr: %w", manifest.Name, err)
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	err = cmd.Start()
	stdoutW.Close()
	stderrW.Close()
	if err != nil {
		stdout.Close()
		stderr.Close()
		return nil, fmt.Errorf("extension %q: start: %w", manifest.Name, err)
	}
	hostCtx, hostCancel := context.WithCancel(context.Background())
	p := &process{
		cmd:      cmd,
		stdin:    stdin,
		writeSem: make(chan struct{}, 1),
		hostSem:  make(chan struct{}, maxHostRequests),
		pending:  make(map[string]chan Frame),
		calls:    make(map[string]chan Frame),
		updates:  make(map[string]func(string)),
		callCtx:  make(map[string]context.Context),
		closed:   make(chan struct{}),
		waitDone: make(chan struct{}),
		reaped:   make(chan struct{}),
		stderr:   newLineRing(maxLogLines),
		host:     host,
		extName:  manifest.Name,
		manifest: manifest,

		hostCtx:    hostCtx,
		hostCancel: hostCancel,
	}
	go func() {
		defer stdout.Close()
		p.read(stdout)
	}()
	go func() {
		defer stderr.Close()
		p.drain(stderr)
	}()
	go func() {
		p.waitErr = cmd.Wait()
		close(p.waitDone)
		// A child of the extension can hold the pipes open, so the reader may
		// never see EOF: give it what is left, then fail the process.
		select {
		case <-p.closed:
		case <-time.After(exitGrace):
		}
		p.fail(errors.New("extension exited"))
		_ = killProcessGroup(cmd)
		close(p.reaped)
	}()

	handshakeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := p.handshake(handshakeCtx); err != nil {
		p.kill()
		return nil, fmt.Errorf("extension %q: %w%s", manifest.Name, err, p.stderrSuffix())
	}
	return p, nil
}

// handshake sends initialize, then requires ready and register_tools for that
// request id. A reply is never invented: a silent child fails the load.
func (p *process) handshake(ctx context.Context) error {
	const requestID = "host-handshake"
	ch := make(chan Frame, 2)
	p.mu.Lock()
	p.pending[requestID] = ch
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.pending, requestID)
		p.mu.Unlock()
	}()
	if err := p.send(ctx, Frame{Type: "initialize", Version: ProtocolVersion, Request: requestID}); err != nil {
		return err
	}
	// The protocol sets no order for the two frames, so one that arrives early
	// is held for the next await instead of being dropped.
	var held []Frame
	ready, err := p.awaitFrame(ctx, ch, "ready", &held)
	if err != nil {
		return fmt.Errorf("handshake: %w", err)
	}
	registered, err := p.awaitFrame(ctx, ch, "register_tools", &held)
	if err != nil {
		return fmt.Errorf("handshake: %w", err)
	}
	if ready.Version != ProtocolVersion {
		return fmt.Errorf("handshake: ready version %d is not supported (host speaks %d)", ready.Version, ProtocolVersion)
	}
	return p.checkRegisteredTools(registered.Tools)
}

// checkRegisteredTools requires the tools an extension registers to be the ones
// its approved manifest declares, by name.
func (p *process) checkRegisteredTools(registered []Tool) error {
	declared := make(map[string]bool, len(p.manifest.Tools))
	for _, tool := range p.manifest.Tools {
		declared[tool.Name] = true
	}
	seen := make(map[string]bool, len(registered))
	for _, tool := range registered {
		if !declared[tool.Name] {
			return fmt.Errorf("handshake: register_tools names %q, which the manifest does not declare", tool.Name)
		}
		seen[tool.Name] = true
	}
	for name := range declared {
		if !seen[name] {
			return fmt.Errorf("handshake: register_tools omits manifest tool %q", name)
		}
	}
	return nil
}

// awaitFrame returns the next frame of type want. Frames of another type go to
// held, and held is checked first.
func (p *process) awaitFrame(ctx context.Context, ch chan Frame, want string, held *[]Frame) (Frame, error) {
	accept := func(f Frame) (Frame, error) {
		if len(f.Error) > 0 {
			return f, fmt.Errorf("extension refused %s: %s", want, p.host.Redact(string(f.Error)))
		}
		return f, nil
	}
	for i, f := range *held {
		if f.Type == want {
			*held = append((*held)[:i], (*held)[i+1:]...)
			return accept(f)
		}
	}
	for {
		select {
		case f := <-ch:
			if f.Type == want {
				return accept(f)
			}
			*held = append(*held, f)
		case <-p.closed:
			err := p.Err()
			if err == nil {
				err = errors.New("extension exited")
			}
			return Frame{}, err
		case <-ctx.Done():
			return Frame{}, fmt.Errorf("no %s within the startup timeout", want)
		}
	}
}

// send writes one frame, one writer at a time so concurrent callers cannot
// interleave JSON lines. A child that stops draining stdin must not hold the
// caller past ctx: waiting for the turn and the write itself both end with ctx.
// A write cut off midway leaves a broken line, so that fails the connection; a
// frame none of which was written is only lost.
func (p *process) send(ctx context.Context, f Frame) error {
	line, err := encode(f)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case p.writeSem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-p.writeSem }()
	if p.stdinDone {
		return errors.New("extension stdin closed")
	}
	type written struct {
		n   int
		err error
	}
	res := make(chan written, 1)
	go func() {
		n, err := p.stdin.Write(line)
		res <- written{n, err}
	}()
	var w written
	select {
	case w = <-res:
		err = w.err
	case <-ctx.Done():
		select {
		case w = <-res:
			err = w.err
		default:
			timedOut := fmt.Errorf("write to extension timed out: %w", ctx.Err())
			// A write deadline wakes the blocked write and says how far it got.
			if d, ok := p.stdin.(interface{ SetWriteDeadline(time.Time) error }); ok && d.SetWriteDeadline(time.Now()) == nil {
				w = <-res
				_ = d.SetWriteDeadline(time.Time{})
				if w.err == nil {
					return nil
				}
				if w.n == 0 {
					return timedOut
				}
				p.stdinDone = true
				_ = p.stdin.Close()
			} else {
				// Closing stdin wakes the blocked write.
				p.stdinDone = true
				_ = p.stdin.Close()
				<-res
			}
			err = timedOut
		}
	}
	if err != nil {
		p.fail(fmt.Errorf("write to extension failed: %w", err))
		return err
	}
	return nil
}

// read routes extension frames. Malformed lines are skipped, never fatal.
func (p *process) read(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64<<10), MaxFrameBytes)
	for scanner.Scan() {
		raw := scanner.Text()
		if len(raw) > MaxFrameBytes {
			p.fail(errors.New("extension frame exceeded 4 MiB"))
			return
		}
		var f Frame
		if json.Unmarshal([]byte(raw), &f) != nil || f.Type == "" {
			p.discarded("malformed frame", raw)
			continue
		}
		p.route(f)
	}
	if err := scanner.Err(); err != nil {
		if strings.Contains(err.Error(), "token too long") {
			err = errors.New("extension frame exceeded 4 MiB")
		}
		p.fail(fmt.Errorf("extension stdout: %w", err))
		return
	}
	p.fail(errors.New("extension closed stdout"))
}

// discarded records a skipped line in the stderr ring, so StderrTail shows why
// a call that never got its reply is stuck. The line is cut at 200 bytes, after
// redaction: the head of a cut secret would not match it any more.
func (p *process) discarded(reason, raw string) {
	raw = p.host.Redact(raw)
	if len(raw) > 200 {
		raw = raw[:200] + "..."
	}
	p.stderr.add("host: " + reason + ": " + raw)
}

func (p *process) route(f Frame) {
	switch f.Type {
	case "log":
		line := p.host.Redact(f.Message)
		p.mu.Lock()
		if len(p.logs) == maxLogLines {
			p.logs = p.logs[1:]
		}
		p.logs = append(p.logs, line)
		onLog := p.onLog
		p.mu.Unlock()
		if onLog != nil {
			onLog(line)
		}
	case "ready", "register_tools":
		p.mu.Lock()
		ch := p.pending[f.Request]
		p.mu.Unlock()
		if ch != nil {
			select {
			case ch <- f:
			default:
			}
		}
	case "host_request":
		if f.Request == "" {
			p.discarded("host_request without requestId", f.Service)
			return
		}
		select {
		case p.hostSem <- struct{}{}:
		default:
			// The child is flooding the host: refuse the request instead of
			// resolving it.
			p.discarded("host_request over the concurrency limit", f.Service)
			go p.denyHost(f)
			return
		}
		// The context is taken here, before the call's result can end it.
		ctx, stop := p.hostRequestCtx(f.CallID)
		go p.answerHost(ctx, stop, f)
	case "tool_update":
		p.mu.Lock()
		update := p.updates[f.CallID]
		p.mu.Unlock()
		if update != nil {
			update(p.host.Redact(f.Text))
		}
	case "tool_result":
		p.mu.Lock()
		ch := p.calls[f.CallID]
		delete(p.calls, f.CallID)
		p.mu.Unlock()
		if ch != nil {
			select {
			case ch <- f:
			default:
			}
		}
	default:
		p.discarded("unknown frame type", f.Type)
	}
}

// hostRequestCtx is the context a host_request is answered in. A request that
// names an in-flight tool call gets that call's context, which carries its
// session, still ended when the process fails; any other request gets the
// process's host context. The returned stop releases the link to the process.
func (p *process) hostRequestCtx(callID string) (context.Context, func()) {
	p.mu.Lock()
	callCtx := p.callCtx[callID]
	p.mu.Unlock()
	if callID == "" || callCtx == nil {
		return p.hostCtx, func() {}
	}
	ctx, cancel := context.WithCancel(callCtx)
	stop := context.AfterFunc(p.hostCtx, cancel)
	return ctx, func() { stop(); cancel() }
}

// answerHost serves one host_request in ctx and replies on its request id with a
// `ready` frame carrying result or error, as the shared suite expects.
func (p *process) answerHost(ctx context.Context, stop func(), f Frame) {
	defer stop()
	defer func() { <-p.hostSem }()
	reply := Frame{Type: "ready", Version: ProtocolVersion, Request: f.Request}
	result, err := p.host.Resolve(ctx, p.extName, p.manifest, f.Service, f.Params)
	if err != nil {
		reply.Error = errorBody("denied", p.host.Redact(err.Error()))
	} else {
		raw, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			reply.Error = errorBody("internal", "host could not encode the result")
		} else {
			reply.Result = raw
		}
	}
	// The reply is not tied to the call: a cancel must neither drop it nor cut
	// a large write short, which would fail the whole connection.
	sendCtx, cancel := context.WithTimeout(p.hostCtx, cancelGrace)
	defer cancel()
	_ = p.send(sendCtx, reply)
}

// denyHost answers a shed host_request, so the child's call fails now rather
// than after its own timeout.
func (p *process) denyHost(f Frame) {
	reply := Frame{Type: "ready", Version: ProtocolVersion, Request: f.Request,
		Error: errorBody("denied", "too many concurrent host requests")}
	sendCtx, cancel := context.WithTimeout(p.hostCtx, cancelGrace)
	defer cancel()
	_ = p.send(sendCtx, reply)
}

func (p *process) drain(stderr io.Reader) {
	scanner := bufio.NewScanner(stderr)
	scanner.Buffer(make([]byte, 16<<10), 256<<10)
	for scanner.Scan() {
		p.stderr.add(scanner.Text())
	}
	// A line over the limit stops the scanner; keep reading so the child's
	// next stderr write does not hit a closed pipe.
	_, _ = io.Copy(io.Discard, stderr)
}

// call runs one tool to completion. Updates stream through onUpdate. A
// canceled context sends tool_cancel and returns an explicit canceled result.
func (p *process) call(ctx context.Context, callID, name string, args json.RawMessage, onUpdate func(string)) (string, bool, error) {
	start := time.Now()
	ch := make(chan Frame, 1)
	p.mu.Lock()
	p.calls[callID] = ch
	p.callCtx[callID] = ctx
	if onUpdate != nil {
		p.updates[callID] = onUpdate
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.calls, callID)
		delete(p.updates, callID)
		delete(p.callCtx, callID)
		p.mu.Unlock()
	}()
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	if err := p.send(ctx, Frame{Type: "tool_call", Request: callID, CallID: callID, Name: name, Args: args}); err != nil {
		if ctx.Err() != nil {
			return ctxEndedResult(ctx, start), true, nil
		}
		return "", false, err
	}
	select {
	case f := <-ch:
		isErr := f.IsError != nil && *f.IsError
		return p.host.Redact(f.Content), isErr, nil
	case <-p.closed:
		err := p.Err()
		if err == nil {
			err = errors.New("extension exited")
		}
		return "", false, fmt.Errorf("%s: %w%s", name, err, p.stderrSuffix())
	case <-ctx.Done():
		// Give the extension its documented chance to answer once; the host
		// does not wait forever for the cancel to be written or acknowledged.
		grace, cancel := context.WithTimeout(context.Background(), cancelGrace)
		defer cancel()
		_ = p.send(grace, Frame{Type: "tool_cancel", Request: callID, CallID: callID})
		select {
		case <-ch:
		case <-grace.Done():
		case <-p.closed:
		}
		return ctxEndedResult(ctx, start), true, nil
	}
}

// ctxEndedResult is the tool result for a call whose context ended: a deadline
// is a timeout naming how long the call ran, anything else a cancel.
func ctxEndedResult(ctx context.Context, start time.Time) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "timed out after " + time.Since(start).Round(100*time.Millisecond).String()
	}
	return "canceled"
}

// notify delivers one subscribed event.
func (p *process) notify(ctx context.Context, event string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return p.send(ctx, Frame{Type: "event", Event: event, Payload: raw})
}

// close shuts the extension down cleanly and reaps it. The reaper started at
// spawn time is the only caller of Wait, so a timeout kill cannot race it.
func (p *process) close() error {
	// The grace period covers the shutdown write too: a child that stopped
	// reading stdin is killed, which also frees any write stuck on it.
	grace, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	go func() {
		_ = p.send(grace, Frame{Type: "shutdown", Request: "host-shutdown"})
		p.closeStdin()
	}()
	select {
	case <-p.reaped: // not killed here: the pid may be another process's by now
		return p.waitErr
	case <-grace.Done():
		p.kill()
		return nil
	}
}

// closeStdin closes the child's stdin under the write token, so a write in
// flight finishes first and a later send is refused without failing the
// connection.
func (p *process) closeStdin() {
	p.writeSem <- struct{}{}
	defer func() { <-p.writeSem }()
	if !p.stdinDone {
		p.stdinDone = true
		_ = p.stdin.Close()
	}
}

func (p *process) kill() {
	_ = killProcessGroup(p.cmd)
	p.closeStdin()
	<-p.waitDone
	p.fail(errors.New("extension killed by host"))
}

// fail records the first terminal error and wakes every waiter.
func (p *process) fail(err error) {
	p.mu.Lock()
	if p.err != nil {
		p.mu.Unlock()
		return
	}
	p.err = err
	p.mu.Unlock()
	p.hostCancel()
	close(p.closed)
}

// Err is the reason the connection ended, if it did.
func (p *process) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// Logs returns the extension's own redacted log lines, oldest first.
func (p *process) Logs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := append([]string(nil), p.logs...)
	for i := range out {
		out[i] = p.host.Redact(out[i])
	}
	return out
}

// StderrTail returns the redacted last lines of extension stderr.
func (p *process) StderrTail(n int) []string {
	lines := p.stderr.snapshot()
	if n > 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for i := range lines {
		lines[i] = p.host.Redact(lines[i])
	}
	return lines
}

func (p *process) stderrSuffix() string {
	tail := p.StderrTail(3)
	if len(tail) == 0 {
		return ""
	}
	return " (stderr: " + strings.Join(tail, " | ") + ")"
}

// childEnv is the scrubbed environment an extension receives. It omits model,
// gateway, and credential variables, so none reaches a child by inheritance.
// An extension is still a same-user process: HOME and OMP_AGENT_DIR are passed
// as documented, and it can read the user's files directly. The declared host
// services are the supported way to read configuration or a credential.
func childEnv() []string { return scrubEnv(os.Environ(), runtime.GOOS) }

// scrubEnv keeps the allow-listed entries of environ. Windows stores names such
// as Path and ComSpec in mixed case, so there names match case-insensitively.
func scrubEnv(environ []string, goos string) []string {
	allow := map[string]bool{
		"PATH": true, "HOME": true, "TMPDIR": true, "TEMP": true, "TMP": true,
		"LANG": true, "LC_ALL": true, "LC_CTYPE": true, "TERM": true,
		"OMP_AGENT_DIR": true, "USERPROFILE": true, "SystemRoot": true,
	}
	if goos == "windows" {
		allow["PATHEXT"] = true
		allow["COMSPEC"] = true
	}
	var env []string
	for _, entry := range environ {
		name, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if goos == "windows" {
			for allowed := range allow {
				if strings.EqualFold(name, allowed) {
					name = allowed
					break
				}
			}
		}
		if allow[name] {
			env = append(env, entry)
		}
	}
	return env
}

// requestSeq numbers tool calls so call ids stay unique per process.
var requestSeq atomic.Uint64

func nextCallID() string {
	return fmt.Sprintf("host-call-%d", requestSeq.Add(1))
}
