package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omp-lite/internal/memory"
)

// enableAutoRetain turns memory.autoRetain on in the test HOME's config.yml;
// it is off by default.
func enableAutoRetain(t *testing.T) {
	t.Helper()
	home, _ := os.UserHomeDir()
	path := filepath.Join(home, ".omp", "agent", "config.yml")
	if err := os.WriteFile(path, []byte("memory:\n  autoRetain: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Exit retains only turns this process added: quitting a session that got
// no new user turn makes no model call, so the exit does not wait on one.
func TestAutoRetainSkipsSessionWithoutNewTurns(t *testing.T) {
	model := newFakeModel(t, func(_ int, w http.ResponseWriter) { sse(w, answer("fact")...) })
	enableAutoRetain(t)
	a, _, closeApp, code := newApp(context.Background(), appOptions{lineMode: true, modelOverride: "acme/plain"}, strings.NewReader(""), io.Discard, io.Discard)
	if code != 0 {
		t.Fatalf("newApp exit %d", code)
	}
	t.Cleanup(closeApp)
	if !a.cfg.Memory.AutoRetain || a.memory == nil {
		t.Fatal("auto-retain is off")
	}
	if _, _, err := a.resumeSession(""); err != nil {
		t.Fatal(err)
	}
	a.autoRetain()
	if n := model.calls.Load(); n != 0 {
		t.Fatalf("empty session: %d model calls at exit, want 0", n)
	}

	a.retained = false
	if err := a.loop.Turn(context.Background(), "remember this"); err != nil {
		t.Fatal(err)
	}
	a.autoRetain()
	if n := model.calls.Load(); n != 2 {
		t.Fatalf("after one turn: %d model calls, want 2 (turn and summary)", n)
	}
}

// A run stopped by a signal exits without the summary call, so a second
// Ctrl+C is not swallowed by a 15 s wait.
func TestAutoRetainSkippedAfterSignal(t *testing.T) {
	model := newFakeModel(t, func(_ int, w http.ResponseWriter) { sse(w, answer("fact")...) })
	enableAutoRetain(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, _, closeApp, code := newApp(ctx, appOptions{lineMode: true, modelOverride: "acme/plain"}, strings.NewReader(""), io.Discard, io.Discard)
	if code != 0 {
		t.Fatalf("newApp exit %d", code)
	}
	t.Cleanup(closeApp)
	if _, _, err := a.resumeSession(""); err != nil {
		t.Fatal(err)
	}
	if err := a.loop.Turn(context.Background(), "remember this"); err != nil {
		t.Fatal(err)
	}
	cancel()
	a.autoRetain()
	if n := model.calls.Load(); n != 1 {
		t.Fatalf("%d model calls, want 1 (the turn, no summary after the signal)", n)
	}
}

// A --resume run that adds no user turn makes no summary call at exit.
func TestResumeWithoutNewTurnsSkipsAutoRetain(t *testing.T) {
	f := newFakeModel(t, pong)
	enableAutoRetain(t)
	root := t.TempDir()
	if code, out, errOut := runPrintCmd("", "-p", "ping", "-model", "acme/plain", "--session-dir", root); code != 0 {
		t.Fatalf("seed run: exit = %d, stdout = %q, stderr = %q", code, out, errOut)
	}
	slugs, _ := filepath.Glob(filepath.Join(root, "*", "*"))
	if len(slugs) != 1 {
		t.Fatalf("seed run left sessions %v, want one", slugs)
	}
	before := f.calls.Load()
	if code, out, errOut := runPrintCmd("", "--line", "-model", "acme/plain", "--session-dir", root, "--resume", filepath.Base(slugs[0])); code != 0 {
		t.Fatalf("resume run: exit = %d, stdout = %q, stderr = %q", code, out, errOut)
	}
	if n := f.calls.Load() - before; n != 0 {
		t.Fatalf("resume without a new turn made %d model calls at exit, want 0", n)
	}
}

// A summary that is NONE, or too short to hold a fact, is the model saying
// nothing is durable; auto-retain stores no row for it.
func TestAutoRetainDropsEmptySummaries(t *testing.T) {
	for _, reply := range []string{"NONE", " none. ", "Empty — nothing to save."} {
		newFakeModel(t, func(_ int, w http.ResponseWriter) { sse(w, answer(reply)...) })
		enableAutoRetain(t)
		a, _, closeApp, code := newApp(context.Background(), appOptions{lineMode: true, modelOverride: "acme/plain"}, strings.NewReader(""), io.Discard, io.Discard)
		if code != 0 {
			t.Fatalf("newApp exit %d", code)
		}
		if _, _, err := a.resumeSession(""); err != nil {
			t.Fatal(err)
		}
		if err := a.loop.Turn(context.Background(), "hi"); err != nil {
			t.Fatal(err)
		}
		a.autoRetain()
		hits, err := a.memory.Recent(context.Background(), memory.Query{Scope: memory.ScopeProject, Project: a.sess.Header().Cwd})
		closeApp()
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 0 {
			t.Fatalf("summary %q stored %d facts, want 0", reply, len(hits))
		}
	}
}
