package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"testing"
	"time"
)

func newTestHost() *host {
	return &host{out: bufio.NewWriter(io.Discard), inflight: map[string]*callState{}, pending: map[string]chan frame{}}
}

func TestRequestReturnsOnCancelAndFreesPending(t *testing.T) {
	h := newTestHost()
	cancel := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := h.request("session_metadata", frame{}, "", cancel)
		done <- err
	}()
	close(cancel)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled request returned no error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("request still blocked after cancel")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.pending) != 0 {
		t.Fatalf("pending entries left: %d", len(h.pending))
	}
}

func TestRequestTimesOutAndFreesPending(t *testing.T) {
	old := hostRequestTimeout
	hostRequestTimeout = 20 * time.Millisecond
	defer func() { hostRequestTimeout = old }()
	h := newTestHost()
	done := make(chan error, 1)
	go func() {
		_, err := h.request("session_metadata", frame{}, "", nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("timed-out request returned no error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("request still blocked after timeout")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.pending) != 0 {
		t.Fatalf("pending entries left: %d", len(h.pending))
	}
}

func TestRequestCarriesTheCallID(t *testing.T) {
	old := hostRequestTimeout
	hostRequestTimeout = 20 * time.Millisecond
	defer func() { hostRequestTimeout = old }()
	var buf bytes.Buffer
	h := &host{out: bufio.NewWriter(&buf), inflight: map[string]*callState{}, pending: map[string]chan frame{}}
	_, _ = h.request("session_metadata", frame{}, "call-7", nil)
	_, _ = h.request("session_metadata", frame{}, "", nil)
	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("%d frames written, want 2", len(lines))
	}
	var withCall, without map[string]any
	if json.Unmarshal(lines[0], &withCall) != nil || json.Unmarshal(lines[1], &without) != nil {
		t.Fatalf("bad frames %q", buf.String())
	}
	if withCall["callId"] != "call-7" {
		t.Fatalf("host_request = %v, want callId call-7", withCall)
	}
	if _, ok := without["callId"]; ok {
		t.Fatalf("host_request = %v, want no callId", without)
	}
}
