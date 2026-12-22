package modeldiscovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"omp-lite/internal/config"
)

// fetchTimeout is omp's DEFAULT_OPENAI_COMPATIBLE_DISCOVERY_TIMEOUT_MS.
const fetchTimeout = 10 * time.Second

// maxBody caps a /models response; omp-lite reads it whole.
const maxBody = 32 << 20

// errNoRoutes means the catalog lacks the api-routes table commandcode needs.
var errNoRoutes = errors.New("models.json has no commandcode api routes; regenerate it with scripts/gen-models-catalog.ts")

// entry is one /models record: a JSON object with a non-empty string id.
type entry map[string]any

// fetchEntries ports omp's fetchOpenAICompatibleModels transport: GET
// <base>/models with an optional bearer key, then the tolerant envelope.
func fetchEntries(ctx context.Context, hc *http.Client, base, key string) ([]entry, error) {
	base = strings.TrimSuffix(strings.TrimSpace(base), "/")
	if base == "" {
		return nil, errors.New("missing base URL for /models")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/models", nil)
	if err != nil {
		return nil, fmt.Errorf("bad /models URL: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach /models: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("GET /models returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("could not read /models: %w", err)
	}
	if len(body) > maxBody {
		return nil, fmt.Errorf("GET /models returned more than %d MiB", maxBody>>20)
	}
	var payload any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, errors.New("GET /models returned invalid JSON")
	}
	entries, ok := extractEntries(payload)
	if !ok {
		return nil, errors.New("GET /models returned no model list")
	}
	return entries, nil
}

// extractEntries accepts a top-level array or an object whose data, models,
// result or items holds one, recursively. Array items without a non-empty
// string id (or with a name that is neither a string nor null) are dropped.
func extractEntries(node any) ([]entry, bool) {
	switch v := node.(type) {
	case []any:
		entries := []entry{}
		for _, item := range v {
			obj, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if id, ok := obj["id"].(string); !ok || id == "" {
				continue
			}
			if name, present := obj["name"]; present && name != nil {
				if _, isString := name.(string); !isString {
					continue
				}
			}
			entries = append(entries, entry(obj))
		}
		return entries, true
	case map[string]any:
		for _, key := range []string{"data", "models", "result", "items"} {
			if candidate, present := v[key]; present {
				if entries, ok := extractEntries(candidate); ok {
					return entries, true
				}
			}
		}
	}
	return nil, false
}

// number is omp's toNumber: a finite JSON number or a numeric string.
func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(n), 64); err == nil && strings.TrimSpace(n) != "" {
			return f, true
		}
	}
	return 0, false
}

// positive is omp's toPositiveNumber with a zero fallback; a value int cannot
// hold (+Inf, 1e20) is zero too.
func positive(v any) int {
	if n, ok := number(v); ok && n > 0 && n < math.MaxInt64 {
		return int(n)
	}
	return 0
}

// defaults is the row omp's fetch builds before a provider maps it.
func (e entry) defaults(base string) config.DiscoveredModel {
	id := e["id"].(string)
	d := config.DiscoveredModel{
		ID:      id,
		Name:    id,
		API:     "openai-completions",
		BaseURL: base,
		Input:   []string{"text"},
	}
	if name, ok := e["name"].(string); ok && name != "" {
		d.Name = name
	}
	if r, ok := e["reasoning"].(bool); ok {
		d.Reasoning = r
	} else if r, ok := e["supports_reasoning"].(bool); ok {
		d.Reasoning = r
	}
	return d
}

// modelName is omp's toModelName.
func (e entry) modelName(fallback string) string {
	if name, ok := e["name"].(string); ok && strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	return fallback
}

// finish dedupes rows by id (the last wins) and sorts them by id.
func finish(rows []config.DiscoveredModel) []config.DiscoveredModel {
	byID := make(map[string]config.DiscoveredModel, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}
	out := make([]config.DiscoveredModel, 0, len(byID))
	for _, r := range byID {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// fetchGeneric lists a provider omp maps with mapWithBundledReference: the
// entry's name and limits over the defaults. The bundled reference's other
// facts reach the row when SetDiscovered merges it into the catalog.
func fetchGeneric(ctx context.Context, hc *http.Client, base, key string) ([]config.DiscoveredModel, error) {
	entries, err := fetchEntries(ctx, hc, base, key)
	if err != nil {
		return nil, err
	}
	base = strings.TrimSuffix(strings.TrimSpace(base), "/")
	rows := make([]config.DiscoveredModel, 0, len(entries))
	for _, e := range entries {
		d := e.defaults(base)
		d.Name = e.modelName(d.Name)
		d.ContextWindow = positive(e["context_length"])
		d.MaxTokens = positive(e["max_completion_tokens"])
		rows = append(rows, d)
	}
	return finish(rows), nil
}

// fetchCommandCode is omp's commandCodeModelManagerOptions mapping: the api
// comes from the catalog's api-routes table, rows carry no reasoning flag and
// no output limit.
func fetchCommandCode(ctx context.Context, hc *http.Client, base, key string, cat *config.ModelCatalog) ([]config.DiscoveredModel, error) {
	if cat == nil {
		return nil, errNoRoutes
	}
	if _, ok := cat.APIRoutes["commandcode"]; !ok {
		return nil, errNoRoutes
	}
	basePath, discoveryURL := commandCodeURLs(base)
	entries, err := fetchEntries(ctx, hc, discoveryURL, key)
	if err != nil {
		return nil, err
	}
	rows := make([]config.DiscoveredModel, 0, len(entries))
	for _, e := range entries {
		d := e.defaults(discoveryURL)
		d.Name = e.modelName(d.Name)
		d.API = "openai-completions"
		if api, _ := cat.RouteAPI("commandcode", d.ID); api == "anthropic-messages" || api == "openai-responses" {
			d.API = api
		}
		if d.API == "anthropic-messages" {
			d.BaseURL = basePath
		}
		d.Reasoning = false
		d.ContextWindow = positive(e["context_length"])
		rows = append(rows, d)
	}
	return finish(rows), nil
}
