package line

import (
	"bufio"
	"bytes"
	"context"
	"strings"
	"testing"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/loop"
	"omp-lite/internal/provider"
	"omp-lite/internal/session"
	"omp-lite/internal/tools"
)

type textProvider struct{ text string }

func (p textProvider) Stream(_ context.Context, req provider.Request) error {
	return req.Stream(agent.StreamEvent{Type: "text", Delta: p.text})
}

func runtimeFor(t *testing.T) *Runtime {
	t.Helper()
	return runtimeWith(t, textProvider{text: "streamed answer"})
}

func runtimeWith(t *testing.T, p provider.Provider) *Runtime {
	t.Helper()
	root := t.TempDir()
	sess, err := session.Create(session.Options{Root: root, Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	model := config.ResolvedModel{Key: "acme/test", Provider: "acme", Model: "test"}
	turnLoop, err := loop.NewLoop(loop.Deps{
		Config:  &config.Config{},
		Model:   model,
		Session: sess,
		Tools:   tools.NewRegistry(),
		Out:     func(agent.StreamEvent) {},
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) {
			return p, nil
		},
	})
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	return &Runtime{
		Loop:      turnLoop,
		Session:   sess,
		ModelName: func() string { return model.Key },
		SetModel: func(key string) (string, error) {
			return key, nil
		},
	}
}

func TestRunStreamsTurnAndQuits(t *testing.T) {
	rt := runtimeFor(t)
	var out bytes.Buffer
	err := Run(context.Background(), rt, strings.NewReader("explain\n/quit\n"), &out)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out.String(), "streamed answer") {
		t.Fatalf("output missing streamed text: %q", out.String())
	}
	records, _ := rt.Session.Snapshot()
	var roles []string
	for _, record := range records {
		if record.Message != nil {
			roles = append(roles, string(record.Message.Role))
		}
	}
	if strings.Join(roles, ",") != "user,assistant" {
		t.Fatalf("roles = %v", roles)
	}
}

func TestRunRecordsPromptsThroughTheHistoryHook(t *testing.T) {
	rt := runtimeFor(t)
	var got []string
	rt.AppendHistory = func(prompt string) { got = append(got, prompt) }
	if err := Run(context.Background(), rt, strings.NewReader("explain\n/quit\n"), &bytes.Buffer{}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if strings.Join(got, "|") != "explain" {
		t.Fatalf("history = %q", got)
	}
}

func TestSlashCommands(t *testing.T) {
	rt := runtimeFor(t)
	var out bytes.Buffer
	quit, err := runCommand(context.Background(), rt, "/help", &out)
	if err != nil || quit {
		t.Fatalf("help: quit=%v err=%v", quit, err)
	}
	if !strings.Contains(out.String(), "/model") {
		t.Fatalf("help output = %q", out.String())
	}
	if _, err := runCommand(context.Background(), rt, "/nope", &out); err == nil {
		t.Fatal("unknown command must error")
	}
	quit, err = runCommand(context.Background(), rt, "/quit", &out)
	if err != nil || !quit {
		t.Fatalf("quit: quit=%v err=%v", quit, err)
	}
}

func TestReadPromptContinuation(t *testing.T) {
	got, err := readPrompt(bufio.NewReader(strings.NewReader("one \\\ntwo\n")))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got != "one \ntwo" {
		t.Fatalf("prompt = %q", got)
	}
}

func TestResumeRebindsStreamingOutput(t *testing.T) {
	rt := runtimeFor(t)
	root := t.TempDir()
	next, err := session.Create(session.Options{Root: root, Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	t.Cleanup(func() { next.Close() })
	nextLoop, err := loop.NewLoop(loop.Deps{
		Config:  &config.Config{},
		Model:   config.ResolvedModel{Key: "acme/next", Provider: "acme", Model: "next"},
		Session: next,
		Tools:   tools.NewRegistry(),
		NewProvider: func(config.ResolvedModel) (provider.Provider, error) {
			return textProvider{text: "resumed answer"}, nil
		},
	})
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	rt.Resume = func(id string) (*session.Session, *loop.Loop, error) {
		if id != next.Header().ID {
			t.Fatalf("resume id = %q", id)
		}
		return next, nextLoop, nil
	}
	var out bytes.Buffer
	rt.Loop.SetOut(PrintEvents(&out))
	if _, err := runCommand(context.Background(), rt, "/resume "+next.Header().ID, &out); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if err := rt.Loop.Turn(context.Background(), "hello"); err != nil {
		t.Fatalf("turn: %v", err)
	}
	if !strings.Contains(out.String(), "resumed answer") {
		t.Fatalf("resumed loop output missing: %q", out.String())
	}
}

type readingProvider struct {
	read   *func(context.Context) (string, error)
	answer *string
}

func (p readingProvider) Stream(ctx context.Context, req provider.Request) error {
	*p.answer, _ = (*p.read)(ctx)
	return req.Stream(agent.StreamEvent{Type: "text", Delta: "done"})
}

// An approval answer read during a turn comes from the prompt source, so it is
// neither lost to a second reader nor taken as the next prompt.
func TestPromptReaderSharesStdinWithTheREPL(t *testing.T) {
	var read func(context.Context) (string, error)
	var answer string
	rt := runtimeWith(t, readingProvider{read: &read, answer: &answer})
	rt.SetPromptReader = func(r func(context.Context) (string, error)) { read = r }
	var out bytes.Buffer
	if err := Run(context.Background(), rt, strings.NewReader("go\ny\n/quit\n"), &out); err != nil {
		t.Fatalf("run: %v", err)
	}
	if answer != "y" {
		t.Fatalf("answer read during the turn = %q, want y", answer)
	}
	records, _ := rt.Session.Snapshot()
	users := 0
	for _, record := range records {
		if record.Message != nil && record.Message.Role == agent.RoleUser {
			users++
		}
	}
	if users != 1 {
		t.Fatalf("%d user messages, want 1: the answer became a prompt", users)
	}
}

func TestPrintEventsTellsOfACutOffResponse(t *testing.T) {
	for stop, want := range map[string]string{
		"":       "half\n",
		"length": "half\n[response cut off at the output token limit]\n",
	} {
		var out bytes.Buffer
		print := PrintEvents(&out)
		print(agent.StreamEvent{Type: "text", Delta: "half"})
		print(agent.StreamEvent{Type: "done", StopReason: stop})
		if out.String() != want {
			t.Errorf("stop reason %q printed %q, want %q", stop, out.String(), want)
		}
	}
}
