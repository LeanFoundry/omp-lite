//go:build integration

package tools

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestRunShellScenarios exercises streaming, timeout, cancellation, the
// output cap, and process-group cleanup with real child processes.
func TestRunShellScenarios(t *testing.T) {
	report, err := RunShellScenarios(context.Background())
	if err != nil {
		t.Fatalf("scenarios: %v", err)
	}
	byName := map[string]ShellScenario{}
	for _, scenario := range report.Scenarios {
		byName[scenario.Name] = scenario
	}
	if len(byName) != 5 {
		t.Fatalf("scenarios = %d, want 5", len(byName))
	}
	stream := byName["stream"]
	if stream.TimedOut || stream.Canceled || !strings.Contains(stream.Output, "one") || !strings.Contains(stream.Output, "two") {
		t.Fatalf("stream scenario: %+v", stream)
	}
	if !byName["timeout"].TimedOut {
		t.Fatalf("timeout scenario did not time out: %+v", byName["timeout"])
	}
	if !byName["cancel"].Canceled {
		t.Fatalf("cancel scenario was not canceled: %+v", byName["cancel"])
	}
	capScenario := byName["output-cap"]
	if !capScenario.Truncated || capScenario.RetainedSize != 4096 || capScenario.TotalBytes <= 4096 {
		t.Fatalf("cap scenario: %+v", capScenario)
	}
	group := byName["process-group"]
	if !group.TimedOut || !group.GroupGone {
		t.Fatalf("group scenario: %+v", group)
	}
}

// TestRunShellExitCode checks a non-zero child exit is reported, not fused
// into a start error.
func TestRunShellExitCode(t *testing.T) {
	result, err := runScenarioShell(context.Background(), "printf 'bad\\n'; exit 7", scenarioOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if result.ExitCode != 7 || !strings.Contains(result.Retained, "bad") {
		t.Fatalf("result: %+v", result)
	}
}

// scenarioOptions bounds one streamed shell run.
type scenarioOptions struct {
	Dir       string
	Env       []string
	Timeout   time.Duration
	OutputCap int
}

// scenarioResult is the bounded outcome of one shell command.
type scenarioResult struct {
	Name         string
	Command      string
	PID          int
	ExitCode     int
	TimedOut     bool
	Canceled     bool
	Truncated    bool
	Retained     string
	RetainedSize int
	TotalBytes   int64
	Duration     time.Duration
	GroupGone    bool
}

// runScenarioShell executes command with the platform shell, streams combined
// stdout/stderr, enforces the timeout and caller cancellation, caps retained
// output, and kills the whole process tree on exit.
func runScenarioShell(ctx context.Context, command string, opts scenarioOptions) (*scenarioResult, error) {
	outcome, err := runProcess(ctx, execSpec{
		Command: command,
		Dir:     opts.Dir,
		Env:     opts.Env,
		Timeout: opts.Timeout,
		Cap:     opts.OutputCap,
	})
	if err != nil {
		return nil, err
	}
	return &scenarioResult{
		Command:      command,
		PID:          outcome.PID,
		ExitCode:     outcome.ExitCode,
		TimedOut:     outcome.TimedOut,
		Canceled:     outcome.Canceled,
		Truncated:    outcome.Truncated,
		Retained:     outcome.Retained,
		RetainedSize: len(outcome.Retained),
		TotalBytes:   outcome.Total,
		Duration:     outcome.Duration,
		GroupGone:    outcome.GroupGone,
	}, nil
}

// ShellScenario is one scenario's bounded result.
type ShellScenario struct {
	Name         string `json:"name"`
	ExitCode     int    `json:"exitCode"`
	TimedOut     bool   `json:"timedOut"`
	Canceled     bool   `json:"canceled"`
	Truncated    bool   `json:"truncated"`
	RetainedSize int    `json:"retainedBytes"`
	TotalBytes   int64  `json:"totalBytes"`
	GroupGone    bool   `json:"groupGone"`
	DurationMs   int64  `json:"durationMs"`
	Output       string `json:"output"`
}

// ShellReport is the result of every shell scenario.
type ShellReport struct {
	Scenarios []ShellScenario `json:"scenarios"`
}

func summarize(result *scenarioResult) ShellScenario {
	preview := result.Retained
	if len(preview) > 160 {
		preview = preview[:160]
	}
	name := result.Name
	if name == "" {
		name = result.Command
	}
	return ShellScenario{
		Name:         name,
		ExitCode:     result.ExitCode,
		TimedOut:     result.TimedOut,
		Canceled:     result.Canceled,
		Truncated:    result.Truncated,
		RetainedSize: result.RetainedSize,
		TotalBytes:   result.TotalBytes,
		GroupGone:    result.GroupGone,
		DurationMs:   result.Duration.Milliseconds(),
		Output:       preview,
	}
}

// RunShellScenarios exercises streaming, timeout, caller cancellation, the
// output cap, and process-group cleanup with real child processes.
func RunShellScenarios(ctx context.Context) (*ShellReport, error) {
	env := []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
	report := &ShellReport{Scenarios: []ShellScenario{}}

	stream, err := runScenarioShell(ctx, "printf 'one\\n'; sleep 0.05; printf 'two\\n'", scenarioOptions{Env: env, Timeout: 5 * time.Second, OutputCap: 1 << 20})
	if err != nil {
		return nil, err
	}
	stream.Name = "stream"
	report.Scenarios = append(report.Scenarios, summarize(stream))

	timedOut, err := runScenarioShell(ctx, "sleep 5", scenarioOptions{Env: env, Timeout: 150 * time.Millisecond})
	if err != nil {
		return nil, err
	}
	timedOut.Name = "timeout"
	report.Scenarios = append(report.Scenarios, summarize(timedOut))

	cancelCtx, cancel := context.WithCancel(ctx)
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	canceled, err := runScenarioShell(cancelCtx, "sleep 5", scenarioOptions{Env: env, Timeout: 5 * time.Second})
	cancel()
	if err != nil {
		return nil, err
	}
	canceled.Name = "cancel"
	report.Scenarios = append(report.Scenarios, summarize(canceled))

	capped, err := runScenarioShell(ctx, "seq 1 20000", scenarioOptions{Env: env, Timeout: 5 * time.Second, OutputCap: 4096})
	if err != nil {
		return nil, err
	}
	capped.Name = "output-cap"
	report.Scenarios = append(report.Scenarios, summarize(capped))

	group, err := runScenarioShell(ctx, "sleep 30 & echo child-started; wait", scenarioOptions{Env: env, Timeout: 200 * time.Millisecond})
	if err != nil {
		return nil, err
	}
	group.Name = "process-group"
	group.Retained = strings.TrimSpace(group.Retained)
	report.Scenarios = append(report.Scenarios, summarize(group))
	return report, nil
}
