package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestAppendHistoryUsesLegacyColumnsAndTriggers(t *testing.T) {
	s := openFixture(t)
	ctx := context.Background()
	base := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return base }

	if err := s.AppendHistory(ctx, "Fix the WAL busy_timeout", "/tmp/proj", "session-1"); err != nil {
		t.Fatalf("AppendHistory: %v", err)
	}

	var (
		cwd      string
		session  string
		created  int64
		useCount int
	)
	if err := s.History().QueryRowContext(ctx,
		"SELECT cwd, session_id, created_at, use_count FROM history WHERE prompt = ?",
		"Fix the WAL busy_timeout").Scan(&cwd, &session, &created, &useCount); err != nil {
		t.Fatalf("read history row: %v", err)
	}
	if cwd != "/tmp/proj" || session != "session-1" || created != base.Unix() || useCount != 1 {
		t.Fatalf("row = cwd:%q session:%q created:%d use:%d", cwd, session, created, useCount)
	}

	// The history_ai trigger indexed the row, so FTS5 MATCH finds it.
	recent, err := s.RecentHistory(ctx, 10)
	if err != nil || len(recent) != 1 || recent[0] != "Fix the WAL busy_timeout" {
		t.Fatalf("RecentHistory = %v, %v", recent, err)
	}
	hits, err := s.SearchHistory(ctx, "busy_timeout", 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("SearchHistory = %v, %v", hits, err)
	}

	// The repeat submission bumps use_count and provenance without adding a row.
	s.now = func() time.Time { return base.Add(5 * time.Second) }
	if err := s.AppendHistory(ctx, "Fix the WAL busy_timeout", "/tmp/other", "session-2"); err != nil {
		t.Fatalf("AppendHistory repeat: %v", err)
	}
	if got := queryInt(t, s.History(), "SELECT COUNT(*) FROM history"); got != 1 {
		t.Fatalf("history rows = %d, want 1", got)
	}
	if err := s.History().QueryRowContext(ctx,
		"SELECT cwd, session_id, created_at, use_count FROM history WHERE prompt = ?",
		"Fix the WAL busy_timeout").Scan(&cwd, &session, &created, &useCount); err != nil {
		t.Fatalf("read history row: %v", err)
	}
	if cwd != "/tmp/other" || session != "session-2" || created != base.Add(5*time.Second).Unix() || useCount != 2 {
		t.Fatalf("updated row = cwd:%q session:%q created:%d use:%d", cwd, session, created, useCount)
	}
	if hits, err := s.SearchHistory(ctx, "busy_timeout", 10); err != nil || len(hits) != 1 {
		t.Fatalf("SearchHistory after upsert = %v, %v", hits, err)
	}
}

func TestHistoryNormalizesPrompts(t *testing.T) {
	s := openFixture(t)
	ctx := context.Background()

	if err := s.AppendHistory(ctx, "line one   \r\nline two\t\r\n\r\n", "", ""); err != nil {
		t.Fatalf("AppendHistory: %v", err)
	}
	if err := s.AppendHistory(ctx, "line one\nline two", "", ""); err != nil {
		t.Fatalf("AppendHistory duplicate: %v", err)
	}
	if got := queryInt(t, s.History(), "SELECT COUNT(*) FROM history"); got != 1 {
		t.Fatalf("normalized duplicate created %d rows, want 1", got)
	}
	if got := queryInt(t, s.History(), "SELECT use_count FROM history"); got != 2 {
		t.Fatalf("use_count = %d, want 2", got)
	}
	prompt := queryStrings(t, s.History(), "SELECT prompt FROM history")
	if len(prompt) != 1 || prompt[0] != "line one\nline two" {
		t.Fatalf("stored prompt = %q", prompt)
	}

	// An empty prompt is a no-op, not an error.
	if err := s.AppendHistory(ctx, " \n\t ", "", ""); err != nil {
		t.Fatalf("AppendHistory empty: %v", err)
	}
	if got := queryInt(t, s.History(), "SELECT COUNT(*) FROM history"); got != 1 {
		t.Fatalf("empty prompt created rows: %d", got)
	}
}

func TestSearchHistoryEscapesOperators(t *testing.T) {
	s := openFixture(t)
	ctx := context.Background()
	base := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return base }

	prompts := []string{
		"check deepseek/deepseek-v4.1-flash now",
		"first prompt AND second prompt",
		"quote \" inside text",
	}
	for i, prompt := range prompts {
		s.now = func() time.Time { return base.Add(time.Duration(i) * time.Second) }
		if err := s.AppendHistory(ctx, prompt, "/tmp", "s"); err != nil {
			t.Fatalf("AppendHistory: %v", err)
		}
	}

	cases := []struct {
		query string
		want  int
	}{
		{"deepseek", 1},
		{"DEEPSEEK", 1},
		{"deep", 1},
		{"v4.1-flash", 1},
		{"deepseek-v4.1-flash", 1},
		{"first AND", 1},
		{"first OR second", 0}, // OR is a literal term here, not an operator
		{"NEAR(first second)", 0},
		{"-", 0},
		{"*", 0},
		{`"`, 0},
		{"^first", 1},
		{"foo:bar", 0},
	}
	for _, tc := range cases {
		got, err := s.SearchHistory(ctx, tc.query, 10)
		if err != nil {
			t.Fatalf("SearchHistory(%q): %v", tc.query, err)
		}
		if len(got) != tc.want {
			t.Fatalf("SearchHistory(%q) = %v, want %d rows", tc.query, got, tc.want)
		}
	}

	// Prefix phrases follow the legacy wordQuery shape: a quoted phrase with
	// its last token as a prefix.
	if got, err := s.SearchHistory(ctx, "first p", 10); err != nil || len(got) != 1 {
		t.Fatalf("SearchHistory phrase = %v, %v", got, err)
	}
}

func TestHistoryLimitsAndOrder(t *testing.T) {
	s := openFixture(t)
	ctx := context.Background()
	base := time.Unix(1_700_000_000, 0)

	for i, prompt := range []string{"one", "two", "three"} {
		s.now = func() time.Time { return base.Add(time.Duration(i) * time.Second) }
		if err := s.AppendHistory(ctx, prompt, "/tmp", "s"); err != nil {
			t.Fatalf("AppendHistory: %v", err)
		}
	}
	recent, err := s.RecentHistory(ctx, 2)
	if err != nil {
		t.Fatalf("RecentHistory: %v", err)
	}
	if strings.Join(recent, ",") != "three,two" {
		t.Fatalf("RecentHistory = %v", recent)
	}
	if recent, err := s.RecentHistory(ctx, 0); err != nil || len(recent) != 0 {
		t.Fatalf("RecentHistory(0) = %v, %v", recent, err)
	}
	if recent, err := s.RecentHistory(ctx, -3); err != nil || len(recent) != 0 {
		t.Fatalf("RecentHistory(-3) = %v, %v", recent, err)
	}
	if recent, err := s.RecentHistory(ctx, historyResultCap+100); err != nil || len(recent) != 3 {
		t.Fatalf("RecentHistory(cap+) = %v, %v", recent, err)
	}
	if got, err := s.SearchHistory(ctx, "t", 1); err != nil || len(got) != 1 || got[0] != "three" {
		t.Fatalf("SearchHistory cap = %v, %v", got, err)
	}
}

func TestHistoryLeavesOtherTablesAlone(t *testing.T) {
	s := openFixture(t)
	ctx := context.Background()
	if _, err := s.History().ExecContext(ctx, "INSERT INTO session_titles (session_id, title) VALUES ('s1','Title')"); err != nil {
		t.Fatalf("seed session_titles: %v", err)
	}
	if _, err := s.History().ExecContext(ctx, "INSERT INTO session_recaps (session_id, cwd, recap) VALUES ('s1','/tmp','recap')"); err != nil {
		t.Fatalf("seed session_recaps: %v", err)
	}
	if _, err := s.History().ExecContext(ctx,
		"INSERT INTO composer_prediction_offers (session_path, session_id, turn_id, text) VALUES ('/tmp/p','s1','t1','offer')"); err != nil {
		t.Fatalf("seed prediction offers: %v", err)
	}

	before := []int{
		queryInt(t, s.History(), "SELECT COUNT(*) FROM session_titles"),
		queryInt(t, s.History(), "SELECT COUNT(*) FROM session_recaps"),
		queryInt(t, s.History(), "SELECT COUNT(*) FROM composer_prediction_offers"),
		queryInt(t, s.History(), "SELECT COUNT(*) FROM composer_prediction_accepts"),
	}
	if err := s.AppendHistory(ctx, "hello world", "/tmp", "s1"); err != nil {
		t.Fatalf("AppendHistory: %v", err)
	}
	if _, err := s.RecentHistory(ctx, 5); err != nil {
		t.Fatalf("RecentHistory: %v", err)
	}
	if _, err := s.SearchHistory(ctx, "hello", 5); err != nil {
		t.Fatalf("SearchHistory: %v", err)
	}
	after := []int{
		queryInt(t, s.History(), "SELECT COUNT(*) FROM session_titles"),
		queryInt(t, s.History(), "SELECT COUNT(*) FROM session_recaps"),
		queryInt(t, s.History(), "SELECT COUNT(*) FROM composer_prediction_offers"),
		queryInt(t, s.History(), "SELECT COUNT(*) FROM composer_prediction_accepts"),
	}
	for i := range before {
		if before[i] != after[i] {
			t.Fatalf("table %d row count changed from %d to %d", i, before[i], after[i])
		}
	}
}
