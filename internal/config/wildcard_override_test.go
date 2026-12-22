package config

import (
	"strings"
	"testing"
)

func TestMatchesOverrideKey(t *testing.T) {
	for _, tc := range []struct {
		key, id string
		want    bool
	}{
		{"gpt-6*", "gpt-6.2", true},
		{"gpt-6*", "gpt-6", true},
		{"gpt-6*", "codex/gpt-6", false},
		{"*/gpt-6*", "a/b/gpt-6-mini", true},
		{"*", "", true},
		{"a*a", "a", false},
		{"a*b*c", "a-b-c", true},
		{"a*b*c", "a-c-b", false},
		{"a*bc*c", "abc", false},
	} {
		if got := matchesOverrideKey(tc.key, tc.id); got != tc.want {
			t.Errorf("%q matches %q = %v, want %v", tc.key, tc.id, got, tc.want)
		}
	}
}

// Every matching wildcard key applies in file order, under the exact key.
func TestWildcardOverridesLayerInFileOrder(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "models.yml", `providers:
  p:
    baseUrl: http://127.0.0.1:9
    api: openai-completions
    auth: none
    models:
      - id: codex/gpt-6
      - id: codex/gpt-6-mini
      - id: other
    modelOverrides:
      codex/gpt-6: {maxTokens: 3}
      "z*": {maxTokens: 9}
      "*/gpt-6*": {maxTokens: 1, contextWindow: 10}
      "codex/*": {maxTokens: 2}
`))
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string][2]int{"codex/gpt-6": {3, 10}, "codex/gpt-6-mini": {2, 10}, "other": {0, 0}} {
		m, err := cfg.Resolve("p/" + id)
		if err != nil {
			t.Fatal(err)
		}
		if m.MaxTokens != want[0] || m.ContextWindow != want[1] {
			t.Errorf("%s: maxTokens %d contextWindow %d, want %v", id, m.MaxTokens, m.ContextWindow, want)
		}
	}
}

// A wildcard key names no model, so an unsupported api on it is reported for
// the models it covers and not as a model called "g*".
func TestWildcardOverrideIsNotListedAsAModel(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "models.yml", `providers:
  p:
    baseUrl: http://127.0.0.1:9
    api: openai-completions
    auth: none
    models:
      - id: g1
    modelOverrides:
      "g*": {api: google-generative-ai}
`))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(&ModelCatalog{Version: 1, Providers: map[string][]catalogModel{
		"p": {{ID: "g2", API: "openai-completions"}, {ID: "h", API: "openai-completions"}},
	}})
	var ids []string
	for _, m := range cfg.UnsupportedModels() {
		ids = append(ids, m.Model)
	}
	if got := strings.Join(ids, ","); got != "g1,g2" {
		t.Fatalf("unsupported models = %s, want g1,g2", got)
	}
}

// One invalid model or override is reported and skipped; the rest of the file
// still loads.
func TestInvalidModelEntryIsSkipped(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "models.yml", `providers:
  p:
    baseUrl: http://127.0.0.1:9
    api: openai-completions
    auth: none
    models:
      - id: good
      - id: bad
        contextWindow: lots
      - name: no id
    modelOverrides:
      good: {maxTokens: many}
      "g*": {maxTokens: 5}
`))
	if err != nil {
		t.Fatalf("one invalid entry failed the whole file: %v", err)
	}
	m, err := cfg.Resolve("p/good")
	if err != nil || m.MaxTokens != 5 {
		t.Fatalf("good = %+v, %v; want maxTokens 5", m, err)
	}
	if _, err := cfg.Resolve("p/bad"); err == nil || !strings.Contains(err.Error(), "contextWindow: must be a non-negative integer") {
		t.Fatalf("resolving the invalid model: %v; want an error naming the skipped entry", err)
	}
	unknown := strings.Join(cfg.UnknownKeys(), "\n")
	for _, want := range []string{
		"providers.p.models[1] (invalid, skipped: contextWindow: must be a non-negative integer)",
		"providers.p.models[2] (invalid, skipped: id is required)",
		"providers.p.modelOverrides.good (invalid, skipped: maxTokens: ",
	} {
		if !strings.Contains(unknown, want) {
			t.Errorf("not reported: %s\ngot:\n%s", want, unknown)
		}
	}
}
