package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omp-lite/internal/config"
	"omp-lite/internal/store"
)

const authDDL = `CREATE TABLE schema_version (version INTEGER PRIMARY KEY); INSERT INTO schema_version VALUES (6);
CREATE TABLE auth_schema_version (id INTEGER PRIMARY KEY CHECK (id = 1), version INTEGER NOT NULL); INSERT INTO auth_schema_version VALUES (1, 9);
CREATE TABLE auth_credentials (id INTEGER PRIMARY KEY AUTOINCREMENT, provider TEXT NOT NULL, credential_type TEXT NOT NULL,
	data TEXT NOT NULL, disabled_cause TEXT DEFAULT NULL, identity_key TEXT DEFAULT NULL,
	created_at INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL DEFAULT 0, salt TEXT DEFAULT NULL);`

// loginApp builds an app over a fixture agent.db under <home>/.omp/agent with
// the given catalog and models.yml.
func loginApp(t *testing.T, catalogJSON, modelsYAML string) (*app, *sql.DB) {
	t.Helper()
	home := t.TempDir()
	base := filepath.Join(home, ".omp", "agent")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	agentPath := filepath.Join(base, "agent.db")
	historyPath := filepath.Join(base, "history.db")
	for path, ddl := range map[string]string{
		agentPath:   authDDL,
		historyPath: `CREATE TABLE history (id INTEGER PRIMARY KEY, prompt TEXT); PRAGMA user_version = 1;`,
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
	st, err := store.Open(store.Paths{Agent: agentPath, History: historyPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	modelsPath := filepath.Join(home, "models.yml")
	catalogPath := filepath.Join(home, "models.json")
	for path, content := range map[string]string{modelsPath: modelsYAML, catalogPath: catalogJSON} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(modelsPath)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := config.LoadModelCatalog(catalogPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(cat)
	return &app{cfg: cfg, store: st, home: home}, st.Agent()
}

func loginCatalog(providers, logins string) string {
	return `{"version":1,"generatedAt":"x","source":"test","providers":{` + providers + `},"references":{},"aliases":{},"suffixes":[],"logins":[` + logins + `]}`
}

const zzModel = `"zz":[{"id":"m1","api":"openai-completions","baseUrl":"https://zz.test/v1","cost":{"input":1,"output":2,"cacheRead":0,"cacheWrite":0},"contextWindow":1000,"maxTokens":100}]`

func TestLoginHookSavesAndReports(t *testing.T) {
	var gotAuth string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(status)
		fmt.Fprint(w, "echo "+strings.TrimPrefix(gotAuth, "Bearer "))
	}))
	defer srv.Close()
	a, db := loginApp(t, loginCatalog(zzModel, `
		{"id":"zz","name":"ZZ Cloud","prompt":"Key?","normalize":"strip-bearer","validate":{"kind":"models-endpoint","url":"`+srv.URL+`/models"}},
		{"id":"nomodel","name":"No Model","prompt":"Key?"},
		{"id":"local","name":"Local","prompt":"Key?","emptyFallback":""},
		{"id":"listedlater","name":"Later","prompt":"Key?","listedFrom":4102444800000},
		{"id":"gone","name":"Gone","prompt":"Key?","disabled":"Gone shut down.","disabledFrom":1000},
		{"id":"soon","name":"Soon","prompt":"Key?","disabled":"Will shut down.","disabledFrom":4102444800000},
		{"id":"quiet","name":"Quiet","prompt":"Key?","hidden":true}`), "providers: {}\n")
	t.Setenv("ZZ_API_KEY", "")
	ctx := context.Background()

	opts := a.loginOptions()
	hidden := map[string]bool{}
	for _, o := range opts {
		hidden[o.ID] = o.Hidden
	}
	if len(opts) != 7 || hidden["zz"] || !hidden["quiet"] || !hidden["listedlater"] || !hidden["gone"] || hidden["soon"] {
		t.Fatalf("options = %+v", opts)
	}
	for _, o := range opts {
		if want := map[string]string{"gone": "Gone shut down."}[o.ID]; o.Disabled != want {
			t.Fatalf("%s: Disabled = %q, want %q", o.ID, o.Disabled, want)
		}
	}

	lines, err := a.login(ctx, "zz", " Bearer sk-live-1\n")
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer sk-live-1" {
		t.Fatalf("probe sent %q", gotAuth)
	}
	want := []string{"Successfully logged in to ZZ Cloud", "Credentials saved to " + filepath.Join(a.home, ".omp", "agent", "agent.db")}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
	var data string
	if err := db.QueryRow("SELECT data FROM auth_credentials WHERE provider = 'zz'").Scan(&data); err != nil || data != `{"key":"sk-live-1","source":"login"}` {
		t.Fatalf("stored %q, %v", data, err)
	}
	// keyFor now resolves it, without a restart.
	if key, err := a.keyFor(ctx, "zz"); err != nil || key != "sk-live-1" {
		t.Fatalf("keyFor = %q, %v", key, err)
	}

	// An environment key shadows the stored one, and the note names it, not its value.
	t.Setenv("ZZ_API_KEY", "env-secret-value")
	lines, err = a.login(ctx, "zz", "sk-live-2")
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 3 || !strings.Contains(lines[2], "ZZ_API_KEY") || strings.Contains(strings.Join(lines, "\n"), "env-secret-value") {
		t.Fatalf("lines = %q", lines)
	}
	t.Setenv("ZZ_API_KEY", "")

	// No model for the provider.
	lines, err = a.login(ctx, "nomodel", "sk-x")
	if err != nil || len(lines) != 3 || !strings.Contains(lines[2], "no models") {
		t.Fatalf("lines = %q, %v", lines, err)
	}

	// A rejected key stores nothing and the error does not hold the key.
	status = http.StatusUnauthorized
	before := queryCount(t, db)
	_, err = a.login(ctx, "zz", "sk-rejected-key")
	if err == nil || strings.Contains(err.Error(), "sk-rejected-key") || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err = %v", err)
	}
	if queryCount(t, db) != before {
		t.Fatal("a rejected key was stored")
	}
	status = http.StatusOK

	// An empty paste with an empty fallback stores nothing.
	before = queryCount(t, db)
	lines, err = a.login(ctx, "local", "  ")
	if err != nil || len(lines) != 1 || queryCount(t, db) != before {
		t.Fatalf("lines = %q, %v, rows %d -> %d", lines, err, before, queryCount(t, db))
	}
	if _, err := a.login(ctx, "nomodel", " "); err == nil {
		t.Fatal("an empty paste without a fallback must fail")
	}

	// A cancelled login stores nothing.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	before = queryCount(t, db)
	if _, err := a.login(cancelled, "nomodel", "sk-late"); err == nil || queryCount(t, db) != before {
		t.Fatalf("cancelled login: %v", err)
	}
}

func queryCount(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM auth_credentials").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestLoginHookDisabledProvider(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		io.WriteString(w, "{}")
	}))
	defer srv.Close()
	validate := `"validate":{"kind":"models-endpoint","url":"` + srv.URL + `"}`
	a, db := loginApp(t, loginCatalog("", `
		{"id":"gone","name":"Gone","prompt":"Key?","disabled":"Gone shut down.","disabledFrom":1000,`+validate+`},
		{"id":"always","name":"Always","prompt":"Key?","disabled":"Closed.",`+validate+`},
		{"id":"soon","name":"Soon","prompt":"Key?","disabled":"Will shut down.","disabledFrom":4102444800000,`+validate+`}`), "providers: {}\n")
	ctx := context.Background()
	for _, id := range []string{"gone", "always"} {
		_, err := a.login(ctx, id, "sk-key")
		if err == nil || err.Error() != id+" is turned off: "+map[string]string{"gone": "Gone shut down.", "always": "Closed."}[id] {
			t.Fatalf("%s: err = %v", id, err)
		}
	}
	if calls != 0 || queryCount(t, db) != 0 {
		t.Fatalf("a disabled provider probed %d times and stored %d rows", calls, queryCount(t, db))
	}
	if _, err := a.login(ctx, "soon", "sk-key"); err != nil {
		t.Fatalf("a scheduled disable not yet in effect: %v", err)
	}
	if _, err := a.login(ctx, "missing", "sk-key"); err == nil {
		t.Fatal("unknown provider accepted")
	}
}

// TestStoredCredentialOrder pins omp's order among stored rows (auth/cascade.ts
// peek): an unexpired OAuth row, then api_key rows saved by /login, then any
// api_key row, each lowest id first, whatever the updated_at.
func TestStoredCredentialOrder(t *testing.T) {
	const far = 4102444800000 // 2100, unix ms
	type seed struct {
		kind, data string
		updated    int
	}
	oauth := func(access string, expires int64) string {
		return fmt.Sprintf(`{"access":%q,"refresh":"r","expires":%d}`, access, expires)
	}
	cases := []struct {
		name string
		rows []seed
		want string
	}{
		{"fresh oauth beats a newer login key", []seed{
			{"api_key", `{"key":"login-key","source":"login"}`, 900},
			{"oauth", oauth("oauth-token", far), 100},
		}, "oauth-token"},
		{"two oauth rows: lowest id wins whatever updated_at", []seed{
			{"oauth", oauth("oauth-first", far), 1},
			{"oauth", oauth("oauth-second", far), 999},
		}, "oauth-first"},
		{"expired oauth loses to a login key", []seed{
			{"oauth", oauth("oauth-expired", 1), 500},
			{"api_key", `{"key":"login-key","source":"login"}`, 1},
		}, "login-key"},
		{"login key beats an older-id plain api_key", []seed{
			{"api_key", `{"key":"plain-key"}`, 0},
			{"api_key", `{"key":"login-key","source":"login"}`, 0},
		}, "login-key"},
		{"two login keys: lowest id wins", []seed{
			{"api_key", `{"key":"login-a","source":"login"}`, 1},
			{"api_key", `{"key":"login-b","source":"login"}`, 999},
		}, "login-a"},
		{"legacy rows with updated_at 0: lowest id", []seed{
			{"api_key", `{"key":"legacy-1"}`, 0},
			{"api_key", `{"key":"legacy-2"}`, 0},
		}, "legacy-1"},
		{"a keyless-fallback login row is not a login key", []seed{
			{"api_key", `{"key":"local-key","source":"login"}`, 0},
			{"api_key", `{"key":"real-login","source":"login"}`, 0},
		}, "real-login"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, db := loginApp(t, loginCatalog("", `{"id":"p","name":"P","prompt":"Key?","emptyFallback":"local-key"}`), "providers: {}\n")
			for _, row := range tc.rows {
				if _, err := db.Exec(`INSERT INTO auth_credentials (provider, credential_type, data, updated_at) VALUES ('p', ?, ?, ?)`,
					row.kind, row.data, row.updated); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.Exec(`INSERT INTO auth_credentials (provider, credential_type, data, updated_at) VALUES ('q', 'api_key', '{"key":"other-provider"}', 1000)`); err != nil {
				t.Fatal(err)
			}
			key, ok, err := a.storedCredential(context.Background(), "p")
			if err != nil || !ok || key != tc.want {
				t.Fatalf("storedCredential = %q, %t, %v; want %q", key, ok, err, tc.want)
			}
		})
	}
	a, _ := loginApp(t, loginCatalog("", ""), "providers: {}\n")
	if _, ok, _ := a.storedCredential(context.Background(), "none"); ok {
		t.Fatal("a provider without rows resolved")
	}
}

// A keyless-fallback marker is skipped as a login key but still serves as the
// last-resort api_key, as in omp.
func TestStoredCredentialKeylessFallbackIsLastResort(t *testing.T) {
	a, db := loginApp(t, loginCatalog("", `{"id":"p","name":"P","prompt":"Key?","emptyFallback":"local-key"}`), "providers: {}\n")
	for _, data := range []string{`{"key":"local-key","source":"login"}`, `{"key":"plain-key"}`} {
		if _, err := db.Exec(`INSERT INTO auth_credentials (provider, credential_type, data) VALUES ('p', 'api_key', ?)`, data); err != nil {
			t.Fatal(err)
		}
	}
	if key, ok, err := a.storedCredential(context.Background(), "p"); err != nil || !ok || key != "local-key" {
		t.Fatalf("storedCredential = %q, %t, %v", key, ok, err)
	}
}

// TestLoginHookSuccessName pins the success line to the rule's connectedName
// when it has one, and the shadow note for a models.yml !command key to what
// is true: the command wins only while it succeeds.
func TestLoginHookSuccessName(t *testing.T) {
	a, _ := loginApp(t, loginCatalog(zzModel, `
		{"id":"zz","name":"ZZ Cloud","connectedName":"ZZ Pro plan","prompt":"Key?"}`), "providers:\n  zz:\n    apiKey: \"!echo cmd\"\n")
	t.Setenv("ZZ_API_KEY", "")
	lines, err := a.login(context.Background(), "zz", "sk-live")
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 3 || lines[0] != "Successfully logged in to ZZ Pro plan" {
		t.Fatalf("lines = %q", lines)
	}
	if want := "Note: the models.yml apiKey !command takes precedence over the stored key only while its command succeeds"; lines[2] != want {
		t.Fatalf("note = %q, want %q", lines[2], want)
	}
}

// A login key the provider refused this run is skipped while another remains;
// once all are refused the lowest id is used again.
func TestStoredCredentialSkipsRejectedKey(t *testing.T) {
	a, db := loginApp(t, loginCatalog("", ""), "providers: {}\n")
	for _, data := range []string{`{"key":"login-a","source":"login"}`, `{"key":"login-b","source":"login"}`} {
		if _, err := db.Exec(`INSERT INTO auth_credentials (provider, credential_type, data) VALUES ('p', 'api_key', ?)`, data); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct{ reject, want string }{{"login-a", "login-b"}, {"login-b", "login-a"}} {
		a.keyRejected("p", step.reject)
		if key, ok, err := a.storedCredential(context.Background(), "p"); err != nil || !ok || key != step.want {
			t.Fatalf("after rejecting %s: storedCredential = %q, %t, %v; want %q", step.reject, key, ok, err, step.want)
		}
	}
}

// An apiKey naming an unset variable yields to the key just stored, so login
// must not say it takes precedence.
func TestLoginHookNoShadowNoteForAnUnsetAPIKeyVariable(t *testing.T) {
	a, _ := loginApp(t, loginCatalog(zzModel, `{"id":"zz","name":"ZZ Cloud","prompt":"Key?"}`), "providers:\n  zz:\n    apiKey: ZZ_PROXY_KEY\n")
	t.Setenv("ZZ_API_KEY", "")
	t.Setenv("ZZ_PROXY_KEY", "")
	lines, err := a.login(context.Background(), "zz", "sk-live")
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 {
		t.Fatalf("lines = %q", lines)
	}
}

// Only omp creates agent.db, so a new user's /login names models.yml and the
// guide section that shows how to write it.
func TestLoginBlockedWithoutAgentDB(t *testing.T) {
	a, _ := loginApp(t, loginCatalog(zzModel, `{"id":"zz","name":"ZZ","prompt":"Key?"}`), "providers: {}\n")
	if got := a.loginBlocked(); got != "" {
		t.Fatalf("with agent.db: %q", got)
	}
	base := t.TempDir()
	st, err := store.Open(store.Paths{Agent: filepath.Join(base, "agent.db"), History: filepath.Join(base, "history.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a.store = st
	got := a.loginBlocked()
	for _, want := range []string{"~/.omp/agent/models.yml", config.GuideURL + "#own-provider"} {
		if !strings.Contains(got, want) {
			t.Errorf("message %q misses %q", got, want)
		}
	}
	guide, err := os.ReadFile("../../docs/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(guide), `id="own-provider"`) {
		t.Error("docs/index.html has no section own-provider")
	}
}
