package cli

import (
	"bytes"
	"database/sql"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omp-lite/internal/config"
	"omp-lite/internal/modeldiscovery"
)

var update = flag.Bool("update", false, "rewrite the golden files")

const modelsFixtureYAML = `providers:
  acme:
    api: openai-completions
    apiKey: literal-key
    models:
      - id: plain
        name: Plain Model
        contextWindow: 128000
        maxTokens: 16384
        cost: {input: 1, output: 2, cacheRead: 0.1}
      - id: smart
        reasoning: true
        input: [text, image]
        thinking: {mode: effort, efforts: [low, high]}
        contextWindow: 1500000
        maxTokens: 64000
      - id: reasoner
        reasoning: true
  commandcode:
    baseUrl: http://127.0.0.1:1/provider
  cmdp:
    api: openai-completions
    apiKey: "!touch COMMAND_RAN"
    models:
      - id: hidden-by-command
`

const modelsFixtureCatalog = `{"version":1,"generatedAt":"2026-12-07T00:00:00Z","source":"test",
"providers":{
"commandcode":[{"id":"zed","name":"Zed","api":"openai-completions","contextWindow":200000,"maxTokens":8000,"cost":{"input":0.5,"output":1.5,"cacheRead":0,"cacheWrite":0,"longContext":{"inputThreshold":128000,"multiplier":2}}},
 {"id":"alpha","api":"anthropic-messages"},
 {"id":"gift","api":"openai-completions","cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0},"pricingStatus":"free"}],
"stranger":[{"id":"locked","api":"openai-completions"}],
"storedonly":[{"id":"kept","api":"openai-completions"}]},
"references":{},"aliases":{},"suffixes":[],
"envKeys":{"commandcode":["COMMAND_CODE_API_KEY","COMMANDCODE_API_KEY"]}}`

// modelsHome writes the fixture models.yml and catalog under a temp HOME and
// clears the environment keys the fixture providers read. The fixture's
// commandcode key points at a dead local port, so a catalog that gains an api
// route table can never send a test to api.commandcode.ai.
func modelsHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	// A key in the developer's shell must not send a test to a real provider.
	for _, p := range modeldiscovery.Providers {
		t.Setenv(strings.ToUpper(strings.ReplaceAll(p.ID, "-", "_"))+"_API_KEY", "")
	}
	for _, name := range []string{"ACME_API_KEY", "CMDP_API_KEY", "COMMANDCODE_API_KEY", "COMMAND_CODE_API_KEY", "STRANGER_API_KEY", "STOREDONLY_API_KEY"} {
		t.Setenv(name, "")
	}
	t.Setenv("COMMANDCODE_API_KEY", "cc-test-key")
	writeFile(t, filepath.Join(home, ".omp", "agent", "models.yml"), strings.ReplaceAll(modelsFixtureYAML, "COMMAND_RAN", filepath.Join(home, "command-ran")))
	writeFile(t, filepath.Join(home, ".omp", "agent", "lite", "models.json"), modelsFixtureCatalog)
	return home
}

func runModels(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := RunModels(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("%s differs from the golden file\n--- got\n%s\n--- want\n%s", name, got, want)
	}
}

func TestRunModelsTable(t *testing.T) {
	if !config.SupportedAPIs["anthropic-messages"] {
		t.Skip("needs the embedded gateway; this is a nogateway build")
	}
	modelsHome(t)
	code, out, errOut := runModels(t)
	if code != 0 || errOut != "" {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	}
	golden(t, "models_table.golden", out)
}

func TestRunModelsJSON(t *testing.T) {
	if !config.SupportedAPIs["anthropic-messages"] {
		t.Skip("needs the embedded gateway; this is a nogateway build")
	}
	modelsHome(t)
	code, out, errOut := runModels(t, "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	}
	if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
		t.Fatalf("--json must print exactly one line, got %q", out)
	}
	golden(t, "models_json.golden", out)

	code, out, _ = runModels(t, "--json", "find", "no-such-model")
	if code != 0 || out != "{\"models\":[]}\n" {
		t.Fatalf("zero matches with --json: exit = %d, out = %q", code, out)
	}
}

func TestRunModelsJSONCarriesCatalogPricing(t *testing.T) {
	if !config.SupportedAPIs["anthropic-messages"] {
		t.Skip("needs the embedded gateway; this is a nogateway build")
	}
	modelsHome(t)
	_, out, _ := runModels(t, "commandcode", "--json")
	for _, want := range []string{
		`"id":"gift"`,
		`"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0},"pricingStatus":"free"`,
		`"cost":{"input":0.5,"output":1.5,"cacheRead":0,"cacheWrite":0,"longContext":{"inputThreshold":128000,"multiplier":2}},"pricingStatus":"fixed"`,
		`"pricingStatus":"unknown"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("--json lacks %s:\n%s", want, out)
		}
	}
}

func TestRunModelsProviderExact(t *testing.T) {
	modelsHome(t)
	code, out, _ := runModels(t, "acme")
	if code != 0 || !strings.HasPrefix(out, "acme (3)\n") || strings.Contains(out, "commandcode") {
		t.Fatalf("exact provider: exit = %d, out = %q", code, out)
	}
	// Flags may follow the pattern.
	code, out, _ = runModels(t, "acme", "--json")
	if code != 0 || strings.Count(out, `"provider":"acme"`) != 3 || strings.Contains(out, "commandcode") {
		t.Fatalf("flag after the pattern: exit = %d, out = %q", code, out)
	}
	// A non-provider pattern falls back to substrings of provider/id and name.
	code, out, _ = runModels(t, "ls", "ZED")
	if code != 0 || !strings.HasPrefix(out, "commandcode (1)\n") || strings.Contains(out, "acme (") {
		t.Fatalf("substring fallback: exit = %d, out = %q", code, out)
	}
}

func TestRunModelsFind(t *testing.T) {
	modelsHome(t)
	code, out, _ := runModels(t, "find", "plain mod")
	if code != 0 || !strings.HasPrefix(out, "acme (1)\n") || !strings.Contains(out, "plain") {
		t.Fatalf("find by name: exit = %d, out = %q", code, out)
	}
	code, out, _ = runModels(t, "find", "commandcode/z")
	if code != 0 || !strings.HasPrefix(out, "commandcode (1)\n") {
		t.Fatalf("find by provider/id: exit = %d, out = %q", code, out)
	}
}

func TestRunModelsFindNeedsPattern(t *testing.T) {
	modelsHome(t)
	for _, args := range [][]string{{"find"}, {"find", "  "}} {
		code, out, errOut := runModels(t, args...)
		if code != 1 || out != "" || !strings.Contains(errOut, "`omp-lite models find` requires a search substring") {
			t.Fatalf("%v: exit = %d, out = %q, stderr = %q", args, code, out, errOut)
		}
	}
}

func TestRunModelsNoMatch(t *testing.T) {
	modelsHome(t)
	code, out, _ := runModels(t, "find", "nothing-like-this")
	if code != 0 || out != "No models matching \"nothing-like-this\"\n" {
		t.Fatalf("exit = %d, out = %q", code, out)
	}
	code, out, _ = runModels(t, "find", `say "hi"`)
	if code != 0 || out != "No models matching \"say \"hi\"\"\n" {
		t.Fatalf("a quote in the pattern prints as typed: exit = %d, out = %q", code, out)
	}
	t.Setenv("COMMANDCODE_API_KEY", "")
	t.Setenv("HOME", t.TempDir())
	code, out, _ = runModels(t)
	if code != 0 || out != "No models available. Set API keys in environment variables.\n" {
		t.Fatalf("no providers: exit = %d, out = %q", code, out)
	}
}

// discoveryHome is a temp HOME whose models.json carries commandcode's api
// route table and whose models.yml points commandcode at baseURL; apiKey is
// further commandcode yaml lines.
func discoveryHome(t *testing.T, baseURL, apiKey string) string {
	t.Helper()
	home := modelsHome(t)
	t.Setenv("COMMANDCODE_API_KEY", "")
	t.Setenv("COMMAND_CODE_API_KEY", "cc-live-key")
	catalog := strings.Replace(modelsFixtureCatalog, `"suffixes":[],`, `"suffixes":[],"apiRoutes":{"commandcode":{"default":"openai-completions","routes":[{"api":"anthropic-messages","prefix":["claude-"]}]}},`, 1)
	writeFile(t, filepath.Join(home, ".omp", "agent", "lite", "models.json"), catalog)
	writeFile(t, filepath.Join(home, ".omp", "agent", "models.yml"), "providers:\n  commandcode:\n    baseUrl: "+baseURL+"/provider\n"+apiKey)
	return home
}

func TestModelsRefreshFetchesCommandCode(t *testing.T) {
	var path, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		w.Write([]byte(`{"data":[{"id":"meta/muse-ember-1.1","name":"Muse Ember 1.1","context_length":262144}]}`))
	}))
	defer srv.Close()
	discoveryHome(t, srv.URL, "")
	code, out, errOut := runModels(t, "refresh")
	if code != 0 || errOut != "" {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	}
	if !strings.Contains(out, "meta/muse-ember-1.1") || !strings.Contains(out, "262K") {
		t.Fatalf("the discovered model is not listed:\n%s", out)
	}
	if path != "/provider/v1/models" || auth != "Bearer cc-live-key" {
		t.Fatalf("request = GET %s with Authorization %q", path, auth)
	}
}

func TestRunModelsCountsCommandKeyWithoutRunningIt(t *testing.T) {
	home := modelsHome(t)
	_, out, _ := runModels(t)
	if !strings.Contains(out, "cmdp (1)") || !strings.Contains(out, "hidden-by-command") {
		t.Fatalf("a !command key counts as available by its presence, as in omp, got:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(home, "command-ran")); !os.IsNotExist(err) {
		t.Fatalf("the !command key ran (stat err = %v)", err)
	}
}

func TestRunModelsReadsOmpEnvName(t *testing.T) {
	if !config.SupportedAPIs["anthropic-messages"] {
		t.Skip("needs the embedded gateway; this is a nogateway build")
	}
	modelsHome(t)
	t.Setenv("COMMANDCODE_API_KEY", "")
	t.Setenv("COMMAND_CODE_API_KEY", "cc-omp-name")
	_, out, _ := runModels(t, "commandcode")
	if !strings.HasPrefix(out, "commandcode (3)\n") {
		t.Fatalf("COMMAND_CODE_API_KEY, omp's name, makes commandcode available:\n%s", out)
	}
}

func TestRunModelsStoredCredential(t *testing.T) {
	home := modelsHome(t)
	agent := filepath.Join(home, ".omp", "agent", "agent.db")
	db, err := sql.Open("sqlite", agent)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE schema_version (version INTEGER PRIMARY KEY); INSERT INTO schema_version VALUES (6);
		CREATE TABLE auth_credentials (id INTEGER PRIMARY KEY AUTOINCREMENT, provider TEXT NOT NULL, credential_type TEXT NOT NULL,
			data TEXT NOT NULL, disabled_cause TEXT DEFAULT NULL, salt TEXT DEFAULT NULL);
		INSERT INTO auth_credentials (provider, credential_type, data) VALUES ('storedonly', 'api_key', '{"key":"sk-stored","source":"login"}');`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runModels(t, "storedonly")
	if code != 0 || !strings.HasPrefix(out, "storedonly (1)\n") || strings.Contains(out+errOut, "sk-stored") {
		t.Fatalf("exit = %d, out = %q, stderr = %q", code, out, errOut)
	}
}

func TestRunModelsWarnsOnUnreadableCatalog(t *testing.T) {
	home := modelsHome(t)
	writeFile(t, filepath.Join(home, ".omp", "agent", "lite", "models.json"), "{not json")
	code, _, errOut := runModels(t)
	if code != 0 || !strings.Contains(errOut, "models: model catalog unavailable (") || !strings.Contains(errOut, "resolving from models.yml only") {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	}
}

func TestRunModelsNoWarningWithoutCatalog(t *testing.T) {
	home := modelsHome(t)
	if err := os.Remove(filepath.Join(home, ".omp", "agent", "lite", "models.json")); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := runModels(t)
	if code != 0 || errOut != "" {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	}
}

func TestRunModelsWarnsOnUnreadableStore(t *testing.T) {
	home := modelsHome(t)
	writeFile(t, filepath.Join(home, ".omp", "agent", "agent.db"), strings.Repeat("not a sqlite database ", 20))
	code, out, errOut := runModels(t)
	if code != 0 || out == "" || !strings.Contains(errOut, "models: stored credentials: ") {
		t.Fatalf("exit = %d, out = %q, stderr = %q", code, out, errOut)
	}
}

func TestFormatNumber(t *testing.T) {
	for n, want := range map[int]string{
		999: "999", 1000: "1K", 1500: "1.5K", 9999: "10K", 25000: "25K", 128000: "128K", 999999: "1000K",
		1_000_000: "1M", 1_500_000: "1.5M", 25_000_000: "25M", 1_500_000_000: "1.5B", 25_000_000_000: "25B",
		// Exact ties round up, as JS toFixed does; a value just under a tie in binary (1.15, 9.95) rounds down.
		1250: "1.3K", 2250: "2.3K", 1750: "1.8K", 1350: "1.4K", 1150: "1.1K", 9950: "9.9K",
		1_250_000: "1.3M", 2_250_000: "2.3M", 1_150_000: "1.1M", 1_250_000_000: "1.3B",
	} {
		if got := formatNumber(n); got != want {
			t.Errorf("formatNumber(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestModelsRefreshReportsFailureAndKeepsExitZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down cc-live-key", http.StatusInternalServerError)
	}))
	defer srv.Close()
	discoveryHome(t, srv.URL, "")
	code, out, errOut := runModels(t, "refresh")
	if code != 0 || errOut != "omp-lite: commandcode: model discovery failed: GET /models returned HTTP 500\n" {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	}
	if !strings.Contains(out, "commandcode") {
		t.Fatalf("the catalog models are still listed:\n%s", out)
	}
}

func TestModelsListNeverRunsKeyCommand(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.Write([]byte(`{"data":[{"id":"meta/muse-ember-1.1"}]}`))
	}))
	defer srv.Close()
	home := discoveryHome(t, srv.URL, "")
	t.Setenv("COMMAND_CODE_API_KEY", "")
	ran := filepath.Join(home, "ran")
	writeFile(t, filepath.Join(home, ".omp", "agent", "models.yml"),
		"providers:\n  commandcode:\n    baseUrl: "+srv.URL+"/provider\n    apiKey: \"!touch "+ran+"; echo cmd-key\"\n")

	if code, out, errOut := runModels(t, "ls"); code != 0 || !strings.Contains(out, "meta/muse-ember-1.1") || errOut != "" {
		t.Fatalf("ls: exit = %d, stderr = %q, out:\n%s", code, errOut, out)
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) || auth != "" {
		t.Fatalf("ls ran the key command or sent its key (stat err = %v, Authorization = %q)", err, auth)
	}
	if code, _, errOut := runModels(t, "refresh"); code != 0 || errOut != "" {
		t.Fatalf("refresh: exit = %d, stderr = %q", code, errOut)
	}
	if _, err := os.Stat(ran); err != nil || auth != "Bearer cmd-key" {
		t.Fatalf("refresh did not use the key command (stat err = %v, Authorization = %q)", err, auth)
	}
}

// models refresh picks a stored credential as a session does: an unexpired
// OAuth token before an api_key row.
func TestModelsRefreshUsesStoredOAuthBeforeAPIKey(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.Write([]byte(`{"data":[{"id":"meta/muse-ember-1.1"}]}`))
	}))
	defer srv.Close()
	home := discoveryHome(t, srv.URL, "")
	t.Setenv("COMMAND_CODE_API_KEY", "")
	db, err := sql.Open("sqlite", filepath.Join(home, ".omp", "agent", "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE schema_version (version INTEGER PRIMARY KEY); INSERT INTO schema_version VALUES (6);
		CREATE TABLE auth_credentials (id INTEGER PRIMARY KEY AUTOINCREMENT, provider TEXT NOT NULL, credential_type TEXT NOT NULL,
			data TEXT NOT NULL, disabled_cause TEXT DEFAULT NULL, salt TEXT DEFAULT NULL);
		INSERT INTO auth_credentials (provider, credential_type, data) VALUES ('commandcode', 'api_key', '{"key":"sk-plain"}');
		INSERT INTO auth_credentials (provider, credential_type, data) VALUES ('commandcode', 'oauth', '{"access":"oauth-token","refresh":"r","expires":99999999999999}');`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runModels(t, "refresh"); code != 0 || errOut != "" || auth != "Bearer oauth-token" {
		t.Fatalf("exit = %d, stderr = %q, Authorization = %q", code, errOut, auth)
	}
}

// The fixture's commandcode provider points at a dead local port: a catalog
// with an api route table reaches that port, never api.commandcode.ai.
func TestModelsFixtureNeverReachesRealCommandCode(t *testing.T) {
	home := modelsHome(t)
	catalog := strings.Replace(modelsFixtureCatalog, `"suffixes":[],`, `"suffixes":[],"apiRoutes":{"commandcode":{"default":"openai-completions","routes":[]}},`, 1)
	writeFile(t, filepath.Join(home, ".omp", "agent", "lite", "models.json"), catalog)
	_, _, errOut := runModels(t, "ls")
	if !strings.Contains(errOut, "commandcode: model discovery failed") || !strings.Contains(errOut, "127.0.0.1:1") {
		t.Fatalf("stderr = %q", errOut)
	}
}
