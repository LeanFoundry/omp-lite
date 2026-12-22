package websearch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testBase = "https://gateway.example.test"

func writeConfig(t *testing.T, home, content string) {
	t.Helper()
	path := filepath.Join(home, ".omp", "agent", "lite", "web-search.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadRoutesDefaultsWhenFileMissing(t *testing.T) {
	routes, err := LoadRoutes(t.TempDir(), testBase)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 || routes[0].Model != ModelPerplexity || routes[1].Model != ModelParallel {
		t.Fatalf("routes = %+v", routes)
	}
	for _, route := range routes {
		if route.BaseURL != testBase {
			t.Errorf("%s base = %q, want %q", route.Model, route.BaseURL, testBase)
		}
	}
}

func TestLoadRoutesTrimsAndDeduplicatesModels(t *testing.T) {
	home := t.TempDir()
	writeConfig(t, home, `{"models":[" parallel/search","perplexity/search ","parallel/search"]}`)
	routes, err := LoadRoutes(home, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 || routes[0].Model != ModelParallel || routes[1].Model != ModelPerplexity {
		t.Fatalf("routes = %+v", routes)
	}
}

func TestLoadRoutesAcceptsAliases(t *testing.T) {
	home := t.TempDir()
	writeConfig(t, home, `{"models":["parallel"," perplexity","parallel/search"]}`)
	routes, err := LoadRoutes(home, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 || routes[0].Model != ModelParallel || routes[1].Model != ModelPerplexity {
		t.Fatalf("routes = %+v", routes)
	}
}

func TestLoadRoutesUserFileBeatsDefaults(t *testing.T) {
	home := t.TempDir()
	writeConfig(t, home, `{"models":["parallel/search","perplexity/search"],"base_url":"https://gateway.example.test"}`)
	routes, err := LoadRoutes(home, "https://ignored.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 || routes[0].Model != ModelParallel || routes[1].Model != ModelPerplexity {
		t.Fatalf("routes = %+v", routes)
	}
	for _, route := range routes {
		if route.BaseURL != "https://gateway.example.test" {
			t.Errorf("base = %q", route.BaseURL)
		}
	}
}

func TestLoadRoutesDefaultBaseNormalization(t *testing.T) {
	routes, err := LoadRoutes(t.TempDir(), "https://gateway.example.test/v1/")
	if err != nil {
		t.Fatal(err)
	}
	if routes[0].BaseURL != testBase {
		t.Errorf("base = %q, want %q", routes[0].BaseURL, testBase)
	}
	if got := Endpoint(routes[0]); got != testBase+"/perplexity/search" {
		t.Errorf("endpoint = %q", got)
	}
}

func TestLoadRoutesRejectsInvalidFiles(t *testing.T) {
	cases := map[string]string{
		"empty models":     `{"models":[]}`,
		"missing models":   `{"base_url":"https://gateway.example.test"}`,
		"unknown model":    `{"models":["perplexity/chat"]}`,
		"non-string":       `{"models":[1]}`,
		"malformed":        `{"models":`,
		"http base":        `{"models":["perplexity/search"],"base_url":"http://gateway.example.test"}`,
		"relative base":    `{"models":["perplexity/search"],"base_url":"/gateway"}`,
		"credentials base": `{"models":["perplexity/search"],"base_url":"https://user:pass@gateway.example.test"}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			writeConfig(t, home, content)
			if _, err := LoadRoutes(home, ""); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestLoadRoutesRejectsOversizedFile(t *testing.T) {
	home := t.TempDir()
	writeConfig(t, home, strings.Repeat(" ", MaxConfigBytes+1)+`{"models":["perplexity/search"]}`)
	_, err := LoadRoutes(home, "")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateRoutes(t *testing.T) {
	if err := ValidateRoutes(nil); err == nil {
		t.Error("empty routes accepted")
	}
	if err := ValidateRoutes([]Route{{Model: "other", BaseURL: "https://example.test"}}); err == nil {
		t.Error("unknown model accepted")
	}
	if err := ValidateRoutes([]Route{{Model: ModelPerplexity, BaseURL: "not a url"}}); err == nil {
		t.Error("relative URL accepted")
	}
	if err := ValidateRoutes([]Route{{Model: ModelPerplexity, BaseURL: "http://127.0.0.1:1"}}); err != nil {
		t.Errorf("local http route rejected: %v", err)
	}
	for _, base := range []string{"http://localhost:8080", "http://[::1]:8080"} {
		if err := ValidateRoutes([]Route{{Model: ModelPerplexity, BaseURL: base}}); err != nil {
			t.Errorf("loopback http route %s rejected: %v", base, err)
		}
	}
	if err := ValidateRoutes([]Route{{Model: ModelPerplexity, BaseURL: "http://gateway.example.test"}}); err == nil {
		t.Error("remote http route accepted, so the bearer key would travel in cleartext")
	}
}

// No gateway is built in: without an address the search says what to set.
func TestRoutesWithoutAGatewayAddressAreRefused(t *testing.T) {
	routes, err := LoadRoutes(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateRoutes(routes); err == nil || !strings.Contains(err.Error(), "web_search.baseUrl") {
		t.Fatalf("err = %v", err)
	}
	if _, err := BuildRoutes(nil, ""); err == nil || !strings.Contains(err.Error(), "web_search.baseUrl") {
		t.Fatalf("err = %v", err)
	}
}

// A gateway names its own Parallel route; the request sends that name.
func TestAnyParallelRouteNameIsAccepted(t *testing.T) {
	routes, err := BuildRoutes([]string{"parallel/my-gateway"}, "https://gateway.example.test/v1")
	if err != nil {
		t.Fatal(err)
	}
	if got := Endpoint(routes[0]); got != "https://gateway.example.test/parallel/v1/search" {
		t.Errorf("endpoint = %q", got)
	}
	body, err := BuildRequest(routes[0], Params{Query: "q"}, 3, time.Now())
	if err != nil || !strings.Contains(string(body), `"model":"parallel/my-gateway"`) {
		t.Errorf("body = %s, err = %v", body, err)
	}
	if _, err := ParseSources("parallel/my-gateway", []byte(`{"results":[]}`)); err != nil {
		t.Errorf("parse: %v", err)
	}
	if _, err := BuildRoutes([]string{"parallel/"}, "https://gateway.example.test"); err == nil {
		t.Error("an empty route name was accepted")
	}
}
