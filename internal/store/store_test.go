package store

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenAgentAndHistoryUseWALWithBusyTimeout(t *testing.T) {
	s := openFixture(t)

	var mode string
	if err := s.Agent().QueryRowContext(context.Background(), "PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatalf("agent journal_mode: %v", err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("agent journal_mode = %q, want wal", mode)
	}
	if got := queryInt(t, s.Agent(), "PRAGMA busy_timeout"); got != busyTimeoutMillis {
		t.Fatalf("agent busy_timeout = %d, want %d", got, busyTimeoutMillis)
	}

	var historyMode string
	if err := s.History().QueryRowContext(context.Background(), "PRAGMA journal_mode").Scan(&historyMode); err != nil {
		t.Fatalf("history journal_mode: %v", err)
	}
	if !strings.EqualFold(historyMode, "wal") {
		t.Fatalf("history journal_mode = %q, want wal", historyMode)
	}
	if got := queryInt(t, s.History(), "PRAGMA busy_timeout"); got != busyTimeoutMillis {
		t.Fatalf("history busy_timeout = %d, want %d", got, busyTimeoutMillis)
	}

	statuses := s.Schemas()
	if len(statuses) != 2 {
		t.Fatalf("Schemas() = %d entries, want 2", len(statuses))
	}
	for _, status := range statuses {
		if !status.OK {
			t.Fatalf("%s schema not OK: %+v", status.DB, status)
		}
	}
}

func TestOpenReadOnlyLeavesTheFilesAsTheyAre(t *testing.T) {
	dir := t.TempDir()
	paths := Paths{Agent: filepath.Join(dir, "agent.db"), History: filepath.Join(dir, "history.db")}
	createDB(t, paths.Agent, agentDDL, "PRAGMA journal_mode=DELETE")
	createDB(t, paths.History, historyDDL, "PRAGMA journal_mode=DELETE")
	s, err := OpenReadOnly(paths)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	for _, status := range s.Schemas() {
		if !status.OK {
			t.Fatalf("%s schema not OK: %+v", status.DB, status)
		}
	}
	if _, err := s.Agent().ExecContext(context.Background(), "CREATE TABLE write_probe (x INTEGER)"); err == nil {
		t.Fatal("read-only agent.db accepted a write")
	}
	if err := s.AppendHistory(context.Background(), "hello", "/tmp", "s1"); err == nil || !strings.Contains(err.Error(), "not writable") {
		t.Fatalf("AppendHistory on a read-only store = %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, path := range []string{paths.Agent, paths.History} {
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, err := os.Stat(path + suffix); !os.IsNotExist(err) {
				t.Fatalf("%s%s exists after a read-only open (err %v)", filepath.Base(path), suffix, err)
			}
		}
		db, err := sql.Open("sqlite", fileDSN(path, url.Values{"mode": {"ro"}}))
		if err != nil {
			t.Fatal(err)
		}
		var mode string
		err = db.QueryRow("PRAGMA journal_mode").Scan(&mode)
		db.Close()
		if err != nil || mode != "delete" {
			t.Fatalf("%s journal_mode = %q (err %v), want delete as created", filepath.Base(path), mode, err)
		}
	}
}

func TestUnknownSchemaVersionsOpenReadOnly(t *testing.T) {
	dir := t.TempDir()
	paths := Paths{
		Agent:   filepath.Join(dir, "agent.db"),
		History: filepath.Join(dir, "history.db"),
	}
	createDB(t, paths.Agent, agentDDL, "DELETE FROM schema_version", "INSERT INTO schema_version VALUES (99)")
	createDB(t, paths.History, historyDDL, "PRAGMA user_version = 99")

	s, err := Open(paths)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	byDB := map[string]SchemaStatus{}
	for _, status := range s.Schemas() {
		byDB[status.DB] = status
	}
	if byDB["agent"].OK || byDB["agent"].Version != 99 || byDB["agent"].Note == "" {
		t.Fatalf("agent status = %+v", byDB["agent"])
	}
	if byDB["history"].OK || byDB["history"].Version != 99 || byDB["history"].Note == "" {
		t.Fatalf("history status = %+v", byDB["history"])
	}

	if _, err := s.Agent().ExecContext(context.Background(), "CREATE TABLE write_probe (x INTEGER)"); err == nil {
		t.Fatal("unknown agent schema accepted a write")
	}
	if _, err := s.History().ExecContext(context.Background(), "CREATE TABLE write_probe (x INTEGER)"); err == nil {
		t.Fatal("unknown history schema accepted a write")
	}
	if err := s.MarkModelUsed(context.Background(), "acme/openai/gpt-6.1-terra"); err == nil || !strings.Contains(err.Error(), "not writable") {
		t.Fatalf("MarkModelUsed on unknown schema = %v", err)
	}
	if err := s.AppendHistory(context.Background(), "hello", "/tmp", "s1"); err == nil || !strings.Contains(err.Error(), "not writable") {
		t.Fatalf("AppendHistory on unknown schema = %v", err)
	}
}

func TestOpenMissingStoresCreatesNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	s, err := Open(Paths{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	if s.Agent() != nil || s.History() != nil {
		t.Fatalf("missing stores returned handles: agent=%v history=%v", s.Agent(), s.History())
	}
	for _, status := range s.Schemas() {
		if status.OK {
			t.Fatalf("%s reported OK without a file: %+v", status.DB, status)
		}
		if status.Note == "" {
			t.Fatalf("%s has no doctor note", status.DB)
		}
	}
	credentials, err := s.CredentialRows(context.Background(), "acme")
	if err != nil || len(credentials) != 0 {
		t.Fatalf("CredentialRows = %d rows, %v", len(credentials), err)
	}
	if err := s.MarkModelUsed(context.Background(), "acme/openai/gpt-6.1-terra"); err == nil {
		t.Fatal("MarkModelUsed succeeded without agent.db")
	}
	if err := s.AppendHistory(context.Background(), "hello", "/tmp", "s1"); err == nil {
		t.Fatal("AppendHistory succeeded without history.db")
	}
	for _, name := range []string{"models.db", "agent.db", "history.db"} {
		path := filepath.Join(home, ".omp", "agent", name)
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("Open created %s (err=%v)", path, err)
		}
	}
}

// A store file SQLite cannot read is reported like a missing one; the other
// store, with its credentials, stays open.
func TestUnreadableStoreFileLeavesTheOtherStoreOpen(t *testing.T) {
	for _, broken := range []string{"agent", "history"} {
		t.Run(broken, func(t *testing.T) {
			paths := fixturePaths(t, t.TempDir())
			path := paths.History
			if broken == "agent" {
				path = paths.Agent
			}
			if err := os.WriteFile(path, []byte("this is not a database file, just text padding it out"), 0o600); err != nil {
				t.Fatal(err)
			}
			s, err := Open(paths)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer s.Close()
			if (s.Agent() == nil) != (broken == "agent") || (s.History() == nil) != (broken == "history") {
				t.Fatalf("handles: agent=%v history=%v with %s broken", s.Agent(), s.History(), broken)
			}
			schemas := s.Schemas()
			if len(schemas) != 2 {
				t.Fatalf("Schemas = %+v, want one status per store", schemas)
			}
			for _, status := range schemas {
				if status.DB == broken && (!status.Failed || status.OK || status.Note == "") ||
					status.DB != broken && (status.Missing || !status.OK) {
					t.Fatalf("status %+v with %s broken", status, broken)
				}
			}
		})
	}
}

func TestSchemasReturnsCopy(t *testing.T) {
	s := openFixture(t)
	first := s.Schemas()
	first[0].OK = false
	first[0].Note = "mutated"
	second := s.Schemas()
	if !second[0].OK || second[0].Note == "mutated" {
		t.Fatalf("Schemas() exposed internal state: %+v", second[0])
	}
}

func TestFailedWritableReopenKeepsReadOnlyHandle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.db")
	createDB(t, path, agentDDL)
	// Cancelling after the probe makes only the writable open fail.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	probe := func(context.Context, *sql.DB) (SchemaStatus, error) {
		cancel()
		return SchemaStatus{DB: "agent", OK: true}, nil
	}
	db, writable, status, err := openGuarded(ctx, path, "agent", probe, false)
	if err != nil {
		t.Fatalf("openGuarded: %v", err)
	}
	defer db.Close()
	if writable {
		t.Fatal("store reported writable although the writable open failed")
	}
	if !strings.Contains(status.Note, "opened read-only") {
		t.Fatalf("note = %q", status.Note)
	}
	if n := queryInt(t, db, "SELECT COUNT(*) FROM schema_version"); n < 0 {
		t.Fatalf("count = %d", n)
	}
}

func TestOpenGuardedPingHonoursContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.db")
	createDB(t, path, agentDDL)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	probe := func(context.Context, *sql.DB) (SchemaStatus, error) { return SchemaStatus{OK: true}, nil }
	db, _, _, err := openGuarded(ctx, path, "agent", probe, false)
	if err == nil {
		db.Close()
		t.Fatal("openGuarded succeeded with a cancelled context")
	}
}

// TestRealStoreCopies exercises the real schemas through private copies: never
// the live ~/.omp files.
func TestRealStoreCopies(t *testing.T) {
	dir := t.TempDir()
	paths := Paths{
		Agent:   copyDump(t, dir, "agent"),
		History: copyDump(t, dir, "history"),
	}
	s, err := Open(paths)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	for _, status := range s.Schemas() {
		if !status.OK {
			t.Fatalf("%s copy not OK: %+v", status.DB, status)
		}
	}

	ctx := context.Background()
	credentials, err := s.CredentialRows(ctx, "commandcode")
	if err != nil {
		t.Fatalf("CredentialRows: %v", err)
	}
	if len(credentials) == 0 {
		t.Fatal("commandcode credentials missing from the agent.db copy")
	}
	for _, row := range credentials {
		if row.Available && row.APIKey == "" {
			t.Fatalf("available credential has no key: %+v", row)
		}
	}

	prompt := "omplite store probe " + filepath.Base(dir)
	if err := s.AppendHistory(ctx, prompt, "/tmp", "omplite-store-test"); err != nil {
		t.Fatalf("AppendHistory: %v", err)
	}
	// A second copy of the same prompt must upsert, not duplicate.
	if err := s.AppendHistory(ctx, prompt, "/tmp", "omplite-store-test"); err != nil {
		t.Fatalf("AppendHistory repeat: %v", err)
	}
	if got := queryInt(t, s.History(), "SELECT COUNT(*) FROM history WHERE prompt = ?", prompt); got != 1 {
		t.Fatalf("history rows for probe = %d, want 1", got)
	}
	hits, err := s.SearchHistory(ctx, prompt, 5)
	if err != nil {
		t.Fatalf("SearchHistory: %v", err)
	}
	if len(hits) != 1 || hits[0] != prompt {
		t.Fatalf("SearchHistory = %v", hits)
	}

	if err := s.MarkModelUsed(ctx, "omplite/store-probe"); err != nil {
		t.Fatalf("MarkModelUsed: %v", err)
	}
	if got := queryInt(t, s.Agent(), "SELECT COUNT(*) FROM model_usage WHERE model_key = ?", "omplite/store-probe"); got != 1 {
		t.Fatalf("model_usage rows for probe = %d", got)
	}
}
