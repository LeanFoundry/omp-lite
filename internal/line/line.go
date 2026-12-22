// Package line implements the line-oriented native interface: one prompt per
// turn, streamed output, and slash commands. It shares the agent loop and
// transcript with the interactive TUI.
package line

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/loop"
	"omp-lite/internal/session"
	"omp-lite/internal/tools"
)

// Runtime is the mutable session state the front end owns. Resume replaces the
// loop and session together so the two never drift.
type Runtime struct {
	Loop         *loop.Loop
	Session      *session.Session
	Config       *config.Config
	ModelName    func() string
	SetModel     func(key string) (string, error)
	ListSessions func() ([]string, error)
	Resume       func(id string) (*session.Session, *loop.Loop, error)
	Compact      func(ctx context.Context) error
	Doctor       func(args []string, out io.Writer) int
	// AppendHistory records a submitted prompt; the caller hides secrets in it.
	AppendHistory func(prompt string)
	// SetAsker installs the line question surface once Run owns the reader.
	SetAsker func(tools.Asker)
	// SetPromptReader hands over the reader that drains stdin lines, so an
	// approval prompt reads through the same single owner of stdin.
	SetPromptReader func(read func(ctx context.Context) (string, error))
	// Signaled is set by Run when a signal ended the session: Ctrl-C at the
	// prompt, or SIGTERM. A Ctrl-C that only aborted a turn leaves it false.
	Signaled bool
}

// Run reads prompts until EOF, /quit, or a fatal error. It handles os.Interrupt
// itself: Ctrl-C aborts the running turn, or quits at the prompt. SIGTERM
// aborts the running turn and ends the session. ctx is detached from
// cancellation because the caller's SIGINT context would otherwise end the
// session together with the turn.
func Run(ctx context.Context, rt *Runtime, in io.Reader, out io.Writer) error {
	if rt == nil || rt.Loop == nil || rt.Session == nil {
		return errors.New("line: incomplete runtime")
	}
	fmt.Fprintf(out, "omp-lite · %s · session %s\n", rt.ModelName(), rt.Session.Header().ID)
	fmt.Fprintln(out, "Type a prompt, /help for commands, /quit to exit.")
	rt.Loop.SetOut(PrintEvents(out))

	ctx, stopTerm := signal.NotifyContext(context.WithoutCancel(ctx), syscall.SIGTERM)
	defer stopTerm()
	reader := bufio.NewReader(in)
	source := newPromptSource(reader)
	if rt.SetAsker != nil {
		rt.SetAsker(&consoleAsker{source: source, out: out})
	}
	if rt.SetPromptReader != nil {
		rt.SetPromptReader(source.Read)
	}
	for {
		fmt.Fprint(out, "> ")
		promptCtx, stopPrompt := signal.NotifyContext(ctx, os.Interrupt)
		prompt, err := source.Read(promptCtx)
		stopPrompt()
		// SIGTERM cancels ctx; a line the reader already queued must not run.
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			rt.Signaled = true
			fmt.Fprintln(out)
			return nil
		}
		if errors.Is(err, io.EOF) && prompt == "" {
			fmt.Fprintln(out)
			return nil
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		prompt = strings.TrimSpace(prompt)
		if prompt == "" {
			continue
		}
		if strings.HasPrefix(prompt, "/") {
			cmdCtx, stopCmd := signal.NotifyContext(ctx, os.Interrupt)
			quit, err := runCommand(cmdCtx, rt, prompt, out)
			stopCmd()
			if err != nil {
				fmt.Fprintf(out, "[error] %v\n", err)
			}
			if quit {
				return nil
			}
			continue
		}

		if rt.AppendHistory != nil {
			rt.AppendHistory(prompt)
		}
		turnCtx, stop := signal.NotifyContext(ctx, os.Interrupt)
		err = rt.Loop.Turn(turnCtx, prompt)
		stop()
		if err != nil {
			if errors.Is(err, context.Canceled) {
				fmt.Fprintln(out, "\n[aborted]")
			} else if errors.As(err, new(*loop.RoundLimitError)) {
				fmt.Fprintf(out, "\n%v\n", err)
			} else {
				fmt.Fprintf(out, "\n[error] %v\n", err)
			}
		}
		fmt.Fprintln(out)
	}
}

// readPrompt accepts a trailing backslash as a line continuation.
func readPrompt(r *bufio.Reader) (string, error) {
	var b strings.Builder
	for {
		line, err := r.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")
		if strings.HasSuffix(trimmed, "\\") {
			b.WriteString(strings.TrimSuffix(trimmed, "\\"))
			b.WriteString("\n")
			if err != nil {
				return b.String(), err
			}
			continue
		}
		b.WriteString(trimmed)
		return b.String(), err
	}
}

func runCommand(ctx context.Context, rt *Runtime, input string, out io.Writer) (bool, error) {
	fields := strings.Fields(input)
	cmd := strings.TrimPrefix(fields[0], "/")
	args := fields[1:]

	switch cmd {
	case "quit", "exit", "q":
		return true, nil
	case "help":
		printHelp(out)
	case "model":
		if len(args) == 0 {
			fmt.Fprintf(out, "%s\n", rt.ModelName())
			return false, nil
		}
		resolved, err := rt.SetModel(args[0])
		if err != nil {
			return false, err
		}
		fmt.Fprintf(out, "model: %s\n", resolved)
	case "sessions":
		if rt.ListSessions == nil {
			return false, errors.New("session listing is unavailable")
		}
		ids, err := rt.ListSessions()
		if err != nil {
			return false, err
		}
		sort.Strings(ids)
		for _, id := range ids {
			fmt.Fprintln(out, id)
		}
	case "resume":
		if len(args) == 0 {
			return false, errors.New("usage: /resume <session-id>")
		}
		if rt.Resume == nil {
			return false, errors.New("resume is unavailable")
		}
		sess, loop, err := rt.Resume(args[0])
		if err != nil {
			return false, err
		}
		rt.Session, rt.Loop = sess, loop
		loop.SetOut(PrintEvents(out))
		fmt.Fprintf(out, "resumed %s\n", sess.Header().ID)
	case "new":
		if rt.Resume == nil {
			return false, errors.New("new session is unavailable")
		}
		sess, loop, err := rt.Resume("")
		if err != nil {
			return false, err
		}
		rt.Session, rt.Loop = sess, loop
		loop.SetOut(PrintEvents(out))
		fmt.Fprintf(out, "new session %s\n", sess.Header().ID)
	case "compact":
		if rt.Compact == nil {
			return false, errors.New("compaction is unavailable")
		}
		if err := rt.Compact(ctx); err != nil {
			return false, err
		}
		fmt.Fprintln(out, "compacted")
	case "doctor":
		if rt.Doctor == nil {
			return false, errors.New("doctor is unavailable")
		}
		rt.Doctor(args, out)
	case "transcript":
		fmt.Fprintln(out, rt.Session.Path())
	default:
		return false, fmt.Errorf("unknown command /%s (try /help)", cmd)
	}
	return false, nil
}

// PrintEvents renders the streamed provider events the loop emits.
func PrintEvents(out io.Writer) func(agent.StreamEvent) {
	return func(ev agent.StreamEvent) {
		switch ev.Type {
		case "text":
			io.WriteString(out, ev.Delta)
		case "thinking":
			// Reasoning stays out of the line transcript; the TUI shows it dimmed.
		case "tool_result":
			// Tool results are already visible through the tool's own output.
		case "error":
			if ev.Error != "" {
				fmt.Fprintf(out, "\n[provider] %s\n", ev.Error)
			}
		case "done":
			io.WriteString(out, "\n")
			if ev.StopReason == "length" {
				io.WriteString(out, "[response cut off at the output token limit]\n")
			}
		}
	}
}

func printHelp(out io.Writer) {
	fmt.Fprint(out, `commands:
  /model [provider/model[:effort]]  show or switch the model
  /sessions                         list native sessions
  /resume <id>                      resume a session
  /new                              start a new session
  /compact                          compact the current transcript
  /transcript                       print the session path
  /doctor [args]                    print the config report
  /help                             this list
  /quit                             exit
`)
}
