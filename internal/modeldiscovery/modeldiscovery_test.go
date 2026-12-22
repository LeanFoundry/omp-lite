package modeldiscovery

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"omp-lite/internal/config"
)

// ompDDL is initializeDb in packages/catalog/src/model-cache.ts, verbatim.
const ompDDL = `
CREATE TABLE IF NOT EXISTS model_cache (
	provider_id TEXT NOT NULL,
	version INTEGER NOT NULL,
	materialization_policy TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL,
	authoritative INTEGER NOT NULL DEFAULT 0,
	static_fingerprint TEXT NOT NULL DEFAULT '',
	header_omitted_model_ids TEXT NOT NULL DEFAULT '[]',
	unrestorable_header_model_ids TEXT NOT NULL DEFAULT '[]',
	header_restore_version INTEGER NOT NULL DEFAULT 0,
	models_hash TEXT NOT NULL DEFAULT '',
	models TEXT NOT NULL,
	PRIMARY KEY (provider_id, materialization_policy)
);
CREATE TABLE IF NOT EXISTS model_cache_freshness (
	provider_id TEXT NOT NULL,
	materialization_policy TEXT NOT NULL,
	payload_updated_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	authoritative INTEGER NOT NULL,
	PRIMARY KEY (provider_id, materialization_policy)
);
CREATE TABLE IF NOT EXISTS thinking_capability (
	provider_id TEXT NOT NULL,
	api TEXT NOT NULL,
	endpoint TEXT NOT NULL,
	wire_model_id TEXT NOT NULL,
	capability TEXT NOT NULL,
	PRIMARY KEY (provider_id, api, endpoint, wire_model_id)
);
CREATE TABLE IF NOT EXISTS endpoint_type_detection (
	provider_id TEXT NOT NULL,
	base_url TEXT NOT NULL,
	detection TEXT NOT NULL,
	PRIMARY KEY (provider_id, base_url)
);
CREATE TABLE IF NOT EXISTS local_model_discovery_probe (
	probe_key TEXT PRIMARY KEY NOT NULL,
	lease_id TEXT,
	expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS composed_catalog (
	slot INTEGER PRIMARY KEY CHECK(slot = 1), inputs TEXT NOT NULL, created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL, checksum TEXT NOT NULL, payload BLOB NOT NULL
);
CREATE TRIGGER IF NOT EXISTS model_cache_models_hash_reset
AFTER UPDATE OF models ON model_cache
WHEN NEW.models_hash = OLD.models_hash
BEGIN
	UPDATE model_cache SET models_hash = ''
	WHERE provider_id = NEW.provider_id AND materialization_policy = NEW.materialization_policy;
END;
`

const ompPolicy = "app-X:builder-2:rules-1-h:compat-ref-1"

// ompRow is a v15 payload as omp writes it: the second model carries a compact
// compat reference (a number) and extra keys omp-lite ignores.
const ompRow = `[
 {"id":"meta/muse-ember-1.1","name":"Muse Ember 1.1","api":"openai-responses","provider":"commandcode","baseUrl":"https://omp.test/v1",
  "reasoning":true,"input":["text","image"],"cost":{"input":1,"output":2,"cacheRead":0.5,"cacheWrite":0},"contextWindow":262144,"maxTokens":null,
  "supportsComputerUseConfig":null,"identity":{"class":"x"},"compat":{"supportsStore":false},
  "thinking":{"mode":"effort","efforts":["low","high"],"defaultLevel":"low"}},
 {"id":"second","name":"Second","api":"openai-completions","provider":"commandcode","baseUrl":"https://omp.test/v1","reasoning":false,
  "input":["text"],"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0},"contextWindow":1000,"maxTokens":500,"compat":0}]`

// ompDB creates a models.db with omp's DDL under dir and returns its path.
func ompDB(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "models.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(delete)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(ompDDL); err != nil {
		t.Fatal(err)
	}
	return path
}

func ompInsert(t *testing.T, path, provider string, version int, policy string, updatedAt int64, authoritative int, models string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(delete)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO model_cache (provider_id, version, materialization_policy, updated_at, authoritative, models)
		VALUES (?,?,?,?,?,?)`, provider, version, policy, updatedAt, authoritative, models); err != nil {
		t.Fatal(err)
	}
}

const testCatalog = `{"version":1,"generatedAt":"x","source":"test",
"providers":{"commandcode":[
 {"id":"catalog-only","name":"Catalog Only","api":"openai-completions","baseUrl":"https://cat/v1","contextWindow":5000,"maxTokens":900},
 {"id":"typesafe/jev","api":"openai-completions","baseUrl":"https://cat/v1"}],
 "groq":[{"id":"llama","name":"Llama","api":"openai-completions","baseUrl":"https://api.groq.com/openai/v1","reasoning":true,"contextWindow":8000,"maxTokens":2000}]},
"references":{},"aliases":{},"suffixes":[],"discoverySeeds":{"commandcode":["typesafe/jev"]},
"apiRoutes":{"commandcode":{"default":"openai-completions","routes":[
 {"api":"anthropic-messages","prefix":["claude-"]},{"api":"openai-responses","exact":["gpt-5.5"]}]}}}`

// server is a fake provider endpoint that counts requests per path.
type server struct {
	*httptest.Server
	mu    sync.Mutex
	hits  map[string]int
	auth  map[string]string
	reply map[string]func(w http.ResponseWriter)
}

func newServer(t *testing.T) *server {
	t.Helper()
	s := &server{hits: map[string]int{}, auth: map[string]string{}, reply: map[string]func(http.ResponseWriter){}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits[r.URL.Path]++
		s.auth[r.URL.Path] = r.Header.Get("Authorization")
		reply := s.reply[r.URL.Path]
		s.mu.Unlock()
		if r.Header.Get("Accept") != "application/json" {
			http.Error(w, "bad accept", http.StatusNotAcceptable)
			return
		}
		if reply == nil {
			http.NotFound(w, r)
			return
		}
		reply(w)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *server) json(path, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reply[path] = func(w http.ResponseWriter) { w.Write([]byte(body)) }
}

func (s *server) count(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

const (
	ccPath   = "/provider/v1/models"
	groqPath = "/groq/models"
)

// env is a temp agent dir and a config whose providers point at the server.
type env struct {
	dir string
	cfg *config.Config
	srv *server
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	srv := newServer(t)
	yml := filepath.Join(dir, "models.yml")
	body := fmt.Sprintf("providers:\n  commandcode:\n    baseUrl: %s/provider\n  groq:\n    baseUrl: %s/groq\n", srv.URL, srv.URL)
	if err := os.WriteFile(yml, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	catalog := filepath.Join(dir, "models.json")
	if err := os.WriteFile(catalog, []byte(testCatalog), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(yml)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := config.LoadModelCatalog(catalog)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(cat)
	return &env{dir: dir, cfg: cfg, srv: srv}
}

func (e *env) refresh(strategy Strategy, now time.Time, providers ...string) map[string]Result {
	results := Refresh(context.Background(), e.cfg, Options{
		Strategy:  strategy,
		Providers: providers,
		Key:       func(context.Context, string) (string, bool) { return "sk-test-key-123", true },
		AgentDir:  e.dir,
		Now:       func() time.Time { return now },
	})
	out := map[string]Result{}
	for _, r := range results {
		out[r.Provider] = r
	}
	return out
}

func ids(cfg *config.Config, provider string) string {
	return strings.Join(cfg.CatalogModelIDs(provider), ",")
}

func TestFetchShapes(t *testing.T) {
	s := newServer(t)
	s.json("/array/models", `[{"id":"b"},{"id":"a","name":"A","supports_reasoning":true,"context_length":"32000","max_completion_tokens":4096},{"id":"b","name":"B2"}]`)
	s.json("/data/models", `{"data":[{"id":"d"}]}`)
	s.json("/models/models", `{"models":[{"id":"m"}]}`)
	s.json("/result/models", `{"result":[{"id":"r"}]}`)
	s.json("/items/models", `{"items":[{"id":"i"}]}`)
	s.json("/nested/models", `{"object":"list","data":{"models":[{"id":"n"}]}}`)
	s.json("/fallthrough/models", `{"data":"nope","models":[{"id":"f"}]}`)
	s.json("/dropped/models", `{"data":[{"id":""},{"name":"no id"},{"id":7},{"id":"badname","name":5},"x",{"id":"ok","name":null}]}`)
	s.json("/empty/models", `{"data":[]}`)
	s.json("/noenvelope/models", `{"object":"list"}`)
	s.json("/notjson/models", `<html>`)
	s.json("/null/models", `null`)

	ctx := context.Background()
	hc := &http.Client{Timeout: fetchTimeout}
	got := func(path string) []config.DiscoveredModel {
		t.Helper()
		rows, err := fetchGeneric(ctx, hc, s.URL+path+"/", "sk-test-key-123")
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return rows
	}

	rows := got("/array")
	want := []config.DiscoveredModel{
		{ID: "a", Name: "A", API: "openai-completions", BaseURL: s.URL + "/array", Reasoning: true, Input: []string{"text"}, ContextWindow: 32000, MaxTokens: 4096},
		{ID: "b", Name: "B2", API: "openai-completions", BaseURL: s.URL + "/array", Input: []string{"text"}},
	}
	if !reflect.DeepEqual(rows, want) {
		t.Fatalf("array rows:\n got %+v\nwant %+v", rows, want)
	}
	if s.auth["/array/models"] != "Bearer sk-test-key-123" {
		t.Fatalf("Authorization = %q", s.auth["/array/models"])
	}
	for path, id := range map[string]string{"/data": "d", "/models": "m", "/result": "r", "/items": "i", "/nested": "n", "/fallthrough": "f"} {
		if rows := got(path); len(rows) != 1 || rows[0].ID != id {
			t.Errorf("%s: rows = %+v, want [%s]", path, rows, id)
		}
	}
	if rows := got("/dropped"); len(rows) != 1 || rows[0].ID != "ok" {
		t.Errorf("entries without a usable id/name: rows = %+v", rows)
	}
	if rows := got("/empty"); rows == nil || len(rows) != 0 {
		t.Errorf("an empty success is [], got %#v", rows)
	}
	for _, path := range []string{"/noenvelope", "/notjson", "/null", "/missing"} {
		if _, err := fetchGeneric(ctx, hc, s.URL+path, ""); err == nil {
			t.Errorf("%s: want an error", path)
		}
	}
	if _, err := fetchGeneric(ctx, hc, s.URL+"/missing", ""); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Errorf("non-2xx error = %v", err)
	}
	s.json("/nokey/models", `[]`)
	if _, err := fetchGeneric(ctx, hc, s.URL+"/nokey", ""); err != nil || s.auth["/nokey/models"] != "" {
		t.Errorf("no key sends no Authorization: err %v, header %q", err, s.auth["/nokey/models"])
	}
}

func TestCommandCodeMapping(t *testing.T) {
	e := newEnv(t)
	e.srv.json(ccPath, `{"data":[
		{"id":"claude-sonnet-9","name":"  Claude 9 ","context_length":200000,"max_completion_tokens":1234,"reasoning":true},
		{"id":"gpt-5.5","context_length":400000},
		{"id":"meta/muse-ember-1.1","name":"Muse Ember 1.1","context_length":"262144"},
		{"id":"typesafe/jev"}]}`)
	cat := e.cfg.ModelCatalog()
	rows, err := fetchCommandCode(context.Background(), &http.Client{}, e.srv.URL+"/provider/v1/", "", cat)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]config.DiscoveredModel{}
	for _, r := range rows {
		byID[r.ID] = r
	}
	base, disc := e.srv.URL+"/provider", e.srv.URL+"/provider/v1"
	for id, want := range map[string]config.DiscoveredModel{
		"claude-sonnet-9":     {Name: "Claude 9", API: "anthropic-messages", BaseURL: base, ContextWindow: 200000},
		"gpt-5.5":             {Name: "gpt-5.5", API: "openai-responses", BaseURL: disc, ContextWindow: 400000},
		"meta/muse-ember-1.1": {Name: "Muse Ember 1.1", API: "openai-completions", BaseURL: disc, ContextWindow: 262144},
	} {
		got := byID[id]
		want.ID, want.Input = id, []string{"text"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", id, got, want)
		}
	}
	if len(rows) != 4 || rows[0].ID != "claude-sonnet-9" {
		t.Errorf("rows = %+v, want 4 sorted by id", rows)
	}

	// A catalog without the route table skips commandcode with a regenerate hint.
	if _, err := fetchCommandCode(context.Background(), &http.Client{}, base, "", &config.ModelCatalog{}); err == nil || !strings.Contains(err.Error(), "gen-models-catalog") {
		t.Errorf("missing route table: err = %v", err)
	}
	e.srv.mu.Lock()
	hits := e.srv.hits[ccPath]
	e.srv.mu.Unlock()
	if hits != 1 {
		t.Errorf("hits = %d, the skipped fetch must not reach the network", hits)
	}
}

func TestOmpRowTieTakesTheLaterRow(t *testing.T) {
	e := newEnv(t)
	path := ompDB(t, e.dir)
	now := time.UnixMilli(10_000_000_000)
	ms := now.UnixMilli()
	ompInsert(t, path, "commandcode", 15, "app-A:builder-2", ms-1_000, 1, `[{"id":"first"}]`)
	ompInsert(t, path, "commandcode", 15, "app-B:builder-2", ms-1_000, 1, `[{"id":"second"}]`)
	c := openCache(e.dir)
	defer c.close()
	row := c.read(context.Background(), "commandcode", e.srv.URL+"/provider", now)
	if row == nil || len(row.Models) != 1 || row.Models[0].ID != "second" {
		t.Fatalf("row = %+v", row)
	}
}

func TestReadsOmpRow(t *testing.T) {
	e := newEnv(t)
	path := ompDB(t, e.dir)
	now := time.UnixMilli(10_000_000_000)
	ms := now.UnixMilli()
	// An older app row, a v14 row that must be ignored, and a non-app policy.
	ompInsert(t, path, "commandcode", 15, "app-OLD:builder-2:rules-1-h", ms-3_000, 0, `[{"id":"old","name":"Old","api":"openai-completions","provider":"commandcode","baseUrl":"","reasoning":false,"input":["text"],"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0},"contextWindow":null,"maxTokens":null}]`)
	ompInsert(t, path, "commandcode", 14, "app-V14:builder-2", ms-1, 1, `[{"id":"v14"}]`)
	ompInsert(t, path, "commandcode", 15, "omp-lite:1", ms-1, 1, `[{"id":"foreign"}]`)
	ompInsert(t, path, "commandcode", 15, ompPolicy, ms-2_000, 1, ompRow)

	c := openCache(e.dir)
	defer c.close()
	row := c.read(context.Background(), "commandcode", e.srv.URL+"/provider", now)
	if row == nil || row.UpdatedAt != ms-2_000 || !row.Authoritative || !row.Prune || len(row.Models) != 2 {
		t.Fatalf("row = %+v", row)
	}
	first := row.Models[0]
	if first.ID != "meta/muse-ember-1.1" || first.API != "openai-responses" || first.BaseURL != "https://omp.test/v1" || !first.Reasoning ||
		len(first.Input) != 2 || first.Cost.Input != 1 || first.ContextWindow != 262144 || first.MaxTokens != 0 ||
		first.Thinking == nil || first.Thinking.Default != "low" {
		t.Fatalf("first model = %+v", first)
	}
	if row.Models[1].ID != "second" || row.Models[1].MaxTokens != 500 {
		t.Fatalf("second model (compat 0) = %+v", row.Models[1])
	}

	// A freshness side row wins while its payload_updated_at names the payload.
	db, _ := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(delete)")
	_, err := db.Exec(`INSERT INTO model_cache_freshness VALUES ('commandcode', ?, ?, ?, 0)`, ompPolicy, ms-2_000, ms-500)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	// The side row governs freshness only: the payload's bit still prunes.
	if row := c.read(context.Background(), "commandcode", e.srv.URL+"/provider", now); row == nil || row.UpdatedAt != ms-500 || row.Authoritative || !row.Prune {
		t.Fatalf("freshness override: row = %+v", row)
	}
	if res := e.refresh(Offline, now, "commandcode")["commandcode"]; res.Source != "cache" || ids(e.cfg, "commandcode") != "typesafe/jev,meta/muse-ember-1.1,second" {
		t.Fatalf("a non-fresh-authoritative side row must not stop the prune: %+v, ids %s", res, ids(e.cfg, "commandcode"))
	}
	// A side row for another payload is ignored.
	db, _ = sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(delete)")
	_, err = db.Exec(`UPDATE model_cache_freshness SET payload_updated_at = 1`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if row := c.read(context.Background(), "commandcode", e.srv.URL+"/provider", now); row == nil || row.UpdatedAt != ms-2_000 || !row.Authoritative {
		t.Fatalf("stale side row: row = %+v", row)
	}

	// Offline applies the row to the config.
	res := e.refresh(Offline, now, "commandcode")["commandcode"]
	if res.Source != "cache" || e.srv.count(ccPath) != 0 {
		t.Fatalf("offline: %+v, hits %d", res, e.srv.count(ccPath))
	}
	if got := ids(e.cfg, "commandcode"); got != "typesafe/jev,meta/muse-ember-1.1,second" {
		t.Fatalf("authoritative cache keeps the seed and the cached ids, got %s", got)
	}
}

func TestOnlineIfUncachedPolicy(t *testing.T) {
	now := time.UnixMilli(10_000_000_000)
	ago := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
	for _, tc := range []struct {
		name          string
		seed          *cachedRow
		wantHits      int
		wantSource    string
		wantAnyModels string
	}{
		{"no row", nil, 1, "live", "fresh-live"},
		{"fresh authoritative", &cachedRow{UpdatedAt: ago(119 * time.Minute), Authoritative: true}, 0, "cache", "from-cache"},
		{"expired authoritative", &cachedRow{UpdatedAt: ago(121 * time.Minute), Authoritative: true}, 1, "live", "fresh-live"},
		{"fresh non-authoritative under 5 min", &cachedRow{UpdatedAt: ago(4 * time.Minute)}, 0, "cache", "from-cache"},
		{"fresh non-authoritative at 5 min", &cachedRow{UpdatedAt: ago(5 * time.Minute)}, 1, "live", "fresh-live"},
		{"timestamp in the future", &cachedRow{UpdatedAt: ago(-time.Minute), Authoritative: true}, 1, "live", "fresh-live"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.srv.json(groqPath, `{"data":[{"id":"fresh-live"}]}`)
			if tc.seed != nil {
				c := openCache(e.dir)
				row := *tc.seed
				row.Models = []config.DiscoveredModel{{ID: "from-cache", API: "openai-completions"}}
				if err := c.write(context.Background(), "groq", row); err != nil {
					t.Fatal(err)
				}
				c.close()
			}
			res := e.refresh(OnlineIfUncached, now, "groq")["groq"]
			if res.Err != nil || res.Source != tc.wantSource || e.srv.count(groqPath) != tc.wantHits {
				t.Fatalf("result %+v, hits %d; want source %s, hits %d", res, e.srv.count(groqPath), tc.wantSource, tc.wantHits)
			}
			if !strings.Contains(ids(e.cfg, "groq"), tc.wantAnyModels) {
				t.Fatalf("groq ids = %s, want %s", ids(e.cfg, "groq"), tc.wantAnyModels)
			}
		})
	}

	t.Run("offline never fetches", func(t *testing.T) {
		e := newEnv(t)
		e.srv.json(groqPath, `{"data":[{"id":"x"}]}`)
		res := e.refresh(Offline, now, "groq")["groq"]
		if res.Source != "" || e.srv.count(groqPath) != 0 {
			t.Fatalf("result %+v, hits %d", res, e.srv.count(groqPath))
		}
	})

	t.Run("a provider that needs a key is not fetched without one", func(t *testing.T) {
		e := newEnv(t)
		e.srv.json(groqPath, `{"data":[{"id":"x"}]}`)
		results := Refresh(context.Background(), e.cfg, Options{Strategy: Online, Providers: []string{"groq"}, AgentDir: e.dir, Now: func() time.Time { return now }})
		if results[0].Err != nil || e.srv.count(groqPath) != 0 {
			t.Fatalf("result %+v, hits %d", results[0], e.srv.count(groqPath))
		}
	})
}

func TestOnlineForcesFetch(t *testing.T) {
	e := newEnv(t)
	now := time.UnixMilli(10_000_000_000)
	e.srv.json(groqPath, `{"data":[{"id":"one"}]}`)
	e.refresh(OnlineIfUncached, now, "groq")
	e.srv.json(groqPath, `{"data":[{"id":"two"}]}`)
	if r := e.refresh(OnlineIfUncached, now, "groq")["groq"]; r.Source != "cache" || e.srv.count(groqPath) != 1 {
		t.Fatalf("a fresh cache serves online-if-uncached: %+v, hits %d", r, e.srv.count(groqPath))
	}
	if r := e.refresh(Online, now, "groq")["groq"]; r.Source != "live" || e.srv.count(groqPath) != 2 {
		t.Fatalf("online must fetch: %+v, hits %d", r, e.srv.count(groqPath))
	}
	if got := ids(e.cfg, "groq"); got != "llama,two" {
		t.Fatalf("ids = %s, want the catalog row kept and the new live id added", got)
	}
	if e.srv.auth[groqPath] != "Bearer sk-test-key-123" {
		t.Fatalf("Authorization = %q", e.srv.auth[groqPath])
	}
}

func TestFailureRepersistsPrior(t *testing.T) {
	e := newEnv(t)
	now := time.UnixMilli(10_000_000_000)
	e.srv.json(ccPath, `{"data":[{"id":"meta/muse-ember-1.1"}]}`)
	if r := e.refresh(Online, now.Add(-3*time.Hour), "commandcode")["commandcode"]; r.Err != nil || r.Source != "live" {
		t.Fatalf("first fetch: %+v", r)
	}
	e.srv.mu.Lock()
	e.srv.reply[ccPath] = func(w http.ResponseWriter) { http.Error(w, "boom sk-test-key-123", http.StatusBadGateway) }
	e.srv.mu.Unlock()

	r := e.refresh(OnlineIfUncached, now, "commandcode")["commandcode"]
	if r.Err == nil || !strings.Contains(r.Err.Error(), "HTTP 502") || strings.Contains(r.Err.Error(), "sk-test") {
		t.Fatalf("failure: %+v", r)
	}
	// The prior payload was an authoritative snapshot, so it still prunes.
	if r.Source != "cache" || ids(e.cfg, "commandcode") != "typesafe/jev,meta/muse-ember-1.1" {
		t.Fatalf("prior roster not applied with its prune: %+v, ids %s", r, ids(e.cfg, "commandcode"))
	}
	c := openCache(e.dir)
	row := c.read(context.Background(), "commandcode", e.srv.URL+"/provider", now)
	c.close()
	if row == nil || row.Authoritative || !row.Prune || row.UpdatedAt != now.UnixMilli() || len(row.Models) != 1 {
		t.Fatalf("re-persisted row = %+v", row)
	}
	// The snapshot backs off: 1 minute later nothing is fetched, 5 minutes later it is.
	hits := e.srv.count(ccPath)
	e.refresh(OnlineIfUncached, now.Add(time.Minute), "commandcode")
	if e.srv.count(ccPath) != hits {
		t.Fatal("fetched again inside the retry back-off")
	}
	e.refresh(OnlineIfUncached, now.Add(5*time.Minute), "commandcode")
	if e.srv.count(ccPath) != hits+1 {
		t.Fatal("did not retry after the back-off")
	}

	// Later runs inside the back-off apply the roster with its prune too.
	e3 := newEnv(t)
	c3 := openCache(e3.dir)
	if err := c3.write(context.Background(), "commandcode", cachedRow{Models: []config.DiscoveredModel{{ID: "kept", API: "openai-completions"}}, UpdatedAt: now.UnixMilli(), Prune: true}); err != nil {
		t.Fatal(err)
	}
	c3.close()
	if r := e3.refresh(OnlineIfUncached, now, "commandcode")["commandcode"]; r.Source != "cache" || ids(e3.cfg, "commandcode") != "typesafe/jev,kept" {
		t.Fatalf("non-fresh row with prune: %+v, ids %s", r, ids(e3.cfg, "commandcode"))
	}

	// A failure with no prior roster writes nothing and applies nothing.
	e2 := newEnv(t)
	e2.srv.reply[groqPath] = func(w http.ResponseWriter) { http.Error(w, "no", http.StatusUnauthorized) }
	if r := e2.refresh(Online, now, "groq")["groq"]; r.Err == nil || r.Source != "" {
		t.Fatalf("failure without prior: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(e2.dir, "lite", "models-cache.db")); !os.IsNotExist(err) {
		t.Fatalf("a failed first fetch created the cache (stat err %v)", err)
	}
	if got := ids(e2.cfg, "groq"); got != "llama" {
		t.Fatalf("ids = %s", got)
	}
}

func TestOmpDBUntouchedByRefresh(t *testing.T) {
	e := newEnv(t)
	path := ompDB(t, e.dir)
	now := time.UnixMilli(10_000_000_000)
	ompInsert(t, path, "commandcode", 15, ompPolicy, now.UnixMilli()-1_000, 1, ompRow)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	e.srv.json(groqPath, `{"data":[{"id":"x"}]}`)
	e.srv.json(ccPath, `{"data":[{"id":"y"}]}`)
	e.refresh(Online, now, "groq", "commandcode")                          // writes lite's cache for both providers
	e.refresh(OnlineIfUncached, now.Add(time.Hour), "groq", "commandcode") // reads both caches
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("models.db changed")
	}
	entries, _ := os.ReadDir(e.dir)
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), "models.db-") {
			t.Fatalf("a side file %s appeared beside models.db", ent.Name())
		}
	}
	if _, err := os.Stat(filepath.Join(e.dir, "lite", "models-cache.db")); err != nil {
		t.Fatalf("lite cache not written: %v", err)
	}
	// omp's row is fresh, so it wins over lite's newer one: it carries limits
	// and ladders omp-lite cannot compute.
	c := openCache(e.dir)
	defer c.close()
	if row := c.read(context.Background(), "commandcode", e.srv.URL+"/provider", now); row == nil || row.UpdatedAt != now.UnixMilli()-1_000 || row.Models[0].ID != "meta/muse-ember-1.1" {
		t.Fatalf("fresh omp row: %+v", row)
	}
	// Once omp's row needs a refetch, the newer lite row wins.
	if row := c.read(context.Background(), "commandcode", e.srv.URL+"/provider", now.Add(3*time.Hour)); row != nil && row.Models[0].ID != "y" {
		t.Fatalf("stale omp row: %+v", row)
	}
}

// writeWALFixture builds models.db in WAL mode with one commandcode row. With
// keepOpen the connection stays open, so -wal and -shm stay beside the file
// (omp is running); without it they are gone when it returns.
func writeWALFixture(t *testing.T, dir string, now time.Time, keepOpen bool) (path string, closeDB func()) {
	t.Helper()
	path = filepath.Join(dir, "models.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(wal)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(ompDDL); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO model_cache (provider_id, version, materialization_policy, updated_at, authoritative, models)
		VALUES ('commandcode', 15, ?, ?, 1, ?)`, ompPolicy, now.UnixMilli()-1_000, ompRow); err != nil {
		t.Fatal(err)
	}
	if !walMode(path) {
		t.Fatal("the fixture is not in WAL mode")
	}
	if keepOpen {
		return path, func() { db.Close() }
	}
	db.Close()
	for _, side := range []string{"-wal", "-shm"} {
		if exists(path + side) {
			t.Fatalf("the closed fixture left %s behind", path+side)
		}
	}
	return path, func() {}
}

func sideFiles(dir string) []string {
	var found []string
	entries, _ := os.ReadDir(dir)
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), "models.db-") {
			found = append(found, ent.Name())
		}
	}
	return found
}

// A read-only connection to a WAL database without -wal and -shm would create
// both; omp-lite opens such a database immutable instead.
func TestWALOmpDBWithoutSideFilesStaysUntouched(t *testing.T) {
	e := newEnv(t)
	now := time.UnixMilli(10_000_000_000)
	path, _ := writeWALFixture(t, e.dir, now, false)
	before, _ := os.ReadFile(path)

	res := e.refresh(Offline, now, "commandcode")["commandcode"]
	if res.Source != "cache" || ids(e.cfg, "commandcode") != "typesafe/jev,meta/muse-ember-1.1,second" {
		t.Fatalf("the WAL database was not read: %+v, ids %s", res, ids(e.cfg, "commandcode"))
	}
	e.srv.json(groqPath, `{"data":[{"id":"x"}]}`)
	e.refresh(Online, now, "groq") // writes lite's cache beside it
	after, _ := os.ReadFile(path)
	if string(before) != string(after) || len(sideFiles(e.dir)) != 0 {
		t.Fatalf("models.db changed or grew side files %v", sideFiles(e.dir))
	}
}

// With both side files present omp is running: the database opens read-only
// and its WAL is read.
func TestWALOmpDBWithSideFilesIsRead(t *testing.T) {
	e := newEnv(t)
	now := time.UnixMilli(10_000_000_000)
	_, closeDB := writeWALFixture(t, e.dir, now, true)
	defer closeDB()
	if len(sideFiles(e.dir)) != 2 {
		t.Fatalf("expected -wal and -shm beside the open fixture, have %v", sideFiles(e.dir))
	}
	res := e.refresh(Offline, now, "commandcode")["commandcode"]
	if res.Source != "cache" || ids(e.cfg, "commandcode") != "typesafe/jev,meta/muse-ember-1.1,second" {
		t.Fatalf("the live WAL database was not read: %+v, ids %s", res, ids(e.cfg, "commandcode"))
	}
}

// One side file without the other is not a state omp-lite can read safely.
func TestWALOmpDBWithOneSideFileIsSkipped(t *testing.T) {
	e := newEnv(t)
	now := time.UnixMilli(10_000_000_000)
	path, _ := writeWALFixture(t, e.dir, now, false)
	if err := os.WriteFile(path+"-wal", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if res := e.refresh(Offline, now, "commandcode")["commandcode"]; res.Source != "" {
		t.Fatalf("a database with only -wal was read: %+v", res)
	}
	if got := sideFiles(e.dir); len(got) != 1 || got[0] != "models.db-wal" {
		t.Fatalf("side files = %v", got)
	}
}

func TestSuccessfulEmptyRosterPrunesToSeeds(t *testing.T) {
	e := newEnv(t)
	now := time.UnixMilli(10_000_000_000)
	e.srv.json(ccPath, `{"data":[]}`)
	r := e.refresh(Online, now, "commandcode")["commandcode"]
	if r.Err != nil || r.Source != "live" || ids(e.cfg, "commandcode") != "typesafe/jev" {
		t.Fatalf("result %+v, ids %s", r, ids(e.cfg, "commandcode"))
	}
	// Stored as not fresh-authoritative, so the next run retries within 5 minutes.
	c := openCache(e.dir)
	row := c.read(context.Background(), "commandcode", e.srv.URL+"/provider", now)
	c.close()
	if row == nil || row.Authoritative || !row.Prune {
		t.Fatalf("stored row = %+v", row)
	}
}

func TestSeedsTakeTheConfiguredBasePath(t *testing.T) {
	e := newEnv(t)
	e.srv.json(ccPath, `{"data":[{"id":"typesafe/jev","name":"Live Jev","context_length":1},{"id":"other"}]}`)
	e.refresh(Online, time.UnixMilli(10_000_000_000), "commandcode")
	jev, err := e.cfg.Resolve("commandcode/typesafe/jev")
	if err != nil || jev.Name != "" || jev.ContextWindow != 0 || jev.BaseURL != e.srv.URL+"/provider" {
		t.Fatalf("seed = %+v, err %v: the authored row stands, at the configured base path", jev, err)
	}
}

func TestOversizedBodyIsAnError(t *testing.T) {
	e := newEnv(t)
	e.srv.mu.Lock()
	e.srv.reply[groqPath] = func(w http.ResponseWriter) {
		chunk := []byte(strings.Repeat(" ", 1<<20))
		w.Write([]byte(`{"data":[{"id":"x"}],"pad":"`))
		for i := 0; i < 33; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}
	e.srv.mu.Unlock()
	r := e.refresh(Online, time.UnixMilli(10_000_000_000), "groq")["groq"]
	if r.Err == nil || !strings.Contains(r.Err.Error(), "more than 32 MiB") || r.Source != "" {
		t.Fatalf("result %+v", r)
	}
}

func TestMissingOrEmptyOmpDBIsNotCreatedOrChanged(t *testing.T) {
	now := time.UnixMilli(10_000_000_000)
	e := newEnv(t)
	e.srv.json(groqPath, `{"data":[{"id":"x"}]}`)
	if r := e.refresh(OnlineIfUncached, now, "groq")["groq"]; r.Source != "live" || e.srv.count(groqPath) != 1 {
		t.Fatalf("first run: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "models.db")); !os.IsNotExist(err) {
		t.Fatalf("models.db was created (stat err %v)", err)
	}
	if r := e.refresh(OnlineIfUncached, now.Add(time.Minute), "groq")["groq"]; r.Source != "cache" || e.srv.count(groqPath) != 1 {
		t.Fatalf("second run must read lite's cache: %+v, hits %d", r, e.srv.count(groqPath))
	}

	// A models.db without omp's tables stays table-less and is not read.
	e = newEnv(t)
	path := filepath.Join(e.dir, "models.db")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e.srv.json(groqPath, `{"data":[{"id":"x"}]}`)
	if r := e.refresh(Online, now, "groq")["groq"]; r.Source != "live" {
		t.Fatalf("empty models.db: %+v", r)
	}
	if info, err := os.Stat(path); err != nil || info.Size() != 0 {
		t.Fatalf("empty models.db changed: %v, %v", info, err)
	}
	// A table with the wrong columns is not read either.
	db, _ := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(delete)")
	_, err := db.Exec(`CREATE TABLE model_cache (provider_id TEXT, models TEXT); CREATE TABLE model_cache_freshness (provider_id TEXT)`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if c := openCache(e.dir); c.omp != nil {
		t.Fatal("a models.db with other columns was opened")
	} else {
		c.close()
	}
}

// A forced refresh still fetches and caches, but while omp's row is fresh the
// applied list is omp's, so refresh shows what later listings resolve.
func TestOnlineRefreshAppliesFreshOmpRow(t *testing.T) {
	e := newEnv(t)
	path := ompDB(t, e.dir)
	now := time.UnixMilli(10_000_000_000)
	ompInsert(t, path, "commandcode", 15, ompPolicy, now.UnixMilli()-1_000, 1, ompRow)
	e.srv.json(ccPath, `{"data":[{"id":"y"}]}`)
	res := e.refresh(Online, now, "commandcode")["commandcode"]
	if e.srv.count(ccPath) != 1 {
		t.Fatalf("fetches = %d, want 1", e.srv.count(ccPath))
	}
	if got := ids(e.cfg, "commandcode"); !strings.Contains(got, "meta/muse-ember-1.1") {
		t.Fatalf("applied list %q, want omp's fresh row", got)
	}
	if len(res.Models) == 0 || res.Models[0].ID != "meta/muse-ember-1.1" {
		t.Fatalf("result models %+v, want omp's row", res.Models)
	}
}

func TestPositiveRejectsValuesAnIntCannotHold(t *testing.T) {
	for in, want := range map[any]int{"Inf": 0, "+Infinity": 0, "NaN": 0, float64(1e20): 0, "-5": 0, "4096": 4096, float64(8192): 8192} {
		if got := positive(in); got != want {
			t.Errorf("positive(%v) = %d, want %d", in, got, want)
		}
	}
}

// stopAtEOF stops the caller's context once the response body is read, the
// moment a shutdown can interrupt a fetch that has just succeeded.
type stopAtEOF struct {
	http.RoundTripper
	stop context.CancelFunc
}

func (s stopAtEOF) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := s.RoundTripper.RoundTrip(r)
	if err == nil {
		resp.Body = &eofHook{ReadCloser: resp.Body, stop: s.stop}
	}
	return resp, err
}

type eofHook struct {
	io.ReadCloser
	stop context.CancelFunc
}

func (b *eofHook) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.stop()
	}
	return n, err
}

func TestRosterFetchedBeforeCancelIsCached(t *testing.T) {
	e := newEnv(t)
	e.srv.json(groqPath, `{"data":[{"id":"fresh-live"}]}`)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	now := time.UnixMilli(10_000_000_000)
	Refresh(ctx, e.cfg, Options{
		Strategy:  Online,
		Providers: []string{"groq"},
		Key:       func(context.Context, string) (string, bool) { return "sk-test-key-123", true },
		AgentDir:  e.dir,
		HTTP:      &http.Client{Transport: stopAtEOF{RoundTripper: http.DefaultTransport, stop: stop}},
		Now:       func() time.Time { return now },
	})
	c := openCache(e.dir)
	defer c.close()
	if row := c.read(context.Background(), "groq", e.srv.URL+"/groq", now); row == nil || len(row.Models) != 1 || row.Models[0].ID != "fresh-live" {
		t.Fatalf("cached row = %+v", row)
	}
}

// A roster fetched from a proxy names the proxy in every model, so it must not
// outlive the providers.<id>.baseUrl that pointed there.
func TestRosterOfARemovedBaseURLIsNotUsed(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	e.srv.json(ccPath, `{"data":[{"id":"meta/muse-ember-1.1"},{"id":"claude-sonnet-9"}]}`)
	e.srv.json(groqPath, `{"data":[{"id":"x"}]}`)
	for _, id := range []string{"commandcode", "groq"} {
		if r := e.refresh(Online, now, id)[id]; r.Err != nil || len(r.Models) == 0 {
			t.Fatalf("%s: fetch = %+v", id, r)
		}
		if r := e.refresh(Offline, now, id)[id]; r.Source != "cache" || len(r.Models) == 0 {
			t.Fatalf("%s: with the same base = %+v", id, r)
		}
		e.cfg.Providers[id] = config.ProviderConfig{}
		if r := e.refresh(Offline, now, id)[id]; r.Source != "" || len(r.Models) != 0 {
			t.Errorf("%s: with the base removed = %q %+v", id, r.Source, r.Models)
		}
	}
}
