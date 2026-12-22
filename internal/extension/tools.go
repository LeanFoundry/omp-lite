package extension

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"omp-lite/internal/agent"
	"omp-lite/internal/tools"
)

// ToolPrefix names extension tools in the registry. The extension name is part
// of the name so two extensions may declare the same tool name.
const ToolPrefix = "ext__"

// Handler adapts one manifest-declared tool to the native registry.
type Handler struct {
	instance *Instance
	tool     Tool
	// registryName is the ext__<extension>__<tool> key the model sees.
	registryName string
}

// Tool returns the static contract from the manifest.
func (h *Handler) Tool() agent.Tool {
	return agent.Tool{
		Name:        h.registryName,
		Label:       h.tool.Label,
		Description: h.tool.Description,
		Schema:      string(h.tool.Schema),
		Approval:    h.tool.Approval,
	}
}

// Execute forwards the call to the extension. A crash, startup failure, or
// malformed manifest is an IsError result, never a host error.
func (h *Handler) Execute(ctx context.Context, args json.RawMessage, tc *tools.Context) (agent.ToolResult, error) {
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	if !json.Valid(args) {
		return agent.ToolResult{Content: "invalid tool arguments: not valid JSON", IsError: true}, nil
	}
	var progress func(string)
	if tc != nil {
		progress = tc.Progress
	}
	content, isErr, err := h.instance.Call(ctx, h.tool.Name, args, progress)
	if err != nil {
		return agent.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	return agent.ToolResult{Content: content, IsError: isErr}, nil
}

// RegisterTools adds every manifest-declared tool to reg and returns the
// registry names it added. A failed registration is returned to the caller so
// the host can report it instead of silently hiding a tool.
func RegisterTools(reg *tools.Registry, loader *Loader) ([]string, error) {
	if reg == nil || loader == nil {
		return nil, nil
	}
	var added []string
	for _, inst := range loader.Instances {
		for _, tool := range inst.Manifest.Tools {
			name := RegistryToolName(inst.Manifest.Name, tool.Name)
			handler := &Handler{instance: inst, tool: tool, registryName: name}
			if err := reg.Register(handler); err != nil {
				return added, fmt.Errorf("extension %q tool %q: %w", inst.Manifest.Name, tool.Name, err)
			}
			added = append(added, name)
		}
	}
	sort.Strings(added)
	return added, nil
}

// RegistryToolName is the deterministic registry key for one extension tool.
// A name over maxToolNameLen, the limit providers enforce, is cut and ends in a
// hash of the full name so two long names stay distinct.
func RegistryToolName(extensionName, toolName string) string {
	name := ToolPrefix + sanitizeName(extensionName) + "__" + sanitizeName(toolName)
	if len(name) <= maxToolNameLen {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return name[:maxToolNameLen-9] + "_" + hex.EncodeToString(sum[:4])
}

// maxToolNameLen is the longest tool name providers accept.
const maxToolNameLen = 64

func sanitizeName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}
