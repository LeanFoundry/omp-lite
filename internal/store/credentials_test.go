package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const credentialTestNow = int64(1_800_000_000_000) // unix ms

func credentialFixture(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	agentPath := filepath.Join(dir, "agent.db")
	createDB(t, agentPath, agentDDL)

	db, err := sql.Open("sqlite", agentPath)
	if err != nil {
		t.Fatalf("open agent.db: %v", err)
	}
	defer db.Close()
	seeds := []struct {
		provider, kind, data, salt, disabled string
	}{
		{"commandcode", "api_key", `{"key":"sk-live-SECRET","source":"login"}`, "", ""},
		{"disabled", "api_key", `{"key":"sk-disabled"}`, "", "oauth refresh failed"},
		{"anthropic", "oauth", fmt.Sprintf(`{"access":"sk-ant-oat-SECRET","refresh":"refresh-SECRET","expires":%d}`, credentialTestNow+3_600_000), "", ""},
		{"expired", "oauth", fmt.Sprintf(`{"access":"tok-expired-SECRET","refresh":"r","expires":%d}`, credentialTestNow-1_000), "", ""},
		{"sealed", "api_key", `{"key":"sk-sealed-SECRET"}`, "vault-salt", ""},
		{"broken", "api_key", `not-json`, "", ""},
		{"weird", "device_code", `{}`, "", ""},
	}
	for _, seed := range seeds {
		var salt, disabled any
		if seed.salt != "" {
			salt = seed.salt
		}
		if seed.disabled != "" {
			disabled = seed.disabled
		}
		if _, err := db.Exec(`
			INSERT INTO auth_credentials (provider, credential_type, data, salt, disabled_cause)
			VALUES (?, ?, ?, ?, ?)`, seed.provider, seed.kind, seed.data, salt, disabled); err != nil {
			t.Fatalf("seed credential %s: %v", seed.provider, err)
		}
	}

	s, err := Open(Paths{
		Agent:   agentPath,
		History: filepath.Join(dir, "missing-history.db"),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	s.now = func() time.Time { return time.UnixMilli(credentialTestNow) }
	return s
}

func authSnapshot(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		"SELECT id || '|' || provider || '|' || credential_type || '|' || data || '|' || COALESCE(disabled_cause,'') || '|' || COALESCE(salt,'') FROM auth_credentials ORDER BY id")
	if err != nil {
		t.Fatalf("snapshot auth_credentials: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan snapshot: %v", err)
		}
		out = append(out, line)
	}
	return out
}

func TestCredentialRowsAvailability(t *testing.T) {
	s := credentialFixture(t)
	before := authSnapshot(t, s.Agent())

	rows, err := s.CredentialRows(context.Background(), "")
	if err != nil {
		t.Fatalf("CredentialRows: %v", err)
	}
	if len(rows) != 6 {
		t.Fatalf("CredentialRows = %d rows, want 6 active rows (disabled skipped): %+v", len(rows), rows)
	}
	byProvider := map[string]CredentialRow{}
	for _, row := range rows {
		byProvider[row.Provider] = row
	}
	if _, ok := byProvider["disabled"]; ok {
		t.Fatal("a disabled_cause row was returned")
	}

	live := byProvider["commandcode"]
	if !live.Available || live.APIKey != "sk-live-SECRET" || live.Type != "api_key" {
		t.Fatalf("live api_key row = %+v", live)
	}

	oauth := byProvider["anthropic"]
	if !oauth.Available || oauth.AccessToken != "sk-ant-oat-SECRET" || oauth.ExpiresAt != credentialTestNow+3_600_000 {
		t.Fatalf("oauth row = %+v", oauth)
	}

	expired := byProvider["expired"]
	if expired.Available || !strings.Contains(expired.UnavailableReason, "expired") || expired.ExpiresAt != credentialTestNow-1_000 {
		t.Fatalf("expired oauth row = %+v", expired)
	}

	sealed := byProvider["sealed"]
	if sealed.Available || !strings.Contains(sealed.UnavailableReason, "sealed") || sealed.APIKey != "" || sealed.AccessToken != "" {
		t.Fatalf("sealed row = %+v", sealed)
	}

	if broken := byProvider["broken"]; broken.Available || !strings.Contains(broken.UnavailableReason, "unreadable") {
		t.Fatalf("broken row = %+v", broken)
	}
	if weird := byProvider["weird"]; weird.Available || !strings.Contains(weird.UnavailableReason, "unsupported credential type") {
		t.Fatalf("unsupported row = %+v", weird)
	}

	// Reads never write: the credential rows and the refresh leases stay as seeded.
	if after := authSnapshot(t, s.Agent()); strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Fatal("CredentialRows modified auth_credentials")
	}
	if got := queryInt(t, s.Agent(), "SELECT COUNT(*) FROM auth_credential_refresh_leases"); got != 0 {
		t.Fatalf("refresh leases = %d, want 0", got)
	}
}

func TestCredentialRowsFilterByProvider(t *testing.T) {
	s := credentialFixture(t)
	rows, err := s.CredentialRows(context.Background(), "commandcode")
	if err != nil {
		t.Fatalf("CredentialRows: %v", err)
	}
	if len(rows) != 1 || rows[0].Provider != "commandcode" {
		t.Fatalf("rows = %+v", rows)
	}
	rows, err = s.CredentialRows(context.Background(), "disabled")
	if err != nil {
		t.Fatalf("CredentialRows: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("disabled provider returned rows: %+v", rows)
	}
}

func TestCredentialRowsRedactSecrets(t *testing.T) {
	s := credentialFixture(t)
	rows, err := s.CredentialRows(context.Background(), "")
	if err != nil {
		t.Fatalf("CredentialRows: %v", err)
	}
	for _, row := range rows {
		rendered := fmt.Sprintf("%v %+v", row, row)
		for _, secret := range []string{"SECRET", "sk-live", "sk-ant-oat", "tok-expired"} {
			if strings.Contains(rendered, secret) {
				t.Fatalf("row rendering leaked %q: %s", secret, rendered)
			}
		}
		if strings.Contains(row.UnavailableReason, "SECRET") {
			t.Fatalf("reason leaked a secret: %q", row.UnavailableReason)
		}
	}
}

// dropSealedRows removes the vault-sealed fixture row, which makes the whole
// store refuse a login write.
func dropSealedRows(t *testing.T, s *Store) {
	t.Helper()
	if _, err := s.Agent().Exec("DELETE FROM auth_credentials WHERE salt IS NOT NULL"); err != nil {
		t.Fatalf("drop sealed rows: %v", err)
	}
}

func TestSaveLoginAPIKeyInsert(t *testing.T) {
	s := credentialFixture(t)
	dropSealedRows(t, s)
	const key = "k<1>&2"
	if err := s.SaveLoginAPIKey(context.Background(), "newprov", key); err != nil {
		t.Fatalf("SaveLoginAPIKey: %v", err)
	}
	var kind, data string
	var salt, identity, disabled sql.NullString
	var created, updated int64
	err := s.Agent().QueryRow(`SELECT credential_type, data, salt, identity_key, disabled_cause, created_at, updated_at
		FROM auth_credentials WHERE provider = 'newprov'`).Scan(&kind, &data, &salt, &identity, &disabled, &created, &updated)
	if err != nil {
		t.Fatalf("read inserted row: %v", err)
	}
	if kind != "api_key" || data != `{"key":"k<1>&2","source":"login"}` {
		t.Fatalf("row = %q %q", kind, data)
	}
	if salt.Valid || identity.Valid || disabled.Valid || created <= 0 || updated <= 0 {
		t.Fatalf("salt=%v identity=%v disabled=%v created=%d updated=%d", salt, identity, disabled, created, updated)
	}
	rows, err := s.CredentialRows(context.Background(), "newprov")
	if err != nil || len(rows) != 1 || !rows[0].Available || rows[0].APIKey != key {
		t.Fatalf("CredentialRows = %+v, %v", rows, err)
	}
}

func TestSaveLoginAPIKeySameKeyUpdatesInPlace(t *testing.T) {
	s := credentialFixture(t)
	dropSealedRows(t, s)
	db := s.Agent()
	for i := 0; i < 2; i++ {
		if _, err := db.Exec(`INSERT INTO auth_credentials (provider, credential_type, data) VALUES ('dup', 'api_key', '{"key":"same"}')`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO auth_credentials (provider, credential_type, data) VALUES ('dup', 'api_key', '{"key":"other"}')`); err != nil {
		t.Fatal(err)
	}
	first := queryInt(t, db, "SELECT MIN(id) FROM auth_credentials WHERE provider = 'dup'")

	if err := s.SaveLoginAPIKey(context.Background(), "dup", "same"); err != nil {
		t.Fatalf("SaveLoginAPIKey: %v", err)
	}
	got := queryStrings(t, db, "SELECT id || '|' || data || '|' || COALESCE(disabled_cause,'') FROM auth_credentials WHERE provider = 'dup' ORDER BY id")
	want := []string{fmt.Sprintf("%d|{\"key\":\"same\",\"source\":\"login\"}|", first)}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("rows = %q, want %q", got, want)
	}
}

func TestSaveLoginAPIKeyDifferentKeyReplacesOldKeys(t *testing.T) {
	s := credentialFixture(t)
	dropSealedRows(t, s)
	db := s.Agent()
	if _, err := db.Exec(`INSERT INTO auth_credentials (provider, credential_type, data) VALUES ('commandcode', 'oauth', '{"access":"a"}')`); err != nil {
		t.Fatal(err)
	}
	old := queryInt(t, db, "SELECT MIN(id) FROM auth_credentials WHERE provider = 'commandcode'")
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS auth_credential_blocks (credential_id INTEGER NOT NULL, provider_key TEXT NOT NULL, block_scope TEXT NOT NULL DEFAULT '', blocked_until_ms INTEGER NOT NULL, updated_at INTEGER NOT NULL, PRIMARY KEY (credential_id, provider_key, block_scope))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO auth_credential_blocks (credential_id, provider_key, blocked_until_ms, updated_at) VALUES (?, 'commandcode:api_key', 1, 1)`, old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO auth_credential_refresh_leases (credential_id, owner, expires_at_ms, updated_at) VALUES (?, 'x', 1, 1)`, old); err != nil {
		t.Fatal(err)
	}
	others := queryStrings(t, db, "SELECT id || '|' || data FROM auth_credentials WHERE provider != 'commandcode' ORDER BY id")

	if err := s.SaveLoginAPIKey(context.Background(), "commandcode", "sk-second"); err != nil {
		t.Fatalf("SaveLoginAPIKey: %v", err)
	}
	got := queryStrings(t, db, "SELECT credential_type || '|' || data FROM auth_credentials WHERE provider = 'commandcode' ORDER BY id")
	want := []string{`oauth|{"access":"a"}`, `api_key|{"key":"sk-second","source":"login"}`}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("commandcode rows = %q, want %q", got, want)
	}
	if after := queryStrings(t, db, "SELECT id || '|' || data FROM auth_credentials WHERE provider != 'commandcode' ORDER BY id"); strings.Join(after, "\n") != strings.Join(others, "\n") {
		t.Fatalf("other providers changed: %q -> %q", others, after)
	}
	for _, table := range []string{"auth_credential_blocks", "auth_credential_refresh_leases"} {
		if n := queryInt(t, db, "SELECT COUNT(*) FROM "+table+" WHERE credential_id = "+fmt.Sprint(old)); n != 0 {
			t.Fatalf("%s keeps %d rows of the deleted key", table, n)
		}
	}
}

func TestSaveLoginAPIKeyRefusesAuthSchema(t *testing.T) {
	s := credentialFixture(t)
	dropSealedRows(t, s)
	if _, err := s.Agent().Exec("UPDATE auth_schema_version SET version = 8 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	before := authSnapshot(t, s.Agent())
	err := s.SaveLoginAPIKey(context.Background(), "commandcode", "sk-new")
	if err == nil || !strings.Contains(err.Error(), "auth schema") {
		t.Fatalf("err = %v", err)
	}
	if after := authSnapshot(t, s.Agent()); strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Fatal("a refused write changed auth_credentials")
	}
}

func TestSaveLoginAPIKeyMissingAuthSchemaRow(t *testing.T) {
	s := credentialFixture(t)
	dropSealedRows(t, s)
	if _, err := s.Agent().Exec("DELETE FROM auth_schema_version"); err != nil {
		t.Fatal(err)
	}
	err := s.SaveLoginAPIKey(context.Background(), "commandcode", "sk-new")
	if err == nil || !strings.Contains(err.Error(), "missing") || strings.Contains(err.Error(), "v0") {
		t.Fatalf("err = %v, want a missing-schema message without a version", err)
	}
}

func TestSaveLoginAPIKeyRefusesSealedStore(t *testing.T) {
	s := credentialFixture(t) // holds the salted "sealed" row
	before := authSnapshot(t, s.Agent())
	err := s.SaveLoginAPIKey(context.Background(), "commandcode", "sk-new")
	if err == nil || !strings.Contains(err.Error(), "omp") {
		t.Fatalf("err = %v, want a message pointing to omp", err)
	}
	if after := authSnapshot(t, s.Agent()); strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Fatal("a refused write changed auth_credentials")
	}
}

func TestSaveLoginAPIKeyRefusesReadOnly(t *testing.T) {
	s := credentialFixture(t)
	dropSealedRows(t, s)
	before := authSnapshot(t, s.Agent())
	s.agentWritable = false
	if err := s.SaveLoginAPIKey(context.Background(), "commandcode", "sk-new"); err == nil {
		t.Fatal("read-only store accepted a write")
	}
	if after := authSnapshot(t, s.Agent()); strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Fatal("a refused write changed auth_credentials")
	}
	if err := (&Store{}).SaveLoginAPIKey(context.Background(), "commandcode", "sk-new"); err == nil {
		t.Fatal("store without agent.db accepted a write")
	}
}

func TestCredentialRowsReportSource(t *testing.T) {
	s := credentialFixture(t)
	if _, err := s.Agent().Exec(`INSERT INTO auth_credentials (provider, credential_type, data) VALUES ('plain', 'api_key', '{"key":"k"}')`); err != nil {
		t.Fatal(err)
	}
	for provider, want := range map[string]string{"commandcode": "login", "plain": ""} {
		rows, err := s.CredentialRows(context.Background(), provider)
		if err != nil || len(rows) != 1 || rows[0].Source != want {
			t.Fatalf("%s rows = %+v, %v; want source %q", provider, rows, err, want)
		}
	}
}

func TestAvailableProviders(t *testing.T) {
	s := credentialFixture(t)
	got, err := s.AvailableProviders(context.Background())
	if err != nil {
		t.Fatalf("AvailableProviders: %v", err)
	}
	want := map[string]bool{"commandcode": true, "anthropic": true}
	if len(got) != len(want) || !got["commandcode"] || !got["anthropic"] {
		t.Fatalf("AvailableProviders = %v, want %v (disabled, expired, sealed, unparsable and unknown rows excluded)", got, want)
	}
}

// omp's agent.db v7 and v8 only add frecency columns to command_usage and
// hint_usage, which omp-lite never writes, so /login still saves at v8; a
// later version stays read-only.
func TestSaveLoginAPIKeyAcceptsAgentSchemaV8(t *testing.T) {
	for _, tc := range []struct {
		version  int
		writable bool
	}{{7, true}, {8, true}, {9, false}} {
		dir := t.TempDir()
		agentPath := filepath.Join(dir, "agent.db")
		createDB(t, agentPath, strings.Replace(agentDDL, "INSERT INTO schema_version VALUES (6);", fmt.Sprintf("INSERT INTO schema_version VALUES (6); INSERT INTO schema_version VALUES (%d);", tc.version), 1))
		s, err := Open(Paths{Agent: agentPath, History: filepath.Join(dir, "missing-history.db")})
		if err != nil {
			t.Fatalf("v%d: Open: %v", tc.version, err)
		}
		err = s.SaveLoginAPIKey(context.Background(), "commandcode", "sk-new")
		s.Close()
		if (err == nil) != tc.writable {
			t.Fatalf("v%d: SaveLoginAPIKey err = %v, want writable %t", tc.version, err, tc.writable)
		}
	}
}

func TestPickCredentialOrder(t *testing.T) {
	api := func(id int64, key, source string) CredentialRow {
		return CredentialRow{ID: id, Type: "api_key", APIKey: key, Source: source, Available: true}
	}
	oauth := CredentialRow{ID: 9, Type: "oauth", AccessToken: "oauth-token", Available: true}
	expired := CredentialRow{ID: 1, Type: "oauth", AccessToken: "old", Available: false}
	keyless := func(key string) bool { return key == "marker" }
	rejected := func(key string) bool { return key == "login-1" }
	for _, tc := range []struct {
		name string
		rows []CredentialRow
		want string
	}{
		{"oauth beats api keys", []CredentialRow{api(1, "plain", ""), oauth}, "oauth-token"},
		{"login beats plain api key", []CredentialRow{api(1, "plain", ""), api(2, "login-2", "login")}, "login-2"},
		{"keyless marker is not a login key", []CredentialRow{api(1, "plain", ""), api(2, "marker", "login")}, "plain"},
		{"lowest id first, skipping a rejected key", []CredentialRow{api(1, "login-1", "login"), api(2, "login-2", "login")}, "login-2"},
		{"expired oauth does not count", []CredentialRow{expired, api(2, "plain", "")}, "plain"},
	} {
		if got, ok := PickCredential(tc.rows, keyless, rejected); !ok || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.name, got, ok, tc.want)
		}
	}
	if _, ok := PickCredential([]CredentialRow{expired}, nil, nil); ok {
		t.Error("an expired oauth row alone yields a key")
	}
}
