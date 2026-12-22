package main

import (
	"strings"
	"testing"

	"omp-lite/internal/tools"
)

// A line break separates shell commands: "echo ok #\nrm -rf x" runs the rm, so
// the approval must not join it into one commented-out line.
func TestApprovalAskKeepsTheArgumentsUnchanged(t *testing.T) {
	args := "exec: echo ok #\nrm -rf x \x1b]; y"
	got := approvalAsk(tools.ApprovalRequest{Tool: "exec", Tier: "shell", Args: args})
	if !strings.HasSuffix(got.Question, "(shell): "+args) {
		t.Fatalf("question = %q", got.Question)
	}
}
