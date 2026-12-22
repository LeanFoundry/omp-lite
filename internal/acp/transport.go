// Package acp serves omp's --mode acp: the Agent Client Protocol (JSON-RPC 2.0,
// one object per line on stdio) over omp-lite sessions, as
// packages/coding-agent/src/modes/acp and packages/utils/src/acp do.
package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"omp-lite/internal/rpc"
)

// ErrClosed is what a call returns once the connection has ended
// (connection.ts: "Connection closed").
var ErrClosed = errors.New("Connection closed")

// RequestError is a JSON-RPC error payload (transport.ts RequestError). A
// handler that returns one answers with it; any other error answers -32603.
type RequestError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *RequestError) Error() string { return e.Message }

// MethodNotFound is -32601 (transport.ts:56).
func MethodNotFound(method string) *RequestError {
	return &RequestError{Code: -32601, Message: `"Method not found": ` + method, Data: map[string]any{"method": method}}
}

// InvalidParams is -32602 (transport.ts:60).
func InvalidParams(detail string) *RequestError {
	return &RequestError{Code: -32602, Message: "Invalid params: " + detail}
}

// ResourceNotFound is -32002 (transport.ts:72).
func ResourceNotFound(uri string) *RequestError {
	return &RequestError{Code: -32002, Message: "Resource not found: " + uri, Data: map[string]any{"uri": uri}}
}

// internalError is -32603 (transport.ts:64).
func internalError(details string) *RequestError {
	return &RequestError{Code: -32603, Message: "Internal error", Data: map[string]any{"details": details}}
}

// Handler serves one inbound request or notification. The result of a request
// is its response; a notification's result and error are dropped. ctx ends
// when the peer disconnects.
type Handler func(ctx context.Context, method string, params json.RawMessage, notification bool) (any, error)

// drainTimeout bounds how long Serve waits for running handlers after the peer
// disconnects (transport.ts INBOUND_DRAIN_TIMEOUT_MS).
var drainTimeout = 30 * time.Second

// cancelWriteWait bounds how long Call waits for its $/cancel_request to be written.
const cancelWriteWait = time.Second

// writeWait is how long a frame waits behind another that is still being
// written (a peer that has stopped reading) before the connection fails.
var writeWait = 10 * time.Second

// Conn is one JSON-RPC connection: it answers the peer's requests and makes
// requests of its own.
type Conn struct {
	r io.Reader

	wlock     chan struct{} // holds one token while a frame is being written
	w         io.Writer
	writeWait time.Duration // how long a frame waits for the writer before the connection fails
	werr      error         // the first write failure; every later write returns it (guarded by mu)
	wfailed   chan struct{} // closed with the first write failure

	drain time.Duration // how long Serve waits for handlers once the peer is gone

	mu      sync.Mutex
	closed  bool
	nextID  int
	pending map[int]chan reply

	// Admit, when set, sees every inbound request and notification on the reader
	// goroutine, in arrival order, before its handler starts in its own goroutine.
	// The context it returns goes to the handler. It must not block.
	Admit func(ctx context.Context, method string, params json.RawMessage) context.Context
	// Scrub, when set, hides secrets in the texts of the errors the connection sends.
	Scrub func(string) string
}

type reply struct {
	result json.RawMessage
	err    error
}

// NewConn returns a connection that reads frames from r and writes them to w.
func NewConn(r io.Reader, w io.Writer) *Conn {
	return &Conn{r: r, w: w, wlock: make(chan struct{}, 1), wfailed: make(chan struct{}), writeWait: writeWait, pending: map[int]chan reply{}, drain: drainTimeout}
}

type inFrame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  *string         `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   *RequestError   `json:"error"`
}

// Serve reads frames until the peer disconnects. Each inbound request runs in
// its own goroutine, so a long prompt never blocks a cancel or a response;
// responses to Call are matched here, on the reader. When the peer disconnects,
// or parent ends, every pending and later Call fails with ErrClosed, the
// handlers' context ends, and Serve waits (bounded) for them to return; it
// returns nil at EOF and parent's error when parent ended first. A failed write
// ends Serve the same way, with the write error. A frame that is
// not JSON-RPC is answered with an error and reading goes on.
func (c *Conn) Serve(parent context.Context, h Handler) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	var running sync.WaitGroup
	read := make(chan error, 1)
	go func() {
		read <- rpc.ReadCommands(c.r, func(raw json.RawMessage) {
			c.dispatch(ctx, &running, h, raw)
		}, func(detail string) {
			c.respond(json.RawMessage("null"), nil, &RequestError{Code: -32700, Message: "Parse error", Data: detail})
		})
	}()
	var err error
	select {
	case err = <-read:
	case <-parent.Done(): // the reader stays blocked on its input; the process is ending
		err = parent.Err()
	case <-c.wfailed: // the peer cannot be answered any more
		err = c.writeErr()
	}
	c.close()
	cancel()
	drained := make(chan struct{})
	go func() { running.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(c.drain):
	}
	return err
}

func (c *Conn) dispatch(ctx context.Context, running *sync.WaitGroup, h Handler, raw json.RawMessage) {
	var f inFrame
	if err := json.Unmarshal(raw, &f); err != nil || f.JSONRPC != "2.0" {
		var probe struct{ ID, Method, Result, Error json.RawMessage }
		json.Unmarshal(raw, &probe)
		if probe.Method == nil && probe.ID != nil && (probe.Result != nil || probe.Error != nil) {
			// a malformed response is never answered; the Call it belongs to fails
			c.settle(inFrame{ID: probe.ID, Error: &RequestError{Code: -32600, Message: "Invalid JSON-RPC message"}})
			return
		}
		id := f.ID
		if id == nil {
			id = json.RawMessage("null")
		}
		c.respond(id, nil, &RequestError{Code: -32600, Message: "Invalid JSON-RPC message"})
		return
	}
	switch {
	case f.Method != nil:
		method, id, params := *f.Method, f.ID, f.Params
		c.mu.Lock()
		if c.closed { // Serve is draining: nothing new may start
			c.mu.Unlock()
			return
		}
		running.Add(1)
		c.mu.Unlock()
		if c.Admit != nil {
			ctx = c.Admit(ctx, method, params)
		}
		go func() {
			defer running.Done()
			result, err := safely(ctx, h, method, params, id == nil)
			if id == nil {
				return
			}
			c.respond(id, result, err)
		}()
	case f.ID != nil:
		c.settle(f)
	default:
		c.respond(json.RawMessage("null"), nil, &RequestError{Code: -32600, Message: "Invalid JSON-RPC message"})
	}
}

// safely runs h, turning a panic into an error, so a handler that fails
// answers its request instead of ending the process.
func safely(ctx context.Context, h Handler, method string, params json.RawMessage, notification bool) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			result, err = nil, fmt.Errorf("panic: %v", r)
		}
	}()
	return h(ctx, method, params, notification)
}

// settle hands a response to its Call. It never blocks: the reply channel holds
// one value and the call is taken out of the table before it is settled. A late,
// repeated or unknown id finds nothing and is ignored.
func (c *Conn) settle(f inFrame) {
	id, err := strconv.Atoi(string(f.ID))
	if err != nil {
		return
	}
	ch := c.take(id)
	if ch == nil {
		return
	}
	if f.Error != nil {
		ch <- reply{err: f.Error}
		return
	}
	ch <- reply{result: f.Result}
}

func (c *Conn) take(id int) chan reply {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := c.pending[id]
	delete(c.pending, id)
	return ch
}

func (c *Conn) close() {
	c.mu.Lock()
	c.closed = true
	pending := c.pending
	c.pending = map[int]chan reply{}
	c.mu.Unlock()
	for _, ch := range pending {
		ch <- reply{err: ErrClosed}
	}
}

func (c *Conn) respond(id json.RawMessage, result any, err error) {
	frame := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result,omitempty"`
		Error   *RequestError   `json:"error,omitempty"`
	}{JSONRPC: "2.0", ID: id}
	switch e := err.(type) {
	case nil:
		frame.Result = result
		if result == nil {
			frame.Result = struct{}{}
		}
	case *RequestError:
		frame.Error = c.scrubbed(e)
	default:
		frame.Error = c.scrubbed(internalError(err.Error()))
	}
	c.write(frame)
}

// scrubbed is e with its message and its details text scrubbed.
func (c *Conn) scrubbed(e *RequestError) *RequestError {
	if c.Scrub == nil {
		return e
	}
	out := *e
	out.Message = c.Scrub(e.Message)
	switch data := e.Data.(type) {
	case string:
		out.Data = c.Scrub(data)
	case map[string]any:
		if details, ok := data["details"].(string); ok {
			copied := make(map[string]any, len(data))
			for k, v := range data {
				copied[k] = v
			}
			copied["details"] = c.Scrub(details)
			out.Data = copied
		}
	}
	return &out
}

// marshal encodes v as one line, newline included, without escaping <, > or &.
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (c *Conn) write(frame any) error {
	line, err := marshal(frame)
	if err != nil {
		return err
	}
	c.mu.Lock()
	err = c.werr
	c.mu.Unlock()
	if err != nil {
		return err
	}
	select {
	case c.wlock <- struct{}{}:
	case <-time.After(c.writeWait):
		return c.failWrite(errors.New("write stalled: the peer is not reading"))
	}
	_, err = c.w.Write(line)
	<-c.wlock
	if err != nil {
		return c.failWrite(err)
	}
	return nil
}

// failWrite records the first write failure and ends the connection's calls,
// so nothing else waits on a peer that cannot be written to.
func (c *Conn) failWrite(err error) error {
	c.mu.Lock()
	if c.werr == nil {
		c.werr = err
		close(c.wfailed)
	}
	err = c.werr
	c.mu.Unlock()
	c.close()
	return err
}

// writeErr is the first write failure, or nil.
func (c *Conn) writeErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.werr
}

// Notify sends a notification.
func (c *Conn) Notify(method string, params any) error {
	return c.write(struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{"2.0", method, params})
}

// Call sends a request and returns the peer's result. A peer error comes back as
// *RequestError. When ctx ends first, the peer is told with $/cancel_request
// (after the request, as both go out from here) and a late answer is ignored.
func (c *Conn) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ch := make(chan reply, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	id := c.nextID
	c.nextID++
	c.pending[id] = ch
	c.mu.Unlock()

	err := c.write(struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{"2.0", id, method, params})
	if err != nil {
		c.take(id)
		return nil, fmt.Errorf("send %s: %w", method, err)
	}
	select {
	case r := <-ch:
		return r.result, r.err
	case <-ctx.Done():
		if c.take(id) == nil { // answered at the same moment
			r := <-ch
			return r.result, r.err
		}
		// A client that stopped reading must not hold up the caller for long: the
		// write runs off this goroutine and is awaited for cancelWriteWait only, so
		// the notice normally goes out before the caller's own answer.
		sent := make(chan struct{})
		go func() {
			c.Notify("$/cancel_request", map[string]any{"requestId": id})
			close(sent)
		}()
		select {
		case <-sent:
		case <-time.After(cancelWriteWait):
		}
		return nil, ctx.Err()
	}
}
