package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omp-lite/internal/config"
	"omp-lite/internal/extension"
	"omp-lite/internal/tools"
)

func TestOpenMemoryFallsBackToSQLite(t *testing.T) {
	home := t.TempDir()
	// Memory is a profile store: OMP_AGENT_DIR moves extension discovery,
	// not this database. Set it to prove the path still follows HOME.
	t.Setenv("OMP_AGENT_DIR", filepath.Join(home, "extension-root"))
	cfg := &config.Config{Memory: config.MemoryConfig{
		Backend: "mnemopi",
		DBPath:  filepath.Join(home, "host-mnemopi.db"),
	}}
	var log bytes.Buffer
	st := openMemory(cfg, home, &log)
	if st == nil {
		t.Fatalf("openMemory returned nil; log = %s", log.String())
	}
	t.Cleanup(func() { st.Close() })
	if cfg.Memory.Backend != "sqlite" {
		t.Fatalf("effective backend = %q", cfg.Memory.Backend)
	}
	want := filepath.Join(config.LiteDir(home), "memory.db")
	if cfg.Memory.DBPath != want {
		t.Fatalf("effective path = %q, want %q", cfg.Memory.DBPath, want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("fallback database: %v", err)
	}
	if !strings.Contains(log.String(), "continuing with sqlite") {
		t.Fatalf("refusal log = %q", log.String())
	}
	if err := tools.RegisterMemory(tools.NewRegistry(), tools.MemoryDeps{
		Store:        st,
		Backend:      cfg.Memory.Backend,
		RecallBudget: cfg.Memory.RecallBudget,
	}); err != nil {
		t.Fatalf("memory tools after fallback: %v", err)
	}
}

func TestConfiguredNodeExtensionFallsBackToLiteEquivalent(t *testing.T) {
	home := t.TempDir()
	liteRoot := filepath.Join(config.LiteDir(home), "extensions")
	manifest := filepath.Join(liteRoot, "node-tool", "extension.json")
	if err := os.MkdirAll(filepath.Dir(manifest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	a := &app{
		home: home,
		cwd:  home,
		err:  &log,
		cfg:  &config.Config{Extensions: []string{"./extensions/node-tool.ts"}},
	}
	a.reportConfiguredExtensions(liteRoot)
	out := log.String()
	if !strings.Contains(out, "Node/JavaScript extensions are unsupported") {
		t.Fatalf("missing refusal: %q", out)
	}
	if !strings.Contains(out, "native equivalent found at "+manifest) {
		t.Fatalf("missing equivalent: %q", out)
	}
}

func TestConfiguredNodeExtensionWithoutEquivalent(t *testing.T) {
	var log bytes.Buffer
	a := &app{
		home: t.TempDir(),
		cwd:  t.TempDir(),
		err:  &log,
		cfg:  &config.Config{Extensions: []string{"pkg/index.js"}},
	}
	a.reportConfiguredExtensions(filepath.Join(a.home, ".omp", "agent", "lite", "extensions"))
	if !strings.Contains(log.String(), "no native equivalent") {
		t.Fatalf("log = %q", log.String())
	}
}

func TestExtensionNameClashNamesTheSkippedManifest(t *testing.T) {
	shared := &extension.Loader{Instances: []*extension.Instance{
		{Manifest: extension.Manifest{Name: "statusline"}, Dir: "/shared", Path: "/shared/statusline/extension.json"},
	}}
	lite := &extension.Loader{Instances: []*extension.Instance{
		{Manifest: extension.Manifest{Name: "statusline"}, Dir: "/lite", Path: "/lite/statusline.json"},
	}}
	mergeExtensionLoaders(shared, lite)
	if len(shared.Instances) != 1 || len(shared.Errors) != 1 {
		t.Fatalf("instances=%d errors=%+v", len(shared.Instances), shared.Errors)
	}
	got := shared.Errors[0]
	if got.Path != "/lite/statusline.json" || !strings.Contains(got.Message, "/shared/statusline/extension.json") {
		t.Fatalf("error = %+v, want the skipped manifest path and the declaring one", got)
	}
}
