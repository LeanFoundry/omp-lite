package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

// MarkModelUsed records that modelKey served a successful turn, so the shared
// recent-model list matches what the Bun binary shows. modelKey uses the
// legacy format "<provider>/<model id>" exactly as stored by omp
// (for example "acme/openai/gpt-6.1-terra"); a thinking effort is part of neither
// the key nor the table.
//
// Only agent.db's model_usage table is written. usage_history and model_perf
// are left untouched; RecordModelPerf owns model_perf.
//
// The write is best-effort by design: a failure is logged with slog (except a
// missing agent.db, the normal state for someone who never ran omp) and returned, and the agent loop deliberately ignores the error so a usage
// write can never fail a turn. Callers that care (doctor, tests) may inspect
// the result.
func (s *Store) MarkModelUsed(ctx context.Context, modelKey string) error {
	err := s.markModelUsed(ctx, modelKey)
	if err != nil && s.agent != nil {
		slog.Warn("store: model usage write failed; the turn continues", "error", err)
	}
	return err
}

func (s *Store) markModelUsed(ctx context.Context, modelKey string) error {
	if strings.TrimSpace(modelKey) == "" {
		return errors.New("store: model key must not be empty")
	}
	if strings.ContainsRune(modelKey, 0) {
		return errors.New("store: model key must not contain a NUL byte")
	}
	if s.agent == nil {
		return errors.New("store: agent.db is not available")
	}
	if !s.agentWritable {
		return fmt.Errorf("store: agent.db schema v%d is not writable by this build", s.agentStatusVersion())
	}

	// One statement is one short transaction; no explicit BEGIN is needed.
	_, err := s.agent.ExecContext(ctx, `
		INSERT INTO model_usage (model_key, last_used_at) VALUES (?, ?)
		ON CONFLICT(model_key) DO UPDATE SET last_used_at = excluded.last_used_at`,
		modelKey, s.now().Unix())
	if err != nil {
		return fmt.Errorf("store: upsert model_usage: %w", err)
	}
	return nil
}

func (s *Store) agentStatusVersion() int {
	for _, status := range s.schemas {
		if status.DB == "agent" {
			return status.Version
		}
	}
	return 0
}
