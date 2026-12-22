package config

import (
	"context"
	"strings"
	"testing"
)

const testCatalog = `{"version":1,"generatedAt":"2026-12-07T00:00:00Z","source":"test",
"providers":{"fireworks":[{"id":"deepseek-v4.1-flash","api":"openai-completions","baseUrl":"https://api.fireworks.ai/inference/v1",
"cost":{"input":0.3,"output":1.2,"cacheRead":0.006,"cacheWrite":0},"contextWindow":1048576,"maxTokens":384000,
"reasoning":true,"thinking":{"mode":"effort","efforts":["low","high","max"]}}]},
"references":{"deepseek-v4.1-flash":"fireworks/deepseek-v4.1-flash"},"aliases":{},"suffixes":["-free",":free"]}`

func TestModelCatalogPricesConfiguredModels(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "models.yml", `providers:
  acme:
    baseUrl: https://example.test/v1
    api: openai-completions
    models:
      - id: fast/deepseek-v4.1-flash
      - id: DeepSeek-V4.1-Flash:free
      - id: priced/deepseek-v4.1-flash
        contextWindow: 1000
        cost: {input: 1, output: 2}
      - id: "@gw/deepseek-v4.1-flash"
`))
	if err != nil {
		t.Fatal(err)
	}
	cat, err := LoadModelCatalog(write(t, dir, "models.json", testCatalog))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(cat)

	for _, id := range []string{"fast/deepseek-v4.1-flash", "DeepSeek-V4.1-Flash:free"} {
		m, err := cfg.Resolve("acme/" + id)
		if err != nil {
			t.Fatal(err)
		}
		want := CostConfig{Input: 0.3, Output: 1.2, CacheRead: 0.006}
		if m.Cost != want || m.ContextWindow != 1048576 || m.MaxTokens != 384000 {
			t.Fatalf("%s = cost %+v ctx %d max %d", id, m.Cost, m.ContextWindow, m.MaxTokens)
		}
	}
	m, err := cfg.Resolve("acme/priced/deepseek-v4.1-flash")
	if err != nil {
		t.Fatal(err)
	}
	if m.Cost != (CostConfig{Input: 1, Output: 2}) || m.ContextWindow != 1000 || m.MaxTokens != 384000 {
		t.Fatalf("declared values overridden: %+v", m)
	}
	m, err = cfg.Resolve("acme/@gw/deepseek-v4.1-flash")
	if err != nil {
		t.Fatal(err)
	}
	if m.Cost != (CostConfig{}) {
		t.Fatalf("@gateway id priced: %+v", m.Cost)
	}

	m, err = cfg.Resolve("fireworks/deepseek-v4.1-flash")
	if err != nil {
		t.Fatal(err)
	}
	if m.BaseURL != "https://api.fireworks.ai/inference/v1" || m.Cost.Input != 0.3 {
		t.Fatalf("catalog provider model = %+v", m)
	}
}

func TestLoadModelCatalogRejectsUnknownVersion(t *testing.T) {
	path := write(t, t.TempDir(), "models.json", `{"version":2}`)
	if _, err := LoadModelCatalog(path); err == nil || !strings.Contains(err.Error(), "version 2") {
		t.Fatalf("err = %v", err)
	}
}

func TestAPIKeyForCatalogOnlyProvider(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "models.yml", "providers: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	cat, err := LoadModelCatalog(write(t, dir, "models.json", testCatalog))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(cat)
	ctx := context.Background()
	stored := func(_ context.Context, provider string) (string, bool, error) {
		return "stored-key", provider == "fireworks", nil
	}

	key, status, err := cfg.APIKeyFor(ctx, "fireworks", map[string]string{}, stored)
	if err != nil || key != "stored-key" || status.Source != "stored" {
		t.Fatalf("stored: key=%q status=%+v err=%v", key, status, err)
	}
	key, status, err = cfg.APIKeyFor(ctx, "fireworks", map[string]string{"FIREWORKS_API_KEY": "env-key"}, stored)
	if err != nil || key != "env-key" || status.Source != "env" {
		t.Fatalf("env: key=%q status=%+v err=%v", key, status, err)
	}
	if _, _, err := cfg.APIKeyFor(ctx, "nowhere", map[string]string{}, stored); err == nil {
		t.Fatal("unknown provider must still error")
	}
}

const discoveryCatalog = `{"version":1,"generatedAt":"2026-12-07T00:00:00Z","source":"test",
"providers":{"cc":[
 {"id":"keep","name":"Kept Name","api":"openai-completions","baseUrl":"https://old/v1","reasoning":true,"input":["text","image"],
  "cost":{"input":1,"output":2,"cacheRead":0.1,"cacheWrite":0},"pricingStatus":"fixed","contextWindow":200000,"maxTokens":64000,
  "thinking":{"mode":"effort","efforts":["low","high"]}},
 {"id":"gone","api":"openai-completions","baseUrl":"https://old/v1"},
 {"id":"seed","api":"openai-completions","baseUrl":"https://old/v1"}]},
"references":{},"aliases":{},"suffixes":[],"discoverySeeds":{"cc":["seed"]},
"apiRoutes":{"cc":{"default":"openai-completions","routes":[
 {"api":"anthropic-messages","prefix":["claude-"]},
 {"api":"openai-responses","exact":["Exact-ID","claude-exact"]}]}}}`

func discoveryConfig(t *testing.T) *Config {
	t.Helper()
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "models.yml", "providers: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	cat, err := LoadModelCatalog(write(t, dir, "models.json", discoveryCatalog))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(cat)
	return cfg
}

func TestSetDiscoveredAdditiveKeepsCatalogFacts(t *testing.T) {
	cfg := discoveryConfig(t)
	cfg.SetDiscovered("cc", []DiscoveredModel{
		{ID: "keep", Name: "keep", API: "openai-responses", BaseURL: "https://new/v1", Input: []string{"text"},
			ContextWindow: 4096, MaxTokens: 0},
		{ID: "fresh", Name: "Fresh", API: "openai-completions", BaseURL: "https://new/v1", Input: []string{"text"},
			Reasoning: true, ContextWindow: 8000},
		{ID: "gone", BaseURL: "https://old/v1", Input: []string{"text", "image"}},
		{ID: "seed", Name: "Live Seed", API: "openai-responses", BaseURL: "https://new/v1", ContextWindow: 1},
	}, false, "https://seed.base")

	if got := strings.Join(cfg.CatalogModelIDs("cc"), ","); got != "keep,gone,seed,fresh" {
		t.Fatalf("ids = %s, want catalog rows in order then the new id", got)
	}
	m, err := cfg.Resolve("cc/keep")
	if err != nil {
		t.Fatal(err)
	}
	if m.API != "openai-responses" || m.BaseURL != "https://new/v1" {
		t.Fatalf("endpoint not discovered: api %q base %q", m.API, m.BaseURL)
	}
	// The listing moved the model to another endpoint, so its input stands alone.
	if m.Name != "Kept Name" || !m.Reasoning || len(m.Input) != 1 || m.Input[0] != "text" {
		t.Fatalf("catalog facts lost: name %q reasoning %v input %v", m.Name, m.Reasoning, m.Input)
	}
	// On the same endpoint the catalog's image support is kept, and a listing
	// that adds it wins too.
	if g, _ := cfg.Resolve("cc/gone"); len(g.Input) != 2 || g.Input[1] != "image" {
		t.Fatalf("same-endpoint input = %v", g.Input)
	}
	// A seed is the authored row: the listing does not change it, and it takes
	// the configured base path.
	if sd, _ := cfg.Resolve("cc/seed"); sd.Name != "" || sd.API != "openai-completions" || sd.BaseURL != "https://seed.base" || sd.ContextWindow != 0 {
		t.Fatalf("seed = %+v", sd)
	}
	if m.Cost != (CostConfig{Input: 1, Output: 2, CacheRead: 0.1}) || m.ContextWindow != 200000 || m.MaxTokens != 64000 {
		t.Fatalf("cost/limits: %+v ctx %d max %d", m.Cost, m.ContextWindow, m.MaxTokens)
	}
	for _, listed := range cfg.ListedModels(func(string) bool { return true }) {
		if listed.ID == "keep" && strings.Join(listed.Efforts, ",") != "low,high" {
			t.Fatalf("thinking ladder lost: %v", listed.Efforts)
		}
	}
	fresh, err := cfg.Resolve("cc/fresh")
	if err != nil || fresh.Name != "Fresh" || !fresh.Reasoning || fresh.ContextWindow != 8000 || fresh.BaseURL != "https://new/v1" {
		t.Fatalf("fresh = %+v, err %v", fresh, err)
	}
	// A second call replaces the first: "fresh" is not carried over.
	cfg.SetDiscovered("cc", nil, false, "")
	if got := strings.Join(cfg.CatalogModelIDs("cc"), ","); got != "keep,gone,seed" {
		t.Fatalf("after an empty roster ids = %s", got)
	}
}

func TestSetDiscoveredAuthoritativePrunes(t *testing.T) {
	cfg := discoveryConfig(t)
	cfg.SetDiscovered("cc", []DiscoveredModel{
		{ID: "keep", Name: "Live Name", API: "openai-completions", ContextWindow: 300000},
		{ID: "fresh", API: "openai-completions"},
	}, true, "")
	if got := strings.Join(cfg.CatalogModelIDs("cc"), ","); got != "keep,seed,fresh" {
		t.Fatalf("ids = %s, want discovered ids plus the seed, without gone", got)
	}
	if m, _ := cfg.Resolve("cc/keep"); m.Name != "Live Name" || m.ContextWindow != 300000 {
		t.Fatalf("keep = %+v", m)
	}
	if _, err := cfg.Resolve("cc/gone"); err == nil {
		t.Fatal("a pruned model still resolves")
	}
}

func TestRouteAPI(t *testing.T) {
	cfg := discoveryConfig(t)
	cat := cfg.ModelCatalog()
	for _, tc := range []struct{ provider, id, api string }{
		{"cc", "claude-sonnet-5", "anthropic-messages"},
		{"cc", "claude-exact", "anthropic-messages"}, // routes match in order: the prefix route comes first
		{"cc", "Exact-ID", "openai-responses"},
		{"cc", "exact-id", "openai-completions"}, // exact is case-sensitive
		{"cc", "Claude-x", "openai-completions"}, // prefix is case-sensitive
		{"cc", "meta/muse", "openai-completions"},
	} {
		if api, ok := cat.RouteAPI(tc.provider, tc.id); !ok || api != tc.api {
			t.Errorf("RouteAPI(%s, %s) = %q, %v; want %q", tc.provider, tc.id, api, ok, tc.api)
		}
	}
	if api, ok := cat.RouteAPI("other", "x"); ok || api != "" {
		t.Errorf("a provider without a table = %q, %v", api, ok)
	}
	var none *ModelCatalog
	if _, ok := none.RouteAPI("cc", "x"); ok {
		t.Error("a nil catalog has no routes")
	}
}

func TestProviderBaseURLOverridesCatalogModelEndpoint(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "models.yml", "providers:\n  fireworks:\n    baseUrl: https://proxy.test/v1\n"))
	if err != nil {
		t.Fatal(err)
	}
	cat, err := LoadModelCatalog(write(t, dir, "models.json", testCatalog))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(cat)
	m, err := cfg.Resolve("fireworks/deepseek-v4.1-flash")
	if err != nil {
		t.Fatal(err)
	}
	if m.BaseURL != "https://proxy.test/v1" {
		t.Fatalf("base url = %q, want the provider override", m.BaseURL)
	}
}

func TestDefaultThinkingOffAppliesToCatalogModelWithEfforts(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "models.yml", "providers: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	cat, err := LoadModelCatalog(write(t, dir, "models.json", testCatalog))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(cat)
	cfg.DefaultThinking = "off"
	m, err := cfg.Resolve("fireworks/deepseek-v4.1-flash")
	if err != nil {
		t.Fatal(err)
	}
	if m.Thinking != "off" {
		t.Fatalf("thinking = %q, want off", m.Thinking)
	}
}
