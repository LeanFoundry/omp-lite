package session

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

const lockFileName = ".lock"

// ErrLocked is returned when another process already has the session open for
// writing: two writers would assign the same record ids.
var ErrLocked = fmt.Errorf("session: already open in another process")

// dirLock is the advisory lock on one session directory. Sessions opened in
// this process share it, so reopening a live session here still works. They
// share its record counter too, under mu, so two handles never assign the same
// record id.
type dirLock struct {
	f       *os.File
	refs    int
	created bool // the lock file did not exist before this lock made it

	mu  sync.Mutex
	seq uint64
}

// seedSeq raises the shared record counter to at least n.
func (l *dirLock) seedSeq(n uint64) {
	l.mu.Lock()
	l.seq = max(l.seq, n)
	l.mu.Unlock()
}

// lastSeq returns the shared record counter.
func (l *dirLock) lastSeq() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.seq
}

var (
	locksMu sync.Mutex
	locks   = map[string]*dirLock{}
)

// lockDir takes the writer lock of the session directory dir, or shares the one
// this process already holds.
func lockDir(dir string) (*dirLock, error) {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	locksMu.Lock()
	defer locksMu.Unlock()
	if l := locks[dir]; l != nil {
		l.refs++
		return l, nil
	}
	lockPath := filepath.Join(dir, lockFileName)
	_, statErr := os.Stat(lockPath)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, sessionFilePerm)
	if err != nil {
		return nil, fmt.Errorf("session: lock %s: %w", dir, err)
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		if !lockBusy(err) {
			return nil, fmt.Errorf("session: lock %s: %w", dir, err)
		}
		return nil, fmt.Errorf("%w: %s", ErrLocked, dir)
	}
	l := &dirLock{f: f, refs: 1, created: errors.Is(statErr, fs.ErrNotExist)}
	locks[dir] = l
	return l, nil
}

// unlockDir drops one hold on the lock of dir and releases it with the last.
func unlockDir(dir string) { releaseDir(dir, false) }

// abandonDir is unlockDir for a failed Open: the last hold also removes a lock
// file that this process created, so a rejected directory is left as found.
func abandonDir(dir string) { releaseDir(dir, true) }

func releaseDir(dir string, removeCreated bool) {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	locksMu.Lock()
	defer locksMu.Unlock()
	l := locks[dir]
	if l == nil {
		return
	}
	if l.refs--; l.refs == 0 {
		if removeCreated && l.created {
			_ = os.Remove(filepath.Join(dir, lockFileName)) // before Close, so no other process can lock the old file meanwhile
		}
		_ = l.f.Close()
		delete(locks, dir)
	}
}
