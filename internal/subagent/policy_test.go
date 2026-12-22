package subagent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omp-lite/internal/config"
	"omp-lite/internal/loop"
	"omp-lite/internal/provider"
	"omp-lite/internal/tools"
)

func TestReadOnlyToolPolicy(t *testing.T) {
	allowed := map[string]bool{}
	for _, name := range ReadOnlyTools {
		allowed[name] = true
	}
	for _, name := range []string{"read", "glob", "grep", "fetch", "todo", "ask"} {
		if !allowed[name] {
			t.Errorf("read-only child does not keep %q", name)
		}
	}
	for _, name := range []string{"write", "edit", "bash", "task"} {
		if allowed[name] {
			t.Errorf("read-only child keeps mutating tool %q", name)
		}
	}
}

// TestModelPrecedence covers explicit model > agentModelOverrides > role.
func TestModelPrecedence(t *testing.T) {
	cfg := testConfig(t)
	runner := &Runner{Config: cfg, DisableWorktrees: true}

	chain, role, source, err := runner.resolveModel(tools.TaskSpec{Model: "fake/big", Agent: "bigchild"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(chain.Current().Key, "fake/big") || source != "explicit" || role != "task" {
		t.Errorf("explicit model: key=%q role=%q source=%q", chain.Current().Key, role, source)
	}

	chain, _, source, err = runner.resolveModel(tools.TaskSpec{Agent: "bigchild"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(chain.Current().Key, "fake/big") || source != "agent-override" {
		t.Errorf("agent override: key=%q source=%q", chain.Current().Key, source)
	}

	chain, _, source, err = runner.resolveModel(tools.TaskSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(chain.Current().Key, "fake/small") || source != "role" {
		t.Errorf("role model: key=%q source=%q", chain.Current().Key, source)
	}

	chain, _, _, err = runner.resolveModel(tools.TaskSpec{Role: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(chain.Current().Key, "fake/small") {
		t.Errorf("explicit role: key=%q", chain.Current().Key)
	}
}

// TestFallbackSuppressionHonorsConfig proves retry.modelFallback=false stops
// the child chain from walking to a fallback model.
func TestFallbackSuppressionHonorsConfig(t *testing.T) {
	retryable := &provider.Error{Kind: "server", Retryable: true}

	cfg := testConfigWithRetry(t, false)
	cfg.Retry.FallbackChains = map[string][]string{"task": {"fake/big"}}
	chain, err := loop.NewModelChain(cfg, "task", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := chain.Next(retryable); ok {
		t.Error("chain advanced despite retry.modelFallback=false")
	}

	cfg = testConfigWithRetry(t, true)
	cfg.Retry.FallbackChains = map[string][]string{"task": {"fake/big"}}
	chain, err = loop.NewModelChain(cfg, "task", "")
	if err != nil {
		t.Fatal(err)
	}
	next, ok := chain.Next(retryable)
	if !ok {
		t.Fatal("chain did not advance with retry.modelFallback=true")
	}
	if !strings.Contains(next.Key, "fake/big") {
		t.Errorf("fallback model = %q, want fake/big", next.Key)
	}
}

func testConfigWithRetry(t *testing.T, fallback bool) *config.Config {
	t.Helper()
	dir := t.TempDir()
	modelsPath := filepath.Join(dir, "models.yml")
	settingsPath := filepath.Join(dir, "config.yml")
	models := `providers:
  fake:
    baseUrl: http://127.0.0.1:9/v1
    api: openai-completions
    auth: none
    models:
      - id: small
      - id: big
`
	value := "false"
	if fallback {
		value = "true"
	}
	settings := "modelRoles:\n  default: fake/small\n  task: fake/small\nretry:\n  modelFallback: " + value + "\n"
	if err := os.WriteFile(modelsPath, []byte(models), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadWithEnv(map[string]string{}, modelsPath, settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
