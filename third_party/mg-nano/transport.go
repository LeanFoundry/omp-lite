package mgnano

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"sync"
	"time"
)

// keyTransport runs every request through the gateway's handler in process,
// with the gateway's master key in place of the caller's credentials. The
// handler runs in its own goroutine and writes into a pipe the response body
// reads from.
type keyTransport struct {
	handler http.Handler
	master  string
	log     *slog.Logger

	mu      sync.Mutex
	closed  bool
	running sync.WaitGroup
}

func (t *keyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, net.ErrClosed
	}
	t.running.Add(1)
	t.mu.Unlock()

	ctx, cancel := context.WithCancel(r.Context())
	req := r.Clone(ctx)
	req.URL.Scheme, req.URL.Host, req.Host = "http", "embedded", "embedded"
	req.RemoteAddr = "127.0.0.1:0"
	req.RequestURI = req.URL.RequestURI()
	if req.Body == nil {
		req.Body = http.NoBody
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "Go-http-client/1.1")
	}
	setMaster(req.Header, t.master)

	pr, pw := io.Pipe()
	context.AfterFunc(ctx, func() { pw.CloseWithError(ctx.Err()) })
	w := &memWriter{pw: pw, header: http.Header{}, ready: make(chan struct{})}
	go func() {
		defer t.running.Done()
		defer req.Body.Close()
		defer cancel() // as net/http does once the handler has returned
		defer func() {
			if p := recover(); p != nil {
				if p != http.ErrAbortHandler {
					t.log.Error("embedded: handler panic", "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
				}
				w.fail(io.ErrUnexpectedEOF)
				return
			}
			w.finish()
		}()
		t.handler.ServeHTTP(w, req)
	}()

	select {
	case <-w.ready:
	case <-r.Context().Done():
		cancel()
		return nil, r.Context().Err()
	}
	if w.err != nil {
		cancel()
		return nil, w.err
	}
	length := int64(-1)
	if n, err := strconv.ParseInt(w.snap.Get("Content-Length"), 10, 64); err == nil && n >= 0 {
		length = n
	}
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", w.status, http.StatusText(w.status)),
		StatusCode:    w.status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        w.snap,
		ContentLength: length,
		Request:       r,
		Body:          &pipeBody{pr: pr, cancel: cancel},
	}, nil
}

// close refuses new requests and waits for the running ones or ctx.
func (t *keyTransport) close(ctx context.Context) error {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	done := make(chan struct{})
	go func() { t.running.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pipeBody is a response body: closing it stops the handler.
type pipeBody struct {
	pr     *io.PipeReader
	cancel context.CancelFunc
	once   sync.Once
}

func (b *pipeBody) Read(p []byte) (int, error) { return b.pr.Read(p) }

func (b *pipeBody) Close() error {
	b.once.Do(func() { _ = b.pr.Close(); b.cancel() })
	return nil
}

// memWriter is the handler's ResponseWriter. Only the handler goroutine
// calls its methods (the write deadline timer aside); RoundTrip reads status,
// snap and err after ready closes.
type memWriter struct {
	pw     *io.PipeWriter
	header http.Header
	snap   http.Header // header as of WriteHeader
	status int
	err    error // the request failed before any header
	ready  chan struct{}
	// signalled is set with ready closed: the caller owns snap from then on.
	signalled bool

	mu       sync.Mutex // guards the write deadline state
	timer    *time.Timer
	expired  bool // the deadline passed
	writing  bool // a Write is in progress
	timedOut bool // the deadline closed the pipe
}

func (w *memWriter) Header() http.Header { return w.header }

func (w *memWriter) WriteHeader(code int) {
	if w.status != 0 || (code >= 100 && code < 200) {
		return
	}
	w.status, w.snap = code, w.header.Clone()
}

func (w *memWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	if !w.signalled && w.snap.Get("Content-Type") == "" {
		w.snap.Set("Content-Type", http.DetectContentType(p))
	}
	w.signal()
	w.mu.Lock()
	if w.expired {
		w.timedOut = true
	}
	w.writing = !w.timedOut
	timedOut := w.timedOut
	w.mu.Unlock()
	if timedOut {
		_ = w.pw.CloseWithError(os.ErrDeadlineExceeded)
		return 0, os.ErrDeadlineExceeded
	}
	n, err := w.pw.Write(p)
	w.mu.Lock()
	w.writing = false
	if w.timedOut && err != nil {
		err = os.ErrDeadlineExceeded
	}
	w.mu.Unlock()
	return n, err
}

// SetWriteDeadline sets the time a Write may block on a reader that does not
// read; http.ResponseController reaches it. A deadline that passes with no
// Write in progress fails the next Write, unless the deadline is set again
// first. The zero time clears it.
func (w *memWriter) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.expired = false
	if t.IsZero() {
		return nil
	}
	if d := time.Until(t); d > 0 {
		w.timer = time.AfterFunc(d, w.deadline)
	} else {
		w.expired = true
	}
	return nil
}

// deadline runs when the write deadline passes.
func (w *memWriter) deadline() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.expired = true
	if w.writing {
		w.timedOut = true
		_ = w.pw.CloseWithError(os.ErrDeadlineExceeded)
	}
}

func (w *memWriter) Flush() {
	w.WriteHeader(http.StatusOK)
	w.signal()
}

func (w *memWriter) signal() {
	if !w.signalled {
		w.signalled = true
		close(w.ready)
	}
}

// fail ends the response with err: the request fails if no header went out,
// else the body read does.
func (w *memWriter) fail(err error) {
	if w.status == 0 {
		w.err = err
	}
	w.signal()
	_ = w.pw.CloseWithError(err)
}

func (w *memWriter) finish() {
	w.WriteHeader(http.StatusOK)
	w.signal()
	_ = w.pw.Close()
}

// setMaster replaces the client credentials in h by the master key.
func setMaster(h http.Header, master string) {
	h.Del("x-api-key")
	h.Del("api-key")
	h.Set("Authorization", "Bearer "+master)
}
