package main

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"omp-lite/internal/config"
	"omp-lite/internal/modeldiscovery"
	"omp-lite/internal/store"
)

// TestMain clears the conventional key variables of the discovery providers,
// so a key in the developer's shell never sends a test to a real provider.
func TestMain(m *testing.M) {
	for _, p := range modeldiscovery.Providers {
		os.Unsetenv(strings.ToUpper(strings.ReplaceAll(p.ID, "-", "_")) + "_API_KEY")
	}
	os.Unsetenv("COMMAND_CODE_API_KEY")
	os.Exit(m.Run())
}

// omp's model_cache tables, as initializeDb in packages/catalog/src/model-cache.ts
// creates them (the columns omp-lite reads).
const discoveryOmpDDL = `
CREATE TABLE model_cache (
	provider_id TEXT NOT NULL, version INTEGER NOT NULL,
	materialization_policy TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL,
	authoritative INTEGER NOT NULL DEFAULT 0, static_fingerprint TEXT NOT NULL DEFAULT '',
	header_omitted_model_ids TEXT NOT NULL DEFAULT '[]', unrestorable_header_model_ids TEXT NOT NULL DEFAULT '[]',
	header_restore_version INTEGER NOT NULL DEFAULT 0, models_hash TEXT NOT NULL DEFAULT '',
	models TEXT NOT NULL, PRIMARY KEY (provider_id, materialization_policy));
CREATE TABLE model_cache_freshness (
	provider_id TEXT NOT NULL, materialization_policy TEXT NOT NULL,
	payload_updated_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
	authoritative INTEGER NOT NULL, PRIMARY KEY (provider_id, materialization_policy));`

// closedStore is a store whose queries fail: it was opened on valid databases
// and then closed.
func closedStore(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	paths := store.Paths{Agent: filepath.Join(dir, "agent.db"), History: filepath.Join(dir, "history.db")}
	for path, ddl := range map[string]string{
		paths.Agent:   authDDL,
		paths.History: `CREATE TABLE history (id INTEGER PRIMARY KEY, prompt TEXT); PRAGMA user_version = 1;`,
	} {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
	st, err := store.Open(paths)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	return st
}

// A failing stored-credential lookup is reported, not read as "no credentials".
func TestStartDiscoveryReportsStoreError(t *testing.T) {
	var errOut strings.Builder
	a := &app{cfg: &config.Config{}, store: closedStore(t), err: &errOut, home: t.TempDir()}
	a.startDiscovery(context.Background())()
	if !strings.Contains(errOut.String(), "model discovery: stored credentials unavailable") {
		t.Fatalf("stderr = %q, want the store failure", errOut.String())
	}
}

// A fresh row in omp's models.db for a provider omp-lite's catalog does not
// list makes that model resolve at startup, with no fetch and no server.
func TestNewAppAppliesCachedDiscovery(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	// OMP_AGENT_DIR does not move models.db, as it does not move lite/models.json.
	t.Setenv("OMP_AGENT_DIR", t.TempDir())
	t.Setenv("COMMAND_CODE_API_KEY", "cc-key")
	agent := filepath.Join(home, ".omp", "agent")
	if err := os.MkdirAll(filepath.Join(agent, "lite"), 0o755); err != nil {
		t.Fatal(err)
	}
	catalog := `{"version":1,"generatedAt":"x","source":"test","providers":{"commandcode":[{"id":"old","api":"openai-completions","baseUrl":"https://cat/v1"}]},
"references":{},"aliases":{},"suffixes":[],"envKeys":{"commandcode":["COMMAND_CODE_API_KEY"]},
"apiRoutes":{"commandcode":{"default":"openai-completions","routes":[]}}}`
	if err := os.WriteFile(filepath.Join(agent, "lite", "models.json"), []byte(catalog), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(agent, "models.db")+"?_pragma=journal_mode(delete)")
	if err != nil {
		t.Fatal(err)
	}
	row := `[{"id":"meta/muse-ember-1.1","name":"Muse Ember 1.1","api":"openai-completions","provider":"commandcode","baseUrl":"https://omp.test/v1","reasoning":false,"input":["text"],"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0},"contextWindow":262144,"maxTokens":null}]`
	_, err = db.Exec(discoveryOmpDDL+`INSERT INTO model_cache (provider_id, version, materialization_policy, updated_at, authoritative, models)
		VALUES ('commandcode', 15, 'app-X:builder-2:rules-1-h', ?, 1, ?)`, time.Now().UnixMilli()-1000, row)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}

	a, _, closeApp, code := newApp(context.Background(), appOptions{lineMode: true, modelOverride: "commandcode/meta/muse-ember-1.1"}, strings.NewReader(""), io.Discard, io.Discard)
	if code != 0 {
		t.Fatalf("newApp exit %d", code)
	}
	t.Cleanup(closeApp)
	m, err := a.cfg.Resolve("commandcode/meta/muse-ember-1.1")
	if err != nil || m.ContextWindow != 262144 || m.BaseURL != "https://omp.test/v1" {
		t.Fatalf("model = %+v, err = %v", m, err)
	}
}
