//go:build !windows

package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"syscall"
	"testing"
	"time"
)

func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !processGone(pid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !processGone(pid) {
		t.Fatalf("child %d is still alive", pid)
	}
}

// A server that ended is started and initialized again by the next call. The
// call that saw it end is not replayed.
func TestStdioServerIsRestartedByTheNextCall(t *testing.T) {
	client, err := Connect(context.Background(), stdioServer(t, "-mode", "stdio"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	first := client.PID()
	if _, err := client.Call(context.Background(), "crash", json.RawMessage(`{}`), nil); err == nil {
		t.Fatal("the call that crashed the server succeeded")
	}
	if client.PID() != first {
		t.Fatal("the crashing call restarted the server; it must not be replayed")
	}
	result, err := client.Call(context.Background(), "echo", json.RawMessage(`{"text":"again"}`), nil)
	if err != nil || result.Content != "again" {
		t.Fatalf("call after the crash = %+v, %v", result, err)
	}
	second := client.PID()
	if second == first {
		t.Fatal("no new process was started")
	}

	// A server that exits while idle is replaced too.
	idle := client.tr.(*stdioTransport)
	if err := syscall.Kill(second, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-idle.closed
	result, err = client.Call(context.Background(), "echo", json.RawMessage(`{"text":"idle"}`), nil)
	if err != nil || result.Content != "idle" {
		t.Fatalf("call after an idle exit = %+v, %v", result, err)
	}
	third := client.PID()
	if err := client.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
	waitGone(t, third)
	if _, err := client.Call(context.Background(), "echo", json.RawMessage(`{}`), nil); err == nil || client.PID() != third {
		t.Fatalf("a closed client must not start the server again: err = %v", err)
	}
}

// A server that keeps dying is not started for ever.
func TestStdioRestartsAreBounded(t *testing.T) {
	client, err := Connect(context.Background(), stdioServer(t, "-mode", "stdio"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	pids := map[int]bool{}
	var last error
	for range maxRestarts + 3 {
		_, last = client.Call(context.Background(), "crash", json.RawMessage(`{}`), nil)
		pids[client.PID()] = true
	}
	if len(pids) != maxRestarts+1 {
		t.Fatalf("%d processes ran, want the first one and %d restarts", len(pids), maxRestarts)
	}
	if last == nil || !strings.Contains(last.Error(), "not starting it again") {
		t.Fatalf("error past the limit = %v", last)
	}
}
