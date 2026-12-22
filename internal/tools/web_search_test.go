package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omp-lite/internal/config"
	"omp-lite/internal/websearch"
)

func registerSearch(t *testing.T, deps SearchDeps) *Registry {
	t.Helper()
	if deps.KeyFor == nil && deps.Config == nil {
		deps.KeyFor = func(context.Context, string) (string, error) { return "test-key", nil }
	}
	r := NewRegistry()
	if err := RegisterSearch(r, deps); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRegisterSearchToolSchema(t *testing.T) {
	r := registerSearch(t, SearchDeps{KeyFor: func(context.Context, string) (string, error) { return "k", nil }})
	tools := r.Tools()
	if len(tools) != 1 || tools[0].Name != "web_search" {
		t.Fatalf("tools = %+v", tools)
	}
	if tools[0].Approval != "read" {
		t.Errorf("approval = %q", tools[0].Approval)
	}
	var schema struct {
		Type       string                    `json:"type"`
		Required   []string                  `json:"required"`
		Properties map[string]map[string]any `json:"properties"`
		Additional *bool                     `json:"additionalProperties"`
	}
	if err := json.Unmarshal([]byte(tools[0].Schema), &schema); err != nil {
		t.Fatal(err)
	}
	if schema.Type != "object" || len(schema.Required) != 1 || schema.Required[0] != "query" {
		t.Errorf("schema = %+v", schema)
	}
	for _, name := range []string{"query", "recency", "limit", "max_tokens", "temperature", "num_search_results", "urls"} {
		if _, ok := schema.Properties[name]; !ok {
			t.Errorf("missing property %q", name)
		}
	}
	if len(schema.Properties) != 7 {
		t.Errorf("properties = %v", schema.Properties)
	}
	if schema.Additional == nil || *schema.Additional {
		t.Errorf("additionalProperties = %v", schema.Additional)
	}
	if recency := schema.Properties["recency"]["enum"]; recency == nil {
		t.Errorf("recency has no enum")
	}
	if limit := schema.Properties["limit"]; limit["minimum"] != float64(1) || limit["maximum"] != float64(20) {
		t.Errorf("limit schema = %v", limit)
	}
}

func TestRegisterSearchRejectsMissingDeps(t *testing.T) {
	if err := RegisterSearch(NewRegistry(), SearchDeps{}); err == nil {
		t.Error("registration without Config or KeyFor succeeded")
	}
	if err := RegisterSearch(nil, SearchDeps{KeyFor: func(context.Context, string) (string, error) { return "k", nil }}); err == nil {
		t.Error("nil registry accepted")
	}
}

func TestWebSearchToolSuccess(t *testing.T) {
	var path, auth, body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		auth = r.Header.Get("Authorization")
		data, _ := io.ReadAll(r.Body)
		body = string(data)
		_, _ = w.Write([]byte(`{"results":[{"title":"Native core","url":"https://example.test/n","snippet":"native excerpt","date":"2026-12-01"}]}`))
	}))
	defer server.Close()
	r := registerSearch(t, SearchDeps{
		KeyFor:     func(context.Context, string) (string, error) { return "tool-key", nil },
		HTTPClient: server.Client(),
		Routes:     []websearch.Route{{Model: websearch.ModelPerplexity, BaseURL: server.URL}},
	})
	result := callTool(t, r, "web_search", map[string]any{
		"query":   "native",
		"limit":   2,
		"recency": "week",
		"urls":    []string{"https://example.test/hint"},
	}, &Context{})
	if result.IsError {
		t.Fatalf("web_search failed: %s", result.Content)
	}
	if !strings.Contains(result.Content, "1. Native core — https://example.test/n") || !strings.Contains(result.Content, "native excerpt") {
		t.Errorf("content = %q", result.Content)
	}
	if path != "/perplexity/search" || auth != "Bearer tool-key" {
		t.Errorf("path=%q auth=%q", path, auth)
	}
	for _, want := range []string{`"max_results":2`, `"search_recency_filter":"week"`, "Also analyze these URLs"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q: %s", want, body)
		}
	}
}

func TestWebSearchToolReportsProgressToTheToolContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"title":"T","url":"https://example.test/t","snippet":"s"}]}`))
	}))
	defer server.Close()
	r := registerSearch(t, SearchDeps{
		HTTPClient: server.Client(),
		Routes:     []websearch.Route{{Model: websearch.ModelPerplexity, BaseURL: server.URL}},
	})
	var progress []string
	result := callTool(t, r, "web_search", map[string]any{"query": "q"}, &Context{Progress: func(text string) { progress = append(progress, text) }})
	if result.IsError {
		t.Fatalf("web_search failed: %s", result.Content)
	}
	if len(progress) == 0 || !strings.Contains(progress[0], "Searching with ") {
		t.Fatalf("progress = %q", progress)
	}
}

func TestWebSearchToolSchemaValidation(t *testing.T) {
	r := registerSearch(t, SearchDeps{KeyFor: func(context.Context, string) (string, error) { return "k", nil }})
	for name, args := range map[string]any{
		"missing query": map[string]any{"limit": 5},
		"limit high":    map[string]any{"query": "q", "limit": 21},
		"limit low":     map[string]any{"query": "q", "limit": 0},
		"bad recency":   map[string]any{"query": "q", "recency": "hour"},
		"too many urls": map[string]any{"query": "q", "urls": make([]string, 21)},
	} {
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		result, err := r.Call(context.Background(), "web_search", raw, &Context{})
		if err != nil {
			t.Fatalf("%s: internal error: %v", name, err)
		}
		if !result.IsError || !strings.Contains(result.Content, "invalid arguments") {
			t.Errorf("%s: result = %+v", name, result)
		}
	}
}

func TestWebSearchToolInvalidConfigFileSurfaces(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".omp", "agent", "lite", "web-search.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"models":["nope"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	r := registerSearch(t, SearchDeps{
		HomeDir: home,
		KeyFor:  func(context.Context, string) (string, error) { return "k", nil },
	})
	result := callTool(t, r, "web_search", map[string]any{"query": "q"}, &Context{})
	if !result.IsError || !strings.Contains(result.Content, "invalid") {
		t.Fatalf("result = %+v", result)
	}
}

func TestWebSearchToolMissingKey(t *testing.T) {
	r := registerSearch(t, SearchDeps{KeyFor: func(context.Context, string) (string, error) { return "", nil }})
	result := callTool(t, r, "web_search", map[string]any{"query": "q"}, &Context{})
	if !result.IsError || !strings.Contains(result.Content, "no credential") {
		t.Fatalf("result = %+v", result)
	}
}

func TestWebSearchToolKeyError(t *testing.T) {
	r := registerSearch(t, SearchDeps{KeyFor: func(context.Context, string) (string, error) {
		return "", errors.New("credential store unavailable")
	}})
	result := callTool(t, r, "web_search", map[string]any{"query": "q"}, &Context{})
	if !result.IsError || !strings.Contains(result.Content, "credential store unavailable") {
		t.Fatalf("result = %+v", result)
	}
}

func TestWebSearchToolCapsLargeResults(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("TEMP", t.TempDir())
	snippet := strings.Repeat("excerpt line\n", 40000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		data, _ := json.Marshal(map[string]any{"results": []map[string]any{{"title": "T", "url": "https://example.test/t", "snippet": snippet}}})
		_, _ = w.Write(data)
	}))
	defer server.Close()
	r := registerSearch(t, SearchDeps{
		KeyFor:     func(context.Context, string) (string, error) { return "k", nil },
		HTTPClient: server.Client(),
		Routes:     []websearch.Route{{Model: websearch.ModelPerplexity, BaseURL: server.URL}},
	})
	result := callTool(t, r, "web_search", map[string]any{"query": "q"}, testContext(t))
	if result.IsError || len(result.Content) > fetchMaxOutput+512 || !strings.Contains(result.Content, "output truncated") {
		t.Fatalf("result = %d bytes, error %v", len(result.Content), result.IsError)
	}
}

func TestWebSearchToolNoResults(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer server.Close()
	r := registerSearch(t, SearchDeps{
		KeyFor:     func(context.Context, string) (string, error) { return "k", nil },
		HTTPClient: server.Client(),
		Routes:     []websearch.Route{{Model: websearch.ModelPerplexity, BaseURL: server.URL}},
	})
	result := callTool(t, r, "web_search", map[string]any{"query": "q"}, &Context{})
	if result.IsError || result.Content != "No results." {
		t.Fatalf("result = %+v", result)
	}
}

func TestWebSearchSectionWithoutModelsKeepsTheFileRoutes(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".omp", "agent", "lite", "web-search.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"models":["parallel/search"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Web: config.WebConfig{Configured: true, BaseURL: "https://search.example"}}
	h := &searchHandler{deps: SearchDeps{Config: cfg, HomeDir: home}}
	routes, err := h.routes()
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 1 || routes[0].Model != websearch.ModelParallel {
		t.Fatalf("routes = %+v, want the web-search.json order (parallel only)", routes)
	}
	cfg.Web.Models = []string{websearch.ModelPerplexity}
	routes, err = h.routes()
	if err != nil || len(routes) != 1 || routes[0].Model != websearch.ModelPerplexity {
		t.Fatalf("explicit models: routes = %+v, err = %v", routes, err)
	}
}
