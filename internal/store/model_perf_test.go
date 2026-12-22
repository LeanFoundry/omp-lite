package store

import (
	"context"
	"database/sql"
	"math"
	"path/filepath"
	"testing"
	"time"
)

func perfRow(t *testing.T, db *sql.DB, key string) []float64 {
	t.Helper()
	var row [6]float64
	err := db.QueryRowContext(context.Background(),
		"SELECT samples, output_tokens, gen_ms, ttft_samples, ttft_ms, updated_at FROM model_perf WHERE model_key = ?", key).
		Scan(&row[0], &row[1], &row[2], &row[3], &row[4], &row[5])
	if err != nil {
		t.Fatalf("model_perf row %s: %v", key, err)
	}
	return row[:]
}

func TestRecordModelPerfInsertsAndAccumulates(t *testing.T) {
	s := openFixture(t)
	ctx := context.Background()
	base := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return base }

	sample := ModelPerfSample{OutputTokens: 200, Duration: 4 * time.Second, TTFT: time.Second}
	if err := s.RecordModelPerf(ctx, "acme/test", sample); err != nil {
		t.Fatalf("RecordModelPerf: %v", err)
	}
	if got, want := perfRow(t, s.Agent(), "acme/test"), []float64{1, 200, 4000, 1, 1000, 1_700_000_000}; !floatsEqual(got, want) {
		t.Fatalf("first row = %v, want %v", got, want)
	}
	if err := s.RecordModelPerf(ctx, "acme/test", ModelPerfSample{OutputTokens: 100, Duration: 2 * time.Second, TTFT: 500 * time.Millisecond}); err != nil {
		t.Fatalf("RecordModelPerf: %v", err)
	}
	if got, want := perfRow(t, s.Agent(), "acme/test"), []float64{2, 300, 6000, 2, 1500, 1_700_000_000}; !floatsEqual(got, want) {
		t.Fatalf("second row = %v, want %v", got, want)
	}
}

func TestRecordModelPerfHalvesAtDecayThreshold(t *testing.T) {
	s := openFixture(t)
	ctx := context.Background()
	for _, key := range []string{"acme/old", "acme/young"} {
		samples := 256
		if key == "acme/young" {
			samples = 255
		}
		if _, err := s.Agent().ExecContext(ctx,
			"INSERT INTO model_perf (model_key, samples, output_tokens, gen_ms, ttft_samples, ttft_ms) VALUES (?, ?, 1000, 10000, 4, 2000)", key, samples); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if err := s.RecordModelPerf(ctx, key, ModelPerfSample{OutputTokens: 100, Duration: 2 * time.Second, TTFT: 500 * time.Millisecond}); err != nil {
			t.Fatalf("RecordModelPerf: %v", err)
		}
	}
	if got, want := perfRow(t, s.Agent(), "acme/old")[:5], []float64{129, 600, 7000, 3, 1500}; !floatsEqual(got, want) {
		t.Fatalf("decayed row = %v, want %v", got, want)
	}
	if got, want := perfRow(t, s.Agent(), "acme/young")[:5], []float64{256, 1100, 12000, 5, 2500}; !floatsEqual(got, want) {
		t.Fatalf("undecayed row = %v, want %v", got, want)
	}
}

func floatsEqual(a, b []float64) bool {
	for i := range a {
		if math.Abs(a[i]-b[i]) > 1e-9 {
			return false
		}
	}
	return len(a) == len(b)
}

func TestRecordModelPerfNormalizesSamples(t *testing.T) {
	s := openFixture(t)
	ctx := context.Background()
	// No tokens or no duration measure nothing.
	for _, bad := range []ModelPerfSample{{OutputTokens: 0, Duration: time.Second}, {OutputTokens: 10}} {
		if err := s.RecordModelPerf(ctx, "acme/none", bad); err != nil {
			t.Fatalf("RecordModelPerf(%+v): %v", bad, err)
		}
	}
	if got := queryInt(t, s.Agent(), "SELECT COUNT(*) FROM model_perf WHERE model_key = 'acme/none'"); got != 0 {
		t.Fatalf("unmeasurable samples wrote %d rows", got)
	}
	// A TTFT at or beyond the duration is bogus latency; throughput still counts.
	if err := s.RecordModelPerf(ctx, "acme/bogus", ModelPerfSample{OutputTokens: 10, Duration: time.Second, TTFT: 2 * time.Second}); err != nil {
		t.Fatalf("RecordModelPerf: %v", err)
	}
	if got := perfRow(t, s.Agent(), "acme/bogus")[:5]; !floatsEqual(got, []float64{1, 10, 1000, 0, 0}) {
		t.Fatalf("bogus ttft row = %v", got)
	}
}

func TestModelPerfReadsStats(t *testing.T) {
	s := openFixture(t)
	ctx := context.Background()
	for _, stmt := range []string{
		"INSERT INTO model_perf (model_key, samples, output_tokens, gen_ms, ttft_samples, ttft_ms) VALUES ('acme/fast', 4, 1000, 10000, 2, 3000)",
		"INSERT INTO model_perf (model_key, samples, output_tokens, gen_ms, ttft_samples, ttft_ms) VALUES ('acme/nottft', 1, 50, 1000, 0, 0)",
		"INSERT INTO model_perf (model_key, samples, output_tokens, gen_ms) VALUES ('acme/empty', 1, 0, 0)",
		"INSERT INTO model_perf (model_key, samples, output_tokens, gen_ms) VALUES ('acme/fast@ultrafast', 1, 300, 1000)",
	} {
		if _, err := s.Agent().ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	perf, err := s.ModelPerf(ctx)
	if err != nil {
		t.Fatalf("ModelPerf: %v", err)
	}
	if got := perf["acme/fast"]; got.Samples != 4 || got.TPS != 100 || got.TTFTMs != 1500 {
		t.Fatalf("acme/fast = %+v, want 4 samples, 100 t/s, 1500 ms", got)
	}
	if got := perf["acme/nottft"]; got.TPS != 50 || got.TTFTMs != 0 {
		t.Fatalf("acme/nottft = %+v, want 50 t/s and no ttft", got)
	}
	if _, ok := perf["acme/empty"]; ok {
		t.Fatal("a row without tokens or duration must be absent")
	}
	if got := perf["acme/fast@ultrafast"]; got.TPS != 300 {
		t.Fatalf("tier rows are keyed by their own name: %+v", got)
	}
}

func TestModelPerfMissingTableIsNoOp(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	paths := Paths{Agent: filepath.Join(dir, "agent.db"), History: filepath.Join(dir, "history.db")}
	createDB(t, paths.Agent, `
CREATE TABLE schema_version (version INTEGER PRIMARY KEY);
INSERT INTO schema_version VALUES (6);`)
	createDB(t, paths.History, historyDDL)
	s, err := Open(paths)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	perf, err := s.ModelPerf(ctx)
	if err != nil || len(perf) != 0 {
		t.Fatalf("ModelPerf without the table = %v, %v; want empty and no error", perf, err)
	}
	if err := s.RecordModelPerf(ctx, "acme/test", ModelPerfSample{OutputTokens: 10, Duration: time.Second}); err != nil {
		t.Fatalf("RecordModelPerf without the table: %v", err)
	}
	if exists, err := tableExists(ctx, s.Agent(), "model_perf"); err != nil || exists {
		t.Fatalf("model_perf exists = %v, %v; the store must never create it", exists, err)
	}

	// No agent.db at all behaves the same.
	none, err := Open(Paths{Agent: filepath.Join(t.TempDir(), "agent.db"), History: filepath.Join(t.TempDir(), "history.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer none.Close()
	if perf, err := none.ModelPerf(ctx); err != nil || len(perf) != 0 {
		t.Fatalf("ModelPerf without agent.db = %v, %v", perf, err)
	}
	if err := none.RecordModelPerf(ctx, "acme/test", ModelPerfSample{OutputTokens: 10, Duration: time.Second}); err != nil {
		t.Fatalf("RecordModelPerf without agent.db: %v", err)
	}
}

func TestRecordModelPerfSkipsReadOnlyStore(t *testing.T) {
	dir := t.TempDir()
	paths := Paths{Agent: filepath.Join(dir, "agent.db"), History: filepath.Join(dir, "history.db")}
	createDB(t, paths.Agent, agentDDL, "DELETE FROM schema_version; INSERT INTO schema_version VALUES (99);")
	createDB(t, paths.History, historyDDL)
	s, err := Open(paths)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	if err := s.RecordModelPerf(context.Background(), "acme/test", ModelPerfSample{OutputTokens: 10, Duration: time.Second}); err != nil {
		t.Fatalf("RecordModelPerf on a read-only store: %v", err)
	}
	if got := queryInt(t, s.Agent(), "SELECT COUNT(*) FROM model_perf"); got != 0 {
		t.Fatalf("read-only store wrote %d rows", got)
	}
}
