// Package store owns the two SQLite stores omp-lite shares with the Bun
// binary: agent.db (settings, credentials, recent-model usage) and history.db
// (prompt history with an FTS5 index).
//
// Open never creates an absent database: the Bun binary owns schema creation
// and migration. A store whose schema version is not the one this build
// supports is opened read-only and reported through Schemas, so the doctor can
// explain why writes are refused instead of failing them one by one.
package store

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

const (
	// supportedAgentVersion is SCHEMA_VERSION in
	// packages/coding-agent/src/session/agent-storage.ts.
	supportedAgentVersion = 6
	// maxCompatibleAgentVersion is the newest agent.db schema omp-lite still
	// writes: omp 19.4.9's v7 and v8 only add frecency columns to
	// command_usage and hint_usage, tables omp-lite never writes.
	maxCompatibleAgentVersion = 8
	// supportedAuthVersion is AUTH_SCHEMA_VERSION in
	// packages/ai/src/auth/sqlite-credential-store.ts.
	supportedAuthVersion = 9
	// supportedHistoryVersion is HISTORY_DATA_VERSION in
	// packages/coding-agent/src/session/history-storage.ts.
	supportedHistoryVersion = 1

	// busyTimeoutMillis bounds how long any statement waits for another
	// process's writer before returning SQLITE_BUSY.
	busyTimeoutMillis = 5000
	// maxConns bounds the page cache each store keeps. Writes serialize
	// inside SQLite regardless of the pool size.
	maxConns = 4
)

// Paths names the two store files. An empty field resolves to
// $HOME/.omp/agent/<name>.db, the location the Bun binary uses.
type Paths struct{ Agent, History string }

// Store is a set of opened handles. Reads may run concurrently; Close must
// not race with any other call.
type Store struct {
	agent   *sql.DB
	history *sql.DB

	agentWritable   bool
	historyWritable bool

	schemas []SchemaStatus

	// now is time.Now; tests replace it to make write timestamps deterministic.
	now func() time.Time

	closeOnce sync.Once
	closeErr  error
}

// Open opens the stores Paths names. A missing or unreadable agent.db or history.db yields
// read methods that return no rows and write methods that fail. A database whose schema version this
// build does not support is opened read-only.
func Open(paths Paths) (*Store, error) { return open(paths, false) }

// OpenReadOnly is Open for a report: every database is opened read-only, so
// neither is switched to WAL nor gets -wal and -shm files, and writes fail.
func OpenReadOnly(paths Paths) (*Store, error) { return open(paths, true) }

func open(paths Paths, readOnly bool) (*Store, error) {
	resolved, err := resolvePaths(paths)
	if err != nil {
		return nil, err
	}
	if !sqliteLinked {
		return nil, errors.New("store: SQLite support is not linked into this build")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	s := &Store{now: time.Now}

	agentDB, agentWritable, agentStatus, err := openGuarded(ctx, resolved.Agent, "agent", probeAgent, readOnly)
	if err != nil {
		agentStatus = unavailable("agent", err)
	}
	s.agent, s.agentWritable = agentDB, agentWritable
	s.schemas = append(s.schemas, agentStatus)

	historyDB, historyWritable, historyStatus, err := openGuarded(ctx, resolved.History, "history", probeHistory, readOnly)
	if err != nil {
		historyStatus = unavailable("history", err)
	}
	s.history, s.historyWritable = historyDB, historyWritable
	s.schemas = append(s.schemas, historyStatus)

	return s, nil
}

// unavailable reports a database that failed to open or probe: no handle,
// and the other database stays usable.
func unavailable(db string, err error) SchemaStatus {
	return SchemaStatus{DB: db, Failed: true, Note: err.Error() + "; this store is unavailable"}
}

// openGuarded opens path read-only first, asks probe whether this build knows
// its schema, and only reopens it writable (WAL, busy timeout) when it does
// and readOnly is false.
func openGuarded(
	ctx context.Context,
	path, db string,
	probe func(context.Context, *sql.DB) (SchemaStatus, error),
	readOnly bool,
) (*sql.DB, bool, SchemaStatus, error) {
	if !fileExists(path) {
		return nil, false, SchemaStatus{DB: db, Missing: true, Note: db + ".db not found at " + path + "; this store is unavailable"}, nil
	}
	ro, err := openReadOnly(ctx, path)
	if err != nil {
		return nil, false, SchemaStatus{}, fmt.Errorf("store: open %s.db: %w", db, err)
	}
	status, err := probe(ctx, ro)
	if err != nil {
		ro.Close()
		return nil, false, SchemaStatus{}, fmt.Errorf("store: check %s.db schema: %w", db, err)
	}
	if !status.OK {
		return ro, false, status, nil
	}
	if readOnly {
		if note := writableNote(ctx, ro); note != "" {
			status.Note += "; " + note
		}
		return ro, false, status, nil
	}
	rw, err := openWritable(ctx, path)
	if err != nil {
		// Reads only need the read-only handle, so keep it.
		status.Note += "; opened read-only: " + err.Error()
		return ro, false, status, nil
	}
	if err := ro.Close(); err != nil {
		rw.Close()
		return nil, false, SchemaStatus{}, fmt.Errorf("store: close %s.db probe handle: %w", db, err)
	}
	if note := writableNote(ctx, rw); note != "" {
		status.Note += "; " + note
	}
	return rw, true, status, nil
}

// Close closes every open handle. It is safe to call more than once.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		var errs []error
		for _, db := range []*sql.DB{s.agent, s.history} {
			if db == nil {
				continue
			}
			if err := db.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

// Agent returns the agent.db handle, or nil when the file is absent.
func (s *Store) Agent() *sql.DB { return s.agent }

// History returns the history.db handle, or nil when the file is absent.
func (s *Store) History() *sql.DB { return s.history }

// resolvePaths fills empty fields with the Bun binary's default locations.
func resolvePaths(p Paths) (Paths, error) {
	if p.Agent != "" && p.History != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, fmt.Errorf("store: resolve home directory: %w", err)
	}
	dir := filepath.Join(home, ".omp", "agent")
	if p.Agent == "" {
		p.Agent = filepath.Join(dir, "agent.db")
	}
	if p.History == "" {
		p.History = filepath.Join(dir, "history.db")
	}
	return p, nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// fileDSN builds a file: URI so SQLite (not the driver) reads mode=ro, and
// percent-escapes paths that hold spaces or '?'.
func fileDSN(path string, query url.Values) string {
	slashed := filepath.ToSlash(path)
	if runtime.GOOS == "windows" && !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	u := url.URL{Scheme: "file", Path: slashed}
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	return u.String()
}

func openReadOnly(ctx context.Context, path string) (*sql.DB, error) {
	query := url.Values{}
	query.Set("mode", "ro")
	query.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeoutMillis))
	query.Add("_pragma", "query_only(1)")
	db, err := sql.Open("sqlite", fileDSN(path, query))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	if err := ping(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// openWritable opens path in WAL mode with NORMAL synchronous, the settings
// the Bun binary uses for agent.db and history.db.
func openWritable(ctx context.Context, path string) (*sql.DB, error) {
	query := url.Values{}
	query.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeoutMillis))
	query.Add("_pragma", "journal_mode(WAL)")
	query.Add("_pragma", "synchronous(NORMAL)")
	db, err := sql.Open("sqlite", fileDSN(path, query))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(2)
	if err := ping(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func ping(ctx context.Context, db *sql.DB) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return db.PingContext(ctx)
}

// writableNote reports, doctor-facing, a writable store that did not end up in
// WAL mode or with the requested busy timeout. It never fails the open.
func writableNote(ctx context.Context, db *sql.DB) string {
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return "journal_mode unreadable: " + err.Error()
	}
	var timeout int
	if err := db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil {
		return "busy_timeout unreadable: " + err.Error()
	}
	if !strings.EqualFold(mode, "wal") || timeout < busyTimeoutMillis {
		return fmt.Sprintf("journal_mode=%s busy_timeout=%dms (WAL with %dms requested)", strings.ToLower(mode), timeout, busyTimeoutMillis)
	}
	return ""
}
