package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"omp-lite/internal/tools"
	"omp-lite/internal/tui"
)

// consoleApprover asks on stdin; -y approves write and shell tools up front.
// In -line mode the REPL owns stdin, so read (set by line.Run) replaces in.
type consoleApprover struct {
	// mu serialises prompts: parallel subagents share one approver and one stdin.
	mu    sync.Mutex
	allow bool
	in    *bufio.Reader
	read  func(ctx context.Context) (string, error)
	out   io.Writer
	// pending is the stdin read a cancelled prompt left running.
	pending chan readResult
	// asked numbers the prompts. An "always" answer for a tool and tier also
	// answers the ones already waiting: always holds the last such number.
	// Later calls are the registry's to remember, per session.
	asked  atomic.Uint64
	always map[string]uint64
}

type readResult struct {
	text string
	err  error
}

func (a *consoleApprover) Prompt(ctx context.Context, req tools.ApprovalRequest) (tools.ApprovalDecision, error) {
	number := a.asked.Add(1)
	key := req.Tier + "\x00" + req.Tool
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.allow || number <= a.always[key] {
		return tools.AllowSession, nil
	}
	if a.read == nil && a.pending != nil {
		// A line a cancelled prompt left behind answered a question that is
		// gone: only a line typed after this prompt counts.
		select {
		case <-a.pending:
			a.pending = nil
		default:
		}
	}
	// The arguments are what a yes runs, so they are shown as the TUI's prompt
	// shows them: control characters are spelled out, not dropped.
	fmt.Fprintf(a.out, "\napprove %s (%s): %s\n[y]es/[a]lways/[N]o? ", req.Tool, req.Tier, tui.VisibleControls(req.Args))
	var text string
	var err error
	if a.read != nil {
		text, err = a.read(ctx)
		if ctx.Err() != nil {
			return tools.Deny, ctx.Err()
		}
	} else {
		// One read at a time owns a.in: a cancelled prompt leaves its read
		// pending, and the next prompt waits on it unless it already finished.
		if a.pending == nil {
			pending := make(chan readResult, 1)
			a.pending = pending
			go func() {
				text, err := a.in.ReadString('\n')
				pending <- readResult{text, err}
			}()
		}
		select {
		case res := <-a.pending:
			a.pending = nil
			text, err = res.text, res.err
		case <-ctx.Done():
			return tools.Deny, ctx.Err()
		}
	}
	if err != nil && text == "" {
		return tools.Deny, nil
	}
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "y", "yes":
		return tools.Allow, nil
	case "a", "always":
		if a.always == nil {
			a.always = map[string]uint64{}
		}
		a.always[key] = a.asked.Load()
		return tools.AllowSession, nil
	default:
		return tools.Deny, nil
	}
}
