package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// modelPerfDecayAt is MODEL_PERF_DECAY_AT in
// packages/coding-agent/src/session/agent-storage.ts: past this many samples
// the aggregates are halved before each new one so old measurements fade.
const modelPerfDecayAt = 256

// ModelPerfSample is one completed provider request, folded into the
// per-model aggregates omp keeps in agent.db's model_perf table.
type ModelPerfSample struct {
	OutputTokens int           // output tokens the provider reported
	Duration     time.Duration // total request duration
	TTFT         time.Duration // time to the first streamed delta; 0 = unknown
}

// ModelPerf is a model's recency-weighted speed, as omp's getModelPerf
// computes it.
type ModelPerf struct {
	Samples float64 // decayed sample count behind the averages
	TPS     float64 // output tokens per second over the request duration
	TTFTMs  float64 // average time to first token in ms; 0 = no sample reported one
}

// RecordModelPerf folds one request into model_perf with omp's upsert, so omp
// and omp-lite share the numbers. modelKey is "<provider>/<model id>", the
// untiered key. Unmeasurable samples (no tokens or no duration) and a store
// that cannot take the write (no agent.db, no model_perf table, schema this
// build treats as read-only) are skipped without error: the table belongs to
// the Bun binary and is never created here.
func (s *Store) RecordModelPerf(ctx context.Context, modelKey string, sample ModelPerfSample) error {
	if strings.TrimSpace(modelKey) == "" || strings.ContainsRune(modelKey, 0) {
		return fmt.Errorf("store: invalid model key %q", modelKey)
	}
	durationMs := float64(sample.Duration) / float64(time.Millisecond)
	if sample.OutputTokens <= 0 || durationMs <= 0 {
		return nil
	}
	if s.agent == nil || !s.agentWritable {
		return nil
	}
	if present, err := tableExists(ctx, s.agent, "model_perf"); err != nil || !present {
		return err
	}
	// A TTFT at or past the duration is bogus latency; the sample still
	// measures throughput.
	var ttftSamples, ttftMs float64
	if t := float64(sample.TTFT) / float64(time.Millisecond); t > 0 && t < durationMs {
		ttftSamples, ttftMs = 1, t
	}
	// ?7 is the decay threshold; the statement otherwise mirrors upsertModelPerf.
	_, err := s.agent.ExecContext(ctx, `
		INSERT INTO model_perf (model_key, samples, output_tokens, gen_ms, ttft_samples, ttft_ms, updated_at)
		VALUES (?1, 1, ?2, ?3, ?4, ?5, ?6)
		ON CONFLICT(model_key) DO UPDATE SET
			samples = (CASE WHEN model_perf.samples >= ?7 THEN model_perf.samples / 2 ELSE model_perf.samples END) + 1,
			output_tokens = (CASE WHEN model_perf.samples >= ?7 THEN model_perf.output_tokens * 0.5 ELSE model_perf.output_tokens END) + excluded.output_tokens,
			gen_ms = (CASE WHEN model_perf.samples >= ?7 THEN model_perf.gen_ms * 0.5 ELSE model_perf.gen_ms END) + excluded.gen_ms,
			ttft_samples = (CASE WHEN model_perf.samples >= ?7 THEN model_perf.ttft_samples * 0.5 ELSE model_perf.ttft_samples END) + excluded.ttft_samples,
			ttft_ms = (CASE WHEN model_perf.samples >= ?7 THEN model_perf.ttft_ms * 0.5 ELSE model_perf.ttft_ms END) + excluded.ttft_ms,
			updated_at = excluded.updated_at`,
		modelKey, sample.OutputTokens, durationMs, ttftSamples, ttftMs, s.now().Unix(), modelPerfDecayAt)
	if err != nil {
		return fmt.Errorf("store: upsert model_perf: %w", err)
	}
	return nil
}

// ModelPerf reads every model's recorded speed, keyed by the model_perf key
// ("provider/model", plus "@tier" for a service tier). Rows without tokens or
// duration are absent. A missing table or agent.db yields an empty map.
func (s *Store) ModelPerf(ctx context.Context) (map[string]ModelPerf, error) {
	out := map[string]ModelPerf{}
	if s.agent == nil {
		return out, nil
	}
	if present, err := tableExists(ctx, s.agent, "model_perf"); err != nil || !present {
		return out, err
	}
	rows, err := s.agent.QueryContext(ctx,
		"SELECT model_key, samples, output_tokens, gen_ms, ttft_samples, ttft_ms FROM model_perf WHERE model_key IS NOT NULL")
	if err != nil {
		return nil, fmt.Errorf("store: read model_perf: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var samples, tokens, genMs, ttftSamples, ttftMs float64
		if err := rows.Scan(&key, &samples, &tokens, &genMs, &ttftSamples, &ttftMs); err != nil {
			return nil, fmt.Errorf("store: read model_perf: %w", err)
		}
		if genMs <= 0 || tokens <= 0 {
			continue
		}
		perf := ModelPerf{Samples: samples, TPS: tokens * 1000 / genMs}
		if ttftSamples > 0 {
			perf.TTFTMs = ttftMs / ttftSamples
		}
		out[key] = perf
	}
	return out, rows.Err()
}
