package config

import "testing"

const requiresEffortCatalog = `{"version":1,"generatedAt":"2026-12-07T00:00:00Z","source":"test",
"providers":{"p":[
{"id":"must","api":"openai-completions","baseUrl":"https://p.test/v1","reasoning":true,"thinking":{"mode":"effort","efforts":["high","low"],"requiresEffort":true}},
{"id":"must-default","api":"openai-completions","baseUrl":"https://p.test/v1","reasoning":true,"thinking":{"mode":"effort","efforts":["low","high"],"defaultLevel":"high","requiresEffort":true}},
{"id":"may","api":"openai-completions","baseUrl":"https://p.test/v1","reasoning":true,"thinking":{"mode":"effort","efforts":["low","high"]}}]},
"references":{},"aliases":{},"suffixes":[]}`

// A model whose thinking cannot be turned off runs at its default effort, or
// its lowest one, when asked for "off" or for no level.
func TestRequiresEffortHasNoOff(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "models.yml", `providers:
  own:
    baseUrl: https://own.test/v1
    api: openai-completions
    auth: none
    models:
      - id: must
        reasoning: true
        thinking: {mode: effort, efforts: [medium, high], requiresEffort: true}
`))
	if err != nil {
		t.Fatal(err)
	}
	cat, err := LoadModelCatalog(write(t, dir, "models.json", requiresEffortCatalog))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(cat)
	for _, tc := range []struct{ defaultThinking, selector, want string }{
		{"", "p/must", "low"},
		{"off", "p/must", "low"},
		{"", "p/must:off", "low"},
		{"", "p/must:high", "high"},
		{"off", "p/must-default", "high"},
		{"", "p/must-default:off", "high"},
		{"", "own/must:off", "medium"},
		{"off", "p/may", "off"},
		{"", "p/may:off", "off"},
		{"", "p/may", ""},
	} {
		cfg.DefaultThinking = tc.defaultThinking
		m, err := cfg.Resolve(tc.selector)
		if err != nil {
			t.Fatalf("%s: %v", tc.selector, err)
		}
		if m.Thinking != tc.want || m.Key != modelKey(m.Provider, m.Model, tc.want) {
			t.Errorf("default %q, %s: thinking %q key %q, want %q", tc.defaultThinking, tc.selector, m.Thinking, m.Key, tc.want)
		}
	}
	for _, m := range cfg.PickerModels(func(string) bool { return true }) {
		if want := m.Model != "may"; m.RequiresEffort != want {
			t.Errorf("picker %s/%s RequiresEffort = %v, want %v", m.Provider, m.Model, m.RequiresEffort, want)
		}
	}
}

func TestMergeDiscoveredKeepsRequiresEffort(t *testing.T) {
	row := ModelConfig{ID: "m", Reasoning: true, Thinking: &ThinkingConfig{Efforts: []string{"low"}, RequiresEffort: true}}
	for _, listed := range []*ThinkingConfig{nil, {Efforts: []string{"low", "high"}}} {
		if got := mergeDiscovered(row, DiscoveredModel{ID: "m", Reasoning: true, Thinking: listed}); !got.Thinking.RequiresEffort {
			t.Errorf("listing %+v lost requiresEffort", listed)
		}
	}
	d := DiscoveredModel{ID: "m", Reasoning: true, Thinking: &ThinkingConfig{Efforts: []string{"low"}, RequiresEffort: true}}
	if !mergeDiscovered(ModelConfig{ID: "m"}, d).Thinking.RequiresEffort {
		t.Error("the listing's own requiresEffort was dropped")
	}
}
