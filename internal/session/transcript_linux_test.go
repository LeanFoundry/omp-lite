//go:build linux

package session

import (
	"os"
	"os/signal"
	"syscall"
	"testing"
)

// A write that lands only partly (here: the file size limit) must not leave its
// prefix in the transcript.
func TestShortAppendIsTruncatedBack(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), t.TempDir())
	if err := s.AppendMessage(textMessage("user", "first")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	before := info.Size()

	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}
	signal.Ignore(syscall.SIGXFSZ)
	t.Cleanup(func() { signal.Reset(syscall.SIGXFSZ) })
	limited := syscall.Rlimit{Cur: uint64(before) + 20, Max: old.Max}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limited); err != nil {
		t.Skipf("cannot lower the file size limit: %v", err)
	}
	err = s.AppendMessage(textMessage("user", "second, longer than the room left"))
	if rerr := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old); rerr != nil {
		t.Fatal(rerr)
	}
	if err == nil {
		t.Fatal("append past the size limit succeeded")
	}

	if info, _ := os.Stat(s.Path()); info.Size() != before {
		t.Fatalf("transcript is %d bytes after the failed append, want %d", info.Size(), before)
	}
	if err := s.AppendMessage(textMessage("user", "third")); err != nil {
		t.Fatalf("append after the failure: %v", err)
	}
	records, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot after the failure: %v", err)
	}
	if len(records) != 3 || records[2].ID != "r3" {
		t.Fatalf("records = %d, last id %q; want 3 records ending r3", len(records), records[len(records)-1].ID)
	}
}
