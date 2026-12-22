package config

import (
	"context"
	"strings"
	"testing"
	"time"
)

// resolveWithin fails the test if resolveCommandSecret is still running after
// the limit; the hang is the defect.
func resolveWithin(t *testing.T, limit time.Duration, script string) (string, error) {
	t.Helper()
	type result struct {
		value string
		err   error
	}
	done := make(chan result, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	go func() {
		value, err := resolveCommandSecret(ctx, script)
		done <- result{value, err}
	}()
	select {
	case r := <-done:
		return r.value, r.err
	case <-time.After(limit):
		t.Fatalf("resolveCommandSecret(%q) still blocked after %s", script, limit)
		return "", nil
	}
}

func TestCommandSecretTimeoutBoundsPipelineChildren(t *testing.T) {
	_, err := resolveWithin(t, 5*time.Second, "sleep 30 | cat")
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v, want a timeout", err)
	}
}

func TestCommandSecretOversizeOutputIsASizeError(t *testing.T) {
	_, err := resolveWithin(t, 5*time.Second, "head -c 300000 /dev/zero | tr '\\0' a")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err = %v, want the size error", err)
	}
}

func TestCommandSecretReturnsTheOutput(t *testing.T) {
	got, err := resolveWithin(t, 5*time.Second, "echo secret-value")
	if err != nil || got != "secret-value" {
		t.Fatalf("got %q, %v", got, err)
	}
}
