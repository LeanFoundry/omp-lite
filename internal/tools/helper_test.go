package tools

import (
	"os"
	"path/filepath"
	"testing"
)

func writeFakeHelper(t *testing.T, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "helper")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), mode); err != nil {
		t.Fatalf("write helper: %v", err)
	}
	return path
}

func TestShellCommandUsesExecutableHelper(t *testing.T) {
	helper := writeFakeHelper(t, 0o755)
	t.Setenv(helperEnv, helper)
	cmd := shellCommand("echo hi")
	if got := cmd.Args[0]; got != helper {
		t.Fatalf("helper command = %q, want %q", got, helper)
	}
	if got := cmd.Args[1:]; len(got) != 2 || got[0] != "-c" || got[1] != "echo hi" {
		t.Fatalf("helper args = %q", got)
	}
}

func TestHelperReadyReprobesReplacedHelper(t *testing.T) {
	path := filepath.Join(t.TempDir(), "helper")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if helperReady(path) {
		t.Fatal("failing helper reported ready")
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0 # repaired\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !helperReady(path) {
		t.Fatal("repaired helper still reported not ready")
	}
}

func TestShellCommandFallsBackWhenHelperMissing(t *testing.T) {
	t.Setenv(helperEnv, filepath.Join(t.TempDir(), "missing"))
	cmd := shellCommand("echo hi")
	if filepath.Base(cmd.Args[0]) != "bash" {
		t.Fatalf("fallback command = %q, want bash", cmd.Args[0])
	}
}

func TestShellCommandIgnoresNonExecutableHelper(t *testing.T) {
	helper := writeFakeHelper(t, 0o644)
	t.Setenv(helperEnv, helper)
	cmd := shellCommand("echo hi")
	if filepath.Base(cmd.Args[0]) != "bash" {
		t.Fatalf("non-executable helper command = %q, want bash", cmd.Args[0])
	}
}

func TestHelperBesideUsesSameDirectoryAsPrimary(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	primary := filepath.Join(bin, "omp-lite")
	if err := os.WriteFile(primary, []byte("binary"), 0o755); err != nil {
		t.Fatalf("write primary: %v", err)
	}
	helper := filepath.Join(bin, "obash")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write helper: %v", err)
	}
	if got := helperBeside(primary); got != helper {
		t.Fatalf("sibling helper = %q, want %q", got, helper)
	}
}

func TestBusyBoxIsNotAcceptedAsShellHelper(t *testing.T) {
	helper := filepath.Join(t.TempDir(), "busybox")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write helper: %v", err)
	}
	t.Setenv(helperEnv, helper)
	cmd := shellCommand("echo hi")
	if filepath.Base(cmd.Args[0]) != "bash" {
		t.Fatalf("BusyBox was used as the shell: %q", cmd.Args)
	}
}

func TestHelperDirAppendsToPathWithoutShadowingHost(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rg"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write rg: %v", err)
	}
	t.Setenv(helperDirEnv, dir)
	env := withHelperDir([]string{"PATH=/usr/bin:/bin"}, resolveHelperDir())
	want := "PATH=/usr/bin:/bin" + string(os.PathListSeparator) + dir
	if len(env) != 1 || env[0] != want {
		t.Fatalf("PATH = %q, want %q", env, want)
	}
}

func TestWithHelperDirMatchesPathCaseInsensitively(t *testing.T) {
	env := withHelperDir([]string{"Path=C:\\Windows", "X=1"}, "D")
	want := "Path=C:\\Windows" + string(os.PathListSeparator) + "D"
	if len(env) != 2 || env[0] != want {
		t.Fatalf("env = %q, want one Path entry %q", env, want)
	}
}

func TestHelperDirFallsBackToSiblingBundle(t *testing.T) {
	dir := t.TempDir()
	bundle := filepath.Join(dir, "helpers", "linux")
	if err := os.MkdirAll(bundle, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	rg := filepath.Join(bundle, "rg")
	if err := os.WriteFile(rg, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write rg: %v", err)
	}
	if got := findHelperDir(dir); got != bundle {
		t.Fatalf("sibling bundle = %q, want %q", got, bundle)
	}
}

func TestExecutableForWindowsUsesExtension(t *testing.T) {
	const plain os.FileMode = 0o666
	for _, name := range []string{"rg.exe", "OBASH.EXE", "run.cmd", "run.bat", "tool.com"} {
		if !executableFor("windows", plain, name) {
			t.Errorf("%s rejected on windows", name)
		}
	}
	for _, name := range []string{"notes.txt", "busybox"} {
		if executableFor("windows", plain, name) {
			t.Errorf("%s accepted on windows", name)
		}
	}
	if executableFor("linux", 0o644, "rg") || !executableFor("linux", 0o755, "rg") {
		t.Error("linux must keep using the exec bits")
	}
}
