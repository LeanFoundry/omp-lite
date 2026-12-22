//go:build !windows

package main

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// A signal while print mode waits for piped stdin ends the run with 130 and
// no error line.
func TestPrintSigtermWhileWaitingForStdinExitsWith130(t *testing.T) {
	newFakeModel(t, pong)
	old := stdinNoticeDelay
	stdinNoticeDelay = 10 * time.Millisecond
	t.Cleanup(func() { stdinNoticeDelay = old })
	inR, inW := io.Pipe()
	t.Cleanup(func() { inW.Close() })
	var errOut lockedBuffer
	exit := make(chan int, 1)
	go func() { exit <- run([]string{"-p", "hi", "-model", "acme/plain"}, inR, io.Discard, &errOut) }()
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(errOut.String(), "Reading prompt"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no stdin notice")
		}
	}
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-exit:
		if code != 130 || strings.Contains(errOut.String(), "read prompt") {
			t.Fatalf("exit %d, stderr %q, want 130 and no error line", code, errOut.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("print mode did not stop on SIGTERM")
	}
}

// SIGTERM is the stop signal of supervisors and rpc clients: it must end the
// run through the normal shutdown path, not kill the process.
func TestRPCSigtermEndsTheRunCleanly(t *testing.T) {
	newFakeModel(t, pong)
	r := startRPC(t)
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-r.exit:
		if code != 130 {
			t.Fatalf("exit %d, want 130 (stopped by signal), stderr %q", code, r.stderr.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("rpc server did not stop on SIGTERM")
	}
}

// Ctrl-C in line mode aborts the turn and nothing else: the session that then
// quits exits 0 and is retained. Ctrl-C at the prompt is a signal stop: 130,
// and no summary call.
func TestLineInterruptIsNotTheEndOfTheRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		quit  func(in io.Writer)
		code  int
		calls int32 // the aborted turn, the second turn, and the summary
	}{
		{"interrupt during the summary", func(in io.Writer) { io.WriteString(in, "/quit\n") }, 0, 3},
		{"quit", func(in io.Writer) { io.WriteString(in, "/quit\n") }, 0, 3},
		{"interrupt at the prompt", func(io.Writer) { syscall.Kill(syscall.Getpid(), syscall.SIGINT) }, 130, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			model := newFakeModel(t, func(call int, w http.ResponseWriter) {
				if call == 1 || call == 3 && tc.name == "interrupt during the summary" {
					<-release
					return
				}
				sse(w, answer("second answer")...)
			})
			t.Cleanup(sync.OnceFunc(func() { close(release) }))
			enableAutoRetain(t)
			inR, inW := io.Pipe()
			t.Cleanup(func() { inW.Close() })
			var out, errOut lockedBuffer
			exit := make(chan int, 1)
			go func() { exit <- run([]string{"--line", "-model", "acme/plain"}, inR, &out, &errOut) }()
			await := func(what string, ok func() bool) {
				t.Helper()
				for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("no %s: stdout %q, stderr %q", what, out.String(), errOut.String())
					}
				}
			}
			io.WriteString(inW, "first\n")
			await("first request", func() bool { return model.calls.Load() == 1 })
			if err := syscall.Kill(syscall.Getpid(), syscall.SIGINT); err != nil {
				t.Fatal(err)
			}
			await("abort", func() bool { return strings.Contains(out.String(), "[aborted]") })
			io.WriteString(inW, "second\n")
			await("second answer", func() bool {
				_, after, ok := strings.Cut(out.String(), "second answer")
				return ok && strings.Contains(after, "> ")
			})
			time.Sleep(50 * time.Millisecond) // the prompt is printed just before it listens
			tc.quit(inW)
			if tc.name == "interrupt during the summary" {
				await("summary request", func() bool { return model.calls.Load() == 3 })
				if err := syscall.Kill(syscall.Getpid(), syscall.SIGINT); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case code := <-exit:
				if code != tc.code || model.calls.Load() != tc.calls {
					t.Fatalf("exit %d after %d model calls, want %d after %d; stderr %q", code, model.calls.Load(), tc.code, tc.calls, errOut.String())
				}
			case <-time.After(10 * time.Second): // below the summary's own 15 s timeout
				t.Fatalf("line mode did not exit: %q", out.String())
			}
		})
	}
}
