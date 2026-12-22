package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/session"
)

// newRecordingApp builds an app whose one extension logs every session event
// it receives to the returned file.
func newRecordingApp(t *testing.T) (*app, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the recording extension is a shell script")
	}
	newFakeModel(t, pong)
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".omp", "agent", "extensions", "recorder")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "events.log")
	manifest := `{"name":"recorder","version":"1","protocolVersion":1,"command":"./run.sh","events":["session_start","session_shutdown"]}`
	script := "#!/bin/sh\nread -r line\n" +
		`echo '{"type":"ready","requestId":"host-handshake","version":1}'` + "\n" +
		`echo '{"type":"register_tools","requestId":"host-handshake","tools":[]}'` + "\n" +
		`while read -r line; do echo "$line" >> ` + logPath + "; done\n"
	if err := os.WriteFile(filepath.Join(dir, "extension.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	a, _, closeApp, code := newApp(context.Background(), appOptions{printMode: true, modelOverride: "acme/plain", noSession: true}, strings.NewReader(""), io.Discard, io.Discard)
	if code != 0 {
		t.Fatalf("newApp exit %d", code)
	}
	t.Cleanup(closeApp)
	return a, logPath
}

// recordedEvents returns the event names logged so far, waiting until want
// have arrived or a short deadline passes.
func recordedEvents(t *testing.T, a *app, logPath string, want int) []string {
	t.Helper()
	var names []string
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		a.events.Flush(time.Second)
		names = nil
		raw, _ := os.ReadFile(logPath)
		for _, line := range strings.Split(string(raw), "\n") {
			switch {
			case strings.Contains(line, `"session_start"`):
				names = append(names, "session_start")
			case strings.Contains(line, `"session_shutdown"`):
				names = append(names, "session_shutdown")
			}
		}
		if len(names) >= want || time.Now().After(deadline) {
			return names
		}
	}
}

func TestFailedResumeEmitsNoSessionShutdown(t *testing.T) {
	a, logPath := newRecordingApp(t)
	if _, _, err := a.resumeSession(""); err != nil {
		t.Fatal(err)
	}
	if got := recordedEvents(t, a, logPath, 1); strings.Join(got, ",") != "session_start" {
		t.Fatalf("after the first session: events = %v", got)
	}
	if _, _, err := a.resumeSession("no-such-session"); err == nil {
		t.Fatal("resuming an unknown session succeeded")
	}
	time.Sleep(200 * time.Millisecond)
	if got := recordedEvents(t, a, logPath, 2); strings.Join(got, ",") != "session_start" {
		t.Fatalf("after a failed resume: events = %v, want only the first session_start", got)
	}
	if _, _, err := a.resumeSession(""); err != nil {
		t.Fatal(err)
	}
	if got := recordedEvents(t, a, logPath, 3); strings.Join(got, ",") != "session_start,session_shutdown,session_start" {
		t.Fatalf("after a good resume: events = %v", got)
	}
}

func TestResumeClosesTheOutgoingSessionAndShutdownTheLast(t *testing.T) {
	a, _ := newRecordingApp(t)
	first, _, err := a.resumeSession("")
	if err != nil {
		t.Fatal(err)
	}
	if err := first.AppendMessage(agent.Message{Role: "user"}); err != nil {
		t.Fatalf("append to the active session: %v", err)
	}
	if _, _, err := a.resumeSession("no-such-session"); err == nil {
		t.Fatal("resuming an unknown session succeeded")
	}
	if err := first.AppendMessage(agent.Message{Role: "user"}); errors.Is(err, session.ErrClosed) {
		t.Fatal("a failed switch closed the active session")
	}
	second, _, err := a.resumeSession("")
	if err != nil {
		t.Fatal(err)
	}
	if err := first.AppendMessage(agent.Message{Role: "user"}); !errors.Is(err, session.ErrClosed) {
		t.Fatalf("outgoing session after a switch: append err = %v, want ErrClosed", err)
	}
	a.shutdown()
	if err := second.AppendMessage(agent.Message{Role: "user"}); !errors.Is(err, session.ErrClosed) {
		t.Fatalf("active session after shutdown: append err = %v, want ErrClosed", err)
	}
}

func TestNewAppRefusesWithoutAHomeDirectory(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	var stderr strings.Builder
	a, _, _, code := newApp(context.Background(), appOptions{printMode: true, noSession: true}, strings.NewReader(""), io.Discard, &stderr)
	if a != nil || code != 1 || !strings.Contains(stderr.String(), "home directory") {
		t.Fatalf("app=%v code=%d stderr=%q", a != nil, code, stderr.String())
	}
}
