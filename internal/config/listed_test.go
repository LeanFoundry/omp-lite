package config

import (
	"fmt"
	"strings"
	"testing"
)

const listedCatalog = `{"version":1,"generatedAt":"2026-12-07T00:00:00Z","source":"test",
"providers":{
"acme":[{"id":"cat-model","name":"Cat Model","api":"openai-completions","input":["text","image"],"cost":{"input":0.3,"output":1.2},
 "contextWindow":272000,"maxTokens":64000,"reasoning":true,"thinking":{"mode":"effort","efforts":["low","high"],"defaultLevel":"high"}}],
"commandcode":[{"id":"zed","api":"openai-completions"},{"id":"alpha","name":"Alpha","api":"anthropic-messages","contextWindow":1000},
 {"id":"legacy","api":"google-generative-ai"}],
"stranger":[{"id":"locked","api":"openai-completions"}]},
"references":{},"aliases":{},"suffixes":[]}`

func listedConfig(t *testing.T) *Config {
	t.Helper()
	cfg := &Config{
		Providers: map[string]ProviderConfig{
			"acme": {API: "openai-completions", Models: []ModelConfig{{ID: "plain", Name: "Plain", ContextWindow: 128000}}},
		},
		catalog: map[string][]ModelConfig{},
	}
	cat, err := LoadModelCatalog(write(t, t.TempDir(), "models.json", listedCatalog))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(cat)
	return cfg
}

func listedKeys(models []ListedModel) string {
	keys := make([]string, 0, len(models))
	for _, m := range models {
		keys = append(keys, m.Provider+"/"+m.ID)
	}
	return strings.Join(keys, ",")
}

func TestListedModelsIncludesCatalogOnlyProvider(t *testing.T) {
	if !SupportedAPIs["anthropic-messages"] {
		t.Skip("needs the embedded gateway; this is a nogateway build")
	}
	cfg := listedConfig(t)
	// enabledModels scopes cycling, not the listing.
	cfg.EnabledModels = []string{"acme/plain"}
	got := cfg.ListedModels(func(provider string) bool { return provider != "stranger" })
	if want := "acme/plain,acme/cat-model,commandcode/zed,commandcode/alpha"; listedKeys(got) != want {
		t.Fatalf("listed = %s, want %s (providers in name order; unsupported api and unavailable provider excluded)", listedKeys(got), want)
	}
	plain, cat, zed, alpha := got[0], got[1], got[2], got[3]
	if alpha.Name != "Alpha" || alpha.ContextWindow != 1000 || zed.Name != "zed" {
		t.Fatalf("alpha = %+v zed = %+v (a missing name falls back to the id)", alpha, zed)
	}
	if plain.Name != "Plain" || plain.ContextWindow != 128000 || plain.Reasoning || len(plain.Efforts) != 0 || fmt.Sprint(plain.Input) != "[text]" {
		t.Fatalf("plain = %+v", plain)
	}
	if cat.MaxTokens != 64000 || !cat.Reasoning || strings.Join(cat.Efforts, ",") != "low,high" || fmt.Sprint(cat.Input) != "[text image]" ||
		cat.Cost.Input != 0.3 || cat.Cost.Output != 1.2 {
		t.Fatalf("cat = %+v", cat)
	}
}

func TestListedModelsSkipsUnavailable(t *testing.T) {
	cfg := listedConfig(t)
	if got := cfg.ListedModels(func(string) bool { return false }); len(got) != 0 {
		t.Fatalf("listed = %s, want none", listedKeys(got))
	}
	if got := cfg.ListedModels(func(provider string) bool { return provider == "acme" }); listedKeys(got) != "acme/plain,acme/cat-model" {
		t.Fatalf("listed = %s", listedKeys(got))
	}
}

func TestKeyAvailable(t *testing.T) {
	cfg := listedConfig(t)
	cfg.Providers["lit"] = ProviderConfig{APIKey: "sk-literal"}
	cfg.Providers["cmd"] = ProviderConfig{APIKey: "!echo secret"}
	cfg.Providers["free"] = ProviderConfig{Auth: "none"}
	env := map[string]string{"STRANGER_API_KEY": "x"}
	stored := map[string]bool{"commandcode": true}
	for provider, want := range map[string]bool{
		"acme":        false,
		"stranger":    true, // env
		"commandcode": true, // stored row
		"lit":         true, // literal key
		"cmd":         true, // a !command counts by its presence, as in omp, and is never run
		"free":        true, // auth: none
		"nowhere":     false,
	} {
		if got := cfg.KeyAvailable(provider, env, stored); got != want {
			t.Errorf("KeyAvailable(%s) = %v, want %v", provider, got, want)
		}
	}
	if cfg.KeyAvailable("acme", env, nil) {
		t.Error("nil stored set must not panic or match")
	}
}

const unavailableCatalog = `{"version":1,"generatedAt":"2026-12-07T00:00:00Z","source":"test",
"providers":{"gitlab-duo":[{"id":"g","api":"anthropic-messages"}],"github-copilot":[{"id":"c","api":"openai-completions"}],
"gone":[{"id":"x","api":"openai-completions"}],"soon":[{"id":"y","api":"openai-completions"}],"plain":[{"id":"p","api":"openai-completions"}]},
"references":{},"aliases":{},"suffixes":[],
"customProviders":["github-copilot","gitlab-duo"],
"logins":[
{"id":"gone","name":"Gone","prompt":"Key?","disabled":"shut down","disabledFrom":1000},
{"id":"gone-always","name":"Gone","prompt":"Key?","disabled":"shut down"},
{"id":"soon","name":"Soon","prompt":"Key?","disabled":"will shut down","disabledFrom":4102444800000}]}`

func TestKeyAvailableExcludesCustomCodeAndDisabledProviders(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "models.yml", "providers: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	cat, err := LoadModelCatalog(write(t, t.TempDir(), "models.json", unavailableCatalog))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(cat)
	cfg.Providers["gone-always"] = ProviderConfig{APIKey: "sk-literal"}
	env := map[string]string{"GITHUB_COPILOT_API_KEY": "k", "GITLAB_DUO_API_KEY": "k", "GONE_API_KEY": "k", "SOON_API_KEY": "k", "PLAIN_API_KEY": "k"}
	stored := map[string]bool{"github-copilot": true, "gitlab-duo": true, "gone": true}
	for provider, want := range map[string]bool{
		"github-copilot": false, // omp builds Copilot headers around a structured credential in its own code
		"gitlab-duo":     false, // omp trades the token for a direct-access token in its own code
		"gone":           false, // disabled in omp's auth rules since 1970
		"gone-always":    false, // a disabled rule without a date is off now
		"soon":           true,  // disabled only from 2100
		"plain":          true,
	} {
		if got := cfg.KeyAvailable(provider, env, stored); got != want {
			t.Errorf("KeyAvailable(%s) = %v, want %v", provider, got, want)
		}
	}
	if got := cfg.ListedModels(func(provider string) bool { return cfg.KeyAvailable(provider, env, stored) }); listedKeys(got) != "plain/p,soon/y" {
		t.Errorf("listed = %s", listedKeys(got))
	}
}
