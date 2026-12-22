package websearch

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Parameter defaults and bounds shared by the engine and the tool schema.
const (
	DefaultLimit = 10
	MinLimit     = 1
	MaxLimit     = 20
)

var recencies = map[string]bool{"day": true, "week": true, "month": true, "year": true}

// Params is one search request. Numeric fields are pointers so an omitted
// value stays distinguishable from a supplied zero; that mirrors the
// extension's nullable parameters.
type Params struct {
	Query            string
	Recency          string
	Limit            *int
	MaxTokens        *int
	Temperature      *float64
	NumSearchResults *int
	URLs             []string
}

// EffectiveLimit applies the extension's limit rules: num_search_results
// wins over limit, a missing or non-positive value means 10, and the result is
// clamped to 1..20.
func EffectiveLimit(params Params) int {
	requested := params.NumSearchResults
	if requested == nil {
		requested = params.Limit
	}
	if requested == nil {
		return DefaultLimit
	}
	if *requested <= 0 {
		return DefaultLimit
	}
	limit := *requested
	if limit > MaxLimit {
		limit = MaxLimit
	}
	return limit
}

// HintedQuery appends optional URLs to the query as hints, not guaranteed
// retrieval.
func HintedQuery(params Params) string {
	urls := make([]string, 0, len(params.URLs))
	for _, item := range params.URLs {
		if item = strings.TrimSpace(item); item != "" {
			urls = append(urls, item)
		}
	}
	if len(urls) == 0 {
		return params.Query
	}
	return params.Query + "\n\nAlso analyze these URLs:\n" + strings.Join(urls, "\n")
}

// BuildRequest builds the JSON body for one route. The gateway's perplexity
// route takes the vendor's POST /search fields (query, max_results,
// search_recency_filter, max_tokens); the parallel route takes objective,
// search_queries, mode and advanced_settings.max_results. temperature is part
// of the tool schema for parity but neither gateway protocol carries it, so it
// is not sent.
func BuildRequest(route Route, params Params, limit int, now time.Time) ([]byte, error) {
	if !KnownModel(route.Model) {
		return nil, fmt.Errorf("websearch: unknown search route %q", route.Model)
	}
	if strings.TrimSpace(params.Query) == "" {
		return nil, fmt.Errorf("websearch: query is required")
	}
	if params.Recency != "" && !recencies[params.Recency] {
		return nil, fmt.Errorf("websearch: recency must be one of day, week, month, year")
	}
	if limit < MinLimit || limit > MaxLimit {
		return nil, fmt.Errorf("websearch: limit must be between %d and %d", MinLimit, MaxLimit)
	}
	hinted := HintedQuery(params)
	switch {
	case route.Model == ModelPerplexity:
		body := map[string]any{
			"model":       ModelPerplexity,
			"query":       hinted,
			"max_results": limit,
		}
		if params.Recency != "" {
			body["search_recency_filter"] = params.Recency
		}
		if params.MaxTokens != nil && *params.MaxTokens > 0 {
			body["max_tokens"] = *params.MaxTokens
		}
		return json.Marshal(body)
	case isParallel(route.Model):
		objective := hinted
		if params.Recency != "" {
			objective += "\nPrefer sources published within the past " + params.Recency +
				", relative to " + now.UTC().Format("2006-01-02") + "."
		}
		body := map[string]any{
			"model":          route.Model,
			"objective":      objective,
			"search_queries": []string{params.Query},
			"mode":           "fast",
			"advanced_settings": map[string]any{
				"max_results": limit,
			},
		}
		return json.Marshal(body)
	}
	return nil, fmt.Errorf("websearch: unknown search route %q", route.Model)
}
