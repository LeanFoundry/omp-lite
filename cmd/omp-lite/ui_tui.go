package main

import (
	"context"
	"fmt"

	"omp-lite/internal/tools"
	"omp-lite/internal/tui"
)

// tuiApprover asks through the TUI's modal bridge instead of reading the tty
// Bubble Tea owns. -y still approves the session up front; with no asker
// (headless) a needed prompt is denied rather than blocking.
type tuiApprover struct {
	allow bool
	asker *tui.Asker
}

func (a tuiApprover) Prompt(ctx context.Context, req tools.ApprovalRequest) (tools.ApprovalDecision, error) {
	if a.allow {
		return tools.AllowSession, nil
	}
	if a.asker == nil {
		return tools.Deny, nil
	}
	answer, err := a.asker.AskApproval(ctx, approvalAsk(req))
	if err != nil {
		return tools.Deny, err
	}
	if answer.Canceled || len(answer.Selected) == 0 {
		return tools.Deny, nil
	}
	switch answer.Selected[0] {
	case "Allow once":
		return tools.Allow, nil
	case "Allow for session":
		return tools.AllowSession, nil
	default:
		return tools.Deny, nil
	}
}

// approvalAsk is the question one approval puts to the user. The arguments go
// in unchanged: a line break separates shell commands, so joining lines would
// show a different command than the one that runs.
func approvalAsk(req tools.ApprovalRequest) tools.AskRequest {
	return tools.AskRequest{
		Question: fmt.Sprintf("Approve %s (%s): %s", req.Tool, req.Tier, req.Args),
		Options: []tools.AskOption{
			{Label: "Allow once"},
			{Label: "Allow for session"},
			{Label: "Deny"},
		},
		Recommended: 0,
	}
}
