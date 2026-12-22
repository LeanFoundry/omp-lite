package session

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func TestArtifactsWriteFullOutputAtomically(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))
	artifacts := s.Artifacts()

	content := strings.Repeat("full tool output line\n", 20_000) // ~440 KB
	rel, err := artifacts.Write("bash-call-1.log", content)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if rel != "artifacts/bash-call-1.log" {
		t.Fatalf("relative path = %q", rel)
	}
	if strings.HasPrefix(rel, "/") || strings.Contains(rel, "..") {
		t.Fatalf("artifact path is not session-relative: %q", rel)
	}
	abs := filepath.Join(s.Dir(), filepath.FromSlash(rel))
	data, err := os.ReadFile(abs)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != content {
		t.Fatalf("artifact content = %d bytes, want %d", len(data), len(content))
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(abs)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if perm := info.Mode().Perm(); perm != sessionFilePerm {
			t.Fatalf("artifact mode = %o, want %o", perm, sessionFilePerm)
		}
	}

	// A second write with the same requested name gets a unique name.
	rel2, err := artifacts.Write("bash-call-1.log", "second")
	if err != nil {
		t.Fatalf("Write duplicate: %v", err)
	}
	if rel2 != "artifacts/bash-call-1-2.log" {
		t.Fatalf("duplicate path = %q", rel2)
	}
	if data, err := os.ReadFile(filepath.Join(s.Dir(), filepath.FromSlash(rel2))); err != nil || string(data) != "second" {
		t.Fatalf("duplicate content = %q, %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(s.Dir(), filepath.FromSlash(rel))); err != nil || string(data) != content {
		t.Fatalf("original artifact was overwritten: %v", err)
	}
}

// Where hard links are unsupported, Write still publishes unique names.
func TestArtifactsWriteWithoutHardLinks(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))
	linkFile = func(string, string) error { return &os.LinkError{Op: "link", Err: syscall.EPERM} }
	t.Cleanup(func() { linkFile = os.Link })

	artifacts := s.Artifacts()
	for _, c := range []struct{ want, content string }{{"artifacts/x.log", "first"}, {"artifacts/x-2.log", "second"}} {
		rel, err := artifacts.Write("x.log", c.content)
		if err != nil {
			t.Fatalf("Write: %v", err)
		}
		if rel != c.want {
			t.Fatalf("path = %q, want %q", rel, c.want)
		}
		if data, err := os.ReadFile(artifacts.Abs(rel)); err != nil || string(data) != c.content {
			t.Fatalf("%s content = %q, %v", rel, data, err)
		}
	}
	if names, _ := os.ReadDir(filepath.Join(s.Dir(), artifactsSubdir)); len(names) != 2 {
		t.Fatalf("artifact directory holds %d entries, want 2 (no staging leftovers)", len(names))
	}
}

func TestArtifactsSanitizeAndConfineNames(t *testing.T) {
	isolatedHome(t)
	root := t.TempDir()
	s := mustCreate(t, root, filepath.Join(t.TempDir(), "cwd"))
	artifacts := s.Artifacts()

	rel, err := artifacts.Write("../../escape.sh", "#!/bin/sh\n")
	if err != nil {
		t.Fatalf("Write traversal: %v", err)
	}
	if rel != "artifacts/escape.sh" {
		t.Fatalf("traversal path = %q, want artifacts/escape.sh", rel)
	}
	if _, err := os.Stat(filepath.Join(root, "escape.sh")); !os.IsNotExist(err) {
		t.Fatalf("artifact escaped the session directory (err=%v)", err)
	}
	if _, err := artifacts.Write("..", "x"); err == nil {
		t.Fatal("Write accepted '..'")
	}
	if _, err := artifacts.Write("", "x"); err == nil {
		t.Fatal("Write accepted an empty name")
	}
	rel, err = artifacts.Write("weird name?.txt", "x")
	if err != nil {
		t.Fatalf("Write unusual name: %v", err)
	}
	if rel != "artifacts/weird-name-.txt" {
		t.Fatalf("sanitized path = %q", rel)
	}
}

func TestArtifactsWriteNoMetadataOrSecrets(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))
	artifacts := s.Artifacts()
	if _, err := artifacts.Write("result.json", `{"ok":true}`); err != nil {
		t.Fatalf("Write: %v", err)
	}

	dir := filepath.Join(s.Dir(), artifactsSubdir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "result.json" {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("artifact directory = %v, want only result.json (no metadata sidecars)", names)
	}
	info, err := entries[0].Info()
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.Size() != int64(len(`{"ok":true}`)) {
		t.Fatalf("artifact size = %d", info.Size())
	}
}

func TestArtifactsConcurrentUniqueNames(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))
	artifacts := s.Artifacts()

	const workers = 24
	var wg sync.WaitGroup
	paths := make([]string, workers)
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			content := strings.Repeat("x", i+1)
			paths[i], errs[i] = artifacts.Write("race.log", content)
		}()
	}
	wg.Wait()
	seen := make(map[string]bool, workers)
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d: %v", i, errs[i])
		}
		if seen[paths[i]] {
			t.Fatalf("duplicate artifact path %q", paths[i])
		}
		seen[paths[i]] = true
		data, err := os.ReadFile(filepath.Join(s.Dir(), filepath.FromSlash(paths[i])))
		if err != nil {
			t.Fatalf("ReadFile %s: %v", paths[i], err)
		}
		if string(data) != strings.Repeat("x", i+1) {
			t.Fatalf("artifact %s content mismatch", paths[i])
		}
	}
}

func TestArtifactIsNeverVisibleBeforeItsContentIsComplete(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))
	artifacts := s.Artifacts()
	content := strings.Repeat("x", 64<<20)
	path := filepath.Join(s.Dir(), "artifacts", "big.log")

	partial := make(chan int64, 1)
	done := make(chan struct{})
	go func() {
		defer close(partial)
		for {
			select {
			case <-done:
				return
			default:
			}
			if info, err := os.Stat(path); err == nil && info.Size() != int64(len(content)) {
				partial <- info.Size()
				return
			}
		}
	}()
	_, err := artifacts.Write("big.log", content)
	close(done)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if size, ok := <-partial; ok {
		t.Fatalf("artifact was visible with %d of %d bytes", size, len(content))
	}
}
