package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// modelsCmdHome gives run() a HOME with one keyed provider and no agent.db.
func modelsCmdHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("ACME_API_KEY", "")
	path := filepath.Join(home, ".omp", "agent", "models.yml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("providers:\n  acme:\n    api: openai-completions\n    apiKey: literal-key\n    models:\n      - id: plain\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func runCapture(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := run(args, strings.NewReader(""), &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestRunDispatchesModels(t *testing.T) {
	modelsCmdHome(t)
	code, out, errOut := runCapture("models", "--json")
	if code != 0 || !strings.HasPrefix(out, `{"models":[{"provider":"acme"`) {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, out, errOut)
	}
	code, out, errOut = runCapture("models", "find")
	if code != 1 || !strings.Contains(errOut, "requires a search substring") {
		t.Fatalf("find without a pattern: exit = %d, stdout = %q, stderr = %q", code, out, errOut)
	}
	// -config and -preset given before the word reach the command.
	code, _, errOut = runCapture("-config", filepath.Join(t.TempDir(), "missing.yml"), "models")
	if code != 1 || !strings.Contains(errOut, "models: config:") {
		t.Fatalf("-config forwarded: exit = %d, stderr = %q", code, errOut)
	}
}

// With -p or --mode, the positional words belong to the prompt, even when the
// first one is "models".
func TestPositionalModelsAfterPromptFlagIsNotDispatched(t *testing.T) {
	modelsCmdHome(t)
	for _, args := range [][]string{
		{"-model", "nowhere/none", "-p", "explain", "models"},
		{"-model", "nowhere/none", "--mode", "text", "models", "are", "fun"},
	} {
		_, out, errOut := runCapture(args...)
		if strings.Contains(out, "No models") || strings.Contains(out, "acme (") || strings.Contains(errOut, "models:") {
			t.Fatalf("%v ran the models command: stdout = %q, stderr = %q", args, out, errOut)
		}
	}
}

func TestPromptStartingWithModelsIsNotDispatched(t *testing.T) {
	modelsCmdHome(t)
	_, out, errOut := runCapture("-p", "models are fun", "-model", "nowhere/none")
	if strings.Contains(out, "No models") || strings.Contains(out, `{"models"`) || strings.Contains(out, "acme (") || strings.Contains(errOut, "models:") {
		t.Fatalf("a -p prompt was treated as the models command: stdout = %q, stderr = %q", out, errOut)
	}
}
