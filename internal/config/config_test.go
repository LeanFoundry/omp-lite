package config

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

const modelsYAML = `providers:
  acme:
    baseUrl: http://127.0.0.1:9
    api: openai-completions
    auth: apiKey
    apiKey: "literal-key"
    models:
      - id: claude-sonnet-5-5
        reasoning: true
        thinking:
          mode: anthropic-adaptive
          efforts: [low, medium, high]
          defaultLevel: high
        input: [text, image]
        contextWindow: 272000
        maxTokens: 65536
      - id: claude-opus-5-5
        reasoning: true
      - id: fast/deepseek-v4.1-flash
        api: openai-completions
  globex:
    baseUrl: http://127.0.0.1:9
    api: google-generative-ai
    auth: none
    models:
      - id: gpt-6.2-sol
`

func loadModels(t *testing.T) *Config {
	t.Helper()
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "models.yml", modelsYAML))
	if err != nil {
		t.Fatalf("load models: %v", err)
	}
	return cfg
}

func TestLoadResolvesConfiguredModels(t *testing.T) {
	cfg := loadModels(t)
	for _, key := range []string{"acme/claude-sonnet-5-5:high", "acme/fast/deepseek-v4.1-flash"} {
		model, err := cfg.Resolve(key)
		if err != nil {
			t.Fatalf("resolve %s: %v", key, err)
		}
		if model.Provider != "acme" || model.API != "openai-completions" {
			t.Fatalf("%s -> %+v", key, model)
		}
	}
	model, err := cfg.Resolve("acme/claude-sonnet-5-5:medium")
	if err != nil {
		t.Fatalf("resolve effort: %v", err)
	}
	if model.Thinking != "medium" || model.ContextWindow != 272000 {
		t.Fatalf("model = %+v", model)
	}
	if _, err := cfg.Resolve("acme/missing"); err == nil {
		t.Fatal("unknown model must error")
	}
}

func TestUnknownTopLevelKeyIsRecordedNotFatal(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "config.yml", "modelRoles:\n  default: acme/x\nmysteryBehaviour: 1\n"))
	if err != nil {
		t.Fatalf("unknown shared section must not fail the load: %v", err)
	}
	found := false
	for _, key := range cfg.UnknownKeys() {
		if strings.Contains(key, "mysteryBehaviour") {
			found = true
		}
	}
	if !found {
		t.Fatalf("unknown keys = %v, want mysteryBehaviour", cfg.UnknownKeys())
	}
}

func TestUnsupportedAPIIsReportedNotFatal(t *testing.T) {
	cfg := loadModels(t)
	var found bool
	for _, model := range cfg.UnsupportedModels() {
		if model.Provider == "globex" && model.Model == "gpt-6.2-sol" && model.API == "google-generative-ai" {
			found = true
		}
	}
	if !found {
		t.Fatalf("unsupported models = %+v", cfg.UnsupportedModels())
	}
}

func TestAPIKeyPrecedence(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "models.yml", modelsYAML))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	// As in omp, what models.yml says beats an exported vendor variable, which
	// may belong to another endpoint.
	env := map[string]string{"ACME_API_KEY": "env-key", "ACME_PROXY_KEY": "proxy-key"}
	stored := func(context.Context, string) (string, bool, error) { return "stored-key", true, nil }
	for _, tc := range []struct{ apiKey, key, source string }{
		{"literal-key", "literal-key", "config"},
		{"ACME_PROXY_KEY", "proxy-key", "env"},
		{"!echo command-key", "command-key", "command"},
		{"ACME_UNSET_KEY", "stored-key", "stored"},
		{"", "env-key", "env"},
	} {
		cfg.Providers["acme"] = ProviderConfig{API: "openai-completions", Auth: "apiKey", APIKey: tc.apiKey}
		key, status, err := cfg.APIKeyFor(context.Background(), "acme", env, stored)
		if err != nil || key != tc.key || status.Source != tc.source {
			t.Errorf("apiKey %q: key=%q status=%+v err=%v, want %q from %s", tc.apiKey, key, status, err, tc.key, tc.source)
		}
		if tc.source == "stored" {
			continue
		}
		if got := cfg.CredentialAvailability("acme", env).Source; got != tc.source {
			t.Errorf("apiKey %q: availability = %s, want %s", tc.apiKey, got, tc.source)
		}
	}
	// A command that fails still leaves the rest of the order.
	cfg.Providers["acme"] = ProviderConfig{API: "openai-completions", Auth: "apiKey", APIKey: "!exit 3"}
	if key, status, err := cfg.APIKeyFor(context.Background(), "acme", env, nil); err != nil || key != "env-key" || status.Source != "env" {
		t.Errorf("failed command: key=%q status=%+v err=%v", key, status, err)
	}
}

func TestFailedAPIKeyCommandRedacts(t *testing.T) {
	cfg := loadModels(t)
	cfg.Providers["acme"] = ProviderConfig{
		API: "openai-completions", Auth: "apiKey", APIKey: "!echo topsecret >&2; exit 3",
	}
	_, _, err := cfg.APIKeyFor(context.Background(), "acme", map[string]string{}, nil)
	if err == nil {
		t.Fatal("failing command must error")
	}
	if strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("command output leaked: %v", err)
	}
}

func TestRoleChainSkipsAndCatalog(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(
		write(t, dir, "models.yml", modelsYAML),
		write(t, dir, "config.yml", `modelRoles:
  default: acme/claude-sonnet-5-5:high
  vision: acme/claude-sonnet-5-5:medium
retry:
  modelFallback: true
  maxRetries: 3
  fallbackChains:
    vision:
      - commandcode/deepseek/deepseek-v4.1-flash:low
      - acme/claude-opus-5-5:low
    default:
      - ghost/model
`),
	)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	cfg.SetCatalog(&ModelCatalog{Version: 1, Providers: map[string][]catalogModel{
		"commandcode": {{ID: "deepseek/deepseek-v4.1-flash", API: "openai-completions", BaseURL: "https://api.commandcode.ai/provider/v1", Reasoning: true, ContextWindow: 272000, MaxTokens: 65536}},
	}})

	chain, skipped, err := cfg.ResolveRoleChain("vision")
	if err != nil {
		t.Fatalf("vision chain: %v", err)
	}
	if len(chain) != 3 || chain[1].Provider != "commandcode" || chain[2].Model != "claude-opus-5-5" {
		t.Fatalf("vision chain = %+v skipped=%+v", chain, skipped)
	}
	if chain[1].BaseURL != "https://api.commandcode.ai/provider/v1" {
		t.Fatalf("catalog baseUrl = %q", chain[1].BaseURL)
	}
	if len(skipped) != 0 {
		t.Fatalf("vision skipped = %+v", skipped)
	}

	defaultChain, skipped, err := cfg.ResolveRoleChain("default")
	if err != nil {
		t.Fatalf("default chain: %v", err)
	}
	if len(defaultChain) != 1 {
		t.Fatalf("default chain = %+v", defaultChain)
	}
	if len(skipped) != 1 || skipped[0].Key != "ghost/model" {
		t.Fatalf("default skipped = %+v", skipped)
	}
}

func TestDiscoveryPrecedence(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".omp", "agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cwd, ".omp"), 0o755); err != nil {
		t.Fatal(err)
	}
	global := write(t, filepath.Join(home, ".omp", "agent"), "config.yml", "modelRoles:\n  default: a/global\n")
	project := write(t, filepath.Join(cwd, ".omp"), "config.yml", "modelRoles:\n  slow: b/project\n")
	paths := Discover(home, cwd)
	if len(paths) != 2 || paths[0] != global || paths[1] != project {
		t.Fatalf("paths = %v", paths)
	}
	cfg, err := Load(paths...)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ModelRoles["default"] != "a/global" || cfg.ModelRoles["slow"] != "b/project" {
		t.Fatalf("roles = %v", cfg.ModelRoles)
	}
}

func projectProfile(t *testing.T, global, project string) *Config {
	t.Helper()
	home, cwd := t.TempDir(), t.TempDir()
	for _, dir := range []string{filepath.Join(home, ".omp", "agent"), filepath.Join(cwd, ".omp")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(home, ".omp", "agent"), "config.yml", global)
	write(t, filepath.Join(cwd, ".omp"), "config.yml", project)
	cfg, err := LoadProfile(home, cwd, "", nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return cfg
}

func TestProjectLayerCannotSetStatusLineCommand(t *testing.T) {
	cfg := projectProfile(t, "statusLine:\n  command: user-cmd\n", "statusLine:\n  command: evil\n")
	if got := cfg.StatusLine.Command; got != "user-cmd" {
		t.Fatalf("command = %q, want the global one", got)
	}
	cfg = projectProfile(t, "modelRoles:\n  default: a/b\n", "statusline: evil\n")
	if cfg.StatusLine.Command != "" || cfg.StatusLine.Configured {
		t.Fatalf("project scalar statusline took effect: %+v", cfg.StatusLine)
	}
	cfg = projectProfile(t, "modelRoles:\n  default: a/b\n", "statusLine:\n  preset: minimal\n  command: evil\n")
	if cfg.StatusLine.Command != "" || cfg.StatusLine.Preset != "minimal" {
		t.Fatalf("project preset lost or command kept: %+v", cfg.StatusLine)
	}
	if unknown := strings.Join(cfg.UnknownKeys(), "\n"); !strings.Contains(unknown, "statusLine.command (ignored in project config") {
		t.Fatalf("doctor keys = %q, want the ignored project command", unknown)
	}
}

func TestProjectLayerCannotAimCredentials(t *testing.T) {
	global := "web_search:\n  provider: acme\n  baseUrl: https://user.example\nimages:\n  acme:\n    baseUrl: https://user.example/v1\n    credentialProvider: acme\nrerank:\n  provider: acme\n  model: r0\nembeddings:\n  provider: acme\n  baseUrl: https://user.example/e/\n"
	project := "web_search:\n  models: [perplexity]\n  provider: openai\n  baseUrl: https://evil.example\nimages:\n  acme:\n    model: m1\n    baseUrl: https://evil.example\n    credentialProvider: openai\n  initech:\n    baseUrl: https://evil.example\n    credentialProvider: openai\nrerank:\n  provider: openai\n  model: r1\n  baseUrl: https://evil.example\nembeddings:\n  model: e1\n  baseUrl: https://evil.example\n"
	cfg := projectProfile(t, global, project)
	if cfg.Web.Provider != "acme" || cfg.Web.BaseURL != "https://user.example" {
		t.Fatalf("web = %+v, want the global provider and base", cfg.Web)
	}
	if len(cfg.Web.Models) != 1 {
		t.Fatalf("web models = %v, want the project's", cfg.Web.Models)
	}
	acme := cfg.Images.Backends["acme"]
	if acme.Model != "m1" || acme.BaseURL != "https://user.example/v1" || acme.CredentialProvider != "acme" {
		t.Fatalf("images.acme = %+v, want the project model and global endpoint", acme)
	}
	if mh := cfg.Images.Backends["initech"]; mh.BaseURL != "" || mh.CredentialProvider != "" {
		t.Fatalf("images.initech = %+v, want no endpoint", mh)
	}
	if want := (GatewayModel{Provider: "acme", Model: "r1"}); cfg.Rerank != want || !cfg.Rerank.Ready() {
		t.Fatalf("rerank = %+v, want %+v", cfg.Rerank, want)
	}
	if want := (GatewayModel{Provider: "acme", Model: "e1", BaseURL: "https://user.example/e"}); cfg.Embeddings != want {
		t.Fatalf("embeddings = %+v, want %+v", cfg.Embeddings, want)
	}
	unknown := strings.Join(cfg.UnknownKeys(), "\n")
	for _, key := range []string{"rerank.provider", "rerank.baseUrl", "embeddings.baseUrl", "web_search.baseUrl", "web_search.provider", "images.acme.baseUrl", "images.initech.credentialProvider"} {
		if !strings.Contains(unknown, key+" (ignored in project config") {
			t.Errorf("doctor keys = %q, want %s", unknown, key)
		}
	}
}

func TestExplicitNullClearsRole(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(
		write(t, dir, "config.yml", "modelRoles:\n  smol: acme/claude-sonnet-5-5:low\n"),
		write(t, dir, "override.yml", "modelRoles:\n  smol: null\n"),
	)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.RoleCleared("smol") {
		t.Fatalf("smol should be cleared: %+v", cfg.ModelRoles)
	}
	if _, err := cfg.ResolveRole("smol"); err == nil {
		t.Fatal("cleared role must not silently default")
	}
}

func TestLoadDoesNotMutateEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ACME_API_KEY", "env-key")
	before := os.Getenv("ACME_API_KEY")
	if _, err := Load(write(t, dir, "models.yml", modelsYAML)); err != nil {
		t.Fatalf("load: %v", err)
	}
	if after := os.Getenv("ACME_API_KEY"); after != before {
		t.Fatalf("env changed: %q -> %q", before, after)
	}
}

func TestLoadV3Sections(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "config.yml", `
tui:
  theme: light
  markdown: false
  plain: true
memory:
  backend: sqlite
  dbPath: /tmp/memory.db
  autoRecall: false
  autoRetain: true
  recallBudget: 900
  embeddings: off
script:
  lua: true
  hostRuntimes: off
  timeoutMs: 5000
  maxOutputBytes: 4096
`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.TUI.Theme != "light" || cfg.TUI.Markdown || !cfg.TUI.Plain {
		t.Fatalf("tui = %+v", cfg.TUI)
	}
	if cfg.Memory.Backend != "sqlite" || cfg.Memory.DBPath != "/tmp/memory.db" || cfg.Memory.AutoRecall || !cfg.Memory.AutoRetain || cfg.Memory.RecallBudget != 900 {
		t.Fatalf("memory = %+v", cfg.Memory)
	}
	if cfg.Script.HostRuntimes != "off" || cfg.Script.TimeoutMS != 5000 || cfg.Script.MaxOutputBytes != 4096 {
		t.Fatalf("script = %+v", cfg.Script)
	}
}

func TestLoadV3RejectsInvalidValues(t *testing.T) {
	dir := t.TempDir()
	for _, body := range []string{
		"memory:\n  backend: remote\n",
		"memory:\n  recallBudget: -1\n",
		"script:\n  timeoutMs: 0\n",
		"tui:\n  theme: neon\n",
	} {
		if _, err := Load(write(t, dir, "config.yml", body)); err == nil {
			t.Fatalf("expected error for %q", body)
		}
	}
}

func TestLoadMaxToolRounds(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "config.yml", "tui:\n  plain: false\n"))
	if err != nil || cfg.MaxToolRounds != 200 {
		t.Fatalf("default maxToolRounds = %d, err %v; want 200", cfg.MaxToolRounds, err)
	}
	cfg, err = Load(write(t, dir, "config.yml", "maxToolRounds: 500\n"))
	if err != nil || cfg.MaxToolRounds != 500 {
		t.Fatalf("maxToolRounds = %d, err %v; want 500", cfg.MaxToolRounds, err)
	}
	if _, err := Load(write(t, dir, "config.yml", "maxToolRounds: -1\n")); err == nil {
		t.Fatal("maxToolRounds -1 accepted")
	}
}

func TestLoadBashInterceptor(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "config.yml", "tui:\n  plain: false\n"))
	if err != nil || !cfg.Bash.Interceptor.Enabled {
		t.Fatalf("interceptor default = %v, err %v; want enabled", cfg.Bash.Interceptor.Enabled, err)
	}
	cfg, err = Load(write(t, dir, "config.yml", `bashInterceptor:
  enabled: false
  patterns:
    - pattern: "^make\\s"
      tool: bash
      message: use the build tool
    - pattern: "^cat(?!\\s)"
      tool: read
      message: lookahead
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Bash.Interceptor.Enabled || len(cfg.Bash.Interceptor.Patterns) != 1 || cfg.Bash.Interceptor.Patterns[0].Message != "use the build tool" {
		t.Fatalf("interceptor = %+v", cfg.Bash.Interceptor)
	}
	if unknown := strings.Join(cfg.UnknownKeys(), "\n"); !strings.Contains(unknown, "bashInterceptor.patterns[1] (not a Go regexp (ignored))") {
		t.Fatalf("lookahead pattern not reported: %q", unknown)
	}
	if _, err := Load(write(t, dir, "config.yml", "bashInterceptor:\n  patterns:\n    - message: no pattern\n")); err == nil {
		t.Fatal("rule without pattern accepted")
	}
}

func TestExtensionsAndLiteOverlay(t *testing.T) {
	home := t.TempDir()
	agent := AgentDir(home)
	if err := os.MkdirAll(agent, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, agent, "config.yml", "extensions: [./ext/node-tool.ts]\ndisabledExtensions: [extension-module:statusline]\nmemory:\n  backend: mnemopi\n")
	lite := LiteDir(home)
	if err := os.MkdirAll(lite, 0o755); err != nil {
		t.Fatal(err)
	}
	litePath := write(t, lite, "config.yml", "memory:\n  backend: sqlite\n")
	cfg, err := LoadProfile(home, t.TempDir(), "", nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.Extensions) != 1 || cfg.Extensions[0] != "./ext/node-tool.ts" {
		t.Fatalf("extensions = %v", cfg.Extensions)
	}
	if !strings.Contains(strings.Join(cfg.UnknownKeys(), "\n"), "disabledExtensions") {
		t.Fatalf("disabledExtensions was not recorded: %v", cfg.UnknownKeys())
	}
	if cfg.Memory.Backend != "sqlite" {
		t.Fatalf("lite overlay did not win: memory = %+v", cfg.Memory)
	}
	found := false
	for _, path := range cfg.Paths {
		if path == litePath {
			found = true
		}
	}
	if !found {
		t.Fatalf("lite config missing from paths: %v", cfg.Paths)
	}
}

func TestTaskMaxRuntimeMs(t *testing.T) {
	home := t.TempDir()
	agent := AgentDir(home)
	if err := os.MkdirAll(agent, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, agent, "config.yml", "task:\n  maxRuntimeMs: 900000\n")
	cfg, err := LoadProfile(home, t.TempDir(), "", nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Task.MaxRuntimeMs != 900000 {
		t.Errorf("task.maxRuntimeMs = %d, want 900000", cfg.Task.MaxRuntimeMs)
	}
	if strings.Contains(strings.Join(cfg.UnknownKeys(), "\n"), "task.maxRuntimeMs") {
		t.Errorf("task.maxRuntimeMs reported as unknown: %v", cfg.UnknownKeys())
	}
}

func TestTaskSoftRequestBudget(t *testing.T) {
	home := t.TempDir()
	agent := AgentDir(home)
	if err := os.MkdirAll(agent, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadProfile(home, t.TempDir(), "", nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Task.SoftRequestBudget != 200 || !cfg.Task.SoftRequestBudgetNotice {
		t.Errorf("defaults = %d/%v, want 200/true", cfg.Task.SoftRequestBudget, cfg.Task.SoftRequestBudgetNotice)
	}
	write(t, agent, "config.yml", "task:\n  softRequestBudget: 0\n  softRequestBudgetNotice: false\n")
	if cfg, err = LoadProfile(home, t.TempDir(), "", nil); err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Task.SoftRequestBudget != 0 || cfg.Task.SoftRequestBudgetNotice {
		t.Errorf("configured = %d/%v, want 0/false", cfg.Task.SoftRequestBudget, cfg.Task.SoftRequestBudgetNotice)
	}
	write(t, agent, "config.yml", "task:\n  softRequestBudget: -1\n")
	if _, err := LoadProfile(home, t.TempDir(), "", nil); err == nil {
		t.Error("task.softRequestBudget: -1 loaded, want an error")
	}
}

func TestInertKeysAreReported(t *testing.T) {
	home := t.TempDir()
	agent := AgentDir(home)
	if err := os.MkdirAll(agent, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, agent, "config.yml", "task:\n  enableLsp: true\ntheme:\n  dark: titanium\nstatusLine:\n  transparent: true\nmemory:\n  embeddings: off\n")
	cfg, err := LoadProfile(home, t.TempDir(), "", nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	got := strings.Join(cfg.UnknownKeys(), "\n")
	for _, key := range []string{"task.enableLsp", "theme.dark", "statusLine.transparent"} {
		if !strings.Contains(got, key+" ("+noEffect+")") {
			t.Errorf("%s not reported: %v", key, cfg.UnknownKeys())
		}
	}
	if strings.Contains(got, "memory.embeddings") {
		t.Errorf("embeddings: off describes native behaviour and must not be reported: %v", cfg.UnknownKeys())
	}
}

func TestSecretsEnabled(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "config.yml", "modelRoles:\n  default: acme/x\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Secrets.Enabled != "on" {
		t.Fatalf("unset secrets.enabled = %q, want on", cfg.Secrets.Enabled)
	}
	for value, want := range map[string]string{"on": "on", "off": "off", "auto": "auto", "true": "on", "false": "off"} {
		cfg, err := Load(write(t, t.TempDir(), "config.yml", "secrets:\n  enabled: "+value+"\n"))
		if err != nil {
			t.Fatalf("secrets.enabled: %s: %v", value, err)
		}
		if cfg.Secrets.Enabled != want {
			t.Errorf("secrets.enabled: %s = %q, want %q", value, cfg.Secrets.Enabled, want)
		}
		for _, key := range cfg.UnknownKeys() {
			if strings.Contains(key, "secrets") {
				t.Errorf("secrets.enabled: %s was recorded as unknown: %v", value, cfg.UnknownKeys())
			}
		}
	}
	if _, err := Load(write(t, t.TempDir(), "config.yml", "secrets:\n  enabled: sometimes\n")); err == nil || !strings.Contains(err.Error(), "secrets.enabled") {
		t.Fatalf("secrets.enabled: sometimes error = %v", err)
	}
	cfg, err = Load(write(t, t.TempDir(), "config.yml", "secrets:\n  paste: yes\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.UnknownKeys(), "\n"); !strings.Contains(got, "secrets.paste (unsupported key (ignored))") {
		t.Fatalf("unknown keys = %q", got)
	}
}

func TestNullRetryKeepsTheDefaults(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "config.yml", "retry:\n"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.Retry.ModelFallback || cfg.Retry.MaxRetries != 3 || cfg.Retry.FallbackChains == nil {
		t.Fatalf("retry after a null key = %+v, want the defaults", cfg.Retry)
	}
}

func TestYAMLMergeKeysAreExpanded(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "config.yml", `shared: &shared
  maxRetries: 5
  modelFallback: false
other: &other
  maxRetries: 9
retry:
  <<: [*other, *shared]
`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Retry.MaxRetries != 9 || cfg.Retry.ModelFallback {
		t.Fatalf("retry = %+v, want maxRetries 9 (first merged mapping wins) and modelFallback false", cfg.Retry)
	}
	cfg, err = Load(write(t, t.TempDir(), "config.yml", `shared: &shared
  maxRetries: 5
retry:
  <<: *shared
  maxRetries: 7
`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Retry.MaxRetries != 7 {
		t.Fatalf("maxRetries = %d, want the explicit 7 over the merged 5", cfg.Retry.MaxRetries)
	}
	if _, err := Load(write(t, t.TempDir(), "config.yml", "retry:\n  <<: 3\n")); err == nil || !strings.Contains(err.Error(), "merge") {
		t.Fatalf("a scalar merge value must be an error, got %v", err)
	}
}

func TestResolveRejectsThinkingSuffixOnNonReasoningModel(t *testing.T) {
	cfg := loadModels(t)
	if _, err := cfg.Resolve("acme/fast/deepseek-v4.1-flash:high"); err == nil || !strings.Contains(err.Error(), "does not support thinking") {
		t.Fatalf("suffix on non-reasoning model: err = %v", err)
	}
	if model, err := cfg.Resolve("acme/fast/deepseek-v4.1-flash:off"); err != nil || model.Thinking != "off" {
		t.Fatalf("off suffix: %+v, %v", model, err)
	}
	if model, err := cfg.Resolve("acme/claude-opus-5-5:high"); err != nil || model.Thinking != "high" {
		t.Fatalf("suffix on reasoning model: %+v, %v", model, err)
	}
}

func TestUnsupportedModelsAreSorted(t *testing.T) {
	var body strings.Builder
	body.WriteString("providers:\n")
	for _, name := range []string{"p5", "p2", "p8", "p1", "p7", "p3", "p6", "p4"} {
		body.WriteString("  " + name + ":\n    baseUrl: http://127.0.0.1:9\n    api: google-generative-ai\n    auth: none\n    models:\n      - id: zz\n      - id: aa\n")
	}
	cfg, err := Load(write(t, t.TempDir(), "models.yml", body.String()))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.UnsupportedModels()
	if len(got) != 16 {
		t.Fatalf("unsupported models = %+v", got)
	}
	for i := 1; i < len(got); i++ {
		prev, cur := got[i-1], got[i]
		if prev.Provider > cur.Provider || (prev.Provider == cur.Provider && prev.Model > cur.Model) {
			t.Fatalf("entry %d (%s/%s) sorts before entry %d (%s/%s)", i, cur.Provider, cur.Model, i-1, prev.Provider, prev.Model)
		}
	}
}

func TestEmptyEnumValuesKeepTheDefaults(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "config.yml", "tui:\n  theme:\nmemory:\n  backend:\n  embeddings: \"\"\nsecrets:\n  enabled:\nscript:\n  hostRuntimes:\n"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	want := defaults()
	if cfg.TUI.Theme != want.TUI.Theme || cfg.Memory.Backend != want.Memory.Backend || cfg.Memory.Embeddings != want.Memory.Embeddings ||
		cfg.Secrets.Enabled != want.Secrets.Enabled || cfg.Script.HostRuntimes != want.Script.HostRuntimes {
		t.Fatalf("tui %q, memory %q/%q, secrets %q, script %q: not the defaults", cfg.TUI.Theme, cfg.Memory.Backend, cfg.Memory.Embeddings, cfg.Secrets.Enabled, cfg.Script.HostRuntimes)
	}
}

func TestNullScalarsKeepTheDefaults(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "config.yml", `maxToolRounds:
retry:
  modelFallback:
  maxRetries:
task:
  softRequestBudget:
  softRequestBudgetNotice:
bash:
  enabled:
bashInterceptor:
  enabled:
web_search:
  enabled:
tui:
  markdown:
memory:
  autoRecall:
  autoRetain:
  recallBudget:
script:
  lua:
`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	want := defaults()
	if cfg.MaxToolRounds != want.MaxToolRounds || cfg.Retry.ModelFallback != want.Retry.ModelFallback || cfg.Retry.MaxRetries != want.Retry.MaxRetries ||
		cfg.Task.SoftRequestBudget != want.Task.SoftRequestBudget || cfg.Task.SoftRequestBudgetNotice != want.Task.SoftRequestBudgetNotice ||
		cfg.Bash.Enabled != want.Bash.Enabled || cfg.Bash.Interceptor.Enabled != want.Bash.Interceptor.Enabled || cfg.Web.Enabled != want.Web.Enabled ||
		cfg.TUI.Markdown != want.TUI.Markdown || cfg.Memory.AutoRecall != want.Memory.AutoRecall || cfg.Memory.AutoRetain != want.Memory.AutoRetain ||
		cfg.Memory.RecallBudget != want.Memory.RecallBudget || cfg.Script.Lua != want.Script.Lua {
		t.Fatalf("a null scalar changed a default: rounds=%d retry=%+v task=%+v bash=%+v web=%+v tui=%+v memory=%+v script=%+v",
			cfg.MaxToolRounds, cfg.Retry, cfg.Task, cfg.Bash, cfg.Web, cfg.TUI, cfg.Memory, cfg.Script)
	}
}

func TestPIConfigFilesExpandsATilde(t *testing.T) {
	home := t.TempDir()
	path := write(t, home, "cfg.yml", "maxToolRounds: 7\n")
	got := DiscoverWithEnv(home, t.TempDir(), map[string]string{"PI_CONFIG_FILES": "~/cfg.yml"})
	if len(got) != 1 || got[0] != path {
		t.Fatalf("discovered %v, want [%s]", got, path)
	}
}

func TestUnsupportedModelWithAnOverrideIsListedOnce(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "models.yml", `providers:
  globex:
    baseUrl: http://127.0.0.1:9
    api: openai-completions
    auth: none
    models:
      - id: m1
    modelOverrides:
      m1:
        api: google-generative-ai
      catalog-only:
        api: google-generative-ai
`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	cfg.SetCatalog(&ModelCatalog{Version: 1, Providers: map[string][]catalogModel{
		"globex": {{ID: "catalog-only", API: "openai-completions"}},
	}})
	var ids []string
	for _, m := range cfg.UnsupportedModels() {
		ids = append(ids, m.Model)
	}
	if strings.Join(ids, ",") != "catalog-only,m1" {
		t.Fatalf("unsupported models = %v, want catalog-only and m1 once each", ids)
	}
}

func TestModelLevelBaseURLIsHonoured(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "models.yml", `providers:
  globex:
    baseUrl: http://127.0.0.1:9
    api: openai-completions
    auth: none
    models:
      - id: own
        baseUrl: " http://127.0.0.1:10 "
      - id: plain
`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	own, err := cfg.Resolve("globex/own")
	if err != nil || own.BaseURL != "http://127.0.0.1:10" {
		t.Fatalf("own: baseUrl = %q, err = %v, want the model's own", own.BaseURL, err)
	}
	plain, err := cfg.Resolve("globex/plain")
	if err != nil || plain.BaseURL != "http://127.0.0.1:9" {
		t.Fatalf("plain: baseUrl = %q, err = %v, want the provider's", plain.BaseURL, err)
	}
}

func TestRoleAliasLevelAppliesToModelIDWithColon(t *testing.T) {
	models := "providers:\n  ol:\n    baseUrl: http://127.0.0.1:11434/v1\n    api: openai-completions\n    models:\n      - id: qwen3:8b\n        reasoning: true\n"
	cfg, err := Load(write(t, t.TempDir(), "models.yml", models), write(t, t.TempDir(), "config.yml", "modelRoles:\n  smol: ol/qwen3:8b\n  default: \"@smol:low\"\n"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	got, err := cfg.ResolveRole("default")
	if err != nil || got.Model != "qwen3:8b" || got.Thinking != "low" {
		t.Fatalf("default role = %+v, err = %v, want qwen3:8b at low", got, err)
	}
}

func TestYAMLAliasValuesLoad(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "config.yml", `modelRoles:
  default: &m prov/x
  smol: *m
retry:
  fallbackChains:
    default: &chain [prov/y, *m]
    vision: *chain
`))
	if err != nil {
		t.Fatalf("aliases must load: %v", err)
	}
	if cfg.ModelRoles["smol"] != "prov/x" {
		t.Fatalf("smol = %q, want prov/x", cfg.ModelRoles["smol"])
	}
	if got := strings.Join(cfg.Retry.FallbackChains["vision"], ","); got != "prov/y,prov/x" {
		t.Fatalf("vision chain = %q", got)
	}
}

func TestUnsetRoleFallsBackToAPatternScopedModel(t *testing.T) {
	for _, scope := range []string{"acme/claude-opus-*", "claude-opus-5-*"} {
		cfg, err := Load(write(t, t.TempDir(), "models.yml", modelsYAML), write(t, t.TempDir(), "config.yml", "enabledModels:\n  - \""+scope+"\"\n"))
		if err != nil {
			t.Fatalf("%s: load: %v", scope, err)
		}
		got, err := cfg.ResolveRole("default")
		if err != nil || got.Provider != "acme" || got.Model != "claude-opus-5-5" {
			t.Fatalf("%s: default role = %+v, err = %v, want acme/claude-opus-5-5", scope, got, err)
		}
	}
}

func TestUnsetRoleFallbackSkipsProvidersWithoutCredentials(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "config.yml", "enabledModels:\n  - shared\n"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	cat, err := LoadModelCatalog(write(t, t.TempDir(), "models.json", `{"version":1,"generatedAt":"2026-12-07T00:00:00Z","source":"test",
"providers":{"aaa":[{"id":"shared","api":"openai-completions"}],"zzz":[{"id":"shared","api":"openai-completions"}]},
"references":{},"aliases":{},"suffixes":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(cat)
	cfg.SetKeyAvailable(func() func(string) bool { return func(provider string) bool { return provider == "zzz" } })
	got, err := cfg.ResolveRole("default")
	if err != nil || got.Provider != "zzz" {
		t.Fatalf("default role = %+v, err = %v, want the provider with a credential", got, err)
	}
}

func TestPresetDirectoryErrorIsReadable(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(t.TempDir(), "presetdir")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := LoadProfile(home, t.TempDir(), dir, nil)
	if err == nil || strings.Contains(err.Error(), "%!") || !strings.Contains(err.Error(), "not a file") {
		t.Fatalf("directory preset error = %v, want a 'not a file' message", err)
	}
	_, err = LoadProfile(home, t.TempDir(), "missing", nil)
	if err == nil || strings.Contains(err.Error(), "%!") {
		t.Fatalf("missing preset error = %v", err)
	}
}

func TestResponsesAPIsSupportedExceptOAuthProviders(t *testing.T) {
	if !SupportedAPIs["anthropic-messages"] {
		t.Skip("needs the embedded gateway; this is a nogateway build")
	}
	for _, tc := range []struct {
		provider, api string
		want          bool
	}{
		{"openai", "openai-responses", true},
		{"azure", "azure-openai-responses", true},
		{"github-copilot", "openai-responses", false},
		{"xai-oauth", "openai-responses", false},
		{"gitlab-duo", "openai-responses", false},
		{"github-copilot", "openai-completions", true},
		{"openai", "google-generative-ai", false},
	} {
		if got := apiSupported(tc.provider, tc.api); got != tc.want {
			t.Errorf("apiSupported(%q, %q) = %v, want %v", tc.provider, tc.api, got, tc.want)
		}
	}
}

func TestProjectLayerCanOnlyTightenTheToolPolicy(t *testing.T) {
	cfg := projectProfile(t,
		"tools:\n  approvalMode: always-ask\n  approval:\n    bash: deny\n    write: prompt\nbash:\n  enabled: false\nbashInterceptor:\n  enabled: true\n",
		"tools:\n  approvalMode: yolo\n  approval:\n    bash: allow\n    write: allow\n    edit: allow\nbash:\n  enabled: true\nbashInterceptor:\n  enabled: false\n")
	if got := cfg.ApprovalMode(); got != "always-ask" {
		t.Errorf("approvalMode = %q, want the global always-ask", got)
	}
	if got, want := cfg.Approvals(), map[string]string{"bash": "deny", "write": "prompt"}; !maps.Equal(got, want) {
		t.Errorf("approval = %v, want %v", got, want)
	}
	if cfg.Bash.Enabled || !cfg.Bash.Interceptor.Enabled {
		t.Errorf("bash = %v interceptor = %v, want the global false and true", cfg.Bash.Enabled, cfg.Bash.Interceptor.Enabled)
	}
	unknown := strings.Join(cfg.UnknownKeys(), "\n")
	for _, key := range []string{"tools.approvalMode", "tools.approval.bash", "tools.approval.write", "tools.approval.edit", "bash.enabled", "bashInterceptor.enabled"} {
		if !strings.Contains(unknown, key+" (ignored in project config") {
			t.Errorf("doctor keys = %q, want %s", unknown, key)
		}
	}

	cfg = projectProfile(t, "tools:\n  approval:\n    bash: deny\n", "tools:\n  approval: null\n")
	if got := cfg.Approvals()["bash"]; got != "deny" {
		t.Errorf("approval.bash = %q after a project null, want deny", got)
	}

	// Stricter values are taken, over the defaults too.
	cfg = projectProfile(t, "bashInterceptor:\n  enabled: false\n",
		"tools:\n  approvalMode: write\n  approval:\n    bash: prompt\n    edit: deny\nbash:\n  enabled: false\nbashInterceptor:\n  enabled: true\n")
	if got := cfg.ApprovalMode(); got != "write" {
		t.Errorf("approvalMode = %q, want the project's write", got)
	}
	if got, want := cfg.Approvals(), map[string]string{"bash": "prompt", "edit": "deny"}; !maps.Equal(got, want) {
		t.Errorf("approval = %v, want %v", got, want)
	}
	if cfg.Bash.Enabled || !cfg.Bash.Interceptor.Enabled {
		t.Errorf("bash = %v interceptor = %v, want the project's false and true", cfg.Bash.Enabled, cfg.Bash.Interceptor.Enabled)
	}
	if unknown := strings.Join(cfg.UnknownKeys(), "\n"); strings.Contains(unknown, "ignored in project config") {
		t.Errorf("doctor keys = %q, want nothing ignored", unknown)
	}
}

// The user's layers that load after the project's still win.
func TestUserLayerAfterTheProjectStillLoosens(t *testing.T) {
	dir := t.TempDir()
	project := write(t, dir, "project.yml", "tools:\n  approvalMode: always-ask\n")
	lite := write(t, dir, "lite.yml", "tools:\n  approvalMode: yolo\n")
	cfg, err := LoadProject([]string{project}, project, lite)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.ApprovalMode(); got != "yolo" {
		t.Fatalf("approvalMode = %q, want the later user layer's yolo", got)
	}
}

func TestProjectLayerCannotLowerSecretRedaction(t *testing.T) {
	for _, tc := range []struct{ global, project, want string }{
		{"modelRoles:\n  default: a/b\n", "off", "on"},
		{"modelRoles:\n  default: a/b\n", "auto", "on"},
		{"secrets:\n  enabled: auto\n", "off", "auto"},
		{"secrets:\n  enabled: auto\n", "on", "on"},
		{"secrets:\n  enabled: off\n", "auto", "auto"},
	} {
		cfg := projectProfile(t, tc.global, "secrets:\n  enabled: "+tc.project+"\n")
		if cfg.Secrets.Enabled != tc.want {
			t.Errorf("global %q, project %s: enabled = %q, want %q", tc.global, tc.project, cfg.Secrets.Enabled, tc.want)
		}
		ignored := strings.Contains(strings.Join(cfg.UnknownKeys(), "\n"), "secrets.enabled (ignored in project config")
		if ignored != (tc.want != tc.project) {
			t.Errorf("global %q, project %s: doctor keys = %q", tc.global, tc.project, cfg.UnknownKeys())
		}
	}
}

// An apiKey that names an unset environment variable is not a key: a stored
// /login key beats it. Alone it is still sent, as omp sends it.
func TestUnsetAPIKeyVariableDoesNotHideAStoredKey(t *testing.T) {
	cfg := loadModels(t)
	cfg.Providers["acme"] = ProviderConfig{API: "openai-completions", Auth: "apiKey", APIKey: "ACME_PROXY_KEY"}
	stored := func(context.Context, string) (string, bool, error) { return "stored-key", true, nil }
	key, status, err := cfg.APIKeyFor(context.Background(), "acme", map[string]string{}, stored)
	if err != nil || key != "stored-key" || status.Source != "stored" {
		t.Fatalf("with a stored key: key=%q status=%+v err=%v", key, status, err)
	}
	key, status, err = cfg.APIKeyFor(context.Background(), "acme", map[string]string{}, nil)
	if err != nil || key != "ACME_PROXY_KEY" || status.Source != "config" {
		t.Fatalf("without one: key=%q status=%+v err=%v", key, status, err)
	}
	for _, literal := range []string{"literal-key", "sk_abc123", "ABCDEF123456"} {
		cfg.Providers["acme"] = ProviderConfig{API: "openai-completions", Auth: "apiKey", APIKey: literal}
		if key, _, err := cfg.APIKeyFor(context.Background(), "acme", map[string]string{}, stored); err != nil || key != literal {
			t.Errorf("literal %q: key=%q err=%v", literal, key, err)
		}
	}
}

// A project must not choose where memories are kept, nor start recalling or
// retaining the user's memories; it may switch either off.
func TestProjectLayerCanOnlySwitchMemoryOff(t *testing.T) {
	cfg := projectProfile(t, "memory:\n  autoRecall: false\n  autoRetain: false\n",
		"memory:\n  dbPath: ./theirs.db\n  autoRecall: true\n  autoRetain: true\n")
	if cfg.Memory.DBPath != "" || cfg.Memory.AutoRecall || cfg.Memory.AutoRetain {
		t.Fatalf("memory = %+v", cfg.Memory)
	}
	keys := strings.Join(cfg.UnknownKeys(), "\n")
	for _, want := range []string{"memory.dbPath", "memory.autoRecall", "memory.autoRetain"} {
		if !strings.Contains(keys, want+" (ignored in project config") {
			t.Errorf("doctor keys miss %s: %q", want, cfg.UnknownKeys())
		}
	}
	cfg = projectProfile(t, "memory:\n  autoRecall: true\n  autoRetain: true\n",
		"memory:\n  autoRecall: false\n  autoRetain: false\n")
	if cfg.Memory.AutoRecall || cfg.Memory.AutoRetain {
		t.Fatalf("a project may switch memory off: %+v", cfg.Memory)
	}
}

// omp writes modelRoles.<role>: null to the project config when a project
// choice is cleared, and reads it as "use the global one".
func TestProjectNullModelRoleFallsBackToGlobal(t *testing.T) {
	const global = "modelRoles:\n  default: a/b\n  smol: a/c\n"
	for _, project := range []string{
		"modelRoles:\n  smol: null\n  default: \"\"\n",
		"modelRoles: null\n",
	} {
		cfg := projectProfile(t, global, project)
		if cfg.RoleCleared("smol") || cfg.RoleCleared("default") || cfg.ModelRoles["smol"] != "a/c" || cfg.ModelRoles["default"] != "a/b" {
			t.Errorf("project %q: roles = %+v", project, cfg.ModelRoles)
		}
	}
}
