package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omp-lite/internal/config"
	"omp-lite/internal/secrets"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func setupHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeFile(t, filepath.Join(home, ".omp", "agent", "models.yml"), `providers:
  acme:
    baseUrl: http://127.0.0.1:9
    api: openai-completions
    auth: apiKey
    apiKey: "supersecret-key"
    models:
      - id: claude-sonnet-5-5
        reasoning: true
        input: [text, image]
        contextWindow: 272000
        maxTokens: 65536
  globex:
    api: google-generative-ai
    auth: none
    models:
      - id: gpt-6.2-sol
`)
	writeFile(t, filepath.Join(home, ".omp", "agent", "config.yml"), `modelRoles:
  default: acme/claude-sonnet-5-5:high
  vision: acme/claude-sonnet-5-5:medium
retry:
  fallbackChains:
    vision:
      - globex/gpt-6.2-sol
images:
  acme:
    model: image/test
    credentialProvider: globex
embeddings:
  provider: globex
  model: embed-model
statusLine:
  preset: compact
  leftSegments: [model, context_pct]
  command: "echo supersecret-key"
`)
	return home
}

func TestDoctorReportsUsableConfigWithoutSecrets(t *testing.T) {
	setupHome(t)
	var out, errOut bytes.Buffer
	code := RunDoctor(nil, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %s", code, errOut.String())
	}
	report := out.String()
	for _, want := range []string{
		"default model: acme/claude-sonnet-5-5:high",
		"vision: acme/claude-sonnet-5-5:medium",
		"CDP endpoint: http://127.0.0.1:9222",
		"images.acme: model=image/test",
		"credential=globex",
		"search routes: not set up (web_search.provider is not set)",
		"rerank: not set up",
		"embeddings: model=embed-model endpoint=(not set) credential=globex",
		"status line: preset=compact left=2 right=0 command=configured refresh=2s",
		"SQLite schema versions:",
		"result: usable",
	} {
		if !strings.Contains(report, want) {
			t.Fatalf("report missing %q:\n%s", want, report)
		}
	}
	if strings.Contains(report, "supersecret-key") {
		t.Fatalf("doctor leaked the API key:\n%s", report)
	}
	if !strings.Contains(report, "models without a native transport") ||
		!strings.Contains(report, "globex/gpt-6.2-sol api=google-generative-ai") {
		t.Fatalf("unsupported models not reported:\n%s", report)
	}
}

func TestDoctorReportsUnusableConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeFile(t, filepath.Join(home, ".omp", "agent", "config.yml"), "modelRoles:\n  slow: acme/missing\n")
	var out, errOut bytes.Buffer
	if code := RunDoctor(nil, &out, &errOut); code == 0 {
		t.Fatalf("expected failure exit, report:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "result: unusable") {
		t.Fatalf("report:\n%s", out.String())
	}
}

func TestDoctorReportsSecretsWithoutValues(t *testing.T) {
	home := setupHome(t)
	t.Setenv("OMP_AGENT_DIR", "")
	t.Setenv("DOCTOR_TEST_API_TOKEN", "env-secret-value-1234")
	writeFile(t, filepath.Join(home, ".omp", "agent", "secrets.yml"), "- type: plain\n  content: yaml-secret-value-5678\n")
	var out, errOut bytes.Buffer
	if code := RunDoctor(nil, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d, stderr = %s", code, errOut.String())
	}
	report := out.String()
	for _, want := range []string{"secrets:\n  mode: on\n", "patterns: 12 built-in, 3 omp-lite", "environment secrets: ", "secrets.yml: 1 loaded, 0 skipped"} {
		if !strings.Contains(report, want) {
			t.Fatalf("report missing %q:\n%s", want, report)
		}
	}
	for _, leak := range []string{"env-secret-value-1234", "yaml-secret-value-5678"} {
		if strings.Contains(report, leak) {
			t.Fatalf("doctor leaked a secret value:\n%s", report)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".omp", "agent", "lite", secrets.KeyFile)); err == nil {
		t.Fatal("doctor created the placeholder key")
	}

	configPath := filepath.Join(home, ".omp", "agent", "config.yml")
	body, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, configPath, string(body)+"secrets:\n  enabled: auto\n")
	out.Reset()
	if code := RunDoctor(nil, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d, stderr = %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "secrets:\n  mode: auto (prompts only)\n") || strings.Contains(out.String(), "patterns:") {
		t.Fatalf("auto report:\n%s", out.String())
	}
}

func TestDoctorReportsWhyTheStoreIsUnavailable(t *testing.T) {
	home := setupHome(t)
	cfg, err := config.LoadProfile(home, home, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	printReport(&out, cfg, nil, home, nil, errors.New("store: open agent.db: permission denied"))
	if !strings.Contains(out.String(), "  unavailable (store: open agent.db: permission denied)") {
		t.Fatalf("the store error is not reported:\n%s", out.String())
	}
}

func TestDoctorDoesNotCallAMissingAgentDBReadOnly(t *testing.T) {
	home := setupHome(t)
	models := filepath.Join(home, ".omp", "agent", "models.yml")
	body, err := os.ReadFile(models)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, models, string(body)+"  nokey:\n    baseUrl: http://127.0.0.1:9\n    api: openai-completions\n    auth: apiKey\n    models:\n      - id: m\n")
	var out, errOut bytes.Buffer
	RunDoctor(nil, &out, &errOut)
	report := out.String()
	if !strings.Contains(report, "nokey: ") || !strings.Contains(report, "agent: v0 missing (agent.db not found") {
		t.Fatalf("report does not show the missing agent.db:\n%s", report)
	}
	if strings.Contains(report, "read-only") {
		t.Fatalf("a missing agent.db is called read-only:\n%s", report)
	}
}

// An unset role resolves only to a provider the user has a credential for, as
// the running agent does.
func TestDoctorUnsetRoleSkipsProvidersWithoutCredentials(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AAA_API_KEY", "")
	t.Setenv("ZZZ_API_KEY", "zzz-test-key")
	writeFile(t, filepath.Join(home, ".omp", "agent", "config.yml"), "enabledModels:\n  - shared\n")
	writeFile(t, filepath.Join(home, ".omp", "agent", "lite", "models.json"), `{"version":1,"generatedAt":"2026-12-07T00:00:00Z","source":"test",
"providers":{"aaa":[{"id":"shared","api":"openai-completions"}],"zzz":[{"id":"shared","api":"openai-completions"}]},
"references":{},"aliases":{},"suffixes":[],"envKeys":{"aaa":["AAA_API_KEY"],"zzz":["ZZZ_API_KEY"]}}`)
	var out, errOut bytes.Buffer
	if code := RunDoctor(nil, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d, stderr = %s, out = %s", code, errOut.String(), out.String())
	}
	if !strings.Contains(out.String(), "default model: zzz/shared") {
		t.Fatalf("default model is not the provider with a credential:\n%s", out.String())
	}
}

func TestSearchRouteSummaryKeepsFileRoutesForASectionWithoutModels(t *testing.T) {
	agentDir := t.TempDir()
	writeFile(t, filepath.Join(agentDir, "lite", "web-search.json"), `{"models":["parallel/search"]}`)
	cfg := &config.Config{Web: config.WebConfig{Configured: true, Provider: "acme", BaseURL: "https://search.example"}}
	got := searchRouteSummary(cfg, agentDir)
	if !strings.HasPrefix(got, "parallel/search") || strings.Contains(got, "perplexity") {
		t.Fatalf("summary = %q, want only the web-search.json route", got)
	}
}

func TestHelpFlagExitsZero(t *testing.T) {
	for name, run := range map[string]func([]string, *bytes.Buffer, *bytes.Buffer) int{
		"doctor": func(a []string, o, e *bytes.Buffer) int { return RunDoctor(a, o, e) },
		"models": func(a []string, o, e *bytes.Buffer) int { return RunModels(a, o, e) },
	} {
		var out, errOut bytes.Buffer
		if code := run([]string{"-h"}, &out, &errOut); code != 0 {
			t.Errorf("%s -h exit = %d, want 0", name, code)
		}
		if !strings.Contains(errOut.String(), "Usage") {
			t.Errorf("%s -h printed no usage: %q", name, errOut.String())
		}
	}
}

func TestMCPURLsArePrintedWithoutCredentials(t *testing.T) {
	home := setupHome(t)
	t.Setenv("OMP_AGENT_DIR", "")
	writeFile(t, filepath.Join(home, ".omp", "agent", "mcp.json"),
		`{"mcpServers":{"web":{"type":"http","url":"https://user:pw-secret@mcp.example:8443/s/path-secret/mcp?apiKey=query-secret"}}}`)
	var doctor, inventory, errOut bytes.Buffer
	RunDoctor(nil, &doctor, &errOut)
	RunExtensions(home, false, &inventory, &errOut)
	for name, report := range map[string]string{"doctor": doctor.String(), "extensions": inventory.String()} {
		if !strings.Contains(report, "https://mcp.example:8443/…") {
			t.Errorf("%s does not name the server:\n%s", name, report)
		}
		if strings.Contains(report, "-secret") || strings.Contains(report, "user:") {
			t.Errorf("%s printed a credential:\n%s", name, report)
		}
	}
}

func TestDoctorNamesToolsWithoutAGateway(t *testing.T) {
	var out bytes.Buffer
	printImageBackends(&out, &config.Config{})
	printGatewayModels(&out, &config.Config{})
	for _, name := range []string{"images", "rerank", "embeddings"} {
		if !strings.Contains(out.String(), name+": not set up (") {
			t.Errorf("doctor does not name %s:\n%s", name, out.String())
		}
	}
}

// The browser tool reads lite/chrome-config.json, so the report must too.
func TestDoctorReportsTheBrowserToolsEndpoint(t *testing.T) {
	home := setupHome(t)
	t.Setenv("OMP_CDP_ENDPOINT", "")
	t.Setenv("PI_CDP_ENDPOINT", "")
	lite := filepath.Join(home, ".omp", "agent", "lite")
	if err := os.MkdirAll(lite, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lite, "chrome-config.json"), []byte(`{"cdpPort":9444}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	RunDoctor(nil, &out, &errOut)
	if !strings.Contains(out.String(), "CDP endpoint: http://127.0.0.1:9444\n") {
		t.Fatalf("report does not name the configured port:\n%s", out.String())
	}
}
