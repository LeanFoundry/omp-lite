package main

import (
	"testing"

	"omp-lite/internal/config"
	"omp-lite/internal/session"
)

// A session whose loop cannot be built is closed and, when new, removed, so a
// failed session/new leaves no fd and no empty session behind.
func TestSessionAtLeavesNothingWhenTheLoopCannotBeBuilt(t *testing.T) {
	root := t.TempDir()
	a := &app{cfg: &config.Config{}, sessionRoot: root}
	sess, l, err := a.sessionAt(t.TempDir(), "")
	if err == nil {
		t.Fatal("sessionAt with no usable model succeeded")
	}
	if sess != nil || l != nil {
		t.Fatalf("sessionAt returned %v, %v with its error", sess, l)
	}
	if names, err := session.List(root); err != nil || len(names) != 0 {
		t.Fatalf("sessions left behind = %v (err %v)", names, err)
	}
}
