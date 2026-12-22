//go:build !windows

package tools

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Rewriting a file keeps its owner and group, and never its setuid or setgid
// bit.
func TestWriteAtomicKeepsOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conf")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root to give a file away")
	}
	if err := os.Chown(path, 1234, 4321); err != nil {
		t.Skip("cannot chown here: ", err)
	}
	if err := os.Chmod(path, 0o640|os.ModeSetuid|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(path, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	if stat.Uid != 1234 || stat.Gid != 4321 {
		t.Errorf("owner = %d:%d, want 1234:4321", stat.Uid, stat.Gid)
	}
	if info.Mode() != 0o640 {
		t.Errorf("mode = %v, want %v", info.Mode(), os.FileMode(0o640))
	}
}

// A new file is filtered by the umask like any other program's; a rewritten one
// keeps its mode.
func TestWriteAtomicHonoursUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	dir := t.TempDir()
	path := filepath.Join(dir, "key")
	for _, want := range []os.FileMode{0o600, 0o644} {
		if err := writeAtomic(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != want {
			t.Errorf("mode = %v, want %v", info.Mode(), want)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("%d entries left in the directory", len(entries))
	}
}
