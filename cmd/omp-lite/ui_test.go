package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"omp-lite/internal/secrets"
	"omp-lite/internal/tools"
)

type answerAsker struct{ answer tools.AskAnswer }

func (a answerAsker) Ask(context.Context, tools.AskRequest) (tools.AskAnswer, error) {
	return a.answer, nil
}

func TestProtectAnswersRegistersTypedSecret(t *testing.T) {
	const token = "q7Zk3Xv9Lm2Pw8Rt5Yb1Nc4Hd6Jf0Sg"
	obf, _, _ := secrets.Load(secrets.Options{Mode: "auto", AgentDir: t.TempDir(), LiteDir: t.TempDir(), Cwd: t.TempDir()})
	asker := protectAnswers(answerAsker{answer: tools.AskAnswer{Text: token}}, obf)
	answer, err := asker.Ask(context.Background(), tools.AskRequest{Question: "key?"})
	if err != nil || answer.Text != token {
		t.Fatalf("answer = %+v, err = %v", answer, err)
	}
	got := obf.Obfuscate("answer: " + token)
	if strings.Contains(got, token) || !strings.Contains(got, "$$SECRET1_") {
		t.Fatalf("tool result = %q", got)
	}
	if protectAnswers(answerAsker{}, nil) == nil {
		t.Fatal("nil obfuscator must keep the asker")
	}
}

func TestProtectHistoryHidesTypedSecret(t *testing.T) {
	const token = "q7Zk3Xv9Lm2Pw8Rt5Yb1Nc4Hd6Jf0Sg"
	obf, _, _ := secrets.Load(secrets.Options{Mode: "auto", AgentDir: t.TempDir(), LiteDir: t.TempDir(), Cwd: t.TempDir()})
	var stored string
	protectHistory(func(prompt string) { stored = prompt }, obf)(token)
	if strings.Contains(stored, token) || !strings.Contains(stored, "$$SECRET1_") {
		t.Fatalf("stored history = %q", stored)
	}
	protectHistory(func(prompt string) { stored = prompt }, nil)("use key " + token)
	if stored != "use key "+token {
		t.Fatalf("nil obfuscator stored %q", stored)
	}
}

// An oversized tui.log is set aside at the next start, so the log cannot grow
// without bound.
func TestTUILogFileRotatesAnOversizedLog(t *testing.T) {
	agent := t.TempDir()
	t.Setenv("OMP_AGENT_DIR", agent)
	dir := filepath.Join(agent, "lite", "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "tui.log")
	if err := os.WriteFile(path, make([]byte, tuiLogMaxBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	restore := tuiLogFile(t.TempDir())
	restore()
	if info, err := os.Stat(path); err != nil || info.Size() != 0 {
		t.Fatalf("tui.log after start: %v, %v; want a fresh empty file", info, err)
	}
	if info, err := os.Stat(path + ".1"); err != nil || info.Size() != tuiLogMaxBytes+1 {
		t.Fatalf("tui.log.1: %v, %v; want the old log", info, err)
	}
}

func TestConsoleApproverReadsThroughTheLineReader(t *testing.T) {
	var out strings.Builder
	approver := &consoleApprover{out: &out, read: func(context.Context) (string, error) { return "y\n", nil }}
	if got, err := approver.Prompt(context.Background(), tools.ApprovalRequest{Tool: "write", Tier: "write"}); err != nil || got != tools.Allow {
		t.Fatalf("answer y: %v, %v", got, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	approver.read = func(ctx context.Context) (string, error) { return "", ctx.Err() }
	if got, err := approver.Prompt(ctx, tools.ApprovalRequest{Tool: "write", Tier: "write"}); err == nil || got != tools.Deny {
		t.Fatalf("canceled prompt: %v, %v, want a denial and an error", got, err)
	}
}

// Parallel subagents share one approver: the prompts are asked one at a time,
// and an "always" answer covers the callers that were waiting.
func TestConsoleApproverAsksOneAtATime(t *testing.T) {
	var active, maxActive, reads atomic.Int32
	approver := &consoleApprover{out: io.Discard, read: func(context.Context) (string, error) {
		reads.Add(1)
		n := active.Add(1)
		for m := maxActive.Load(); n > m && !maxActive.CompareAndSwap(m, n); m = maxActive.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		active.Add(-1)
		return "a\n", nil
	}}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			approver.Prompt(context.Background(), tools.ApprovalRequest{Tool: "write", Tier: "write"})
		}()
	}
	wg.Wait()
	if maxActive.Load() != 1 || reads.Load() != 1 {
		t.Fatalf("max concurrent prompts = %d, reads = %d, want 1 and 1", maxActive.Load(), reads.Load())
	}
}

// "always" is the registry's to remember, per tool and tier: the approver asks
// again for every later call it is handed, another tool's or the same one's.
func TestConsoleApproverAlwaysIsNotAFlagForEveryTool(t *testing.T) {
	answers := []string{"a\n", "n\n", "n\n", "n\n"}
	approver := &consoleApprover{out: io.Discard, read: func(context.Context) (string, error) {
		if len(answers) == 0 {
			t.Fatal("asked more often than there are answers")
		}
		answer := answers[0]
		answers = answers[1:]
		return answer, nil
	}}
	if got, err := approver.Prompt(context.Background(), tools.ApprovalRequest{Tool: "write", Tier: "write"}); err != nil || got != tools.AllowSession {
		t.Fatalf("answer a: %v, %v", got, err)
	}
	for _, req := range []tools.ApprovalRequest{{Tool: "bash", Tier: "shell"}, {Tool: "edit", Tier: "write"}, {Tool: "write", Tier: "write"}} {
		if got, err := approver.Prompt(context.Background(), req); err != nil || got != tools.Deny {
			t.Fatalf("%s after an always for write: %v, %v; want it asked and denied", req.Tool, got, err)
		}
	}
}

// An "always" answer covers only the waiting prompts for its own tool and tier.
func TestConsoleApproverAlwaysLeavesOtherWaitingToolsAsked(t *testing.T) {
	var reads atomic.Int32
	asked := make(chan struct{})
	release := make(chan struct{})
	approver := &consoleApprover{out: io.Discard, read: func(context.Context) (string, error) {
		if reads.Add(1) == 1 {
			close(asked)
			<-release
			return "a\n", nil
		}
		return "n\n", nil
	}}
	go approver.Prompt(context.Background(), tools.ApprovalRequest{Tool: "write", Tier: "write"})
	<-asked
	done := make(chan tools.ApprovalDecision, 1)
	go func() {
		got, _ := approver.Prompt(context.Background(), tools.ApprovalRequest{Tool: "bash", Tier: "shell"})
		done <- got
	}()
	time.Sleep(20 * time.Millisecond)
	close(release)
	if got := <-done; got != tools.Deny || reads.Load() != 2 {
		t.Fatalf("waiting bash prompt: %v after %d reads, want it asked and denied", got, reads.Load())
	}
}

// The question shows what a yes would run, on one line and with the terminal
// escapes and control characters of the arguments taken out.
func TestConsoleApproverShowsTheArguments(t *testing.T) {
	var out strings.Builder
	approver := &consoleApprover{out: &out, read: func(context.Context) (string, error) { return "n\n", nil }}
	req := tools.ApprovalRequest{Tool: "bash", Tier: "shell", Args: "{\"command\":\"rm -rf build ~/data\"}\n\x1b[2J\rhidden\u009b31m \x1b]rm -rf ~"}
	if _, err := approver.Prompt(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	want := "\napprove bash (shell): {\"command\":\"rm -rf build ~/data\"}\n\\x1b[2J\\rhidden\\u009b31m \\x1b]rm -rf ~\n[y]es/[a]lways/[N]o? "
	if out.String() != want {
		t.Fatalf("prompt = %q, want %q", out.String(), want)
	}
}

// A prompt cancelled while it waits on stdin leaves no second reader behind,
// and a line typed after the cancel but before the next prompt answers the
// cancelled question: the next prompt waits for a fresh line.
func TestConsoleApproverNextPromptIgnoresTheLineLeftByACancel(t *testing.T) {
	pr, pw := io.Pipe()
	t.Cleanup(func() { pw.Close() })
	approver := &consoleApprover{in: bufio.NewReader(pr), out: io.Discard}
	req := tools.ApprovalRequest{Tool: "write", Tier: "write"}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := approver.Prompt(ctx, req); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first prompt: %v, want the deadline", err)
	}
	if _, err := pw.Write([]byte("a\n")); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(2 * time.Second); len(approver.pending) == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if len(approver.pending) != 1 {
		t.Fatal("the cancelled prompt's read did not finish")
	}
	next, cancelNext := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelNext()
	if got, err := approver.Prompt(next, req); !errors.Is(err, context.DeadlineExceeded) || got != tools.Deny {
		t.Fatalf("second prompt took the stale line: %v, %v; want a denial at the deadline", got, err)
	}
	go pw.Write([]byte("y\n"))
	third, cancelThird := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelThird()
	if got, err := approver.Prompt(third, req); err != nil || got != tools.Allow {
		t.Fatalf("third prompt: %v, %v; want Allow", got, err)
	}
	if approver.allow {
		t.Fatal("the stale always answer set allow for the run")
	}
}

func TestConsoleApproverStopsWaitingOnStdinWhenCanceled(t *testing.T) {
	pr, pw := io.Pipe()
	t.Cleanup(func() { pw.Close() })
	approver := &consoleApprover{in: bufio.NewReader(pr), out: io.Discard}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	type answer struct {
		decision tools.ApprovalDecision
		err      error
	}
	done := make(chan answer, 1)
	go func() {
		decision, err := approver.Prompt(ctx, tools.ApprovalRequest{Tool: "write", Tier: "write"})
		done <- answer{decision, err}
	}()
	select {
	case got := <-done:
		if got.decision != tools.Deny || !errors.Is(got.err, context.Canceled) {
			t.Fatalf("canceled prompt: %v, %v, want a denial and context.Canceled", got.decision, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the approval prompt is still blocked on stdin after cancel")
	}
}
