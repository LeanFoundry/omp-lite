package main

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"omp-lite/internal/config"
	"omp-lite/internal/store"
)

func TestPickerModelsCarryConfigAndRecordedSpeed(t *testing.T) {
	dir := t.TempDir()
	paths := store.Paths{Agent: filepath.Join(dir, "agent.db"), History: filepath.Join(dir, "history.db")}
	for path, ddl := range map[string]string{
		paths.Agent: `CREATE TABLE schema_version (version INTEGER PRIMARY KEY); INSERT INTO schema_version VALUES (6);
			CREATE TABLE model_perf (model_key TEXT PRIMARY KEY, samples REAL NOT NULL DEFAULT 0, output_tokens REAL NOT NULL DEFAULT 0,
				gen_ms REAL NOT NULL DEFAULT 0, ttft_samples REAL NOT NULL DEFAULT 0, ttft_ms REAL NOT NULL DEFAULT 0,
				updated_at INTEGER NOT NULL DEFAULT 0);
			INSERT INTO model_perf VALUES ('acme/a', 2, 300, 3000, 2, 2400, 0);`,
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
	defer st.Close()

	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"acme": {
		API: "openai-completions",
		Models: []config.ModelConfig{
			{ID: "a", Name: "Model A", ContextWindow: 272000, Cost: config.CostConfig{Input: 0.3, Output: 1.2},
				Reasoning: true, Thinking: &config.ThinkingConfig{Efforts: []string{"low", "high"}, Default: "high"}},
			{ID: "b"},
		},
	}}}
	a := &app{cfg: cfg, store: st}
	got := a.pickerModels()
	if len(got) != 2 {
		t.Fatalf("pickerModels = %+v, want 2 models", got)
	}
	first := got[0]
	if first.Selector != "acme/a" || first.Name != "Model A" || first.ContextWindow != 272000 || first.CostIn != 0.3 || first.CostOut != 1.2 ||
		len(first.Efforts) != 2 || first.Thinking != "high" || first.TPS != 100 || first.TTFT != 1200*time.Millisecond {
		t.Fatalf("first = %+v", first)
	}
	if second := got[1]; second.Selector != "acme/b" || second.TPS != 0 || second.TTFT != 0 {
		t.Fatalf("second = %+v, want no speed", second)
	}

	if got := (&app{cfg: cfg}).pickerModels(); len(got) != 2 || got[0].TPS != 0 {
		t.Fatalf("without a store = %+v", got)
	}
}

func TestPickerModelsListCatalogOnlyProvidersWithACredential(t *testing.T) {
	a, db := loginApp(t, loginCatalog(
		`"commandcode":[{"id":"zed","name":"Zed","api":"openai-completions","contextWindow":200000}],`+
			`"stored":[{"id":"kept","api":"openai-completions"}],`+
			`"viaenv":[{"id":"e","api":"openai-completions"}],`+
			`"nokey":[{"id":"n","api":"openai-completions"}],`+
			`"expired":[{"id":"x","api":"openai-completions"}],`+
			`"custom":[{"id":"c","api":"openai-completions"}]`, ""),
		"providers:\n  acme:\n    api: openai-completions\n    models: [{id: plain}]\n")
	a.cfg.ModelCatalog().EnvKeys = map[string][]string{"commandcode": {"COMMAND_CODE_API_KEY", "COMMANDCODE_API_KEY"}}
	a.cfg.ModelCatalog().CustomProviders = []string{"custom"}
	for _, name := range []string{"COMMANDCODE_API_KEY", "STORED_API_KEY", "VIAENV_API_KEY", "NOKEY_API_KEY", "EXPIRED_API_KEY"} {
		t.Setenv(name, "")
	}
	t.Setenv("COMMAND_CODE_API_KEY", "omp-name-key")
	t.Setenv("VIAENV_API_KEY", "env-key")
	t.Setenv("CUSTOM_API_KEY", "custom-key")
	for _, row := range []string{
		`('stored', 'api_key', '{"key":"sk-stored","source":"login"}')`,
		`('expired', 'oauth', '{"access":"a","refresh":"r","expires":1}')`,
	} {
		if _, err := db.Exec(`INSERT INTO auth_credentials (provider, credential_type, data) VALUES ` + row); err != nil {
			t.Fatal(err)
		}
	}

	var got []string
	for _, m := range a.pickerModels() {
		got = append(got, m.Selector)
	}
	if want := "acme/plain,commandcode/zed,stored/kept,viaenv/e"; strings.Join(got, ",") != want {
		t.Fatalf("pickerModels = %s, want %s (an env name omp reads and a stored row count; no key, an expired OAuth row and a custom-code provider do not)", strings.Join(got, ","), want)
	}
	if first := a.pickerModels()[1]; first.Name != "Zed" || first.ContextWindow != 200000 {
		t.Fatalf("catalog-only row = %+v, want the picker columns", first)
	}

	// The store is optional: env still lists, a stored row cannot.
	b := &app{cfg: a.cfg}
	got = nil
	for _, m := range b.pickerModels() {
		got = append(got, m.Selector)
	}
	if want := "acme/plain,commandcode/zed,viaenv/e"; strings.Join(got, ",") != want {
		t.Fatalf("without a store = %s, want %s", strings.Join(got, ","), want)
	}
}

// The statusline hook's output is held to its first 4 KiB as it arrives, not
// buffered whole.
func TestHeadBufferKeepsOnlyTheHead(t *testing.T) {
	var h headBuffer
	chunk := make([]byte, 1<<16)
	for i := 0; i < 16; i++ {
		if n, err := h.Write(chunk); n != len(chunk) || err != nil {
			t.Fatalf("Write = %d, %v; want a full write", n, err)
		}
	}
	if len(h.buf) != statusHeadBytes {
		t.Fatalf("kept %d bytes, want %d", len(h.buf), statusHeadBytes)
	}
}

// A statusline script that leaves a background process holding its stdout must
// not block the status line past the command timeout.
func TestStatusCommandDoesNotWaitForBackgroundChildren(t *testing.T) {
	a := &app{cfg: &config.Config{}, cwd: t.TempDir()}
	a.cfg.StatusLine.Command = "sleep 30 & echo ready"
	done := make(chan string, 1)
	go func() { done <- a.statusCommand() }()
	select {
	case got := <-done:
		if got != "ready" {
			t.Fatalf("status line %q, want %q", got, "ready")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("statusCommand is still blocked on the background child")
	}
}

// Cutting long statusline output at 4 KiB must not leave half a rune.
func TestStatusCommandTruncatesOnARuneBoundary(t *testing.T) {
	a := &app{cfg: &config.Config{}, cwd: t.TempDir()}
	a.cfg.StatusLine.Command = "head -c 4095 /dev/zero | tr '\\0' a; printf 'é'"
	got := a.statusCommand()
	if !utf8.ValidString(got) || len(got) != 4095 {
		t.Fatalf("status line is %d bytes, valid UTF-8 %v; want 4095 bytes of whole runes", len(got), utf8.ValidString(got))
	}
}

// The statusline command runs off the update loop while /resume swaps the
// session; it must not read the swapped fields (run with -race).
func TestStatusCommandDuringResumeDoesNotRace(t *testing.T) {
	newFakeModel(t, pong)
	a, _, closeApp, code := newApp(context.Background(), appOptions{lineMode: true, modelOverride: "acme/plain", noSession: true}, strings.NewReader(""), io.Discard, io.Discard)
	if code != 0 {
		t.Fatalf("newApp exit %d", code)
	}
	t.Cleanup(closeApp)
	a.cfg.StatusLine.Command = "echo ready"
	if _, _, err := a.resumeSession(""); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 20; i++ {
			a.statusCommand()
		}
	}()
	for i := 0; i < 5; i++ {
		if _, _, err := a.resumeSession(""); err != nil {
			t.Fatal(err)
		}
	}
	<-done
}

// A history.db another process holds locked must not stall a submit for seconds.
func TestAppendPromptHistoryDoesNotWaitLongOnALockedStore(t *testing.T) {
	dir := t.TempDir()
	paths := store.Paths{Agent: filepath.Join(dir, "agent.db"), History: filepath.Join(dir, "history.db")}
	for path, ddl := range map[string]string{
		paths.Agent:   authDDL,
		paths.History: `CREATE TABLE history (id INTEGER PRIMARY KEY AUTOINCREMENT, prompt TEXT NOT NULL UNIQUE, created_at INTEGER, cwd TEXT, session_id TEXT, use_count INTEGER NOT NULL DEFAULT 1); PRAGMA user_version = 1;`,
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
	locker, err := sql.Open("sqlite", paths.History)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { locker.Close() })
	tx, err := locker.Begin()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback() })
	if _, err := tx.Exec("INSERT INTO history (prompt) VALUES ('held')"); err != nil {
		t.Fatal(err)
	}
	newFakeModel(t, pong)
	a, _, closeApp, code := newApp(context.Background(), appOptions{lineMode: true, modelOverride: "acme/plain", noSession: true}, strings.NewReader(""), io.Discard, io.Discard)
	if code != 0 {
		t.Fatalf("newApp exit %d", code)
	}
	t.Cleanup(closeApp)
	if _, _, err := a.resumeSession(""); err != nil {
		t.Fatal(err)
	}
	a.store = st
	start := time.Now()
	a.appendPromptHistory("hello")
	if d := time.Since(start); d > time.Second {
		t.Fatalf("appendPromptHistory took %v on a locked store, want well under 1s", d)
	}
}

// A prompt-history write that fails is logged, once.
func TestAppendPromptHistoryLogsFailureOnce(t *testing.T) {
	newFakeModel(t, pong)
	a, _, closeApp, code := newApp(context.Background(), appOptions{lineMode: true, modelOverride: "acme/plain", noSession: true}, strings.NewReader(""), io.Discard, io.Discard)
	if code != 0 {
		t.Fatalf("newApp exit %d", code)
	}
	t.Cleanup(closeApp)
	if _, _, err := a.resumeSession(""); err != nil {
		t.Fatal(err)
	}
	a.store = closedStore(t)
	var logged strings.Builder
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	a.appendPromptHistory("one")
	a.appendPromptHistory("two")
	if n := strings.Count(logged.String(), "prompt history is not recorded"); n != 1 {
		t.Fatalf("log = %q, want one warning", logged.String())
	}
}

func TestStatusShellUsesTheWindowsShellOnWindows(t *testing.T) {
	cases := []struct {
		goos, comspec string
		want          []string
	}{
		{"linux", "", []string{"sh", "-c", "echo hi"}},
		{"windows", `C:\Windows\System32\cmd.exe`, []string{`C:\Windows\System32\cmd.exe`, "/C", "echo hi"}},
		{"windows", "", []string{"cmd.exe", "/C", "echo hi"}},
	}
	for _, tc := range cases {
		if got := statusShell(tc.goos, tc.comspec, "echo hi"); strings.Join(got, "\x00") != strings.Join(tc.want, "\x00") {
			t.Errorf("statusShell(%q, %q) = %q, want %q", tc.goos, tc.comspec, got, tc.want)
		}
	}
}
