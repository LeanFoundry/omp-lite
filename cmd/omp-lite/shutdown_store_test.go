package main

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"omp-lite/internal/store"
)

// A --no-session run whose temp dir cannot be made fails cleanly, through the
// same shutdown as the other startup failures.
func TestNoSessionTempDirFailureExitsOne(t *testing.T) {
	newFakeModel(t, pong)
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	code, _, errOut := runPrintCmd("", "--line", "--no-session", "-model", "acme/plain")
	if code != 1 || !strings.Contains(errOut, "--no-session:") {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	}
}

func TestShutdownClosesTheStore(t *testing.T) {
	dir := t.TempDir()
	paths := store.Paths{Agent: filepath.Join(dir, "agent.db"), History: filepath.Join(dir, "history.db")}
	for path, ddl := range map[string]string{
		paths.Agent:   authDDL,
		paths.History: `CREATE TABLE history (id INTEGER PRIMARY KEY, prompt TEXT); PRAGMA user_version = 1;`,
	} {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
	st, err := store.Open(paths)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if st.Agent() == nil {
		t.Fatal("agent.db did not open")
	}

	(&app{store: st}).shutdown()
	if err := st.Agent().PingContext(context.Background()); err == nil {
		t.Fatal("agent.db is still open after shutdown")
	}
}
