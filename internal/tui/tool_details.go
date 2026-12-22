package tui

import (
	"fmt"
	"regexp"
	"strings"
)

// base64Run matches the long opaque payloads image reads and truncated tool
// output inline. Replacing them keeps details useful without flooding the
// terminal with pages of encoding.
var base64Run = regexp.MustCompile(`[A-Za-z0-9+/=]{400,}`)

// compactToolResult replaces long base64 runs with their size.
func compactToolResult(content string) string {
	return base64Run.ReplaceAllStringFunc(content, func(match string) string {
		return fmt.Sprintf("[base64 %d bytes]", len(match))
	})
}

// toolDetailRows lists the facts a tool result cannot show compactly: saved
// paths, model, provider, role, and accumulated usage. Base64 payloads never
// appear.
func toolDetailRows(rt *Runtime) []row {
	if rt == nil {
		return []row{{kind: rowInfo, text: "details unavailable"}}
	}
	var lines []string
	model := "unknown"
	if rt.ModelName != nil {
		if name := strings.TrimSpace(rt.ModelName()); name != "" {
			model = name
		}
	}
	lines = append(lines, "model "+model)
	if provider, rest, ok := strings.Cut(model, "/"); ok && provider != "" {
		lines = append(lines, "provider "+provider+" · model-id "+rest)
	}
	if rt.RoleName != nil {
		if role := strings.TrimSpace(rt.RoleName()); role != "" {
			lines = append(lines, "role "+role)
		}
	}
	if rt.Session != nil {
		header := rt.Session.Header()
		lines = append(lines, "session "+header.ID)
		if header.Cwd != "" {
			lines = append(lines, "cwd "+header.Cwd)
		}
		lines = append(lines, "transcript "+rt.Session.Path())
		lines = append(lines, "artifacts "+rt.Session.Dir()+"/artifacts")
		if totals, err := rt.Session.Usage(); err != nil {
			lines = append(lines, "usage unavailable: "+err.Error())
		} else {
			lines = append(lines, fmt.Sprintf("usage in %s · out %s · cache-read %s · cache-write %s",
				formatTokens(totals.InputTokens), formatTokens(totals.OutputTokens),
				formatTokens(totals.CacheReadTokens), formatTokens(totals.CacheWriteTokens)))
		}
	}
	rows := make([]row, 0, len(lines))
	for _, line := range lines {
		rows = append(rows, row{kind: rowInfo, text: line})
	}
	return rows
}
