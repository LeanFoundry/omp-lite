//go:build unix

package extension

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// processGone reports whether pid no longer runs; a zombie waiting for its
// reaper counts as gone.
func processGone(pid int) bool {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	stat := string(raw)
	return strings.HasPrefix(stat[strings.LastIndex(stat, ")")+2:], "Z")
}

// grandchildPid waits for the pid the fixture in dir recorded.
func grandchildPid(t *testing.T, dir string) int {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		raw, err := os.ReadFile(filepath.Join(dir, "grandchild.pid"))
		if err == nil {
			if pid, _ := strconv.Atoi(string(raw)); pid != 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the fixture never recorded its grandchild")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !processGone(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d outlived its extension", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestKillTakesDownGrandchildren(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "deafgrandchild", "deafgrandchild", "deafgrandchild-ext", nil)
	inst := loadOne(t, dir, &Host{})
	if err := inst.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	pid := grandchildPid(t, dir)
	inst.proc.kill()
	waitGone(t, pid)
}

// A crash fails the call in flight although a child of the extension still
// holds its stdout, and takes that child down.
func TestCrashFailsTheCallThoughAChildHoldsStdout(t *testing.T) {
	const name = "holdstdout-grandchild-crash"
	dir := install(t, t.TempDir(), name, name, name+"-ext", nil)
	inst := loadOne(t, dir, &Host{})
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	content, _, err := inst.Call(ctx, "echo", json.RawMessage(`{"text":"x"}`), nil)
	if err == nil || !strings.Contains(err.Error(), "extension exited") {
		t.Fatalf("call = %q err=%v, want the extension's exit", content, err)
	}
	if inst.State() != "failed" {
		t.Fatalf("state = %s", inst.State())
	}
	waitGone(t, grandchildPid(t, dir))
}

// A clean close takes down what the extension left running.
func TestCloseTakesDownGrandchildren(t *testing.T) {
	dir := install(t, t.TempDir(), "grandchild", "grandchild", "grandchild-ext", nil)
	inst := loadOne(t, dir, &Host{})
	if err := inst.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	pid := grandchildPid(t, dir)
	if err := inst.Close(); err != nil {
		t.Fatal(err)
	}
	waitGone(t, pid)
}
