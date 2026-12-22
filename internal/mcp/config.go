// Package mcp implements the native MCP client: JSON-RPC 2.0 over stdio and
// streamable HTTP, tool discovery, calls with progress, and bounded shutdown.
// OAuth servers are skipped with a doctor note; no browser flow is invoked.
package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
)

// ProtocolVersion is the MCP revision this client speaks.
const ProtocolVersion = "2025-06-18"

// ClientName and ClientVersion identify this host during initialize.
const (
	ClientName    = "omp-lite"
	ClientVersion = "0.1.0"
)

// MaxFrameBytes bounds one MCP message (stdio line or HTTP body).
const MaxFrameBytes = 8 << 20

// DefaultToolCallTimeout bounds one tools/call when the server sets no
// timeout, as in omp.
const DefaultToolCallTimeout = 600 * time.Second

// MaxToolCallTimeout is the longest per-server timeout a config can set; a
// larger value is clamped so the millisecond conversion cannot overflow.
const MaxToolCallTimeout = 24 * time.Hour

// ConnectTimeout bounds initialization so an unreachable server cannot stall
// agent startup.
const ConnectTimeout = 10 * time.Second

// Server is one runnable mcp.json entry.
type Server struct {
	Name    string
	Type    string // stdio | http
	Command string
	Args    []string
	Env     map[string]string
	Cwd     string
	URL     string
	Headers map[string]string
	Timeout time.Duration
	// OriginLocked headers are literal and never sent to another origin.
	OriginLocked bool
}

// Note is a manifest entry the client refuses or skips, surfaced by doctor and
// the extension inventory. State is ok | skip | warn.
type Note struct {
	Server  string
	State   string
	Message string
}

// DisplayURL is a server URL as messages and reports show it: scheme and host
// only, with an ellipsis when something was left out. Userinfo, path and query
// can all carry keys.
func DisplayURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "…"
	}
	shown := u.Scheme + "://" + u.Host
	if u.User != nil || strings.TrimPrefix(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		shown += "/…"
	}
	return shown
}

// ConfigPath returns <agent dir>/mcp.json.
func ConfigPath(agentDir string) string {
	return filepath.Join(agentDir, "mcp.json")
}

// Load reads mcpServers from path. A missing file is not an error. A name in
// the top-level disabledServers list is skipped, as in omp. Other top-level
// keys are ignored; an unknown server key is refused.
func Load(path string) ([]Server, []Note, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	var doc struct {
		Servers         map[string]json.RawMessage `json:"mcpServers"`
		DisabledServers json.RawMessage            `json:"disabledServers"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&doc); err != nil {
		return nil, nil, fmt.Errorf("mcp.json: %w", err)
	}
	// omp ignores a disabledServers value that is not an array, and any
	// non-string element in it.
	disabled := map[string]bool{}
	var disabledList []any
	if json.Unmarshal(doc.DisabledServers, &disabledList) == nil {
		for _, item := range disabledList {
			if name, ok := item.(string); ok {
				disabled[name] = true
			}
		}
	}
	names := make([]string, 0, len(doc.Servers))
	for name := range doc.Servers {
		names = append(names, name)
	}
	sort.Strings(names)
	var servers []Server
	var notes []Note
	for _, name := range names {
		if disabled[name] {
			notes = append(notes, Note{Server: name, State: "skip", Message: "disabled"})
			continue
		}
		server, note := parseServer(name, doc.Servers[name])
		if note != nil {
			notes = append(notes, *note)
			continue
		}
		servers = append(servers, server)
	}
	return servers, notes, nil
}

// entry is the accepted subset of one mcpServers row. Keys OMP understands but
// this host does not implement are accepted and ignored, except auth/oauth
// which make the server unrunnable here and produce a skip note.
type entry struct {
	Type            string            `json:"type"`
	Command         string            `json:"command"`
	Args            []string          `json:"args"`
	Env             map[string]string `json:"env"`
	Cwd             string            `json:"cwd"`
	URL             string            `json:"url"`
	Headers         map[string]string `json:"headers"`
	Enabled         *bool             `json:"enabled"`
	Timeout         int               `json:"timeout"`
	OAuth           json.RawMessage   `json:"oauth"`
	Auth            json.RawMessage   `json:"auth"`
	RequestIDFormat string            `json:"requestIdFormat"`
	Instructions    *bool             `json:"instructions"`
	Platforms       []string          `json:"platforms"`
	EnvPolicy       string            `json:"envPolicy"`
	EnvLiteralKeys  []string          `json:"envLiteralKeys"`
	HeaderPolicy    string            `json:"headerPolicy"`
}

// authEnabled reports whether an oauth/auth value asks for a flow. JSON
// false, null, an empty string, "none", and "false" explicitly disable it;
// an object or a non-empty string (such as "oauth") enables it.
func authEnabled(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var flag bool
	if err := json.Unmarshal(raw, &flag); err == nil {
		return flag
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		switch strings.ToLower(strings.TrimSpace(text)) {
		case "", "none", "false", "off", "no":
			return false
		}
		return true
	}
	var null any
	if err := json.Unmarshal(raw, &null); err == nil && null == nil {
		return false
	}
	return true
}

func parseServer(name string, raw json.RawMessage) (Server, *Note) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var e entry
	if err := dec.Decode(&e); err != nil {
		return Server{}, &Note{Server: name, State: "warn", Message: "invalid entry: " + err.Error()}
	}
	if e.Enabled != nil && !*e.Enabled {
		return Server{}, &Note{Server: name, State: "skip", Message: "disabled"}
	}
	if authEnabled(e.OAuth) || authEnabled(e.Auth) {
		return Server{}, &Note{Server: name, State: "skip", Message: "authentication is not implemented; skipped (set oauth/auth off or supply a token header)"}
	}
	if len(e.Platforms) > 0 && !platformAllowed(e.Platforms) {
		return Server{}, &Note{Server: name, State: "skip", Message: "not enabled for this platform"}
	}
	e.Command, e.Cwd, e.URL = expandVars(e.Command), expandVars(e.Cwd), expandVars(e.URL)
	for i, arg := range e.Args {
		e.Args[i] = expandVars(arg)
	}
	transport := e.Type
	if transport == "" {
		transport = "stdio"
	}
	if e.Command != "" && e.URL != "" {
		return Server{}, &Note{Server: name, State: "warn", Message: `both "command" and "url" are set`}
	}
	server := Server{Name: name, Type: transport, Command: e.Command, Args: e.Args, Cwd: e.Cwd, URL: e.URL, Headers: e.Headers}
	if e.Timeout > 0 {
		server.Timeout = MaxToolCallTimeout
		if e.Timeout < int(MaxToolCallTimeout/time.Millisecond) {
			server.Timeout = time.Duration(e.Timeout) * time.Millisecond
		}
	}
	switch transport {
	case "stdio":
		if e.Command == "" {
			return Server{}, &Note{Server: name, State: "warn", Message: `stdio server requires a "command"`}
		}
		if e.URL != "" {
			return Server{}, &Note{Server: name, State: "warn", Message: `stdio server must not set "url"`}
		}
		env, err := expandEnv(e.Env)
		if err != nil {
			return Server{}, &Note{Server: name, State: "warn", Message: err.Error()}
		}
		server.Env = env
	case "http":
		if e.URL == "" {
			return Server{}, &Note{Server: name, State: "warn", Message: `http server requires a "url"`}
		}
		if e.Command != "" {
			return Server{}, &Note{Server: name, State: "warn", Message: `http server must not set "command"`}
		}
		// As in omp, origin-locked headers are taken literally.
		server.OriginLocked = e.HeaderPolicy == "origin-locked"
		if !server.OriginLocked {
			headers, err := expandHeaders(e.Headers)
			if err != nil {
				return Server{}, &Note{Server: name, State: "warn", Message: err.Error()}
			}
			server.Headers = headers
		}
	case "sse":
		return Server{}, &Note{Server: name, State: "skip", Message: "legacy SSE transport is not implemented; use type http"}
	default:
		return Server{}, &Note{Server: name, State: "warn", Message: fmt.Sprintf("unknown server type %q", transport)}
	}
	return server, nil
}

// expandHeaders and expandEnv expand variables in each value. `!command` values
// are refused: this host never runs a shell to resolve configuration.
func expandHeaders(headers map[string]string) (map[string]string, error) {
	if headers == nil {
		return nil, nil
	}
	out := make(map[string]string, len(headers))
	for key, value := range headers {
		if strings.HasPrefix(strings.TrimSpace(value), "!") {
			return nil, fmt.Errorf("header %s: shell command values are not supported", key)
		}
		out[key] = expandVars(value)
	}
	return out, nil
}

func expandEnv(env map[string]string) (map[string]string, error) {
	if env == nil {
		return nil, nil
	}
	out := make(map[string]string, len(env))
	for key, value := range env {
		if strings.HasPrefix(strings.TrimSpace(value), "!") {
			return nil, fmt.Errorf("env %s: shell command values are not supported", key)
		}
		out[key] = expandVars(value)
	}
	return out, nil
}

// varRef is ${VAR} or ${VAR:-default}, as omp reads them.
var varRef = regexp.MustCompile(`\$\{([^}:]+)(:-[^}]*)?\}`)

// expandVars expands from the host environment. A default applies when the
// variable is unset or empty; without one an unset variable stays literal.
func expandVars(value string) string {
	return varRef.ReplaceAllStringFunc(value, func(ref string) string {
		parts := varRef.FindStringSubmatch(ref)
		resolved, ok := os.LookupEnv(parts[1])
		switch {
		case ok && (parts[2] == "" || resolved != ""):
			return resolved
		case parts[2] != "":
			return parts[2][len(":-"):]
		}
		return ref
	})
}

func platformAllowed(platforms []string) bool {
	// mcp.json lists Node's process.platform values: linux, darwin, win32.
	current := runtime.GOOS
	if current == "windows" {
		current = "win32"
	}
	for _, p := range platforms {
		if p == current {
			return true
		}
	}
	return false
}
