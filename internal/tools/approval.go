package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ErrApprovalUnavailable is what a Prompter returns when the host has no UI to
// ask; the call then fails closed with omp's text.
var ErrApprovalUnavailable = errors.New("no interactive UI available")

// approvalUnavailableText is omp's refusal when a tool needs approval and
// there is no UI (extensibility/extensions/wrapper.ts:571-590).
func approvalUnavailableText(tool string) string {
	return fmt.Sprintf("Tool %q requires approval but no interactive UI available.\n"+
		"Options:\n"+
		"  1. Set tools.approvalMode: yolo in /settings\n"+
		"  2. Add tools.approval.%s: allow to config\n"+
		"  3. Use an interactive UI to approve the tool call", tool, tool)
}

// ApprovalDecision is the user's answer to one approval prompt.
type ApprovalDecision int

const (
	// Allow runs this one call.
	Allow ApprovalDecision = iota
	// AllowSession allows every later call of the same tool in the session.
	AllowSession
	// Deny refuses the call.
	Deny
)

// ApprovalRequest describes one call that needs user approval.
type ApprovalRequest struct {
	Tool string
	Tier string // read | write | shell
	Args string // rendered, already truncated
	// RawArgs are the call's untruncated JSON arguments, or for a script's
	// omp.exec its {"command": ...}. A host that must scrub secrets reads
	// these, as the rendered Args can cut a secret in two.
	RawArgs []byte
	// ToolCallID is the model's call the prompt gates.
	ToolCallID string
}

// Prompter asks the user whether a tool call may run.
type Prompter interface {
	Prompt(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)
}

// approvalArgsLimit bounds the rendered argument preview in a prompt.
const approvalArgsLimit = 2000

// RenderApprovalArgs renders raw tool arguments for a prompt, truncated so a
// huge patch or file body never floods the terminal.
func RenderApprovalArgs(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return "{}"
	}
	if len(text) > approvalArgsLimit {
		cut := approvalArgsLimit
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		return text[:cut] + "\n… (truncated)"
	}
	return text
}

// normalizeTier maps a tool's declared approval to one of the three tiers.
func normalizeTier(tier string) string {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "write":
		return "write"
	case "shell", "exec":
		return "shell"
	default:
		return "read"
	}
}

// approvalKey is the per-session allowlist key for a tool.
func approvalKey(tool, tier string) string {
	return tier + "\x00" + tool
}

type approvalPolicy int

const (
	approvalNone approvalPolicy = iota
	approvalAllow
	approvalDeny
	approvalPrompt
)

// normalizeApprovalPolicy mirrors omp's tools.approval values. Unknown values
// are ignored so a newer config cannot accidentally block a tool.
func normalizeApprovalPolicy(value string) approvalPolicy {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "allow":
		return approvalAllow
	case "deny":
		return approvalDeny
	case "prompt":
		return approvalPrompt
	default:
		return approvalNone
	}
}

func tierRank(tier string) int {
	switch tier {
	case "write":
		return 1
	case "shell":
		return 2
	default:
		return 0
	}
}

// approvalModeAllows mirrors omp's APPROVAL_MODE_MAX_TIER: always-ask modes
// auto-approve read, write auto-approves read and write, yolo approves every
// tier. An empty or unknown mode keeps omp's schema default, yolo.
func approvalModeAllows(mode, tier string) bool {
	max := 2
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "always-ask", "always-ask-cached":
		max = 0
	case "write":
		max = 1
	case "yolo", "":
		max = 2
	default:
		max = 2
	}
	return tierRank(tier) <= max
}
