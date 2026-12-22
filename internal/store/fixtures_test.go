package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

// The DDL below is copied from the live stores (sqlite3 sqlite_master of
// /tmp/dbdump) and the Bun sources, so tests exercise the real shapes without
// opening any live file.

const agentDDL = `
CREATE TABLE schema_version (version INTEGER PRIMARY KEY);
INSERT INTO schema_version VALUES (6);
CREATE TABLE auth_schema_version (id INTEGER PRIMARY KEY CHECK (id = 1), version INTEGER NOT NULL);
INSERT INTO auth_schema_version VALUES (1, 9);
CREATE TABLE model_usage (
	model_key TEXT PRIMARY KEY,
	last_used_at INTEGER NOT NULL DEFAULT (CAST(strftime('%s','now') AS INTEGER))
);
CREATE TABLE model_perf (
	model_key TEXT PRIMARY KEY,
	samples REAL NOT NULL DEFAULT 0,
	output_tokens REAL NOT NULL DEFAULT 0,
	gen_ms REAL NOT NULL DEFAULT 0,
	ttft_samples REAL NOT NULL DEFAULT 0,
	ttft_ms REAL NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT (CAST(strftime('%s','now') AS INTEGER))
);
CREATE TABLE usage_history (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	recorded_at INTEGER NOT NULL,
	provider TEXT NOT NULL,
	account_key TEXT NOT NULL,
	email TEXT,
	account_id TEXT,
	limit_id TEXT NOT NULL,
	label TEXT NOT NULL,
	window_label TEXT,
	used_fraction REAL,
	status TEXT,
	resets_at INTEGER
);
CREATE TABLE auth_credential_refresh_leases (
	credential_id INTEGER PRIMARY KEY,
	owner TEXT NOT NULL,
	expires_at_ms INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE auth_credentials (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	provider TEXT NOT NULL,
	credential_type TEXT NOT NULL,
	data TEXT NOT NULL,
	disabled_cause TEXT DEFAULT NULL,
	identity_key TEXT DEFAULT NULL,
	created_at INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0,
	salt TEXT DEFAULT NULL
);
`

const historyDDL = `
CREATE TABLE history (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	prompt TEXT NOT NULL UNIQUE,
	created_at INTEGER NOT NULL DEFAULT (CAST(strftime('%s','now') AS INTEGER)),
	cwd TEXT,
	session_id TEXT,
	use_count INTEGER NOT NULL DEFAULT 1
);
CREATE VIRTUAL TABLE history_fts USING fts5(prompt, content='history', content_rowid='id');
CREATE TRIGGER history_ai AFTER INSERT ON history BEGIN
	INSERT INTO history_fts(rowid, prompt) VALUES (new.id, new.prompt);
END;
CREATE TRIGGER history_ad AFTER DELETE ON history BEGIN
	INSERT INTO history_fts(history_fts, rowid, prompt) VALUES ('delete', old.id, old.prompt);
END;
CREATE TABLE session_titles (
	session_id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	updated_at INTEGER NOT NULL DEFAULT (CAST(strftime('%s','now') AS INTEGER))
);
CREATE TABLE session_recaps (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id TEXT NOT NULL,
	cwd TEXT NOT NULL,
	recap TEXT NOT NULL,
	created_at INTEGER NOT NULL DEFAULT (CAST(strftime('%s','now') AS INTEGER))
);
CREATE TABLE composer_prediction_offers (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	session_path TEXT NOT NULL,
	session_id TEXT NOT NULL,
	turn_id TEXT NOT NULL,
	text TEXT NOT NULL,
	UNIQUE (session_id, turn_id, text)
);
CREATE TABLE composer_prediction_accepts (
	offer_id INTEGER PRIMARY KEY REFERENCES composer_prediction_offers(id) ON DELETE CASCADE
);
CREATE INDEX idx_history_created_at ON history(created_at DESC);
PRAGMA user_version = 1;
`

// createDB runs stmts against a fresh database at path.
func createDB(t *testing.T, path string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	db.SetMaxOpenConns(1)
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			t.Fatalf("exec in %s: %v\n%s", path, err, stmt)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close %s: %v", path, err)
	}
}

// fixturePaths creates the two store files under dir.
func fixturePaths(t *testing.T, dir string) Paths {
	t.Helper()
	paths := Paths{
		Agent:   filepath.Join(dir, "agent.db"),
		History: filepath.Join(dir, "history.db"),
	}
	createDB(t, paths.Agent, agentDDL)
	createDB(t, paths.History, historyDDL)
	return paths
}

func openFixture(t *testing.T) *Store {
	t.Helper()
	s, err := Open(fixturePaths(t, t.TempDir()))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func queryStrings(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), query, args...)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatalf("scan: %v", err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return values
}

func queryInt(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var value int
	if err := db.QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		t.Fatalf("query int: %v", err)
	}
	return value
}

// copyDump copies one read-only dump database into dir, skipping the test when
// the dump is not present on this machine.
func copyDump(t *testing.T, dir, name string) string {
	t.Helper()
	src := filepath.Join("/tmp/dbdump", name+".db")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Skipf("%s unavailable: %v", src, err)
	}
	dst := filepath.Join(dir, name+".db")
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatalf("copy %s: %v", src, err)
	}
	return dst
}
