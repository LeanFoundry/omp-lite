package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtensionLoadErrorNamesTheManifest(t *testing.T) {
	newFakeModel(t, pong)
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".omp", "agent", "extensions", "broken-ext")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "extension.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, errOut := runPrintCmd("", "-p", "ping", "-model", "acme/plain")
	if !strings.Contains(errOut, "broken-ext") {
		t.Fatalf("stderr does not name the failing extension: %q", errOut)
	}
}
