package store

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMarkModelUsedUpsertsLegacyKeys(t *testing.T) {
	s := openFixture(t)
	ctx := context.Background()

	// Sentinel rows must survive every usage write.
	if _, err := s.Agent().ExecContext(ctx,
		"INSERT INTO usage_history (recorded_at, provider, account_key, limit_id, label) VALUES (1, 'acme', 'account', 'limit', 'label')"); err != nil {
		t.Fatalf("seed usage_history: %v", err)
	}
	if _, err := s.Agent().ExecContext(ctx,
		"INSERT INTO model_perf (model_key, samples) VALUES ('legacy/model', 3)"); err != nil {
		t.Fatalf("seed model_perf: %v", err)
	}

	base := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return base }
	if err := s.MarkModelUsed(ctx, "acme/openai/gpt-6.1-terra"); err != nil {
		t.Fatalf("MarkModelUsed: %v", err)
	}
	s.now = func() time.Time { return base.Add(10 * time.Second) }
	if err := s.MarkModelUsed(ctx, "commandcode/deepseek/deepseek-v4.1-flash"); err != nil {
		t.Fatalf("MarkModelUsed: %v", err)
	}
	s.now = func() time.Time { return base.Add(20 * time.Second) }
	if err := s.MarkModelUsed(ctx, "acme/openai/gpt-6.1-terra"); err != nil {
		t.Fatalf("MarkModelUsed (repeat): %v", err)
	}

	keys := queryStrings(t, s.Agent(), "SELECT model_key FROM model_usage ORDER BY last_used_at DESC, model_key")
	want := []string{"acme/openai/gpt-6.1-terra", "commandcode/deepseek/deepseek-v4.1-flash"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Fatalf("model_usage keys = %v, want %v", keys, want)
	}
	if got := queryInt(t, s.Agent(), "SELECT last_used_at FROM model_usage WHERE model_key = ?", "acme/openai/gpt-6.1-terra"); got != int(base.Add(20*time.Second).Unix()) {
		t.Fatalf("last_used_at = %d, want %d", got, base.Add(20*time.Second).Unix())
	}
	if got := queryInt(t, s.Agent(), "SELECT COUNT(*) FROM model_usage"); got != 2 {
		t.Fatalf("model_usage rows = %d, want 2", got)
	}

	if got := queryInt(t, s.Agent(), "SELECT COUNT(*) FROM usage_history"); got != 1 {
		t.Fatalf("usage_history rows = %d, want the seeded 1", got)
	}
	perf := queryStrings(t, s.Agent(), "SELECT model_key || ':' || CAST(samples AS INTEGER) FROM model_perf")
	if len(perf) != 1 || perf[0] != "legacy/model:3" {
		t.Fatalf("model_perf = %v, want untouched legacy/model:3", perf)
	}
}

func TestMarkModelUsedFailuresAreReturnedNotFatal(t *testing.T) {
	ctx := context.Background()

	missing, err := Open(Paths{
		Agent:   filepath.Join(t.TempDir(), "agent.db"),
		History: filepath.Join(t.TempDir(), "history.db"),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer missing.Close()
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	if err := missing.MarkModelUsed(ctx, "acme/openai/gpt-6.1-terra"); err == nil {
		t.Fatal("MarkModelUsed succeeded without agent.db")
	}
	// Someone who never ran omp has no agent.db; that is not worth a warning per turn.
	if logged.Len() != 0 {
		t.Fatalf("a missing agent.db was logged: %s", logged.String())
	}

	s := openFixture(t)
	if err := s.MarkModelUsed(ctx, ""); err == nil {
		t.Fatal("MarkModelUsed accepted an empty key")
	}
	if err := s.MarkModelUsed(ctx, "acme/openai\x00/gpt"); err == nil {
		t.Fatal("MarkModelUsed accepted a NUL byte")
	}
	// A rejected write leaves the store usable for the next turn.
	if err := s.MarkModelUsed(ctx, "acme/openai/gpt-6.1-terra"); err != nil {
		t.Fatalf("MarkModelUsed after a rejected key: %v", err)
	}
}
