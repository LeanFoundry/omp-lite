//go:build unix

package script

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"omp-lite/internal/config"
)

func TestHostWaitBoundedWhenGrandchildHoldsStdio(t *testing.T) {
	setsid, err := exec.LookPath("setsid")
	if err != nil {
		t.Skip("setsid not available")
	}
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not available")
	}
	bin := t.TempDir()
	// The runtime exits at once but leaves a session leader behind that
	// inherits stdout, so only WaitDelay can end cmd.Wait before the sleep does.
	writeFakeRuntime(t, bin, "node", "#!/bin/sh\ncase \"$1\" in --version) exit 1 ;; esac\n"+setsid+" "+sleep+" 8 &\necho done\n")
	t.Setenv("PATH", bin)
	engine := New(hostConfig(), Deps{Cwd: t.TempDir()})
	type outcome struct {
		res Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := engine.Run(context.Background(), Spec{Language: "js", Code: `1`})
		done <- outcome{res, err}
	}()
	select {
	case got := <-done:
		if got.err != nil || got.res.Error != "" {
			t.Fatalf("Run = %+v, %v; want a clean finish", got.res, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run blocked on a grandchild holding stdio")
	}
}

// countingNode writes a fake node that logs one line per invocation.
func countingNode(t *testing.T) (bin, counter string) {
	t.Helper()
	bin = t.TempDir()
	counter = filepath.Join(bin, "calls")
	writeFakeRuntime(t, bin, "node", "#!/bin/sh\necho x >> '"+counter+"'\necho v22.6.0\n")
	return bin, counter
}

func probeCount(t *testing.T, counter string) int {
	t.Helper()
	data, err := os.ReadFile(counter)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

func TestRuntimeResolutionSurvivesEngines(t *testing.T) {
	binA, counterA := countingNode(t)
	t.Setenv("PATH", binA)
	first, err := New(config.ScriptConfig{Lua: true}, Deps{}).runtimeFor("ts")
	if err != nil {
		t.Fatal(err)
	}
	probes := probeCount(t, counterA)
	if probes == 0 {
		t.Fatal("first resolution ran no probe")
	}
	second, err := New(config.ScriptConfig{Lua: true}, Deps{}).runtimeFor("ts")
	if err != nil {
		t.Fatal(err)
	}
	if got := probeCount(t, counterA); got != probes {
		t.Fatalf("second engine probed again: %d probes, want %d", got, probes)
	}
	if second.path != first.path || second.version != first.version {
		t.Fatalf("cached runtime differs: %+v vs %+v", second, first)
	}

	binB, counterB := countingNode(t)
	t.Setenv("PATH", binB)
	if _, err := New(config.ScriptConfig{Lua: true}, Deps{}).runtimeFor("ts"); err != nil {
		t.Fatal(err)
	}
	if probeCount(t, counterB) == 0 {
		t.Fatal("a different PATH reused the cached resolution")
	}
}

func TestRuntimeMissingIsNotCached(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if _, err := New(config.ScriptConfig{Lua: true}, Deps{}).runtimeFor("js"); err == nil {
		t.Fatal("expected an error without bun or node")
	}
	writeFakeRuntime(t, bin, "node", "#!/bin/sh\necho v22.6.0\n")
	rt, err := New(config.ScriptConfig{Lua: true}, Deps{}).runtimeFor("js")
	if err != nil || rt.name != "node" {
		t.Fatalf("installed node not found after a miss: %v, %+v", err, rt)
	}
}

// A child the runtime leaves behind does not outlive the call.
func TestHostKillsBackgroundChildAfterNormalExit(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not available")
	}
	bin := t.TempDir()
	pidFile := filepath.Join(bin, "pid")
	writeFakeRuntime(t, bin, "node", "#!/bin/sh\ncase \"$1\" in --version) exit 1 ;; esac\n"+sleep+" 8 >/dev/null 2>&1 &\necho $! > '"+pidFile+"'\n")
	t.Setenv("PATH", bin)
	res, err := New(hostConfig(), Deps{Cwd: t.TempDir()}).Run(context.Background(), Spec{Language: "js", Code: `1`})
	if err != nil || res.Error != "" {
		t.Fatalf("Run = %+v, %v; want a clean finish", res, err)
	}
	pid, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	// A killed child may stay as a zombie until init reaps it.
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		stat, err := os.ReadFile("/proc/" + strings.TrimSpace(string(pid)) + "/stat")
		if err != nil || strings.Contains(string(stat), ") Z ") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("background child still runs: %s", stat)
		}
	}
}
