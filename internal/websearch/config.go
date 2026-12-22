// Package websearch implements the native web_search engine: route
// configuration, gateway request builders, response parsing, retries and
// route fallback. It does not depend on the tool registry; internal/tools
// registers web_search on top of it.
package websearch

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const (
	// ModelPerplexity and ModelParallel are the default routes, in fallback
	// order. A gateway may name its Parallel route parallel/<anything>.
	ModelPerplexity = "perplexity/search"
	ModelParallel   = "parallel/search"

	// MaxConfigBytes caps OMP agent/web-search.json.
	MaxConfigBytes = 1 << 20
)

// KnownModel reports whether a full route name can be used.
func KnownModel(model string) bool {
	return model == ModelPerplexity || isParallel(model)
}

func isParallel(model string) bool {
	name, ok := strings.CutPrefix(model, "parallel/")
	return ok && name != ""
}

// Route is one ordered search backend: a model name and the absolute gateway
// base URL that serves it.
type Route struct {
	Model   string
	BaseURL string
}

// routeToken trims a configured route and expands the "perplexity" and
// "parallel" aliases to the full route names.
func routeToken(raw string) string {
	token := strings.TrimSpace(raw)
	switch token {
	case "perplexity":
		return ModelPerplexity
	case "parallel":
		return ModelParallel
	}
	return token
}

// BuildRoutes expands a config.yml web_search.models token list into ordered
// routes on base. "perplexity" and "parallel" are accepted aliases for the
// full route names models.yml uses.
func BuildRoutes(models []string, base string) ([]Route, error) {
	if len(models) == 0 {
		models = defaultModels()
	}
	normalized := normalizeBase(base)
	routes := make([]Route, 0, len(models))
	seen := make(map[string]bool, len(models))
	for _, raw := range models {
		token := routeToken(raw)
		if !KnownModel(token) {
			return nil, fmt.Errorf("websearch: unknown search route %q", raw)
		}
		if seen[token] {
			continue
		}
		seen[token] = true
		routes = append(routes, Route{Model: token, BaseURL: normalized})
	}
	if err := ValidateRoutes(routes); err != nil {
		return nil, err
	}
	return routes, nil
}

// LoadRoutes reads <home>/.omp/agent/lite/web-search.json, whose models accept
// the same aliases as config.yml. A missing file selects
// the built-in routes on defaultBase. An unreadable or invalid file is an
// error the caller surfaces to the model; it never falls back silently.
func LoadRoutes(home, defaultBase string) ([]Route, error) {
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	if home == "" {
		return LoadRoutesFromDir("", defaultBase)
	}
	return LoadRoutesFromDir(filepath.Join(home, ".omp", "agent"), defaultBase)
}

// LoadRoutesFromDir reads web-search.json directly from an agent directory.
// It is the OMP_AGENT_DIR-aware form of LoadRoutes.
func LoadRoutesFromDir(dir, defaultBase string) ([]Route, error) {
	base := normalizeBase(defaultBase)
	if dir == "" {
		return routesFor(defaultModels(), base), nil
	}
	path := filepath.Join(dir, "lite", "web-search.json")
	data, err := readBounded(path, MaxConfigBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return routesFor(defaultModels(), base), nil
		}
		return nil, fmt.Errorf("websearch: %w", err)
	}
	var payload struct {
		Models  []string `json:"models"`
		BaseURL string   `json:"base_url"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("websearch: cannot read valid JSON from %s: %w", path, err)
	}
	if len(payload.Models) == 0 {
		return nil, invalidModels(path)
	}
	models := make([]string, 0, len(payload.Models))
	seen := make(map[string]bool, len(payload.Models))
	for _, raw := range payload.Models {
		model := routeToken(raw)
		if !KnownModel(model) {
			return nil, invalidModels(path)
		}
		if !seen[model] {
			seen[model] = true
			models = append(models, model)
		}
	}
	if payload.BaseURL != "" {
		validated, err := validateBaseURL(payload.BaseURL, true)
		if err != nil {
			return nil, fmt.Errorf("websearch: %s: base_url: %w", path, err)
		}
		base = validated
	}
	return routesFor(models, base), nil
}

func defaultModels() []string {
	return []string{ModelPerplexity, ModelParallel}
}

func routesFor(models []string, base string) []Route {
	routes := make([]Route, 0, len(models))
	for _, model := range models {
		routes = append(routes, Route{Model: model, BaseURL: base})
	}
	return routes
}

func invalidModels(path string) error {
	return fmt.Errorf("websearch: invalid %s: set models to a fallback-ordered list from %s", path, strings.Join(defaultModels(), ", "))
}

func readBounded(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, limit)
	}
	return data, nil
}

// normalizeBase resolves a configured gateway base to an absolute http(s) URL
// and strips the OpenAI "/v1" suffix that models.yml appends to provider base
// URLs; search routes live at the gateway root.
func normalizeBase(raw string) string {
	return strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(raw), "/"), "/v1")
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validateBaseURL(raw string, httpsOnly bool) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if !parsed.IsAbs() || parsed.Host == "" {
		return "", fmt.Errorf("must be an absolute URL, got %q", raw)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
	case "http":
		if httpsOnly {
			return "", fmt.Errorf("must use https, got %q", raw)
		}
	default:
		return "", fmt.Errorf("unsupported scheme %q", parsed.Scheme)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
		return "", fmt.Errorf("must not carry query, fragment, or credentials")
	}
	return raw, nil
}

// Endpoint is the absolute URL of a route.
func Endpoint(route Route) string {
	base := strings.TrimRight(route.BaseURL, "/")
	if isParallel(route.Model) {
		return base + "/parallel/v1/search"
	}
	return base + "/perplexity/search"
}

// ValidateRoutes rejects an empty list or a route outside the two supported
// kinds, and validates each base URL. The bearer key travels on every route,
// so http is accepted only for a loopback host (httptest, local proxies); file
// overrides are https.
func ValidateRoutes(routes []Route) error {
	if len(routes) == 0 {
		return errors.New("websearch: no routes configured")
	}
	for _, route := range routes {
		if !KnownModel(route.Model) {
			return fmt.Errorf("websearch: unknown search route %q", route.Model)
		}
		if route.BaseURL == "" {
			return errors.New("websearch: no gateway address: set web_search.baseUrl in config.yml, or web_search.provider to a provider in models.yml that has one")
		}
		validated, err := validateBaseURL(route.BaseURL, false)
		if err != nil {
			return fmt.Errorf("websearch: route %s: %w", route.Model, err)
		}
		if parsed, _ := url.Parse(validated); strings.EqualFold(parsed.Scheme, "http") && !isLoopbackHost(parsed.Hostname()) {
			return fmt.Errorf("websearch: route %s: must use https unless the host is loopback, got %q", route.Model, validated)
		}
	}
	return nil
}
