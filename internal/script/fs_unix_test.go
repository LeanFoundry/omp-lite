//go:build unix

package script

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestHostFSReadRefusesFIFO(t *testing.T) {
	root := t.TempDir()
	fifo := filepath.Join(root, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	fs := newHostFS(root, root, 1<<20)
	done := make(chan error, 1)
	go func() {
		_, err := fs.read("pipe")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "special file") {
			t.Fatalf("read of a FIFO = %v, want a special file refusal", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("read of a FIFO blocked")
	}
}

func TestHostFSAllowsARootBehindASymlink(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	fs := newHostFS(link, link, 1<<20)
	if _, err := fs.write("a.txt", "hi"); err != nil {
		t.Fatalf("write under a symlinked root: %v", err)
	}
	if body, err := fs.read("a.txt"); err != nil || body != "hi" {
		t.Fatalf("read under a symlinked root = %q, %v", body, err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(real, "out")); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.resolve("out/x"); err == nil {
		t.Fatal("a symlink leaving the root was allowed")
	}
}

func TestHostFSGlobExpandsHome(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	fs := newHostFS(root, root, 1<<20)
	if _, err := fs.write("src/a.go", "x"); err != nil {
		t.Fatal(err)
	}
	for _, pattern := range []string{"~/src/*.go", "~/src/a.go"} {
		got, err := fs.glob(context.Background(), pattern, "", 10)
		if err != nil || len(got) != 1 || got[0] != "src/a.go" {
			t.Fatalf("glob(%q) = %v, %v", pattern, got, err)
		}
	}
}

func TestHostFSGlobStopsWhenTheContextEnds(t *testing.T) {
	root := t.TempDir()
	fs := newHostFS(root, root, 1<<20)
	if _, err := fs.write("a.go", "x"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fs.glob(ctx, "**/*.go", "", 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("glob with a cancelled context = %v, want context.Canceled", err)
	}
}

func TestWithinRootFailsClosedWithoutARoot(t *testing.T) {
	for _, root := range []string{"", "."} {
		if withinRoot(root, "/etc/passwd") {
			t.Fatalf("withinRoot(%q, /etc/passwd) = true", root)
		}
	}
}

func TestHostFSGlobNonASCII(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "résumé-1.md"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	fs := newHostFS(root, root, 1<<20)
	got, err := fs.glob(context.Background(), "résumé*.md", "", 0)
	if err != nil || len(got) != 1 {
		t.Errorf("glob = %q, %v", got, err)
	}
}

// A list cut at the default limit must not pass for every match.
func TestHostFSGlobRefusesToCutSilently(t *testing.T) {
	root := t.TempDir()
	for i := range 2001 {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%04d", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	engine := New(hostConfig(), Deps{Cwd: root, Root: root})
	for code, want := range map[string]string{
		`return #omp.fs.glob("*")`:                   "more than 2000 matches",
		`return #omp.fs.glob("*", {limit = 5})`:      "",
		`return #omp.fs.glob("*", {limit = 5000})`:   "",
		`return #omp.fs.glob("f000*", {path = "."})`: "",
	} {
		res, err := engine.Run(context.Background(), Spec{Language: "lua", Code: code})
		if err != nil || (want == "") != (res.Error == "") || !strings.Contains(res.Error, want) {
			t.Errorf("%s = %+v, %v; want error %q", code, res, err, want)
		}
	}
}
