package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// /doctor reports on the config files and preset the session started with, not
// on the default profile.
func TestLineDoctorUsesTheLaunchConfig(t *testing.T) {
	newFakeModel(t, pong)
	dir := t.TempDir()
	config, preset := filepath.Join(dir, "extra.yml"), filepath.Join(dir, "work.yml")
	for _, path := range []string{config, preset} {
		if err := os.WriteFile(path, []byte("modelRoles:\n  default: acme/plain\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	code, out, errOut := runPrintCmd("/doctor\n/quit\n", "-line", "--config", config, "--preset", preset)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	_, files, _ := strings.Cut(out, "config files: ")
	files, _, _ = strings.Cut(files, "\n")
	if !strings.Contains(files, config) || !strings.Contains(files, preset) {
		t.Fatalf("config files = %q, want %s and %s (stdout %q)", files, config, preset, out)
	}
}
