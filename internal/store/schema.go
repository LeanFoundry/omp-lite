package store

import (
	"context"
	"database/sql"
	"fmt"
)

// SchemaStatus is one store's doctor-facing schema state. It never contains a
// secret: only database names, versions and a human note.
type SchemaStatus struct {
	DB      string // agent | history
	Version int
	OK      bool
	Missing bool // the database file does not exist
	Failed  bool // the database file exists but could not be opened or probed
	Note    string
}

// Schemas returns the schema status gathered by Open, in agent, history
// order.
func (s *Store) Schemas() []SchemaStatus {
	return append([]SchemaStatus(nil), s.schemas...)
}

// tableExists reports whether db holds a table (or view) called name.
func tableExists(ctx context.Context, db *sql.DB, name string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type IN ('table','view') AND name = ?", name).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func probeAgent(ctx context.Context, db *sql.DB) (SchemaStatus, error) {
	status := SchemaStatus{DB: "agent"}
	version, err := maxSchemaVersion(ctx, db, "schema_version")
	if err != nil {
		return status, err
	}
	status.Version = version

	authVersion := 0
	authPresent, err := tableExists(ctx, db, "auth_schema_version")
	if err != nil {
		return status, err
	}
	if authPresent {
		if authVersion, err = maxSchemaVersion(ctx, db, "auth_schema_version"); err != nil {
			return status, err
		}
	}

	switch {
	case version == 0:
		status.Note = "agent.db has no schema_version row; opened read-only because this build cannot migrate it"
	case version < supportedAgentVersion || version > maxCompatibleAgentVersion:
		status.Note = fmt.Sprintf("agent.db schema v%d, expected v%d-v%d; opened read-only", version, supportedAgentVersion, maxCompatibleAgentVersion)
	default:
		status.OK = true
		status.Note = fmt.Sprintf("agent.db schema v%d", version)
		if !authPresent {
			status.Note += "; no auth schema, credentials unavailable"
		} else if authVersion != supportedAuthVersion {
			status.Note += fmt.Sprintf("; auth schema v%d (expected v%d), credential reads may be limited", authVersion, supportedAuthVersion)
		}
	}
	return status, nil
}

func maxSchemaVersion(ctx context.Context, db *sql.DB, table string) (int, error) {
	present, err := tableExists(ctx, db, table)
	if err != nil {
		return 0, err
	}
	if !present {
		return 0, nil
	}
	var newest sql.NullInt64
	// table is a caller constant, never user input.
	if err := db.QueryRowContext(ctx, "SELECT MAX(version) FROM "+table).Scan(&newest); err != nil {
		return 0, err
	}
	if !newest.Valid {
		return 0, nil
	}
	return int(newest.Int64), nil
}

func probeHistory(ctx context.Context, db *sql.DB) (SchemaStatus, error) {
	status := SchemaStatus{DB: "history"}
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return status, err
	}
	status.Version = version
	present, err := tableExists(ctx, db, "history")
	if err != nil {
		return status, err
	}
	switch {
	case !present:
		status.Note = "history.db has no history table; opened read-only because this build cannot migrate it"
	case version == supportedHistoryVersion:
		status.OK = true
		status.Note = fmt.Sprintf("history schema v%d", version)
	default:
		status.Note = fmt.Sprintf("history schema v%d, expected v%d; opened read-only", version, supportedHistoryVersion)
	}
	return status, nil
}
