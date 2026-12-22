//go:build !windows

package line

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/loop"
	"omp-lite/internal/provider"
	"omp-lite/internal/session"
	"omp-lite/internal/tools"
)

// blockingProvider blocks its first turn until the context is canceled and
// answers every later turn.
type blockingProvider struct {
	started chan struct{}
	calls   int
}

func (p *blockingProvider) Stream(ctx context.Context, req provider.Request) error {
	p.calls++
	if p.calls == 1 {
		close(p.started)
		<-ctx.Done()
		return ctx.Err()
	}
	return req.Stream(agent.StreamEvent{Type: "text", Delta: "second answer"})
}

func TestInterruptAbortsTurnNotSession(t *testing.T) {
	sess, err := session.Create(session.Options{Root: t.TempDir(), Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	model := config.ResolvedModel{Key: "acme/test", Provider: "acme", Model: "test"}
	prov := &blockingProvider{started: make(chan struct{})}
	turnLoop, err := loop.NewLoop(loop.Deps{
		Config:      &config.Config{},
		Model:       model,
		Session:     sess,
		Tools:       tools.NewRegistry(),
		Out:         func(agent.StreamEvent) {},
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) { return prov, nil },
	})
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	rt := &Runtime{Loop: turnLoop, Session: sess, ModelName: func() string { return model.Key }}

	pr, pw := io.Pipe()
	var out bytes.Buffer
	done := make(chan error, 1)
	// main hands Run the process-wide SIGINT context.
	root, stopRoot := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stopRoot()
	go func() { done <- Run(root, rt, pr, &out) }()

	io.WriteString(pw, "first\n")
	select {
	case <-prov.started:
	case <-time.After(10 * time.Second):
		t.Fatal("turn never started")
	}
	self, _ := os.FindProcess(os.Getpid())
	if err := self.Signal(os.Interrupt); err != nil {
		t.Fatalf("signal: %v", err)
	}
	// The session must still read the next prompt after the abort.
	deadline := time.After(10 * time.Second)
	for !strings.Contains(out.String(), "[aborted]") {
		select {
		case err := <-done:
			t.Fatalf("Run exited after the interrupt: %v; output %q", err, out.String())
		case <-deadline:
			t.Fatalf("no [aborted] marker: %q", out.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	io.WriteString(pw, "second\n/quit\n")
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not finish")
	}
	if !strings.Contains(out.String(), "second answer") {
		t.Fatalf("second turn did not run: %q", out.String())
	}
}

func TestSigtermAbortsTurnAndEndsSession(t *testing.T) {
	sess, err := session.Create(session.Options{Root: t.TempDir(), Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	model := config.ResolvedModel{Key: "acme/test", Provider: "acme", Model: "test"}
	prov := &blockingProvider{started: make(chan struct{})}
	turnLoop, err := loop.NewLoop(loop.Deps{
		Config:      &config.Config{},
		Model:       model,
		Session:     sess,
		Tools:       tools.NewRegistry(),
		Out:         func(agent.StreamEvent) {},
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) { return prov, nil },
	})
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	rt := &Runtime{Loop: turnLoop, Session: sess, ModelName: func() string { return model.Key }}

	pr, pw := io.Pipe()
	defer pw.Close()
	var out bytes.Buffer
	done := make(chan error, 1)
	// main hands Run a context that already traps SIGINT and SIGTERM.
	root, stopRoot := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopRoot()
	go func() { done <- Run(root, rt, pr, &out) }()

	io.WriteString(pw, "first\n")
	select {
	case <-prov.started:
	case <-time.After(10 * time.Second):
		t.Fatal("turn never started")
	}
	// A line already queued on stdin must not run after SIGTERM.
	io.WriteString(pw, "queued\n")
	self, _ := os.FindProcess(os.Getpid())
	if err := self.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run ignored SIGTERM")
	}
	if n := strings.Count(out.String(), "[aborted]"); n != 1 {
		t.Fatalf("%d turns ran, want 1: the queued prompt ran after SIGTERM: %q", n, out.String())
	}
}

func TestInterruptAbortsSlashCommandNotSession(t *testing.T) {
	sess, err := session.Create(session.Options{Root: t.TempDir(), Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	turnLoop, err := loop.NewLoop(loop.Deps{
		Config:      &config.Config{},
		Model:       config.ResolvedModel{Key: "acme/test", Provider: "acme", Model: "test"},
		Session:     sess,
		Tools:       tools.NewRegistry(),
		Out:         func(agent.StreamEvent) {},
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) { return &blockingProvider{}, nil },
	})
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	started := make(chan struct{})
	rt := &Runtime{Loop: turnLoop, Session: sess, ModelName: func() string { return "acme/test" },
		Compact: func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}}

	pr, pw := io.Pipe()
	defer pw.Close()
	var out bytes.Buffer
	done := make(chan error, 1)
	root, stopRoot := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stopRoot()
	go func() { done <- Run(root, rt, pr, &out) }()

	io.WriteString(pw, "/compact\n")
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("compaction never started")
	}
	self, _ := os.FindProcess(os.Getpid())
	if err := self.Signal(os.Interrupt); err != nil {
		t.Fatalf("signal: %v", err)
	}
	io.WriteString(pw, "/quit\n")
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("Ctrl-C did not abort /compact: %q", out.String())
	}
}
