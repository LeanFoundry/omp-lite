package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"omp-lite/internal/agent"
	"omp-lite/internal/tools"
)

// ToolPrefix names MCP tools in the registry.
const ToolPrefix = "mcp__"

// MaxResultBytes caps one tool result sent to the model; the rest goes to a
// session artifact when one is available.
const MaxResultBytes = 256 << 10

// MaxToolNameLength is the longest registry tool name strict provider APIs
// accept (`^[a-zA-Z0-9_-]{1,64}$`).
const MaxToolNameLength = 64

// Manager owns every connected MCP server for one session.
type Manager struct {
	Path    string
	Clients []*Client
	Notes   []Note
}

// Open loads path and connects every runnable server. A failed connection is
// recorded as a warn note and does not abort the session or hide other servers.
func Open(ctx context.Context, path string) *Manager {
	m := &Manager{Path: path}
	servers, notes, err := Load(path)
	if err != nil {
		m.Notes = append(m.Notes, Note{State: "warn", Message: err.Error()})
		return m
	}
	m.Notes = append(m.Notes, notes...)
	clients := make([]*Client, len(servers))
	errs := make([]error, len(servers))
	var wg sync.WaitGroup
	for i := range servers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			client, connectErr := Connect(ctx, servers[i])
			if connectErr != nil {
				errs[i] = connectErr
				return
			}
			clients[i] = client
		}(i)
	}
	wg.Wait()
	for i := range servers {
		switch {
		case errs[i] != nil:
			m.Notes = append(m.Notes, Note{Server: servers[i].Name, State: "warn", Message: errs[i].Error()})
		case clients[i] == nil:
			continue
		default:
			m.Clients = append(m.Clients, clients[i])
			note := Note{Server: servers[i].Name, State: "ok", Message: fmt.Sprintf("%d tools", len(clients[i].Tools()))}
			if clients[i].Warning != "" {
				note.State = "warn"
				note.Message += "; " + clients[i].Warning
			}
			m.Notes = append(m.Notes, note)
		}
	}
	sort.Slice(m.Clients, func(i, j int) bool { return m.Clients[i].Server.Name < m.Clients[j].Server.Name })
	return m
}

// Handlers returns the registry name -> handler map, resolving collisions
// deterministically with a numeric suffix.
func (m *Manager) Handlers() map[string]*Handler {
	out := make(map[string]*Handler)
	for _, client := range m.Clients {
		for _, tool := range client.Tools() {
			base := RegistryToolName(client.Server.Name, tool.Name)
			name := base
			for suffix := 2; out[name] != nil; suffix++ {
				name = capToolName(base + "_" + strconv.Itoa(suffix))
			}
			out[name] = &Handler{client: client, tool: tool, name: name}
		}
	}
	return out
}

// Register adds every discovered MCP tool to reg and returns the registry
// names added, sorted. A tool the registry rejects is skipped with a warn note,
// so one bad tool does not abort startup or hide the others.
func (m *Manager) Register(reg *tools.Registry) ([]string, error) {
	if reg == nil {
		return nil, nil
	}
	handlers := m.Handlers()
	all := make([]string, 0, len(handlers))
	for name := range handlers {
		all = append(all, name)
	}
	sort.Strings(all)
	names := make([]string, 0, len(all))
	for _, name := range all {
		if err := reg.Register(handlers[name]); err != nil {
			m.Notes = append(m.Notes, Note{
				Server:  handlers[name].client.Server.Name,
				State:   "warn",
				Message: fmt.Sprintf("tool %q skipped: %v", name, err),
			})
			continue
		}
		names = append(names, name)
	}
	return names, nil
}

// Close shuts every server down at once, so the 2 s grace of a server that
// ignores stdin EOF is not paid per server. It returns the first error in
// client order.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	errs := make([]error, len(m.Clients))
	var wg sync.WaitGroup
	for i, client := range m.Clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = client.Close()
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// RegistryToolName is the deterministic registry key for one MCP tool.
func RegistryToolName(server, tool string) string {
	return capToolName(ToolPrefix + sanitize(server) + "__" + sanitize(tool))
}

// capToolName shortens an over-long name to MaxToolNameLength: a readable
// prefix plus an 8-character base-36 hash of the full name, as omp does.
func capToolName(name string) string {
	if len(name) <= MaxToolNameLength {
		return name
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	hash := strconv.FormatUint(h.Sum64(), 36)
	if len(hash) > 8 {
		hash = hash[:8]
	}
	return name[:MaxToolNameLength-len(hash)-1] + "_" + hash
}

func sanitize(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "tool"
	}
	return b.String()
}

// Handler adapts one MCP tool to the native registry.
type Handler struct {
	client *Client
	tool   Tool
	name   string
}

// Tool returns the discovered contract. The approval tier is always write: a
// server's annotations are its own unverified claims.
func (h *Handler) Tool() agent.Tool {
	return agent.Tool{
		Name:        h.name,
		Label:       h.tool.Name,
		Description: h.tool.Description,
		Schema:      string(h.tool.Schema),
		Approval:    "write",
	}
}

// Execute calls the server and maps a transport failure to IsError. Progress
// notifications stream into the tool context.
func (h *Handler) Execute(ctx context.Context, args json.RawMessage, tc *tools.Context) (agent.ToolResult, error) {
	var progress func(string)
	if tc != nil {
		progress = tc.Progress
	}
	var onProgress func(Progress)
	if progress != nil {
		onProgress = func(p Progress) {
			text := formatProgress(p)
			if text != "" {
				progress(text)
			}
		}
	}
	result, err := h.client.Call(ctx, h.tool.Name, args, onProgress)
	if err != nil {
		// The server's error message is as large as it likes, so it is capped too.
		message := fmt.Sprintf("mcp %s: %v", h.client.Server.Name, err)
		return agent.ToolResult{Content: capResult(tc, h.name, message), IsError: true}, nil
	}
	return agent.ToolResult{Content: capResult(tc, h.name, result.Content), IsError: result.IsError}, nil
}

// capResult keeps the first MaxResultBytes of content and spills the whole text
// to a session artifact when one is available.
func capResult(tc *tools.Context, name, content string) string {
	if len(content) <= MaxResultBytes {
		return content
	}
	cut := MaxResultBytes
	for cut > 0 && !utf8.RuneStart(content[cut]) {
		cut--
	}
	note := fmt.Sprintf("\n\n… output truncated at %d bytes", MaxResultBytes)
	if tc != nil && tc.Artifacts != nil {
		if rel, err := tc.Artifacts.Write(name+".txt", content); err == nil {
			note += "; full output is in " + tc.Artifacts.Abs(rel)
		} else {
			note += fmt.Sprintf(" (could not write artifact: %v)", err)
		}
	}
	return content[:cut] + note
}

func formatProgress(p Progress) string {
	label := ""
	if p.Message != "" {
		label = p.Message
	}
	if p.Total != nil && *p.Total > 0 {
		percent := int(p.Value / *p.Total * 100)
		count := fmt.Sprintf("%.0f/%.0f", p.Value, *p.Total)
		if label != "" {
			return fmt.Sprintf("%s (%s, %d%%)", label, count, percent)
		}
		return fmt.Sprintf("%s (%d%%)", count, percent)
	}
	if label != "" {
		return label
	}
	return fmt.Sprintf("%.0f", p.Value)
}
