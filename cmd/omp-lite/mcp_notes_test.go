package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omp-lite/internal/agent"
	"omp-lite/internal/tools"
)

type namedHandler string

func (h namedHandler) Tool() agent.Tool {
	return agent.Tool{Name: string(h), Schema: `{"type":"object"}`}
}

func (h namedHandler) Execute(context.Context, json.RawMessage, *tools.Context) (agent.ToolResult, error) {
	return agent.ToolResult{}, nil
}

// mcpScript is a stdio MCP server that answers initialize and tools/list with
// one tool named "echo", then waits for stdin to close.
const mcpScript = `
reply() { printf '{"jsonrpc":"2.0","id":%s,"result":%s}\n' "$1" "$2"; }
idof() { printf '%s' "$1" | sed 's/.*"id": *\("[^"]*"\|[0-9]*\).*/\1/'; }
read -r line; reply "$(idof "$line")" '{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"s","version":"1"}}'
read -r line
read -r line; reply "$(idof "$line")" '{"tools":[{"name":"echo","inputSchema":{"type":"object"}}]}'
cat >/dev/null
`

// TestRegisterMCPPrintsTheNoteOfASkippedTool checks that a tool the registry
// rejects does not abort startup and that its warn note is printed after Register.
func TestRegisterMCPPrintsTheNoteOfASkippedTool(t *testing.T) {
	dir := t.TempDir()
	doc, err := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"srv": map[string]any{"type": "stdio", "command": "sh", "args": []string{"-c", mcpScript}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mcp.json"), doc, 0o644); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	a := &app{tools: tools.NewRegistry(), err: &stderr}
	if err := a.tools.Register(namedHandler("mcp__srv__echo")); err != nil {
		t.Fatal(err)
	}
	if err := a.registerMCP(context.Background(), dir); err != nil {
		t.Fatalf("registerMCP = %v, want a skipped tool not to abort startup", err)
	}
	defer a.mcp.Close()
	if got := stderr.String(); !strings.Contains(got, "omp-lite: mcp srv:") || !strings.Contains(got, "mcp__srv__echo") || !strings.Contains(got, "skipped") {
		t.Fatalf("stderr = %q, want a warn note for the skipped tool", got)
	}
}
