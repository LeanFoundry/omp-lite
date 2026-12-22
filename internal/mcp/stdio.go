package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ProgressFunc receives one server progress notification for a call.
type ProgressFunc func(progress float64, total *float64, message string)

// transport carries JSON-RPC for one server.
type transport interface {
	Call(ctx context.Context, method string, params any, onProgress ProgressFunc) (json.RawMessage, error)
	Notify(ctx context.Context, method string, params any) error
	Close() error
}

type callOutcome struct {
	result json.RawMessage
	rpcErr *rpcError
	err    error
}

type stdioTransport struct {
	server  Server
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	writeMu sync.Mutex

	mu       sync.Mutex
	pending  map[string]chan callOutcome
	progress map[string]ProgressFunc
	err      error
	closed   chan struct{}
	stderr   *lineBuffer
	// requests queues server-initiated requests for answerLoop; a server that
	// floods requests faster than they are answered loses the excess.
	requests chan rpcMessage

	// Close runs once: a restart closes the dead transport before Client.Close may.
	closeOnce sync.Once
	closeErr  error
}

// startStdio spawns the server and starts its reader. Initialization happens
// at the Client level.
func startStdio(server Server) (*stdioTransport, error) {
	cmd := exec.Command(server.Command, server.Args...)
	if server.Cwd != "" {
		cmd.Dir = server.Cwd
	}
	cmd.Env = append(os.Environ(), envList(server.Env)...)
	setProcessGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp %s: stdin: %w", server.Name, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp %s: stdout: %w", server.Name, err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp %s: stderr: %w", server.Name, err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("mcp %s: start: %w", server.Name, err)
	}
	t := &stdioTransport{
		server:   server,
		cmd:      cmd,
		stdin:    stdin,
		pending:  make(map[string]chan callOutcome),
		progress: make(map[string]ProgressFunc),
		closed:   make(chan struct{}),
		stderr:   &lineBuffer{limit: 100},
		requests: make(chan rpcMessage, 16),
	}
	go t.answerLoop()
	go t.read(stdout)
	go t.drain(stderr)
	return t, nil
}

func (t *stdioTransport) read(stdout io.Reader) {
	reader := bufio.NewReaderSize(stdout, 64<<10)
	for {
		line, tail, err := readLine(reader)
		var msg rpcMessage
		if tail != nil {
			t.failOversized(line, tail)
		} else if json.Unmarshal(bytes.TrimSpace(line), &msg) == nil {
			t.route(msg)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = errors.New("server closed stdout")
			}
			t.fail(err)
			return
		}
	}
}

// oversizedEnds is how much of each end of an oversized line is kept to find
// the id of the response it carried.
const oversizedEnds = 256

// readLine returns the next line. A line over MaxFrameBytes is read to its end
// without being kept: line is then only its start and tail, else nil, its end.
func readLine(reader *bufio.Reader) (line, tail []byte, err error) {
	for {
		var chunk []byte
		chunk, err = reader.ReadSlice('\n')
		if tail == nil && len(line)+len(chunk) <= MaxFrameBytes+1 {
			line = append(line, chunk...)
		} else {
			if tail == nil {
				tail = append([]byte{}, line[max(0, len(line)-oversizedEnds):]...)
				line = append(line, chunk[:min(len(chunk), oversizedEnds)]...)
				line = append([]byte(nil), line[:min(len(line), oversizedEnds)]...)
			}
			tail = append(tail, chunk...)
			tail = tail[max(0, len(tail)-oversizedEnds):]
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, tail, err
		}
	}
}

// The id of a response at the start or the end of a line. Only this host's own
// "omp-N" ids match, and only as a member of the outermost object.
var (
	headResponseID = regexp.MustCompile(`^\s*\{\s*(?:"jsonrpc"\s*:\s*"2\.0"\s*,\s*)?"id"\s*:\s*"(omp-\d+)"`)
	tailResponseID = regexp.MustCompile(`"id"\s*:\s*"(omp-\d+)"\s*(?:,\s*"jsonrpc"\s*:\s*"2\.0"\s*)?\}\s*$`)
)

// failOversized fails the call an oversized line answered, or every call in
// flight when the line does not say which one that was.
func (t *stdioTransport) failOversized(head, tail []byte) {
	match := headResponseID.FindSubmatch(head)
	if match == nil {
		match = tailResponseID.FindSubmatch(tail)
	}
	var failed []chan callOutcome
	t.mu.Lock()
	for id, ch := range t.pending {
		if match == nil || id == string(match[1]) {
			failed = append(failed, ch)
			delete(t.pending, id)
		}
	}
	t.mu.Unlock()
	for _, ch := range failed {
		ch <- callOutcome{err: errors.New("response exceeded 8 MiB")}
	}
}

func (t *stdioTransport) route(msg rpcMessage) {
	switch {
	case msg.Method != "" && idPresent(msg.ID):
		select {
		case t.requests <- msg:
		default:
		}
	case msg.Method != "":
		t.notifyProgress(msg)
	default:
		id, ok := progressTokenOf(msg.ID)
		if !ok {
			return
		}
		t.mu.Lock()
		ch := t.pending[id]
		delete(t.pending, id)
		t.mu.Unlock()
		if ch != nil {
			ch <- callOutcome{result: msg.Result, rpcErr: msg.Error}
		}
	}
}

func (t *stdioTransport) answerLoop() {
	for {
		select {
		case msg := <-t.requests:
			t.answer(msg)
		case <-t.closed:
			return
		}
	}
}

// answer replies to a server-initiated request.
func (t *stdioTransport) answer(msg rpcMessage) {
	_ = t.write(requestReply(msg))
}

func (t *stdioTransport) notifyProgress(msg rpcMessage) {
	if msg.Method != "notifications/progress" {
		return
	}
	var params struct {
		ProgressToken json.RawMessage `json:"progressToken"`
		Progress      *float64        `json:"progress"`
		Total         *float64        `json:"total"`
		Message       string          `json:"message"`
	}
	if json.Unmarshal(msg.Params, &params) != nil || params.Progress == nil {
		return
	}
	token, ok := progressTokenOf(params.ProgressToken)
	if !ok {
		return
	}
	t.mu.Lock()
	callback := t.progress[token]
	t.mu.Unlock()
	if callback != nil {
		callback(*params.Progress, params.Total, params.Message)
	}
}

func (t *stdioTransport) write(value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if _, err := t.stdin.Write(append(raw, '\n')); err != nil {
		t.fail(fmt.Errorf("write failed: %w", err))
		return err
	}
	return nil
}

func (t *stdioTransport) Call(ctx context.Context, method string, params any, onProgress ProgressFunc) (json.RawMessage, error) {
	id := nextRequestID()
	raw, err := withProgressToken(params, id)
	if err != nil {
		return nil, err
	}
	// The consumer runs on its own goroutine so a slow one cannot stall the
	// stdout reader that every call on this server depends on.
	var queue *progressQueue
	if onProgress != nil {
		queue = newProgressQueue(onProgress)
		onProgress = queue.send
		defer queue.close()
	}
	ch := make(chan callOutcome, 1)
	t.mu.Lock()
	t.pending[id] = ch
	if onProgress != nil {
		t.progress[id] = onProgress
	}
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		delete(t.pending, id)
		delete(t.progress, id)
		t.mu.Unlock()
	}()
	request := rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: raw}
	if err := t.send(ctx, request); err != nil {
		if ctx.Err() != nil {
			t.cancelAsync(id) // the abandoned write may still reach the server
		}
		return nil, err
	}
	select {
	case outcome := <-ch:
		queue.wait() // deliver the updates that arrived before the result
		if outcome.err != nil {
			return nil, outcome.err
		}
		if outcome.rpcErr != nil {
			return nil, outcome.rpcErr
		}
		return outcome.result, nil
	case <-t.closed:
		return nil, fmt.Errorf("mcp %s: %w%s", t.server.Name, t.Err(), t.stderrSuffix())
	case <-ctx.Done():
		// A child that stopped reading stdin must not hold the cancelled call
		// up; Close releases a stuck write by closing stdin.
		go func() {
			_ = t.Notify(context.Background(), "notifications/cancelled", map[string]any{"requestId": id, "reason": "canceled"})
		}()
		return nil, ctx.Err()
	}
}

// cancelAsync tells the server to drop request id. The notification queues
// behind a request write that is still pending, so it goes out on its own
// goroutine.
func (t *stdioTransport) cancelAsync(id string) {
	go func() {
		_ = t.Notify(context.Background(), "notifications/cancelled", map[string]any{"requestId": id, "reason": "canceled"})
	}()
}

// progressQueue hands one call's progress updates to its consumer on a
// separate goroutine. Updates are dropped while the consumer is behind.
type progressQueue struct {
	mu      sync.Mutex
	closed  bool
	updates chan progressUpdate
	done    chan struct{}
}

type progressUpdate struct {
	value   float64
	total   *float64
	message string
}

func newProgressQueue(deliver ProgressFunc) *progressQueue {
	q := &progressQueue{updates: make(chan progressUpdate, 32), done: make(chan struct{})}
	go func() {
		defer close(q.done)
		for u := range q.updates {
			deliver(u.value, u.total, u.message)
		}
	}()
	return q
}

func (q *progressQueue) send(value float64, total *float64, message string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	select {
	case q.updates <- progressUpdate{value, total, message}:
	default:
	}
}

// close stops accepting updates; the consumer finishes what is queued.
func (q *progressQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.closed {
		q.closed = true
		close(q.updates)
	}
}

// wait closes the queue and blocks until the consumer has seen every queued
// update. It is a no-op on a nil queue.
func (q *progressQueue) wait() {
	if q == nil {
		return
	}
	q.close()
	<-q.done
}

func (t *stdioTransport) Notify(ctx context.Context, method string, params any) error {
	raw, err := marshalParams(params)
	if err != nil {
		return err
	}
	return t.send(ctx, rpcRequest{JSONRPC: "2.0", Method: method, Params: raw})
}

// send writes one message but returns when ctx ends or the transport fails,
// so a child that stopped reading stdin cannot hold the caller past its
// timeout. The abandoned write stays blocked until the child reads again or
// Close closes stdin.
func (t *stdioTransport) send(ctx context.Context, value any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- t.write(value) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-t.closed:
		return fmt.Errorf("mcp %s: %w%s", t.server.Name, t.Err(), t.stderrSuffix())
	}
}

func (t *stdioTransport) Close() error {
	t.closeOnce.Do(func() { t.closeErr = t.shutdown() })
	return t.closeErr
}

func (t *stdioTransport) shutdown() error {
	_ = t.stdin.Close()
	done := make(chan error, 1)
	go func() { done <- t.cmd.Wait() }()
	select {
	case err := <-done:
		// The server may have exited while a wrapper's child lives on.
		killProcessGroup(t.cmd)
		return err
	case <-time.After(2 * time.Second):
		killProcessGroup(t.cmd)
		<-done
		return nil
	}
}

func (t *stdioTransport) drain(stderr io.Reader) {
	scanner := bufio.NewScanner(stderr)
	scanner.Buffer(make([]byte, 16<<10), 256<<10)
	for scanner.Scan() {
		t.stderr.add(scanner.Text())
	}
	if scanner.Err() != nil {
		// An oversized line stops the scanner; keep reading so the child never
		// blocks on a full stderr pipe.
		t.stderr.add("stderr line exceeded 256 KiB")
		_, _ = io.Copy(io.Discard, stderr)
	}
}

func (t *stdioTransport) fail(err error) {
	t.mu.Lock()
	if t.err != nil {
		t.mu.Unlock()
		return
	}
	t.err = err
	pending := t.pending
	t.pending = make(map[string]chan callOutcome)
	t.mu.Unlock()
	close(t.closed)
	for _, ch := range pending {
		ch <- callOutcome{err: err}
	}
}

// Pid is the child process id.
func (t *stdioTransport) Pid() int {
	if t.cmd == nil || t.cmd.Process == nil {
		return 0
	}
	return t.cmd.Process.Pid
}

func (t *stdioTransport) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

func (t *stdioTransport) stderrSuffix() string {
	tail := t.stderr.tail(3)
	if len(tail) == 0 {
		return ""
	}
	return " (stderr: " + strings.Join(tail, " | ") + ")"
}

// envList renders a sorted KEY=VALUE list for exec.Cmd.
func envList(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	out := make([]string, 0, len(env))
	for key, value := range env {
		out = append(out, key+"="+value)
	}
	return out
}

// lineBuffer is a bounded stderr tail.
type lineBuffer struct {
	mu    sync.Mutex
	lines []string
	limit int
}

func (b *lineBuffer) add(line string) {
	line = strings.TrimRight(line, "\r\n")
	if strings.TrimSpace(line) == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.lines) == b.limit {
		b.lines = b.lines[1:]
	}
	b.lines = append(b.lines, line)
}

func (b *lineBuffer) tail(n int) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	lines := b.lines
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return append([]string(nil), lines...)
}

func idPresent(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "" && trimmed != "null"
}
