package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"omp-lite/internal/ompwire"
	"omp-lite/internal/tools"
)

// permissionOptions are offered on every gated tool call
// (session/acp-permission-gate.ts:15-20).
var permissionOptions = []map[string]string{
	{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
	{"optionId": "allow_always", "name": "Always allow", "kind": "allow_always"},
	{"optionId": "reject_once", "name": "Reject", "kind": "reject_once"},
	{"optionId": "reject_always", "name": "Always reject", "kind": "reject_always"},
}

// titleLimit cuts a command in a permission title (acp-permission-gate.ts:90).
const titleLimit = 80

// permission asks the ACP client to approve the gated tool calls of one session
// with session/request_permission (acp-client-bridge.ts requestPermission). It
// is the session's tools.Prompter.
type permission struct {
	conn      *Conn
	scrubJSON func(string) string
	mapper    *Mapper // Cwd and ScrubJSON only

	mu        sync.Mutex
	sessionID string
	callID    string          // the call now executing, as the client knows it
	callTool  string          // and its tool
	rejected  map[string]bool // tools the client chose "Always reject" for
}

func (p *permission) bind(sessionID string) {
	p.mu.Lock()
	p.sessionID = sessionID
	p.mu.Unlock()
}

// track follows which call is executing: calls run one at a time, and their
// tool_execution_start reaches the client before the call can ask.
func (p *permission) track(ev ompwire.Event) {
	switch ev["type"] {
	case "tool_execution_start":
		id, _ := ev["toolCallId"].(string)
		tool, _ := ev["toolName"].(string)
		p.mu.Lock()
		p.callID, p.callTool = id, tool
		p.mu.Unlock()
	case "tool_execution_end":
		p.mu.Lock()
		p.callID, p.callTool = "", ""
		p.mu.Unlock()
	}
}

// Prompt sends the request and waits for the client. A cancelled turn, a
// cancelled dialog, a reject and a lost connection all deny; ending ctx also
// tells the client to close the dialog.
func (p *permission) Prompt(ctx context.Context, req tools.ApprovalRequest) (tools.ApprovalDecision, error) {
	p.mu.Lock()
	sessionID, callID := p.sessionID, p.callID
	if p.callTool != req.Tool {
		callID = "approval-" + req.Tool
	}
	rejected := p.rejected[req.Tool]
	p.mu.Unlock()
	if rejected {
		return tools.Deny, nil
	}

	// Everything the client sees derives from the scrubbed arguments, so a
	// title cut to length never leaves half a secret behind.
	var rawInput json.RawMessage
	var fallback string // the rendered arguments, when there is no argument object
	if len(req.RawArgs) > 0 && json.Valid(req.RawArgs) {
		rawInput = json.RawMessage(p.scrub(string(req.RawArgs)))
	} else {
		fallback = p.scrub(req.Args)
		rawInput, _ = json.Marshal(map[string]string{"command": fallback})
	}
	var args map[string]any
	json.Unmarshal(rawInput, &args)
	toolCall := map[string]any{
		"toolCallId": callID, "title": permissionTitle(req.Tool, args), "kind": ToolKind(req.Tool),
		"status": "pending", "rawInput": rawInput,
	}
	if content := startContent(req.Tool, args); len(content) > 0 {
		toolCall["content"] = content
	} else if fallback != "" {
		toolCall["content"] = []map[string]any{textContent(limitText(fallback))}
	}
	if locations := p.mapper.locations(args); len(locations) > 0 {
		toolCall["locations"] = locations
	}
	line, err := marshal(map[string]any{"sessionId": sessionID, "toolCall": toolCall, "options": permissionOptions})
	if err != nil {
		return tools.Deny, err
	}
	raw, err := p.conn.Call(ctx, "session/request_permission", json.RawMessage(p.scrub(string(line))))
	if err != nil {
		return tools.Deny, err
	}
	var res struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return tools.Deny, fmt.Errorf("bad permission response: %w", err)
	}
	if res.Outcome.Outcome == "cancelled" {
		return tools.Deny, context.Canceled // the registry words it as a cancellation, not a refusal
	}
	if res.Outcome.Outcome != "selected" {
		return tools.Deny, nil
	}
	switch res.Outcome.OptionID {
	case "allow_once":
		return tools.Allow, nil
	case "allow_always":
		return tools.AllowSession, nil
	case "reject_once":
		return tools.Deny, nil
	case "reject_always":
		p.mu.Lock()
		if p.rejected == nil {
			p.rejected = map[string]bool{}
		}
		p.rejected[req.Tool] = true
		p.mu.Unlock()
		return tools.Deny, nil
	}
	return tools.Deny, fmt.Errorf("Tool permission response used unknown option ID: %s", res.Outcome.OptionID)
}

func (p *permission) scrub(s string) string {
	if p.scrubJSON == nil {
		return s
	}
	return p.scrubJSON(s)
}

// permissionTitle is the dialog's one-line label: a command as typed, cut to 80
// characters, else the call's title.
func permissionTitle(tool string, args map[string]any) string {
	if tool == "bash" {
		if command := stringArg(args, "command"); command != "" {
			if runes := []rune(command); len(runes) > titleLimit {
				return string(runes[:titleLimit])
			}
			return command
		}
		return tool
	}
	return title(tool, args)
}
