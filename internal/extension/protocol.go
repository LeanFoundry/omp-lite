// Package extension runs native extension executables over the JSON-lines
// contract pinned by protocol/extension.schema.json. It never starts a
// JavaScript runtime: a .ts command is a manifest error surfaced by the
// inventory and the loader.
package extension

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

// ProtocolVersion is the `initialize` version this host speaks.
const ProtocolVersion = 1

// MaxFrameBytes bounds one JSON line. A larger line ends the extension
// connection instead of growing the host's memory without limit.
const MaxFrameBytes = 4 << 20

// maxLogLines bounds the extension's own log ring kept for diagnostics.
const maxLogLines = 200

// ServerError is the error body of a host reply.
type ServerError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Frame is one protocol line. Unset fields are omitted, so one type encodes
// host requests, extension replies, and host replies.
type Frame struct {
	Type    string          `json:"type"`
	Version int             `json:"version,omitempty"`
	Request string          `json:"requestId,omitempty"`
	CallID  string          `json:"callId,omitempty"`
	Tools   []Tool          `json:"tools,omitempty"`
	Name    string          `json:"name,omitempty"`
	Args    json.RawMessage `json:"arguments,omitempty"`
	Text    string          `json:"text,omitempty"`
	Content string          `json:"content,omitempty"`
	IsError *bool           `json:"isError,omitempty"`
	Event   string          `json:"event,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Service string          `json:"service,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Level   string          `json:"level,omitempty"`
	Message string          `json:"message,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

// Tool is one `register_tools` entry and the manifest's declared tool shape.
type Tool struct {
	Name        string          `json:"name"`
	Label       string          `json:"label,omitempty"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"`
	Approval    string          `json:"approval"`
}

// Manifest is a validated extension manifest.
type Manifest struct {
	Name            string   `json:"name"`
	Version         string   `json:"version"`
	ProtocolVersion int      `json:"protocolVersion"`
	Command         string   `json:"command"`
	Events          []string `json:"events,omitempty"`
	HostServices    []string `json:"hostServices,omitempty"`
	Tools           []Tool   `json:"tools,omitempty"`
}

// Known event names. A manifest may subscribe only to these.
var knownEvents = map[string]bool{
	"session_start":    true,
	"session_shutdown": true,
	"agent_start":      true,
	"agent_end":        true,
	"turn_start":       true,
	"turn_end":         true,
	"tool_call":        true,
	"tool_result":      true,
	"compaction":       true,
}

// Known host services. A manifest may request only these, and an undeclared
// request is denied at call time.
var knownHostServices = map[string]bool{
	"config_read":        true,
	"credential_resolve": true,
	"artifact_append":    true,
	"notify":             true,
	"session_metadata":   true,
}

// ParseManifest strictly decodes and validates one manifest. Unknown keys,
// unknown events/services, and a JavaScript command are errors.
func ParseManifest(raw []byte) (Manifest, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("malformed manifest: %w", err)
	}
	// More() reports false before a stray "]" or "}", so look for any token.
	if _, err := dec.Token(); err != io.EOF {
		return Manifest{}, errors.New("malformed manifest: trailing data")
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// Validate checks the manifest fields the host relies on.
func (m *Manifest) Validate() error {
	if !manifestNamePattern(m.Name) {
		return fmt.Errorf("invalid name %q (expected ^[a-z][a-z0-9-]*$)", m.Name)
	}
	if strings.TrimSpace(m.Version) == "" {
		return errors.New("version is required")
	}
	if m.ProtocolVersion != ProtocolVersion {
		return fmt.Errorf("protocolVersion %d is not supported (host speaks %d)", m.ProtocolVersion, ProtocolVersion)
	}
	if strings.TrimSpace(m.Command) == "" {
		return errors.New("command is required")
	}
	if isJavaScript(m.Command) {
		return fmt.Errorf("command '%s' is a JavaScript module; native omp runs executable extensions only", m.Command)
	}
	if filepath.IsAbs(m.Command) {
		return fmt.Errorf("command %q must be relative to the manifest directory", m.Command)
	}
	if cleaned := filepath.Clean(m.Command); cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return fmt.Errorf("command %q must stay below the manifest directory", m.Command)
	}
	for _, event := range m.Events {
		if !knownEvents[event] {
			return fmt.Errorf("unknown event %q", event)
		}
	}
	for _, service := range m.HostServices {
		if !knownHostServices[service] {
			return fmt.Errorf("unknown host service %q", service)
		}
	}
	seen := make(map[string]bool, len(m.Tools))
	for i := range m.Tools {
		tool := &m.Tools[i]
		if !toolNamePattern(tool.Name) {
			return fmt.Errorf("tool %q: invalid name (expected ^[a-z][a-z0-9_]*$)", tool.Name)
		}
		if strings.TrimSpace(tool.Description) == "" {
			return fmt.Errorf("tool %q: description is required", tool.Name)
		}
		if seen[tool.Name] {
			return fmt.Errorf("tool %q is declared twice", tool.Name)
		}
		seen[tool.Name] = true
		if strings.TrimSpace(tool.Approval) == "" {
			return fmt.Errorf("tool %q: approval is required", tool.Name)
		}
		switch tool.Approval {
		case "read", "write", "shell":
		default:
			return fmt.Errorf("tool %q: approval %q must be read, write, or shell", tool.Name, tool.Approval)
		}
		var schema map[string]any
		if err := json.Unmarshal(tool.Schema, &schema); err != nil || schema == nil {
			return fmt.Errorf("tool %q: schema must be a JSON object", tool.Name)
		}
		if kind, has := schema["type"]; has && kind != "object" {
			return fmt.Errorf("tool %q: schema type must be \"object\"", tool.Name)
		}
	}
	return nil
}

// Subscribed reports whether the manifest subscribes to event.
func (m *Manifest) Subscribed(event string) bool {
	for _, name := range m.Events {
		if name == event {
			return true
		}
	}
	return false
}

// Granted reports whether the manifest declares service.
func (m *Manifest) Granted(service string) bool {
	for _, name := range m.HostServices {
		if name == service {
			return true
		}
	}
	return false
}

// isJavaScript reports whether a command names a JS/TS module rather than a
// native executable. The check runs on the manifest text before any stat, so
// a missing `.ts` file still gets the migration notice.
func isJavaScript(command string) bool {
	switch strings.ToLower(filepath.Ext(command)) {
	case ".ts", ".tsx", ".js", ".mjs", ".cjs", ".mts", ".cts":
		return true
	}
	return false
}

func manifestNamePattern(name string) bool {
	if name == "" || name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

func toolNamePattern(name string) bool {
	if name == "" || name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

// encode marshals one frame as a single JSON line.
func encode(f Frame) ([]byte, error) {
	line, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

// errorBody builds the JSON error object for a host reply.
func errorBody(code, message string) json.RawMessage {
	raw, _ := json.Marshal(ServerError{Code: code, Message: message})
	return raw
}
