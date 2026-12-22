package websearch

import (
	"encoding/json"
	"testing"
	"time"
)

func decodeBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, body)
	}
	return out
}

func TestBuildPerplexityRequest(t *testing.T) {
	params := Params{
		Query:       "native core",
		Recency:     "week",
		MaxTokens:   new(120),
		Temperature: new(0.2),
		URLs:        []string{"https://example.test/a", " ", "https://example.test/b"},
	}
	body, err := BuildRequest(Route{Model: ModelPerplexity, BaseURL: testBase}, params, 7, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	fields := decodeBody(t, body)
	if fields["model"] != ModelPerplexity {
		t.Errorf("model = %v", fields["model"])
	}
	query, _ := fields["query"].(string)
	if query != "native core\n\nAlso analyze these URLs:\nhttps://example.test/a\nhttps://example.test/b" {
		t.Errorf("query = %q", query)
	}
	if fields["max_results"] != float64(7) {
		t.Errorf("max_results = %v", fields["max_results"])
	}
	if fields["search_recency_filter"] != "week" {
		t.Errorf("recency = %v", fields["search_recency_filter"])
	}
	if fields["max_tokens"] != float64(120) {
		t.Errorf("max_tokens = %v", fields["max_tokens"])
	}
	for _, unwanted := range []string{"num_results", "temperature"} {
		if _, ok := fields[unwanted]; ok {
			t.Errorf("unexpected %q in perplexity body", unwanted)
		}
	}
}

func TestBuildParallelRequest(t *testing.T) {
	now := time.Date(2026, 12, 5, 23, 59, 0, 0, time.FixedZone("x", 3600))
	params := Params{
		Query:   "native core",
		Recency: "month",
		URLs:    []string{"https://example.test/hint"},
	}
	body, err := BuildRequest(Route{Model: ModelParallel, BaseURL: testBase}, params, 3, now)
	if err != nil {
		t.Fatal(err)
	}
	fields := decodeBody(t, body)
	if fields["model"] != ModelParallel {
		t.Errorf("model = %v", fields["model"])
	}
	objective, _ := fields["objective"].(string)
	want := "native core\n\nAlso analyze these URLs:\nhttps://example.test/hint\nPrefer sources published within the past month, relative to 2026-12-05."
	if objective != want {
		t.Errorf("objective = %q, want %q", objective, want)
	}
	queries, _ := fields["search_queries"].([]any)
	if len(queries) != 1 || queries[0] != "native core" {
		t.Errorf("search_queries = %v", queries)
	}
	if fields["mode"] != "fast" {
		t.Errorf("mode = %v", fields["mode"])
	}
	advanced, _ := fields["advanced_settings"].(map[string]any)
	if advanced["max_results"] != float64(3) {
		t.Errorf("advanced_settings = %v", advanced)
	}
}

func TestBuildRequestRecencyWithoutDateText(t *testing.T) {
	body, err := BuildRequest(Route{Model: ModelParallel, BaseURL: testBase}, Params{Query: "q"}, 10, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	fields := decodeBody(t, body)
	if fields["objective"] != "q" {
		t.Errorf("objective = %v", fields["objective"])
	}
}

func TestBuildRequestValidation(t *testing.T) {
	if _, err := BuildRequest(Route{Model: ModelPerplexity, BaseURL: testBase}, Params{}, 10, time.Now()); err == nil {
		t.Error("empty query accepted")
	}
	if _, err := BuildRequest(Route{Model: ModelPerplexity, BaseURL: testBase}, Params{Query: "q", Recency: "hour"}, 10, time.Now()); err == nil {
		t.Error("invalid recency accepted")
	}
	if _, err := BuildRequest(Route{Model: ModelPerplexity, BaseURL: testBase}, Params{Query: "q"}, 21, time.Now()); err == nil {
		t.Error("limit above 20 accepted")
	}
	if _, err := BuildRequest(Route{Model: "other", BaseURL: testBase}, Params{Query: "q"}, 10, time.Now()); err == nil {
		t.Error("unknown model accepted")
	}
}

func TestEffectiveLimit(t *testing.T) {
	cases := []struct {
		name   string
		params Params
		want   int
	}{
		{"default", Params{}, 10},
		{"limit", Params{Limit: new(4)}, 4},
		{"clamp low", Params{Limit: new(0)}, 10},
		{"clamp negative", Params{Limit: new(-3)}, 10},
		{"clamp high", Params{Limit: new(21)}, 20},
		{"num wins", Params{Limit: new(4), NumSearchResults: new(2)}, 2},
		{"num high", Params{NumSearchResults: new(99)}, 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EffectiveLimit(tc.params); got != tc.want {
				t.Errorf("EffectiveLimit = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestEndpoint(t *testing.T) {
	base := Route{BaseURL: "https://gateway.example.test/"}
	if got := Endpoint(Route{Model: ModelPerplexity, BaseURL: base.BaseURL}); got != "https://gateway.example.test/perplexity/search" {
		t.Errorf("perplexity endpoint = %q", got)
	}
	if got := Endpoint(Route{Model: ModelParallel, BaseURL: base.BaseURL}); got != "https://gateway.example.test/parallel/v1/search" {
		t.Errorf("parallel endpoint = %q", got)
	}
}
