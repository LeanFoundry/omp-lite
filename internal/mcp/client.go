package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Tool is one discovered MCP tool.
type Tool struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

// Progress is one server progress update.
type Progress struct {
	Value   float64
	Total   *float64
	Message string
}

// ServerInfo is the peer identity reported during initialize.
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// maxRestarts bounds how often a dying stdio server is started again within
// restartWindow, as omp does, so one that exits at once cannot loop.
const (
	maxRestarts   = 5
	restartWindow = 30 * time.Second
)

// Client is one initialized MCP server connection.
type Client struct {
	Server   Server
	Info     ServerInfo
	Protocol string
	// Warning is set when discovery kept only part of the server's tools.
	Warning string

	tools []Tool

	// mu guards tr, closed and restarts, and serialises restarts.
	mu       sync.Mutex
	tr       transport
	closed   bool
	restarts []time.Time
	// life ends at Close, which cuts a restart in progress short.
	life context.Context
	end  context.CancelFunc

	// noTools is set when the server's capabilities omit "tools".
	noTools bool
}

// Connect starts the transport and performs initialize, the initialized
// notification, and paginated tool discovery. The whole handshake is bounded
// by ConnectTimeout as well as the caller's context.
func Connect(ctx context.Context, server Server) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("mcp %s: %w", server.Name, err)
	}
	connectCtx, cancel := context.WithTimeout(ctx, ConnectTimeout)
	defer cancel()
	var tr transport
	var err error
	switch server.Type {
	case "stdio":
		tr, err = startStdio(server)
	case "http":
		tr = newHTTPTransport(server)
	default:
		return nil, fmt.Errorf("mcp %s: unsupported transport %q", server.Name, server.Type)
	}
	if err != nil {
		return nil, err
	}
	c := &Client{Server: server, tr: tr}
	c.life, c.end = context.WithCancel(context.Background())
	if err := c.initialize(connectCtx); err != nil {
		_ = tr.Close()
		return nil, fmt.Errorf("mcp %s: %w", server.Name, err)
	}
	if c.noTools { // omp lists tools only when the server declares the capability
		return c, nil
	}
	if err := c.discoverTools(connectCtx); err != nil {
		_ = tr.Close()
		return nil, fmt.Errorf("mcp %s: %w", server.Name, err)
	}
	return c, nil
}

func (c *Client) initialize(ctx context.Context) error {
	params := map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": ClientName, "version": ClientVersion},
	}
	raw, err := c.tr.Call(ctx, "initialize", params, nil)
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	var result struct {
		ProtocolVersion string                     `json:"protocolVersion"`
		Capabilities    map[string]json.RawMessage `json:"capabilities"`
		ServerInfo      ServerInfo                 `json:"serverInfo"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("initialize: malformed result: %w", err)
	}
	if result.ProtocolVersion == "" {
		return errors.New("initialize: server returned no protocolVersion")
	}
	c.Protocol = result.ProtocolVersion
	_, hasTools := result.Capabilities["tools"]
	c.noTools = !hasTools
	c.Info = result.ServerInfo
	if http, ok := c.tr.(*httpTransport); ok {
		http.setProtocol(result.ProtocolVersion)
	}
	if err := c.tr.Notify(ctx, "notifications/initialized", map[string]any{}); err != nil {
		return fmt.Errorf("initialized notification: %w", err)
	}
	return nil
}

// live returns the transport for the next call. A stdio server whose process
// ended is started and initialized again first. The call that was in flight
// when it ended is not replayed, as in omp: the server may have run it.
func (c *Client) live(ctx context.Context) (transport, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	old, ok := c.tr.(*stdioTransport)
	if !ok || c.closed || old.Err() == nil {
		return c.tr, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now()
	c.restarts = slices.DeleteFunc(c.restarts, func(at time.Time) bool { return now.Sub(at) >= restartWindow })
	if len(c.restarts) >= maxRestarts {
		return nil, fmt.Errorf("mcp %s: restarted %d times within %s, not starting it again yet: %w%s",
			c.Server.Name, maxRestarts, restartWindow, old.Err(), old.stderrSuffix())
	}
	c.restarts = append(c.restarts, now)
	_ = old.Close() // reap the child and what it started
	ctx, cancel := context.WithTimeout(ctx, ConnectTimeout)
	defer cancel()
	defer context.AfterFunc(c.life, cancel)()
	tr, err := startStdio(c.Server)
	if err != nil {
		return nil, err
	}
	if err := (&Client{Server: c.Server, tr: tr}).initialize(ctx); err != nil {
		_ = tr.Close()
		return nil, fmt.Errorf("mcp %s: restart: %w", c.Server.Name, err)
	}
	c.tr = tr
	return tr, nil
}

// discoverTools lists tools with cursor pagination, bounded so a broken
// server cannot loop the host.
func (c *Client) discoverTools(ctx context.Context) error {
	cursor := ""
	seen := map[string]bool{}
	for range 20 {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.tr.Call(ctx, "tools/list", params, nil)
		if err != nil {
			return fmt.Errorf("tools/list: %w", err)
		}
		var result struct {
			Tools []struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				InputSchema json.RawMessage `json:"inputSchema"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			return fmt.Errorf("tools/list: malformed result: %w", err)
		}
		for _, tool := range result.Tools {
			if tool.Name == "" || seen[tool.Name] {
				continue
			}
			seen[tool.Name] = true
			// The registry accepts only an object schema; a boolean, array or
			// string schema from a server must not abort startup.
			var schema map[string]any
			if json.Unmarshal(tool.InputSchema, &schema) != nil || schema == nil {
				tool.InputSchema = json.RawMessage(`{"type":"object"}`)
			}
			c.tools = append(c.tools, Tool{
				Name:        tool.Name,
				Description: tool.Description,
				Schema:      tool.InputSchema,
			})
		}
		cursor = result.NextCursor
		if cursor == "" {
			break
		}
	}
	if cursor != "" {
		c.Warning = "tools/list: discovery truncated after 20 pages"
	}
	sort.Slice(c.tools, func(i, j int) bool { return c.tools[i].Name < c.tools[j].Name })
	return nil
}

// Tools returns the discovered tools sorted by name.
func (c *Client) Tools() []Tool {
	out := make([]Tool, len(c.tools))
	copy(out, c.tools)
	return out
}

// CallResult is one tool call's outcome.
type CallResult struct {
	Content string
	IsError bool
}

// Call invokes one tool, streaming progress notifications.
func (c *Client) Call(ctx context.Context, name string, args json.RawMessage, onProgress func(Progress)) (CallResult, error) {
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	// Keep the raw JSON so integers above 2^53 reach the server unrounded.
	if !json.Valid(args) {
		return CallResult{}, errors.New("invalid tool arguments: not valid JSON")
	}
	var callback ProgressFunc
	if onProgress != nil {
		callback = func(value float64, total *float64, message string) {
			onProgress(Progress{Value: value, Total: total, Message: message})
		}
	}
	tr, err := c.live(ctx)
	if err != nil {
		return CallResult{}, err
	}
	timeout := c.Server.Timeout
	if timeout <= 0 {
		timeout = DefaultToolCallTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	raw, err := tr.Call(ctx, "tools/call", map[string]any{"name": name, "arguments": args}, callback)
	if err != nil {
		return CallResult{}, err
	}
	var result struct {
		Content []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			MimeType string          `json:"mimeType"`
			Data     string          `json:"data"`
			URI      string          `json:"uri"`
			Resource json.RawMessage `json:"resource"`
		} `json:"content"`
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return CallResult{}, fmt.Errorf("tools/call: malformed result: %w", err)
	}
	var parts []string
	for _, part := range result.Content {
		switch part.Type {
		case "text":
			parts = append(parts, part.Text)
		case "image":
			parts = append(parts, fmt.Sprintf("[image: %s]", part.MimeType))
		case "audio":
			parts = append(parts, fmt.Sprintf("[audio: %s]", part.MimeType))
		case "resource", "resource_link":
			if part.URI != "" {
				parts = append(parts, fmt.Sprintf("[resource: %s]", part.URI))
			} else if len(part.Resource) > 0 {
				parts = append(parts, string(part.Resource))
			}
		default:
			if part.Text != "" {
				parts = append(parts, part.Text)
			}
		}
	}
	content := strings.Join(parts, "\n")
	if content == "" && len(result.StructuredContent) > 0 {
		content = string(result.StructuredContent)
	}
	return CallResult{Content: content, IsError: result.IsError}, nil
}

// PID returns the stdio child pid, or 0 for HTTP transports. Tests use it to
// prove shutdown leaves no orphan; the host does not need it.
func (c *Client) PID() int {
	type pidder interface{ Pid() int }
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.tr.(pidder); ok {
		return p.Pid()
	}
	return 0
}

// Close shuts the transport down and reaps a stdio child.
func (c *Client) Close() error {
	if c.end != nil {
		c.end()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.tr == nil {
		return nil
	}
	return c.tr.Close()
}

// WaitFor polls until cond is true or the deadline passes. Tests use it; the
// host itself never adds scheduler-dependent sleeps.
func (c *Client) WaitFor(ctx context.Context, cond func() bool) error {
	for {
		if cond() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}
