package extension

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"omp-lite/internal/config"
	"omp-lite/internal/session"
)

// Host answers extension host_request frames. Every service is optional; an
// unset collaborator makes that service fail closed with an explicit error.
type Host struct {
	// Config supplies safe, non-secret configuration for config_read.
	Config *config.Config
	// KeyFor resolves a provider credential for credential_resolve. A returned
	// value is registered with the redactor before it crosses the pipe.
	KeyFor func(ctx context.Context, provider string) (string, error)
	// Artifacts appends extension output to the session artifact directory.
	// ctx is the context of the tool call that made the request, so a host
	// shared by several sessions can pick the calling one; a request that
	// names no call gets the host's own context.
	Artifacts func(ctx context.Context) *session.Artifacts
	// Metadata returns the session metadata map; ctx is as for Artifacts.
	Metadata func(ctx context.Context) map[string]any
	// Notify surfaces a user-visible notification.
	Notify func(message string)

	redactor Redactor
	mu       sync.Mutex
	denials  []string
	grants   []string
}

// Redactor returns the host-wide redactor. Credential values resolved for any
// extension are redacted from every extension's logs and errors.
func (h *Host) Redactor() *Redactor { return &h.redactor }

// Redact removes registered secrets from text.
func (h *Host) Redact(text string) string { return h.redactor.Redact(text) }

// RedactError keeps the error chain while removing registered secrets.
func (h *Host) RedactError(err error) error { return h.redactor.RedactError(err) }

// Resolve answers one host request. service is checked against the manifest's
// declared grants; undeclared calls are denied and recorded.
func (h *Host) Resolve(ctx context.Context, extName string, manifest *Manifest, service string, params json.RawMessage) (any, error) {
	record := fmt.Sprintf("%s: %s", extName, service)
	if !knownHostServices[service] {
		h.record(false, record)
		return nil, fmt.Errorf("unknown host service %q", service)
	}
	if !manifest.Granted(service) {
		h.record(false, record)
		return nil, fmt.Errorf("extension %q did not declare host service %q", extName, service)
	}
	h.record(true, record)
	switch service {
	case "config_read":
		return h.configRead(), nil
	case "credential_resolve":
		var req struct {
			Provider string `json:"provider"`
		}
		if err := parseParams(service, params, &req); err != nil {
			return nil, err
		}
		if req.Provider == "" {
			return nil, errors.New("credential_resolve needs a provider")
		}
		if h.KeyFor == nil {
			return nil, errors.New("credential resolution is not available on this host")
		}
		key, err := h.KeyFor(ctx, req.Provider)
		if err != nil {
			return nil, h.redactor.RedactError(err)
		}
		h.redactor.Add(key)
		return map[string]any{"provider": req.Provider, "apiKey": key}, nil
	case "artifact_append":
		var req struct {
			Name    string `json:"name"`
			Content string `json:"content"`
		}
		if err := parseParams(service, params, &req); err != nil {
			return nil, err
		}
		if req.Name == "" {
			return nil, errors.New("artifact_append needs a name")
		}
		var artifacts *session.Artifacts
		if h.Artifacts != nil {
			artifacts = h.Artifacts(ctx)
		}
		if artifacts == nil {
			return nil, errors.New("artifacts are not available on this host")
		}
		path, err := artifacts.Write(req.Name, h.redactor.Redact(req.Content))
		if err != nil {
			return nil, err
		}
		return map[string]any{"path": path}, nil
	case "notify":
		var req struct {
			Message string `json:"message"`
		}
		if err := parseParams(service, params, &req); err != nil {
			return nil, err
		}
		if h.Notify != nil && req.Message != "" {
			h.Notify(h.redactor.Redact(req.Message))
		}
		return map[string]any{}, nil
	case "session_metadata":
		if h.Metadata == nil {
			return map[string]any{}, nil
		}
		return h.Metadata(ctx), nil
	default:
		return nil, fmt.Errorf("host service %q is not implemented", service)
	}
}

// parseParams decodes a host request's params into req. Absent params leave req
// empty; params that are not a JSON object of the expected shape are malformed.
func parseParams(service string, params json.RawMessage, req any) error {
	if len(params) == 0 {
		return nil
	}
	if err := json.Unmarshal(params, req); err != nil {
		return fmt.Errorf("%s: malformed params: %w", service, err)
	}
	return nil
}

// configRead returns configuration that is safe to show an extension: paths
// and resolved role keys, never credentials or environment values.
func (h *Host) configRead() map[string]any {
	out := map[string]any{"approvalMode": "yolo"}
	if h.Config == nil {
		return out
	}
	out["paths"] = append([]string(nil), h.Config.Paths...)
	out["approvalMode"] = h.Config.ApprovalMode()
	out["defaultThinking"] = h.Config.DefaultThinking
	roles := map[string]string{}
	for _, role := range h.Config.ModelRoleNames() {
		if model, err := h.Config.ResolveRole(role); err == nil {
			roles[role] = model.Key
		}
	}
	out["modelRoles"] = roles
	out["unknownKeys"] = h.Config.UnknownKeys()
	return out
}

func (h *Host) record(granted bool, entry string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	records := &h.denials
	if granted {
		records = &h.grants
	}
	// each entry once: an extension can repeat a call for as long as it runs
	if i, found := slices.BinarySearch(*records, entry); !found {
		*records = slices.Insert(*records, i, entry)
	}
}

// Grants lists the host calls that were answered, sorted.
func (h *Host) Grants() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.grants...)
}

// Denials lists the host calls refused because the manifest did not declare
// the service, sorted.
func (h *Host) Denials() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.denials...)
}
