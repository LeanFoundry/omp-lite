package loop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omp-lite/internal/config"
	"omp-lite/internal/provider"
)

// loadFixturePreset copies the sanitized preset and provider stanzas into an
// isolated HOME and loads them through the documented preset path.
func loadFixturePreset(t *testing.T, name string) *config.Config {
	t.Helper()
	home := t.TempDir()
	agentDir := filepath.Join(home, ".omp", "agent")
	if err := os.MkdirAll(filepath.Join(agentDir, "presets"), 0o755); err != nil {
		t.Fatalf("mkdir agent dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "config.yml"), []byte("\n"), 0o600); err != nil {
		t.Fatalf("write config.yml: %v", err)
	}
	copyFile(t, filepath.Join("..", "..", "testdata", "config", "models.yml"), filepath.Join(agentDir, "models.yml"))
	copyFile(t, filepath.Join("..", "..", "testdata", "config", "presets", name+".yml"), filepath.Join(agentDir, "presets", name+".yml"))

	cfg, err := config.LoadWithEnv(map[string]string{},
		filepath.Join(agentDir, "config.yml"), filepath.Join(agentDir, "models.yml"), config.PresetPath(home, name))
	if err != nil {
		t.Fatalf("load preset %s: %v", name, err)
	}
	return cfg
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

func makeConfig(t *testing.T, modelsYAML, settingsYAML string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	modelsPath := filepath.Join(dir, "models.yml")
	settingsPath := filepath.Join(dir, "config.yml")
	if err := os.WriteFile(modelsPath, []byte(modelsYAML), 0o600); err != nil {
		t.Fatalf("write models: %v", err)
	}
	if err := os.WriteFile(settingsPath, []byte(settingsYAML), 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	cfg, err := config.Load(modelsPath, settingsPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	return cfg
}

func chainKeys(c *ModelChain) []string {
	keys := make([]string, 0, len(c.models))
	for _, model := range c.models {
		keys = append(keys, model.Key)
	}
	return keys
}

func retryable(status int) error {
	return &provider.Error{StatusCode: status}
}

func TestMGPresetDefaultChain(t *testing.T) {
	if !config.SupportedAPIs["anthropic-messages"] {
		t.Skip("needs the embedded gateway; this is a nogateway build")
	}
	cfg := loadFixturePreset(t, "acme")
	chain, err := NewModelChain(cfg, "default", "")
	if err != nil {
		t.Fatalf("new chain: %v", err)
	}
	if got, want := chain.Current().Key, "acme/claude-sonnet-5-5:high"; got != want {
		t.Fatalf("current = %q, want %q (all: %v)", got, want, chainKeys(chain))
	}
	if !cfg.Retry.ModelFallback {
		t.Fatal("acme preset disables model fallback")
	}

	next, ok := chain.Next(retryable(503))
	if !ok {
		t.Fatalf("fallback not taken: %v", chainKeys(chain))
	}
	if got, want := next.Key, "acme/claude-opus-5-5:medium"; got != want {
		t.Fatalf("fallback = %q, want %q", got, want)
	}
	if _, ok := chain.Next(retryable(503)); ok {
		t.Fatal("chain advanced past its configured fallbacks")
	}

	// A non-retryable failure never consumes a chain entry.
	fresh, err := NewModelChain(cfg, "default", "")
	if err != nil {
		t.Fatalf("new chain: %v", err)
	}
	if _, ok := fresh.Next(&provider.Error{StatusCode: 400, Kind: "validation", Retryable: false}); ok {
		t.Fatal("validation failure triggered fallback")
	}
	if got := fresh.Current().Key; got != "acme/claude-sonnet-5-5:high" {
		t.Fatalf("non-retryable failure moved the chain to %q", got)
	}
}

func TestMGPresetRoleAndFallbackOrder(t *testing.T) {
	if !config.SupportedAPIs["anthropic-messages"] {
		t.Skip("needs the embedded gateway; this is a nogateway build")
	}
	cfg := loadFixturePreset(t, "acme")
	chain, err := NewModelChain(cfg, "vision", "")
	if err != nil {
		t.Fatalf("new chain: %v", err)
	}
	want := []string{
		"acme/claude-sonnet-5-5:medium",
		"commandcode/deepseek/deepseek-v4.1-flash:low",
		"acme/claude-opus-5-5:low",
	}
	if got := chainKeys(chain); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("chain = %v, want %v", got, want)
	}
	first, ok := chain.Next(retryable(429))
	if !ok || first.Key != want[1] {
		t.Fatalf("first fallback = %q (%v)", first.Key, ok)
	}
	second, ok := chain.Next(retryable(500))
	if !ok || second.Key != want[2] {
		t.Fatalf("second fallback = %q (%v)", second.Key, ok)
	}
	if chain.Current().Key != want[2] {
		t.Fatalf("serving model = %q, want %q", chain.Current().Key, want[2])
	}

	task, err := NewModelChain(cfg, "task", "")
	if err != nil {
		t.Fatalf("task chain: %v", err)
	}
	if got, wantKey := task.Current().Key, "acme/claude-sonnet-5-5:high"; got != wantKey {
		t.Fatalf("task current = %q, want %q", got, wantKey)
	}
	next, ok := task.Next(retryable(503))
	if !ok || next.Key != "acme/claude-opus-5-5:medium" {
		t.Fatalf("task fallback = %q (%v)", next.Key, ok)
	}
}

func TestModelChainResetReturnsToPrimary(t *testing.T) {
	chain := &ModelChain{
		cfg:    &config.Config{Retry: config.RetryConfig{ModelFallback: true}},
		models: []config.ResolvedModel{{Key: "a/one"}, {Key: "b/two"}},
	}
	if next, ok := chain.Next(retryable(503)); !ok || next.Key != "b/two" {
		t.Fatalf("next = %+v, %v", next, ok)
	}
	chain.Reset()
	if got := chain.Current().Key; got != "a/one" {
		t.Fatalf("current after Reset = %q, want a/one", got)
	}
	if next, ok := chain.Next(retryable(503)); !ok || next.Key != "b/two" {
		t.Fatalf("a Reset chain must fall back again, got %+v, %v", next, ok)
	}
}

// The UI reads Current while the turn goroutine advances or resets the chain;
// run with -race.
func TestModelChainCurrentIsSafeDuringNext(t *testing.T) {
	chain := &ModelChain{
		cfg:    &config.Config{Retry: config.RetryConfig{ModelFallback: true}},
		models: []config.ResolvedModel{{Key: "a/one"}, {Key: "b/two"}},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 1000; i++ {
			chain.Next(retryable(503))
			chain.Reset()
		}
	}()
	for i := 0; i < 1000; i++ {
		_ = chain.Current()
	}
	<-done
}

func TestMGDolaPresetHasNoFallback(t *testing.T) {
	cfg := loadFixturePreset(t, "acme-single")
	chain, err := NewModelChain(cfg, "default", "")
	if err != nil {
		t.Fatalf("new chain: %v", err)
	}
	if got, want := chain.Current().Key, "acme/labs/chat-turbo-260628:high"; got != want {
		t.Fatalf("current = %q, want %q (all: %v)", got, want, chainKeys(chain))
	}
	if _, ok := chain.Next(retryable(503)); ok {
		t.Fatal("acme-single modelFallback:false still fell back")
	}
}

func TestExplicitOverrideDoesNotFallBack(t *testing.T) {
	if !config.SupportedAPIs["anthropic-messages"] {
		t.Skip("needs the embedded gateway; this is a nogateway build")
	}
	cfg := loadFixturePreset(t, "acme")
	chain, err := NewModelChain(cfg, "default", "acme/claude-haiku-5-5:low")
	if err != nil {
		t.Fatalf("new chain: %v", err)
	}
	if got := chainKeys(chain); len(got) != 1 || got[0] != "acme/claude-haiku-5-5:low" {
		t.Fatalf("override chain = %v", got)
	}
	if _, ok := chain.Next(retryable(500)); ok {
		t.Fatal("override used the role/default fallback chain")
	}
	if got := chain.Skipped(); len(got) != 0 {
		t.Fatalf("skipped = %v", got)
	}
}

func TestExplicitRoleOrderThenSessionThenFallbacks(t *testing.T) {
	cfg := makeConfig(t, `
providers:
  p:
    baseUrl: http://127.0.0.1:1/v1
    api: openai-completions
    models:
      - id: a
        reasoning: true
      - id: b
        reasoning: true
      - id: c
        reasoning: true
      - id: d
        reasoning: true
`, `
modelRoles:
  default: p/a:low, p/b:high
enabledModels:
  - p/c:low
retry:
  modelFallback: true
  fallbackChains:
    default:
      - p/d:low
`)
	chain, err := NewModelChain(cfg, "default", "")
	if err != nil {
		t.Fatalf("new chain: %v", err)
	}
	want := "p/a:low,p/b:high,p/c:low,p/d:low"
	if got := strings.Join(chainKeys(chain), ","); got != want {
		t.Fatalf("chain = %v, want %s", chainKeys(chain), want)
	}

	if _, ok := chain.Next(&provider.Error{StatusCode: 400, Retryable: false}); ok {
		t.Fatal("validation error fell back")
	}
	for i, wantKey := range []string{"p/b:high", "p/c:low", "p/d:low"} {
		next, ok := chain.Next(retryable(502))
		if !ok || next.Key != wantKey {
			t.Fatalf("fallback %d = %q (%v), want %q", i, next.Key, ok, wantKey)
		}
	}
	if _, ok := chain.Next(retryable(502)); ok {
		t.Fatal("chain advanced past configured order")
	}
}

func TestOverrideUsesItsOwnConfiguredChain(t *testing.T) {
	cfg := makeConfig(t, `
providers:
  p:
    baseUrl: http://127.0.0.1:1/v1
    api: openai-completions
    models:
      - id: a
        reasoning: true
      - id: b
        reasoning: true
      - id: c
        reasoning: true
`, `
modelRoles:
  default: p/c:low
retry:
  modelFallback: true
  fallbackChains:
    default:
      - p/c:low
    p/a:low:
      - p/b:high
`)
	chain, err := NewModelChain(cfg, "default", "p/a:low")
	if err != nil {
		t.Fatalf("new chain: %v", err)
	}
	if got := chainKeys(chain); len(got) != 2 || got[0] != "p/a:low" || got[1] != "p/b:high" {
		t.Fatalf("override chain = %v", got)
	}
	next, ok := chain.Next(retryable(503))
	if !ok || next.Key != "p/b:high" {
		t.Fatalf("override fallback = %q (%v)", next.Key, ok)
	}
}

func TestSkippedRecordsUnresolvableEntries(t *testing.T) {
	cfg := makeConfig(t, `
providers:
  p:
    baseUrl: http://127.0.0.1:1/v1
    api: openai-completions
    models:
      - id: a
        reasoning: true
      - id: b
        reasoning: true
`, `
modelRoles:
  default: p/a:low
retry:
  modelFallback: true
  fallbackChains:
    default:
      - p/missing:low
      - p/b:high
`)
	chain, err := NewModelChain(cfg, "default", "")
	if err != nil {
		t.Fatalf("new chain: %v", err)
	}
	skipped := chain.Skipped()
	if len(skipped) != 1 || skipped[0] != "p/missing:low" {
		t.Fatalf("skipped = %v", skipped)
	}
	next, ok := chain.Next(retryable(503))
	if !ok || next.Key != "p/b:high" {
		t.Fatalf("fallback after skipped entry = %q (%v)", next.Key, ok)
	}
}

func TestNewModelChainRejectsNilConfig(t *testing.T) {
	if _, err := NewModelChain(nil, "default", ""); err == nil {
		t.Fatal("expected nil config error")
	}
}
