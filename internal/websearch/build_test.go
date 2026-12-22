package websearch

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBuildRoutesExpandsAliases(t *testing.T) {
	routes, err := BuildRoutes([]string{"parallel", "perplexity", "parallel"}, "https://gateway.example/v1")
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 {
		t.Fatalf("routes = %+v", routes)
	}
	if routes[0].Model != ModelParallel || routes[1].Model != ModelPerplexity {
		t.Fatalf("order = %+v", routes)
	}
	if routes[0].BaseURL != "https://gateway.example" {
		t.Fatalf("base = %q", routes[0].BaseURL)
	}
}

func TestBuildRoutesDefaultsAndRejectsUnknown(t *testing.T) {
	routes, err := BuildRoutes(nil, testBase)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 || routes[0].Model != ModelPerplexity {
		t.Fatalf("defaults = %+v", routes)
	}
	if _, err := BuildRoutes([]string{"bing"}, "https://gateway.example"); err == nil {
		t.Fatal("unknown route must fail")
	}
}

func TestLoadRoutesFromDirUsesAgentDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "lite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lite", "web-search.json"), []byte(`{"models":["parallel/search"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	routes, err := LoadRoutesFromDir(dir, "https://gateway.example")
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 1 || routes[0].Model != ModelParallel {
		t.Fatalf("routes = %+v", routes)
	}
}
