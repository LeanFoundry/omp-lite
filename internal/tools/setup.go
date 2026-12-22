package tools

import (
	"context"
	"encoding/json"
	"fmt"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
)

// setupHandler stands in for a tool whose gateway is not configured, so a new
// user finds the tool and learns how to turn it on.
type setupHandler struct {
	tool    agent.Tool
	message string
}

// needsSetup returns tool as a stand-in that only answers with its setup
// steps: the config.yml example and the guide section named anchor. It does
// nothing else, so it needs no approval.
func needsSetup(tool agent.Tool, anchor, example string) Handler {
	tool.Description += " Not set up yet: a call only returns the setup steps for the user."
	tool.Approval = "read"
	return &setupHandler{tool: tool, message: fmt.Sprintf(
		"%s is not set up. Tell the user to add this to ~/.omp/agent/config.yml and restart omp-lite:\n\n%s\n\nGuide: %s#%s",
		tool.Name, example, config.GuideURL, anchor)}
}

func (h *setupHandler) Tool() agent.Tool { return h.tool }

func (h *setupHandler) Execute(context.Context, json.RawMessage, *Context) (agent.ToolResult, error) {
	return agent.ToolResult{Content: h.message, IsError: true}, nil
}
