package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"omp-lite/internal/config"
)

func bashContext(t *testing.T) *Context {
	t.Helper()
	tc := testContext(t)
	tc.Approver = &countingApprover{decision: AllowSession}
	return tc
}

func TestBashStreamsOutputAndExitCode(t *testing.T) {
	r := newRegistry(t)
	tc := bashContext(t)
	result := callTool(t, r, "bash", map[string]any{"command": "printf 'one\\n'; printf 'two\\n' >&2"}, tc)
	if result.IsError {
		t.Fatalf("bash failed: %+v", result)
	}
	if !strings.Contains(result.Content, "one") || !strings.Contains(result.Content, "two") {
		t.Fatalf("stdout/stderr not merged: %q", result.Content)
	}
	if !strings.Contains(result.Content, "[exit 0") {
		t.Fatalf("exit footer missing: %q", result.Content)
	}
	result = callTool(t, r, "bash", map[string]any{"command": "exit 7"}, tc)
	if !result.IsError || !strings.Contains(result.Content, "[exit 7") {
		t.Fatalf("nonzero exit = %+v", result)
	}
}

func TestBashForwardsLiveOutput(t *testing.T) {
	r := newRegistry(t)
	tc := bashContext(t)
	var mu sync.Mutex
	var updates []string
	returned := false
	tc.Progress = func(text string) {
		mu.Lock()
		defer mu.Unlock()
		if returned {
			t.Errorf("update %q after the result", text)
		}
		updates = append(updates, text)
	}
	result := callTool(t, r, "bash", map[string]any{"command": "echo first; sleep 0.5; echo second"}, tc)
	mu.Lock()
	returned = true
	live := strings.Join(updates, "")
	mu.Unlock()
	if result.IsError || !strings.Contains(result.Content, "second") {
		t.Fatalf("bash failed: %+v", result)
	}
	if !strings.HasPrefix(live, "first\n") {
		t.Fatalf("live output = %q, want it to start with the first line", live)
	}
}

func TestBashCwdAndScrubbedEnvironment(t *testing.T) {
	r := newRegistry(t)
	tc := bashContext(t)
	t.Setenv("OMP_TEST_SECRET", "super-secret-value")
	t.Setenv("PATH", "/usr/bin:/bin")
	result := callTool(t, r, "bash", map[string]any{"command": "pwd; env"}, tc)
	if result.IsError {
		t.Fatal(result.Content)
	}
	if !strings.Contains(result.Content, tc.Cwd) {
		t.Errorf("cwd not applied: %q", result.Content)
	}
	if strings.Contains(result.Content, "super-secret-value") {
		t.Error("secret environment variable leaked into the shell")
	}
	if !strings.Contains(result.Content, "PATH=") {
		t.Error("PATH missing from scrubbed environment")
	}
}

func TestBashTimeoutKillsProcessGroup(t *testing.T) {
	r := newRegistry(t)
	tc := bashContext(t)
	start := time.Now()
	result := callTool(t, r, "bash", map[string]any{"command": "sleep 30 & echo child; wait", "timeout": 0.2}, tc)
	elapsed := time.Since(start)
	if !result.IsError || !strings.Contains(result.Content, "timed out") {
		t.Fatalf("timeout result = %+v", result)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("timeout took %s; process group was not killed", elapsed)
	}
}

func TestBashCallerCancellation(t *testing.T) {
	r := newRegistry(t)
	tc := bashContext(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	raw, _ := json.Marshal(map[string]any{"command": "sleep 30"})
	result, err := r.Call(ctx, "bash", raw, tc)
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError || !strings.Contains(result.Content, "canceled") {
		t.Fatalf("cancel result = %+v", result)
	}
}

func TestBashOutputCapSpillsFullOutput(t *testing.T) {
	r := newRegistry(t)
	tc := bashContext(t)
	result := callTool(t, r, "bash", map[string]any{"command": "seq 1 100000"}, tc)
	if result.IsError {
		t.Fatal(result.Content)
	}
	if !strings.Contains(result.Content, "output truncated") {
		t.Fatalf("cap notice missing: %q", tail(result.Content, 200))
	}
	index := strings.LastIndex(result.Content, "full output is in ")
	if index < 0 {
		t.Fatalf("artifact path missing: %q", tail(result.Content, 300))
	}
	path := strings.TrimSpace(result.Content[index+len("full output is in "):])
	path = strings.SplitN(path, "\n", 2)[0]
	info, err := os.Stat(filepath.Clean(path))
	if err != nil {
		t.Fatalf("artifact %q: %v", path, err)
	}
	if info.Size() <= maxBashRetained {
		t.Errorf("artifact is only %d bytes; full output was not spilled", info.Size())
	}
	t.Cleanup(func() { _ = os.Remove(path) })
}

func TestBashCappedArtifactSaysItIsPartial(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses head and /dev/zero")
	}
	r := newRegistry(t)
	tc := bashContext(t)
	total := int64(maxBashArtifact) + 1<<20
	result := callTool(t, r, "bash", map[string]any{"command": fmt.Sprintf("head -c %d /dev/zero", total)}, tc)
	want := fmt.Sprintf("first %d of %d bytes is in ", maxBashArtifact, total)
	index := strings.LastIndex(result.Content, want)
	if index < 0 || strings.Contains(result.Content, "full output is in") {
		t.Fatalf("partial artifact not announced: %q", tail(result.Content, 300))
	}
	path := strings.SplitN(strings.TrimSpace(result.Content[index+len(want):]), "\n", 2)[0]
	t.Cleanup(func() { _ = os.Remove(path) })
}

func TestBashEmptyCommand(t *testing.T) {
	r := newRegistry(t)
	tc := bashContext(t)
	result := callTool(t, r, "bash", map[string]any{"command": "  "}, tc)
	if !result.IsError {
		t.Fatal("empty command accepted")
	}
}

func TestBashRunsWithoutApproverUnderDefaultPolicy(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	result := callTool(t, r, "bash", map[string]any{"command": "date +%s"}, tc)
	if result.IsError {
		t.Fatalf("default approval policy denied bash: %+v", result)
	}
}

func TestHelperProbeFallsBackOnLoaderStyleExit(t *testing.T) {
	// A loader can start and exit 127 before the helper's own code runs. The
	// probe must reject that helper so the host shell handles the command.
	helper := filepath.Join(t.TempDir(), "obash")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nexit 127\n"), 0o755); err != nil {
		t.Fatalf("write helper: %v", err)
	}
	t.Setenv(helperEnv, helper)
	outcome, err := runProcess(context.Background(), execSpec{Command: "printf fallback", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("runProcess: %v", err)
	}
	if outcome.ExitCode != 0 || !strings.Contains(outcome.Retained, "fallback") {
		t.Fatalf("fallback outcome = %+v", outcome)
	}
}

func TestRunProcessFallsBackWhenHelperDisappearsAfterProbe(t *testing.T) {
	helper := filepath.Join(t.TempDir(), "obash")
	if err := os.WriteFile(helper, []byte("#!/definitely/missing/interpreter\n"), 0o755); err != nil {
		t.Fatalf("write helper: %v", err)
	}
	t.Setenv(helperEnv, helper)
	// Seed the positive cache to exercise the startProcessGroup fallback path
	// as well; the file is executable but cannot actually start.
	key := probeKeyFor(helper)
	helperProbeCache.Store(key, true)
	t.Cleanup(func() { helperProbeCache.Delete(key) })
	outcome, err := runProcess(context.Background(), execSpec{Command: "printf fallback", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("runProcess: %v", err)
	}
	if outcome.ExitCode != 0 || !strings.Contains(outcome.Retained, "fallback") {
		t.Fatalf("fallback outcome = %+v", outcome)
	}
}

func TestConfigureBashAppliesSettings(t *testing.T) {
	r := newRegistry(t)
	tc := bashContext(t)
	ConfigureBash(r, config.BashConfig{Enabled: true, TimeoutSeconds: 1, MaxOutputBytes: 64})
	result := callTool(t, r, "bash", map[string]any{"command": "seq 1 1000; sleep 5"}, tc)
	if !strings.Contains(result.Content, "timed out after 1s") || !strings.Contains(result.Content, "kept 64 of") {
		t.Fatalf("timeout or cap not applied: %q", result.Content)
	}

	off := newRegistry(t)
	ConfigureBash(off, config.BashConfig{Enabled: false})
	for _, tool := range off.Tools() {
		if tool.Name == "bash" {
			t.Fatal("bash.enabled false left bash visible")
		}
	}
	if !off.ToolDenied("bash") {
		t.Fatal("bash.enabled false did not refuse bash")
	}
}

func TestBashTruncationNoticeReportsSpoolFailure(t *testing.T) {
	r := newRegistry(t)
	tc := bashContext(t)
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	result := callTool(t, r, "bash", map[string]any{"command": "seq 1 100000"}, tc)
	if result.IsError {
		t.Fatal(result.Content)
	}
	if !strings.Contains(result.Content, "full output unavailable") {
		t.Fatalf("spool failure not reported: %q", tail(result.Content, 300))
	}
}

func TestRunProcessBoundsSpoolFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses head and /dev/zero")
	}
	t.Setenv("TMPDIR", t.TempDir())
	total := int64(maxBashArtifact) + 1<<20
	outcome, err := runProcess(context.Background(), execSpec{
		Command: fmt.Sprintf("head -c %d /dev/zero", total),
		Timeout: 30 * time.Second,
		Full:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(outcome.FullPath)
	info, err := os.Stat(outcome.FullPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != maxBashArtifact {
		t.Errorf("spool is %d bytes, want %d", info.Size(), maxBashArtifact)
	}
	if outcome.Total != total || !outcome.Truncated {
		t.Errorf("total = %d truncated = %v, want %d true", outcome.Total, outcome.Truncated, total)
	}
}
