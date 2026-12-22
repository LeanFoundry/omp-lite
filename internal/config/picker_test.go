package config

import (
	"strings"
	"testing"
)

const pickerCatalog = `{"version":1,"generatedAt":"2026-12-07T00:00:00Z","source":"test",
"providers":{
"acme":[{"id":"cat-model","api":"openai-completions","cost":{"input":0.3,"output":1.2},"contextWindow":272000,
"reasoning":true,"thinking":{"mode":"effort","efforts":["low","high"],"defaultLevel":"high"}}],
"stranger":[{"id":"unconfigured","api":"openai-completions","contextWindow":1000}]},
"references":{},"aliases":{},"suffixes":[]}`

func pickerKeys(models []PickerModel) string {
	keys := make([]string, 0, len(models))
	for _, m := range models {
		keys = append(keys, m.Provider+"/"+m.Model)
	}
	return strings.Join(keys, ",")
}

func TestPickerModels(t *testing.T) {
	cfg := &Config{
		Providers: map[string]ProviderConfig{
			"acme": {
				API: "openai-completions",
				Models: []ModelConfig{
					{ID: "plain", Name: "Plain", ContextWindow: 128000, Cost: CostConfig{Input: 1, Output: 2}},
					{ID: "smart", Reasoning: true, Thinking: &ThinkingConfig{Efforts: []string{"low", "high"}, Default: "low"}},
					{ID: "legacy", API: "google-generative-ai"},
					{ID: "hidden"},
				},
			},
		},
		EnabledModels: []string{"acme/plain", "acme/smart", "acme/legacy", "acme/cat-*"},
		catalog:       map[string][]ModelConfig{},
	}
	cfg.refreshUnsupported()
	cat, err := LoadModelCatalog(write(t, t.TempDir(), "models.json", pickerCatalog))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(cat)

	got := cfg.PickerModels(nil)
	if want := "acme/plain,acme/smart,acme/cat-model"; pickerKeys(got) != want {
		t.Fatalf("picker models = %s, want %s (scope, unsupported api and unconfigured provider excluded)", pickerKeys(got), want)
	}
	plain, smart, catalog := got[0], got[1], got[2]
	if plain.Name != "Plain" || plain.ContextWindow != 128000 || plain.Cost.Input != 1 || plain.Cost.Output != 2 || len(plain.Efforts) != 0 {
		t.Fatalf("plain = %+v", plain)
	}
	if strings.Join(smart.Efforts, ",") != "low,high" || smart.Thinking != "low" {
		t.Fatalf("smart = %+v", smart)
	}
	if catalog.ContextWindow != 272000 || catalog.Cost.Output != 1.2 || catalog.Thinking != "high" {
		t.Fatalf("catalog = %+v", catalog)
	}

	cfg.EnabledModels = nil
	if want := "acme/plain,acme/smart,acme/hidden,acme/cat-model"; pickerKeys(cfg.PickerModels(nil)) != want {
		t.Fatalf("unscoped picker models = %s, want %s", pickerKeys(cfg.PickerModels(nil)), want)
	}
}

func TestPickerModelsIncludesAvailableCatalogOnlyProviders(t *testing.T) {
	cfg := &Config{
		Providers: map[string]ProviderConfig{"acme": {API: "openai-completions", Models: []ModelConfig{{ID: "plain"}}}},
		catalog:   map[string][]ModelConfig{},
	}
	cat, err := LoadModelCatalog(write(t, t.TempDir(), "models.json", pickerCatalog))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(cat)

	var asked []string
	available := func(provider string) bool {
		asked = append(asked, provider)
		return provider == "stranger"
	}
	if want, got := "acme/plain,acme/cat-model,stranger/unconfigured", pickerKeys(cfg.PickerModels(available)); got != want {
		t.Fatalf("picker models = %s, want %s (catalog-only provider with a credential joins, in provider-name order)", got, want)
	}
	if got := strings.Join(asked, ","); got != "stranger" {
		t.Fatalf("available was asked about %s; a models.yml provider is always listed", got)
	}
	if got := pickerKeys(cfg.PickerModels(func(string) bool { return false })); got != "acme/plain,acme/cat-model" {
		t.Fatalf("no credential: %s", got)
	}

	// The enabledModels scope still applies to the added provider.
	cfg.EnabledModels = []string{"acme/plain"}
	if got := pickerKeys(cfg.PickerModels(available)); got != "acme/plain" {
		t.Fatalf("scoped: %s", got)
	}
	cfg.EnabledModels = []string{"stranger/*"}
	if got := pickerKeys(cfg.PickerModels(available)); got != "stranger/unconfigured" {
		t.Fatalf("scoped to the added provider: %s", got)
	}
}
