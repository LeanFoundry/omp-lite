//go:build !windows

package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Servers that ignore stdin EOF each cost a 2 s grace; Manager.Close pays it
// once, not once per server.
func TestManagerCloseWaitsOnceForServersThatIgnoreEOF(t *testing.T) {
	manager := &Manager{}
	for range 3 {
		tr, err := startStdio(Server{Name: "stubborn", Type: "stdio", Command: "sleep", Args: []string{"300"}})
		if err != nil {
			t.Fatal(err)
		}
		manager.Clients = append(manager.Clients, &Client{tr: tr})
	}
	start := time.Now()
	_ = manager.Close()
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("Close of 3 stubborn servers took %v, want about one 2 s grace", elapsed)
	}
}

func TestStdioCloseKillsWrapperGrandchild(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	tr, err := startStdio(Server{Name: "wrapper", Type: "stdio", Command: "sh",
		Args: []string{"-c", "sleep 300 & echo $! > " + pidFile + "; wait"}})
	if err != nil {
		t.Fatal(err)
	}
	var grandchild int
	deadline := time.Now().Add(5 * time.Second)
	for grandchild == 0 && time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil {
			fmt.Sscanf(string(data), "%d", &grandchild)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if grandchild == 0 {
		t.Fatal("wrapper never started its child")
	}
	defer syscall.Kill(grandchild, syscall.SIGKILL)
	_ = tr.Close()
	deadline = time.Now().Add(2 * time.Second)
	for !processGone(grandchild) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !processGone(grandchild) {
		t.Fatalf("grandchild %d is still alive after Close", grandchild)
	}
}
