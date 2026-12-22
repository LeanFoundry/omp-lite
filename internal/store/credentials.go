package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// CredentialRow is one stored credential from agent.db's auth_credentials
// table. Secrets are only in APIKey and AccessToken; String and every error
// this package builds redact them.
//
// Precedence (environment, then models.yml apiKey, then these rows) is
// enforced by internal/config; this layer only reports what is stored.
type CredentialRow struct {
	ID       int64
	Provider string
	Type     string // api_key | oauth

	// APIKey is set for an available api_key row.
	APIKey string
	// AccessToken is set for an available oauth row.
	AccessToken string
	// ExpiresAt is the oauth access-token expiry in unix milliseconds.
	ExpiresAt int64

	// Source is an api_key row's "source" ("login" for a key typed into /login).
	Source string

	// Available reports whether this row can authenticate a request now.
	Available bool
	// UnavailableReason is doctor-facing and never holds secret material.
	UnavailableReason string
}

// String redacts every secret so a CredentialRow can be logged with %v or %+v.
func (r CredentialRow) String() string {
	return fmt.Sprintf("CredentialRow{id:%d provider:%q type:%q available:%t expired:%t reason:%q}",
		r.ID, r.Provider, r.Type, r.Available, !r.Available && r.ExpiresAt > 0, r.UnavailableReason)
}

// CredentialRows returns the active credentials for provider, or for every
// provider when provider is empty. Rows with a disabled_cause are skipped.
// Unexpired oauth rows and parsable api_key rows come back available; expired
// oauth rows and rows sealed under a vault key this build cannot open come
// back with Available false and a reason. Nothing is written: neither the
// credential tables nor the refresh leases are touched.
func (s *Store) CredentialRows(ctx context.Context, provider string) ([]CredentialRow, error) {
	if s.agent == nil {
		return nil, nil
	}
	present, err := tableExists(ctx, s.agent, "auth_credentials")
	if err != nil {
		return nil, fmt.Errorf("store: inspect auth_credentials: %w", err)
	}
	if !present {
		return nil, nil
	}

	query := `
		SELECT id, provider, credential_type, data, salt
		FROM auth_credentials
		WHERE disabled_cause IS NULL`
	args := []any{}
	if provider != "" {
		query += " AND provider = ?"
		args = append(args, provider)
	}
	query += " ORDER BY id ASC"

	rows, err := s.agent.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: read auth_credentials: %w", err)
	}
	defer rows.Close()

	now := s.now().UnixMilli()
	var out []CredentialRow
	for rows.Next() {
		var (
			id   int64
			prov string
			kind string
			data string
			salt sql.NullString
		)
		if err := rows.Scan(&id, &prov, &kind, &data, &salt); err != nil {
			return nil, fmt.Errorf("store: scan auth_credentials row: %w", err)
		}
		out = append(out, decodeCredentialRow(id, prov, kind, data, salt, now))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read auth_credentials: %w", err)
	}
	return out, nil
}

// AvailableProviders returns the providers that have an active credential able
// to authenticate a request now. It reads, never writes, and returns no
// secret.
func (s *Store) AvailableProviders(ctx context.Context) (map[string]bool, error) {
	rows, err := s.CredentialRows(ctx, "")
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, row := range rows {
		if row.Available && (row.APIKey != "" || row.AccessToken != "") {
			out[row.Provider] = true
		}
	}
	return out, nil
}

// decodeCredentialRow turns one stored row into a CredentialRow. Errors stay
// local: an unreadable credential is reported as unavailable, never fatal, and
// the reason never includes the stored bytes.
func decodeCredentialRow(id int64, provider, kind, data string, salt sql.NullString, nowMillis int64) CredentialRow {
	row := CredentialRow{ID: id, Provider: provider, Type: kind}

	if salt.Valid {
		row.UnavailableReason = "credential is sealed with a vault key this build cannot open"
		return row
	}

	switch kind {
	case "api_key":
		var payload struct {
			Key    string `json:"key"`
			Source string `json:"source"`
		}
		if err := json.Unmarshal([]byte(data), &payload); err != nil || payload.Key == "" {
			row.UnavailableReason = "api key credential is unreadable"
			return row
		}
		row.Available = true
		row.APIKey = payload.Key
		row.Source = payload.Source
	case "oauth":
		var payload struct {
			Access  string `json:"access"`
			Refresh string `json:"refresh"`
			Expires int64  `json:"expires"`
		}
		if err := json.Unmarshal([]byte(data), &payload); err != nil || payload.Access == "" {
			row.UnavailableReason = "oauth credential is unreadable"
			return row
		}
		row.ExpiresAt = payload.Expires
		if payload.Expires <= nowMillis {
			row.UnavailableReason = "oauth access token expired; run omp auth login to refresh it"
			return row
		}
		row.Available = true
		row.AccessToken = payload.Access
	default:
		row.UnavailableReason = fmt.Sprintf("unsupported credential type %q", kind)
	}
	return row
}

// SaveLoginAPIKey stores an API key the user typed into /login: a row holding
// the same key is updated in place, or a new row is added, and every other
// api_key row of the provider is deleted with its blocks and refresh leases.
// OAuth rows stay. Unlike omp's upsertAuthCredential, which keeps older keys
// beside the new one, a new key replaces the old: an old revoked key would
// otherwise stay first in line.
//
// It writes nothing, and says why, when agent.db is absent or read-only, when
// the auth schema is not the one this build supports, or when any row is
// sealed under a vault key this build cannot open.
func (s *Store) SaveLoginAPIKey(ctx context.Context, provider, key string) error {
	if s.agent == nil {
		return errors.New("store: agent.db is not available")
	}
	if !s.agentWritable {
		return fmt.Errorf("store: agent.db schema v%d is not writable by this build", s.agentStatusVersion())
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(struct {
		Key    string `json:"key"`
		Source string `json:"source"`
	}{key, "login"}); err != nil {
		return fmt.Errorf("store: encode credential: %w", err)
	}
	data := string(bytes.TrimRight(buf.Bytes(), "\n"))

	tx, err := s.agent.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin credential write: %w", err)
	}
	defer tx.Rollback()

	var authVersion sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT version FROM auth_schema_version WHERE id = 1").Scan(&authVersion); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: read auth schema version: %w", err)
	}
	if !authVersion.Valid {
		return errors.New("store: auth schema version is missing; log in with omp instead")
	}
	if authVersion.Int64 != supportedAuthVersion {
		return fmt.Errorf("store: auth schema v%d is not the v%d this build writes; log in with omp instead", authVersion.Int64, supportedAuthVersion)
	}
	var sealed int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM auth_credentials WHERE salt IS NOT NULL").Scan(&sealed); err != nil {
		return fmt.Errorf("store: read auth_credentials: %w", err)
	}
	if sealed > 0 {
		return errors.New("store: credentials are sealed with an OS vault key that omp-lite cannot write; log in with omp instead")
	}

	rows, err := tx.QueryContext(ctx,
		"SELECT id, credential_type, data FROM auth_credentials WHERE provider = ? AND disabled_cause IS NULL ORDER BY id ASC", provider)
	if err != nil {
		return fmt.Errorf("store: read auth_credentials: %w", err)
	}
	var same []int64
	for rows.Next() {
		var (
			id         int64
			kind, body string
		)
		if err := rows.Scan(&id, &kind, &body); err != nil {
			rows.Close()
			return fmt.Errorf("store: scan auth_credentials row: %w", err)
		}
		if kind != "api_key" {
			continue
		}
		var payload struct {
			Key string `json:"key"`
		}
		if json.Unmarshal([]byte(body), &payload) == nil && payload.Key == key {
			same = append(same, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("store: read auth_credentials: %w", err)
	}
	rows.Close()

	const now = "CAST(strftime('%s','now') AS INTEGER)"
	var kept int64
	if len(same) == 0 {
		var res sql.Result
		res, err = tx.ExecContext(ctx,
			"INSERT INTO auth_credentials (provider, credential_type, data, salt, identity_key, created_at, updated_at) VALUES (?, 'api_key', ?, NULL, NULL, "+now+", "+now+")",
			provider, data)
		if err == nil {
			kept, err = res.LastInsertId()
		}
	} else {
		kept = same[0]
		_, err = tx.ExecContext(ctx,
			"UPDATE auth_credentials SET credential_type = 'api_key', data = ?, salt = NULL, identity_key = NULL, updated_at = "+now+" WHERE id = ?",
			data, kept)
	}
	if err != nil {
		return fmt.Errorf("store: write auth_credentials: %w", err)
	}
	const others = "SELECT id FROM auth_credentials WHERE provider = ? AND credential_type = 'api_key' AND id != ?"
	for _, table := range []string{"auth_credential_blocks", "auth_credential_refresh_leases"} {
		var present int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", table).Scan(&present); err != nil {
			return fmt.Errorf("store: inspect %s: %w", table, err)
		}
		if present == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE credential_id IN ("+others+")", provider, kept); err != nil {
			return fmt.Errorf("store: delete replaced credentials: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM auth_credentials WHERE id IN ("+others+")", provider, kept); err != nil {
		return fmt.Errorf("store: delete replaced credentials: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit credential write: %w", err)
	}
	return nil
}

// PickCredential picks among a provider's rows in omp's order
// (packages/ai/src/auth/cascade.ts peek): an unexpired OAuth row, then an
// api_key saved by /login, then any api_key row, each the lowest id first
// (rows come in id order). A login key for which keyless reports true (the
// provider's keyless-fallback marker) does not count as a login key. Within a
// tier a key for which rejected reports true is skipped while another remains.
// Either func may be nil.
func PickCredential(rows []CredentialRow, keyless, rejected func(key string) bool) (string, bool) {
	var oauth, login, anyKey []string
	for _, row := range rows {
		if !row.Available {
			continue
		}
		switch {
		case row.APIKey != "":
			if row.Source == "login" && (keyless == nil || !keyless(row.APIKey)) {
				login = append(login, row.APIKey)
			}
			anyKey = append(anyKey, row.APIKey)
		case row.AccessToken != "":
			oauth = append(oauth, row.AccessToken)
		}
	}
	for _, tier := range [][]string{oauth, login, anyKey} {
		if len(tier) == 0 {
			continue
		}
		for _, key := range tier {
			if rejected == nil || !rejected(key) {
				return key, true
			}
		}
		return tier[0], true
	}
	return "", false
}
