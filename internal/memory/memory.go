// Package memory is the native long-term memory store: a single SQLite
// database with an FTS5 index of short, durable facts. It replaces the
// host-only Mnemopi and Hindsight backends for builds that cannot run them.
//
// A fact is a short note, not a transcript: the store refuses credential
// material and oversized or overly line-dense text. Facts are scoped to the
// "global" store or to one project key; a project recall sees its own rows and
// the global rows, never another project's. Retaining normalized text twice
// updates the existing row instead of inserting a duplicate.
//
// Everything here is local. There is no embedding model and no network call.
// ValidateBackend still rejects host-only backends; the startup host reports
// that refusal and explicitly opens this store as the fallback.
package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Scope names a fact's visibility.
const (
	ScopeProject = "project"
	ScopeGlobal  = "global"
)

// DefaultRecallBudget is the default snippet byte budget for one recall, the
// same value memory.recallBudget defaults to in config.
const DefaultRecallBudget = 1200

// Limits on one stored fact. A fact is a note for later turns, not a log; the
// caps also keep raw tool output and transcripts out of the store.
const (
	MaxFactBytes = 8192
	MaxFactLines = 200
	maxTags      = 16
	maxTagLen    = 32
	maxSourceLen = 256
)

// Default recall sizes. A caller may raise the limit up to MaxRecallLimit.
const (
	DefaultRecallLimit = 10
	MaxRecallLimit     = 50
)

// Errors callers can test with errors.Is.
var (
	// ErrUnsupportedBackend reports a memory backend this build does not
	// implement (mnemopi, hindsight, or an unknown name). Callers that want a
	// fallback choose it explicitly after reporting this error.
	ErrUnsupportedBackend = errors.New("memory: unsupported backend")
	// ErrSchemaTooNew reports a database written by a newer build.
	ErrSchemaTooNew = errors.New("memory: database schema is newer than this build")
	// ErrUnsupportedSchema reports a database whose schema version this build
	// cannot migrate.
	ErrUnsupportedSchema = errors.New("memory: unsupported database schema")
	// ErrSecret reports text that looks like credential material.
	ErrSecret = errors.New("memory: refusing to store credential material")
	// ErrEmptyText reports a retain without a fact.
	ErrEmptyText = errors.New("memory: empty fact text")
	// ErrTooLarge reports text over MaxFactBytes or MaxFactLines.
	ErrTooLarge = errors.New("memory: fact is too large to store")
	// ErrInvalidScope reports a scope other than project or global.
	ErrInvalidScope = errors.New("memory: invalid scope")
	// ErrInvalidTags reports a query tag filter that normalization would
	// narrow: a tag containing a comma, or more than 16 distinct tags.
	ErrInvalidTags = errors.New("memory: invalid tag filter")
	// ErrProjectRequired reports a project-scoped retain without a project key.
	ErrProjectRequired = errors.New("memory: project scope requires a project key")
	// ErrNoSQLite reports a build built without the SQLite driver.
	ErrNoSQLite = errors.New("memory: SQLite support is not linked into this build")
)

// Fact is one stored memory row. Retain ignores ID, CreatedAt and UpdatedAt.
type Fact struct {
	ID        int64
	Scope     string
	Project   string
	Text      string
	Tags      []string
	Source    string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// RetainResult reports what a Retain did. Inserted is false when an identical
// normalized fact already existed and its timestamp was refreshed.
type RetainResult struct {
	ID        int64
	Inserted  bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Query selects facts for a recall. Empty Text yields no hits; use Recent for
// a time-ordered listing. Scope defaults to project; a project-scoped query
// with no project key sees global facts only, so it can never leak another
// project's rows. Limit defaults to DefaultRecallLimit. BudgetBytes, when
// positive, caps the total snippet bytes returned.
type Query struct {
	Text        string
	Scope       string
	Project     string
	Tags        []string
	Limit       int
	BudgetBytes int
}

// Hit is one recalled fact. Snippet is the budgeted text a caller should show;
// Text is the full stored fact.
type Hit struct {
	ID        int64
	Scope     string
	Project   string
	Text      string
	Snippet   string
	Tags      []string
	Source    string
	Rank      float64
	CreatedAt time.Time
	UpdatedAt time.Time
	Truncated bool
}

// ForgetFilter selects rows to delete. ID wins when positive. Otherwise Scope
// must be project (with Project) or global. An empty filter is an error so a
// typo cannot wipe the store.
type ForgetFilter struct {
	ID      int64
	Scope   string
	Project string
}

// Store is one open memory database. It is safe for concurrent use.
type Store struct {
	db   *sql.DB
	path string

	now func() time.Time

	closeOnce sync.Once
	closeErr  error
}

// Open opens the memory database at path, creating its parent directory with
// mode 0700 and the file with mode 0600. ":memory:" opens a private,
// connection-scoped database for tests. An empty path resolves to
// $HOME/.omp/agent/lite/memory.db.
func Open(path string) (*Store, error) {
	if !sqliteLinked {
		return nil, ErrNoSQLite
	}
	resolved, dsn, inMemory, err := resolvePath(path)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("memory: open %s: %w", resolved, err)
	}
	if inMemory {
		// A memory database exists per connection; the pool must never open a
		// second one.
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	} else {
		db.SetMaxOpenConns(4)
		db.SetMaxIdleConns(2)
	}
	s := &Store{db: db, path: resolved, now: time.Now}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("memory: open %s: %w", resolved, err)
	}
	if err := migrate(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("memory: open %s: %w", resolved, err)
	}
	return s, nil
}

// resolvePath turns path into an absolute file path (or ":memory:") plus the
// driver DSN, creating the file with owner-only permissions.
func resolvePath(path string) (resolved, dsn string, inMemory bool, err error) {
	path = strings.TrimSpace(path)
	if path == ":memory:" {
		return ":memory:", ":memory:", true, nil
	}
	if path == "" {
		home, homeErr := os.UserHomeDir()
		if homeErr != nil {
			return "", "", false, fmt.Errorf("memory: resolve default path: %w", homeErr)
		}
		path = filepath.Join(home, ".omp", "agent", "lite", "memory.db")
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, homeErr := os.UserHomeDir()
		if homeErr != nil {
			return "", "", false, fmt.Errorf("memory: resolve %q: %w", path, homeErr)
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~/"))
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", "", false, fmt.Errorf("memory: resolve path %q: %w", path, err)
	}
	dir := filepath.Dir(abs)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", false, fmt.Errorf("memory: create directory %s: %w", dir, err)
	}
	if err := ensureFile(abs); err != nil {
		return "", "", false, err
	}
	// file: URI so a path with '?', '#' or spaces is not read as DSN syntax.
	return abs, fileDSN(abs, runtime.GOOS == "windows"), false, nil
}

// fileDSN builds the file: URI for abs. A Windows drive path gets a leading
// slash, or "C:" would be read as the URI authority.
func fileDSN(abs string, windows bool) string {
	slashed := filepath.ToSlash(abs)
	if windows && !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	u := url.URL{Scheme: "file", Path: slashed}
	return u.String()
}

// ensureFile creates path with mode 0600, or tightens an existing file to
// 0600, before SQLite opens it and picks the process umask's mode.
func ensureFile(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	switch {
	case err == nil:
		return f.Close()
	case errors.Is(err, os.ErrExist):
		info, statErr := os.Stat(path)
		if statErr != nil {
			return fmt.Errorf("memory: stat %s: %w", path, statErr)
		}
		if info.IsDir() {
			return fmt.Errorf("memory: %s is a directory, not a database file", path)
		}
		if info.Mode().Perm() != 0o600 {
			if chmodErr := os.Chmod(path, 0o600); chmodErr != nil {
				return fmt.Errorf("memory: set mode 0600 on %s: %w", path, chmodErr)
			}
		}
		return nil
	default:
		return fmt.Errorf("memory: create %s: %w", path, err)
	}
}

// Close closes the database. It is safe to call more than once.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		if s.db != nil {
			s.closeErr = s.db.Close()
		}
	})
	return s.closeErr
}

// Path returns the resolved database path (":memory:" for a test store).
func (s *Store) Path() string { return s.path }

// IntegrityCheck runs SQLite's integrity_check plus the FTS5 index
// consistency check and returns an error with the first problem found.
func (s *Store) IntegrityCheck(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return fmt.Errorf("memory: integrity_check: %w", err)
	}
	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			return fmt.Errorf("memory: integrity_check: %w", err)
		}
		if !strings.EqualFold(strings.TrimSpace(line), "ok") {
			problems = append(problems, line)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("memory: integrity_check: %w", err)
	}
	rows.Close()
	if len(problems) > 0 {
		return fmt.Errorf("memory: integrity_check: %s", strings.Join(problems, "; "))
	}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO facts_fts(facts_fts) VALUES('integrity-check')"); err != nil {
		return fmt.Errorf("memory: facts_fts integrity-check: %w", err)
	}
	return nil
}

// ValidateBackend reports whether this build can serve backend. sqlite (and
// its alias local) are the native store; off means memory is disabled and is
// accepted so callers can skip opening a store. Mnemopi, Hindsight and unknown
// names return an error wrapping ErrUnsupportedBackend; the startup host may
// report it and explicitly fall back to SQLite.
func ValidateBackend(backend string) error {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "", "sqlite", "local", "off":
		return nil
	default:
		return fmt.Errorf("%w: %q; native memory supports sqlite and local, and off disables memory (mnemopi and hindsight are host-only)", ErrUnsupportedBackend, backend)
	}
}
