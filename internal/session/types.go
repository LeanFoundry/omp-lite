// Package session persists native agent transcripts as append-only JSONL under
// ~/.omp/agent/lite/sessions/<cwd-slug>/<session-id>/transcript.jsonl.
//
// The on-disk record shape is pinned by protocol/transcript.schema.json and the
// Go types in internal/agent. A session never touches the legacy v3 sessions
// directory: DefaultRoot is the only path builder and it always appends
// "lite/sessions" below ~/.omp/agent.
package session

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"omp-lite/internal/agent"
)

const (
	// HeaderVersion is the only transcript layout this build writes or opens.
	HeaderVersion = 1

	transcriptFile  = "transcript.jsonl"
	artifactsSubdir = "artifacts"
	sessionDirPerm  = 0o700
	sessionFilePerm = 0o600
)

var (
	// ErrClosed is returned by appends, Rename and Compact after Close. Snapshot,
	// Context, Usage and ResumeState keep reading the transcript file.
	ErrClosed = errors.New("session: closed")
	// ErrCorrupt marks a transcript with a malformed, truncated, or inconsistent
	// line. The wrapped error always names the file and 1-based line number.
	ErrCorrupt = errors.New("session: corrupt transcript")
	// errTruncatedTail marks a final line with no newline, which a read racing
	// an append can observe.
	errTruncatedTail = errors.New("truncated record")
)

// Options configures Create. Empty Root means DefaultRoot(""); empty Cwd means
// the process working directory at creation time.
type Options struct {
	Root     string // default ~/.omp/agent/lite/sessions
	Cwd      string
	Provider string
	Model    string
}

// Session is one open transcript. All mutation goes through its mutex so a
// single writer appends complete lines; Snapshot reads the file independently
// and never takes the write lock.
type Session struct {
	mu     sync.Mutex
	dir    string
	path   string
	header agent.SessionHeader
	f      *os.File
	lock   *dirLock // holds the record counter shared by every handle on dir
	closed bool
}

// ResumeState describes the work a resumed session has already started.
//
// A caller that opens a session after a crash must not replay completed tool
// calls. Only PendingToolCalls are safe to execute; every other call in the
// transcript already has a tool result.
type ResumeState struct {
	// Interrupted is true when the final turn has no terminal event after its
	// last user message, or when any tool call is still awaiting a result.
	Interrupted bool
	// LastRecordID is the id of the last record in the transcript ("" when the
	// transcript holds only its header).
	LastRecordID string
	// PendingToolCalls are model-requested calls without a matching tool result,
	// in request order. They have not run, so resuming them is not a duplicate.
	PendingToolCalls []agent.ToolCall
}

// DefaultRoot returns the native session root for home. An empty home means the
// current user's home directory. The result is always .../.omp/agent/lite/sessions,
// never omp's .../.omp/agent/sessions tree.
func DefaultRoot(home string) string {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, ".omp", "agent", "lite", "sessions")
}

// cwdSlug maps an absolute working directory to a stable, filesystem-safe
// directory name. The readable prefix comes from the path; eight hex digits of
// its SHA-256 keep two different paths from colliding after sanitizing.
func cwdSlug(cwd string) string {
	clean := filepath.ToSlash(filepath.Clean(cwd))
	clean = strings.TrimPrefix(clean, "/")
	clean = strings.ReplaceAll(clean, ":", "")

	var b strings.Builder
	for _, r := range clean {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-.")
	if name == "" {
		name = "root"
	}
	if len(name) > 64 {
		name = strings.TrimRight(name[:64], "-.")
		if name == "" {
			name = "root"
		}
	}
	sum := sha256.Sum256([]byte(clean))
	return fmt.Sprintf("%s-%x", name, sum[:4])
}

func newSessionID(now time.Time) string {
	// Nanosecond precision keeps lexicographic order meaningful for List and
	// OpenLatest even on filesystems with coarse mtimes.
	return now.UTC().Format("20060102-150405.000000000") + "-" + randomHex(4)
}

func recordID(seq uint64) string {
	return fmt.Sprintf("r%d", seq)
}

// validateSessionID accepts only ids that are a single safe path element.
func validateSessionID(id string) error {
	if id == "" {
		return errors.New("session: empty id")
	}
	if len(id) > 128 {
		return fmt.Errorf("session: id longer than 128 bytes: %d", len(id))
	}
	if id == "." || id == ".." || strings.HasPrefix(id, ".") {
		return fmt.Errorf("session: invalid id %q", id)
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return fmt.Errorf("session: invalid id %q", id)
		}
	}
	return nil
}
