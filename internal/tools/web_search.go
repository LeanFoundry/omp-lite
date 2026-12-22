package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/websearch"
)

// SearchDeps wires the web_search tool to configuration, credentials and the
// HTTP transport. Config and KeyFor supply the key of web_search.provider; the remaining
// fields are optional overrides for tests and non-default deployments.
type SearchDeps struct {
	Config     *config.Config
	KeyFor     func(ctx context.Context, provider string) (string, error)
	HTTPClient *http.Client

	HomeDir  string
	AgentDir string
	BaseURL  string
	Routes   []websearch.Route
	Progress func(websearch.Update)
}

const searchSchema = `{
  "type": "object",
  "properties": {
    "query": {"type": "string"},
    "recency": {"type": "string", "enum": ["day", "week", "month", "year"]},
    "limit": {"type": "integer", "minimum": 1, "maximum": 20},
    "max_tokens": {"type": "integer"},
    "temperature": {"type": "number"},
    "num_search_results": {"type": "integer"},
    "urls": {"type": "array", "items": {"type": "string"}, "maxItems": 20}
  },
  "required": ["query"],
  "additionalProperties": false
}`

type searchHandler struct {
	deps SearchDeps
}

func (h *searchHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:        "web_search",
		Label:       "Web Search",
		Description: "Search the web and return ranked results (title, URL, date, excerpt) through the search routes of the gateway configured in web_search.* in config.yml, or OMP agent/web-search.json when config.yml has no section. Routes fall back in order (perplexity/search, then parallel/search by default) on retryable errors. Returns sources, not a synthesized answer. Optional URLs are appended as query hints.",
		Schema:      searchSchema,
		Approval:    "read",
	}
}

type searchArgs struct {
	Query            string   `json:"query"`
	Recency          string   `json:"recency"`
	Limit            *int     `json:"limit"`
	MaxTokens        *int     `json:"max_tokens"`
	Temperature      *float64 `json:"temperature"`
	NumSearchResults *int     `json:"num_search_results"`
	URLs             []string `json:"urls"`
}

func (h *searchHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args searchArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("web_search: invalid arguments: %v", err), IsError: true}, nil
	}
	if strings.TrimSpace(args.Query) == "" {
		return agent.ToolResult{Content: "web_search: query is required", IsError: true}, nil
	}
	routes, err := h.routes()
	if err != nil {
		return agent.ToolResult{Content: "web_search: " + err.Error(), IsError: true}, nil
	}
	key, err := h.key(ctx)
	if err != nil {
		return agent.ToolResult{Content: "web_search: " + err.Error(), IsError: true}, nil
	}
	if key == "" {
		return agent.ToolResult{Content: fmt.Sprintf("web_search: no credential available for provider %q", h.provider()), IsError: true}, nil
	}
	client, err := websearch.NewClient(routes, key, h.deps.HTTPClient)
	if err != nil {
		return agent.ToolResult{Content: "web_search: " + err.Error(), IsError: true}, nil
	}
	client.Progress = h.deps.Progress
	if client.Progress == nil && tc != nil && tc.Progress != nil {
		client.Progress = func(u websearch.Update) { tc.Progress(u.Text) }
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, websearch.DefaultTimeout)
	defer cancel()
	response, err := client.Search(timeoutCtx, websearch.Params{
		Query:            args.Query,
		Recency:          args.Recency,
		Limit:            args.Limit,
		MaxTokens:        args.MaxTokens,
		Temperature:      args.Temperature,
		NumSearchResults: args.NumSearchResults,
		URLs:             args.URLs,
	})
	if err != nil {
		return agent.ToolResult{Content: "web_search: " + websearch.Redact(err.Error(), key), IsError: true}, nil
	}
	text := response.Text
	if text == "" {
		text = websearch.NoResultsText
	}
	return agent.ToolResult{Content: capOutput(tc, "web_search.txt", text, fetchMaxOutput)}, nil
}

func (h *searchHandler) routes() ([]websearch.Route, error) {
	if len(h.deps.Routes) > 0 {
		routes := append([]websearch.Route(nil), h.deps.Routes...)
		if err := websearch.ValidateRoutes(routes); err != nil {
			return nil, err
		}
		return routes, nil
	}
	if h.deps.Config != nil && h.deps.Config.Web.Configured {
		base := h.deps.Config.Web.BaseURL
		if base == "" {
			provider := h.provider()
			if p, ok := h.deps.Config.Providers[provider]; ok {
				base = p.BaseURL
			}
		}
		if base == "" {
			base = h.deps.Config.NativeGateway()
		}
		if len(h.deps.Config.Web.Models) > 0 {
			return websearch.BuildRoutes(h.deps.Config.Web.Models, base)
		}
		// A section without models keeps the route order of the env or web-search.json.
		if len(h.deps.Config.SearchRoutes()) > 0 {
			return websearch.BuildRoutes(h.deps.Config.SearchRoutes(), base)
		}
		return h.fileRoutes(base)
	}
	if h.deps.Config != nil && len(h.deps.Config.SearchRoutes()) > 0 {
		base := h.deps.BaseURL
		if base == "" {
			base = h.deps.Config.NativeGateway()
		}
		return websearch.BuildRoutes(h.deps.Config.SearchRoutes(), base)
	}
	base := h.deps.BaseURL
	if base == "" && h.deps.Config != nil {
		base = h.deps.Config.NativeGateway()
	}
	return h.fileRoutes(base)
}

// fileRoutes loads the routes of web-search.json, or the built-in order.
func (h *searchHandler) fileRoutes(base string) ([]websearch.Route, error) {
	if h.deps.AgentDir != "" {
		return websearch.LoadRoutesFromDir(h.deps.AgentDir, base)
	}
	return websearch.LoadRoutes(h.deps.HomeDir, base)
}

// provider is web_search.provider, the credential provider. Only a handler
// built without a Config has none.
func (h *searchHandler) provider() string {
	if h.deps.Config != nil && strings.TrimSpace(h.deps.Config.Web.Provider) != "" {
		return h.deps.Config.Web.Provider
	}
	return ""
}

func (h *searchHandler) key(ctx context.Context) (string, error) {
	provider := h.provider()
	if h.deps.KeyFor != nil {
		key, err := h.deps.KeyFor(ctx, provider)
		if err != nil {
			return "", fmt.Errorf("%s", websearch.Redact(err.Error(), key))
		}
		return strings.TrimSpace(key), nil
	}
	if h.deps.Config == nil {
		return "", fmt.Errorf("no %s credential resolver configured", provider)
	}
	key, _, err := h.deps.Config.APIKeyFor(ctx, provider, environFromOS(), nil)
	if err != nil {
		return "", fmt.Errorf("%s", websearch.Redact(err.Error(), key))
	}
	return strings.TrimSpace(key), nil
}

func environFromOS() map[string]string {
	entries := os.Environ()
	env := make(map[string]string, len(entries))
	for _, entry := range entries {
		if i := strings.IndexByte(entry, '='); i > 0 {
			env[entry[:i]] = entry[i+1:]
		}
	}
	return env
}

// RegisterSearch adds the web_search tool. The integrator calls it after
// RegisterDefaults, e.g.
//
//	tools.RegisterSearch(r, tools.SearchDeps{Config: cfg, KeyFor: keyFor, HTTPClient: client})
func RegisterSearch(r *Registry, deps SearchDeps) error {
	if r == nil {
		return fmt.Errorf("tools: nil registry")
	}
	if deps.Config == nil && deps.KeyFor == nil {
		return fmt.Errorf("tools: web_search needs Config or KeyFor")
	}
	if deps.Config != nil && !deps.Config.Web.Enabled {
		return nil
	}
	handler := &searchHandler{deps: deps}
	if deps.Config != nil && deps.Config.Web.Provider == "" {
		return r.Register(needsSetup(handler.Tool(), "web_search", "web_search:\n  provider: <name of a provider in models.yml>"))
	}
	return r.Register(handler)
}
