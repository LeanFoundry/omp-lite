package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// gatedRecorder blocks every write until release is closed, then records them.
type gatedRecorder struct {
	release chan struct{}
	writes  chan string
}

func (w *gatedRecorder) Write(p []byte) (int, error) {
	<-w.release
	w.writes <- string(p)
	return len(p), nil
}
func (w *gatedRecorder) Close() error { return nil }

// A call whose request write was still pending when its context ended must
// still be followed by notifications/cancelled once the server reads again.
func TestStdioCallCancelsARequestThatWasStillBeingWritten(t *testing.T) {
	gate := &gatedRecorder{release: make(chan struct{}), writes: make(chan string, 4)}
	tr := &stdioTransport{
		server:   Server{Name: "stalled"},
		stdin:    gate,
		pending:  map[string]chan callOutcome{},
		progress: map[string]ProgressFunc{},
		closed:   make(chan struct{}),
		stderr:   &lineBuffer{limit: 10},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := tr.Call(ctx, "tools/call", map[string]any{}, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Call = %v, want the context error", err)
	}
	close(gate.release)
	var got []string
	for len(got) < 2 {
		select {
		case w := <-gate.writes:
			got = append(got, w)
		case <-time.After(2 * time.Second):
			t.Fatalf("writes = %q, want the request then notifications/cancelled", got)
		}
	}
	if !strings.Contains(got[0], `"tools/call"`) || !strings.Contains(got[1], "notifications/cancelled") {
		t.Fatalf("writes = %q, want the request then notifications/cancelled", got)
	}
}
