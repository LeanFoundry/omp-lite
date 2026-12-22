package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omp-lite/internal/config"
)

func TestRegisterSearchHonorsDisabledConfig(t *testing.T) {
	r := NewRegistry()
	if err := RegisterSearch(r, SearchDeps{
		Config: &config.Config{Web: config.WebConfig{Enabled: false}},
		KeyFor: func(context.Context, string) (string, error) { return "k", nil },
	}); err != nil {
		t.Fatal(err)
	}
	if len(r.Tools()) != 0 {
		t.Fatalf("disabled web_search registered %+v", r.Tools())
	}
}

// No gateway is built in. A tool that needs one is still offered, and a call
// says what to put in config.yml and links a section the guide has.
func TestUnconfiguredToolsExplainTheirSetup(t *testing.T) {
	cfg := &config.Config{Web: config.WebConfig{Enabled: true}}
	r := NewRegistry()
	if err := errors.Join(
		RegisterImages(r, ImageDeps{Config: cfg}),
		RegisterRankEmbed(r, RankEmbedDeps{Config: cfg}),
		RegisterSearch(r, SearchDeps{Config: cfg}),
	); err != nil {
		t.Fatal(err)
	}
	guide, err := os.ReadFile("../../docs/index.html")
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]struct{ args, section string }{
		"generate_image": {`{"prompt":"a dot"}`, "images"},
		"rerank":         {`{"query":"q","documents":["a"]}`, "rerank"},
		"embeddings":     {`{"input":"a"}`, "embeddings"},
		"web_search":     {`{"query":"q"}`, "web_search"},
	} {
		result, err := r.Call(context.Background(), name, json.RawMessage(want.args), &Context{})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		for _, text := range []string{"\n" + want.section + ":\n", config.GuideURL + "#" + want.section} {
			if !result.IsError || !strings.Contains(result.Content, text) {
				t.Errorf("%s: answer %q, want an error with %q", name, result.Content, text)
			}
		}
		if !strings.Contains(string(guide), `id="`+want.section+`"`) {
			t.Errorf("docs/index.html has no section %q", want.section)
		}
	}
	if len(r.Tools()) != 4 {
		t.Errorf("tools = %+v, want 4", r.Tools())
	}
}

func TestSearchAgentDirOverridesHome(t *testing.T) {
	agent := t.TempDir()
	if err := os.Mkdir(filepath.Join(agent, "lite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agent, "lite", "web-search.json"), []byte(`{"models":["parallel/search"],"base_url":"https://agent.example"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h := &searchHandler{deps: SearchDeps{AgentDir: agent, HomeDir: t.TempDir(), KeyFor: func(context.Context, string) (string, error) { return "k", nil }}}
	routes, err := h.routes()
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 1 || routes[0].BaseURL != "https://agent.example" {
		t.Fatalf("routes = %+v", routes)
	}
}
