package memory

import (
	"context"
	"database/sql"
	"fmt"
)

// schemaVersion is the facts schema this build writes and reads. A database
// with a higher version is refused rather than opened read-only: memory is
// advisory data, and silently ignoring newer rows is worse than a clear error.
const schemaVersion = 1

// factsDDL is applied in one transaction on a fresh database. The FTS5 table
// is external-content, so the triggers keep it in step with every insert,
// update and delete; the dedupe UPDATE therefore reindexes too.
var factsDDL = []string{
	`CREATE TABLE facts (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		scope TEXT NOT NULL CHECK (scope IN ('project', 'global')),
		project_key TEXT NOT NULL DEFAULT '',
		text TEXT NOT NULL,
		hash TEXT NOT NULL,
		tags TEXT NOT NULL DEFAULT '',
		source TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		UNIQUE (scope, project_key, hash)
	)`,
	`CREATE INDEX facts_updated ON facts (updated_at DESC)`,
	`CREATE VIRTUAL TABLE facts_fts USING fts5(
		text,
		tags,
		content='facts',
		content_rowid='id',
		tokenize='unicode61'
	)`,
	`CREATE TRIGGER facts_ai AFTER INSERT ON facts BEGIN
		INSERT INTO facts_fts (rowid, text, tags) VALUES (new.id, new.text, new.tags);
	END`,
	`CREATE TRIGGER facts_ad AFTER DELETE ON facts BEGIN
		INSERT INTO facts_fts (facts_fts, rowid, text, tags) VALUES ('delete', old.id, old.text, old.tags);
	END`,
	`CREATE TRIGGER facts_au AFTER UPDATE ON facts BEGIN
		INSERT INTO facts_fts (facts_fts, rowid, text, tags) VALUES ('delete', old.id, old.text, old.tags);
		INSERT INTO facts_fts (rowid, text, tags) VALUES (new.id, new.text, new.tags);
	END`,
}

// migrate creates the schema when the database is new and refuses versions it
// does not know. The version is stored in PRAGMA user_version. The check and
// the DDL share one immediate transaction, so two processes opening a fresh
// file cannot both create the tables.
func migrate(ctx context.Context, db *sql.DB) error {
	version, err := userVersion(ctx, db)
	if err != nil {
		return err
	}
	if version > schemaVersion {
		return fmt.Errorf("%w: v%d, this build supports v%d", ErrSchemaTooNew, version, schemaVersion)
	}
	if version == schemaVersion {
		return nil
	}
	if version != 0 {
		return fmt.Errorf("%w: v%d, this build supports v%d", ErrUnsupportedSchema, version, schemaVersion)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Re-read under the write lock: another process may have migrated first.
	current, err := userVersion(ctx, tx)
	if err != nil {
		return err
	}
	switch {
	case current > schemaVersion:
		return fmt.Errorf("%w: v%d, this build supports v%d", ErrSchemaTooNew, current, schemaVersion)
	case current == schemaVersion:
		return tx.Commit()
	case current != 0:
		return fmt.Errorf("%w: v%d, this build supports v%d", ErrUnsupportedSchema, current, schemaVersion)
	}
	for _, statement := range factsDDL {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("create memory schema: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return fmt.Errorf("set memory schema version: %w", err)
	}
	return tx.Commit()
}

// versionQuerier is satisfied by both *sql.DB and *sql.Tx.
type versionQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func userVersion(ctx context.Context, q versionQuerier) (int, error) {
	var version int
	if err := q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, fmt.Errorf("read memory schema version: %w", err)
	}
	return version, nil
}

// SchemaVersion reports the schema version of the open database.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	return userVersion(ctx, s.db)
}
