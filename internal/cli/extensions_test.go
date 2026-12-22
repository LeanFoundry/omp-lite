package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omp-lite/internal/config"
)

// The inventory is a cross-track contract: the Rust command prints the same
// lines, so the field order and states here are asserted, not just presence.
func TestRunExtensionsInventory(t *testing.T) {
	home := t.TempDir()
	// The inventory prefers OMP_AGENT_DIR; clear it so the isolated HOME wins.
	t.Setenv("OMP_AGENT_DIR", "")
	dir := filepath.Join(home, ".omp", "agent", "extensions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"name":"ref","version":"1.0","protocolVersion":1,"command":"./run.sh",
		"events":["turn_end","turn_start"],"tools":[{"name":"echo","description":"Echo","schema":{"type":"object"},"approval":"read"}]}`
	if err := os.WriteFile(filepath.Join(dir, "extension.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	mcp := `{"mcpServers":{"web":{"type":"http","url":"https://mcp.example"},"off":{"command":"/bin/cat","enabled":false},"au":{"command":"/bin/cat","oauth":true}}}`
	if err := os.WriteFile(filepath.Join(home, ".omp", "agent", "mcp.json"), []byte(mcp), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := RunExtensions(home, false, &out, &errOut); code != 1 {
		t.Fatalf("an invalid manifest must exit 1, got %d (%s)", code, errOut.String())
	}
	text := out.String()
	for _, want := range []string{
		"ref 1.0 (protocol 1) [ok]",
		"  command: " + filepath.Join(dir, "run.sh"),
		"  events: turn_end, turn_start",
		"  tool echo (read)",
		"invalid manifest: " + filepath.Join(dir, "broken.json"),
		"mcp web [ok] http https://mcp.example",
		"mcp off [skip] disabled",
		"mcp au [skip] authentication is not implemented",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("inventory missing %q\n%s", want, text)
		}
	}
	if strings.Index(text, "mcp au [skip]") > strings.Index(text, "mcp off [skip]") {
		t.Error("notes must be sorted")
	}
	// A TypeScript command is refused with a migration notice and never runs.
	ts := filepath.Join(dir, "legacy.ts")
	if err := os.WriteFile(ts, []byte("export default {}\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "legacy.json"), []byte(`{"name":"legacy","version":"1","protocolVersion":1,"command":"./legacy.ts"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := RunExtensions(home, false, &out, &errOut); code != 1 {
		t.Fatalf("a TypeScript command must exit 1, got %d", code)
	}
	if !strings.Contains(out.String(), "invalid manifest: "+filepath.Join(dir, "legacy.json")+": command './legacy.ts' is a JavaScript module") {
		t.Errorf("TypeScript manifest not refused by name:\n%s", out.String())
	}
	if err := os.Remove(ts); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "legacy.json")); err != nil {
		t.Fatal(err)
	}
	// A non-executable command must be named as such, never silently listed ok.
	if err := os.Chmod(filepath.Join(dir, "run.sh"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	RunExtensions(home, false, &out, &errOut)
	if !strings.Contains(out.String(), `is not an executable file`) {
		t.Errorf("non-executable command not flagged:\n%s", out.String())
	}
}

func TestInventoryListsLiteRootAndRefusedNodeExtensions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OMP_AGENT_DIR", "")
	lite := filepath.Join(home, ".omp", "agent", "lite", "extensions")
	if err := os.MkdirAll(lite, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lite, "weather.ts"), []byte("export default {}\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := RunExtensions(home, false, &out, &errOut); code != 0 {
		t.Fatalf("inventory exit = %d (%s)", code, errOut.String())
	}
	text := out.String()
	if !strings.Contains(text, "extension dir: "+lite) {
		t.Fatalf("lite root missing:\n%s", text)
	}
	if !strings.Contains(text, "unsupported node extension: weather.ts [no native equivalent]") {
		t.Fatalf("node refusal missing:\n%s", text)
	}
}

// A name declared under both roots is refused in the second root exactly as
// the session refuses it, so the inventory shows it as invalid, not [ok] twice.
func TestRunExtensionsDuplicateNameAcrossRoots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OMP_AGENT_DIR", "")
	manifest := `{"name":"dup","version":"1.0","protocolVersion":1,"command":"./run.sh"}`
	for _, dir := range []string{
		filepath.Join(home, ".omp", "agent", "extensions", "dup"),
		filepath.Join(config.LiteDir(home), "extensions", "dup"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "extension.json"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var out, errOut bytes.Buffer
	if code := RunExtensions(home, false, &out, &errOut); code != 1 {
		t.Fatalf("a refused duplicate must exit 1, got %d (%s)", code, errOut.String())
	}
	text := out.String()
	if n := strings.Count(text, "dup 1.0 (protocol 1) [ok]"); n != 1 {
		t.Errorf("dup listed ok %d times, want 1\n%s", n, text)
	}
	if !strings.Contains(text, "invalid manifest: "+filepath.Join(config.LiteDir(home), "extensions", "dup", "extension.json")+": extension name \"dup\" is already declared by") {
		t.Errorf("duplicate not refused by name:\n%s", text)
	}
}
