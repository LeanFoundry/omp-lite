//go:build !windows

package session

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// holdLock takes the lock file the way another process would: on its own file
// description, which this process's own sessions do not share.
func holdLock(t *testing.T, dir string) *os.File {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, lockFileName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := lockFile(f); err != nil {
		f.Close()
		t.Fatalf("take the lock: %v", err)
	}
	return f
}

func TestOpenRefusesASessionAnotherProcessHolds(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), t.TempDir())
	dir := s.Dir()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	other := holdLock(t, dir)
	if _, err := Open(dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("Open of a locked session = %v, want ErrLocked", err)
	}
	other.Close() // the other process exits

	again, err := Open(dir)
	if err != nil {
		t.Fatalf("Open after the lock was released: %v", err)
	}
	defer again.Close()
}

func TestSessionsOfOneProcessShareTheLockUntilTheLastCloses(t *testing.T) {
	isolatedHome(t)
	first := mustCreate(t, t.TempDir(), t.TempDir())
	dir := first.Dir()
	second, err := Open(dir)
	if err != nil {
		t.Fatalf("reopening a session this process holds: %v", err)
	}

	for _, s := range []*Session{first, second} {
		probe, err := os.OpenFile(filepath.Join(dir, lockFileName), os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if lockFile(probe) == nil {
			t.Fatal("the lock was free while a session of this process was open")
		}
		probe.Close()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	other := holdLock(t, dir) // free once both are closed
	other.Close()
}

func TestRenameKeepsTheLock(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), t.TempDir())
	if err := s.Rename("renamed"); err != nil {
		t.Fatal(err)
	}
	probe, err := os.OpenFile(filepath.Join(s.Dir(), lockFileName), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if lockFile(probe) == nil {
		t.Fatal("the renamed session is not locked")
	}
}

func TestOnlyAHeldLockIsReportedAsLocked(t *testing.T) {
	if !lockBusy(syscall.EWOULDBLOCK) || !lockBusy(syscall.EAGAIN) {
		t.Fatal("a held lock is not reported as busy")
	}
	if lockBusy(syscall.EBADF) {
		t.Fatal("an unrelated error is reported as busy")
	}
	f, err := os.CreateTemp(t.TempDir(), "closed")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := lockFile(f); err == nil || lockBusy(err) {
		t.Fatalf("lockFile on a closed file = %v, want a non-busy error", err)
	}
}

// A rename that cannot take the lock of the renamed directory reports it
// instead of leaving the session unlocked without a word.
func TestRenameReportsALockItCannotTake(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), t.TempDir())
	defer s.Close()
	lock := filepath.Join(s.Dir(), lockFileName)
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lock, 0o700); err != nil { // locking it now fails with EISDIR
		t.Fatal(err)
	}
	if err := s.Rename("renamed"); err == nil {
		t.Fatal("Rename returned nil although the renamed directory could not be locked")
	}
	if _, err := os.Stat(s.Dir()); err != nil {
		t.Fatalf("the session directory is gone after the failed rename: %v", err)
	}
}
