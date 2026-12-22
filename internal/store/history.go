package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// historyResultCap is the legacy ceiling on rows a single list or search may
// return (HistoryStorage.#normalizeLimit).
const historyResultCap = 1000

// readableHistoryRow filters out rows a damaged page decoded as foreign bytes,
// as the legacy reader does.
const readableHistoryRow = "typeof(h.prompt) = 'text' AND typeof(h.created_at) = 'integer' AND typeof(h.use_count) = 'integer'"

// AppendHistory stores prompt for cwd/sessionID the way the Bun binary does:
// prompt is normalized, then upserted so history_fts, maintained by the
// history_ai trigger, indexes the inserted row. A repeat submission bumps
// use_count and refreshes provenance; because the update path fires no
// trigger and the prompt text is unchanged, the FTS index stays correct. A
// prompt that normalizes to empty is a no-op.
//
// Only history rows are touched. session_titles, session_recaps and the
// composer prediction tables are never written here.
func (s *Store) AppendHistory(ctx context.Context, prompt, cwd, sessionID string) error {
	prompt = normalizePrompt(prompt)
	if prompt == "" {
		return nil
	}
	if s.history == nil {
		return errors.New("store: history.db is not available")
	}
	if !s.historyWritable {
		return fmt.Errorf("store: history.db schema v%d is not writable by this build", s.historyStatusVersion())
	}

	_, err := s.history.ExecContext(ctx, `
		INSERT INTO history (prompt, created_at, cwd, session_id)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(prompt) DO UPDATE SET
			created_at = excluded.created_at,
			cwd = excluded.cwd,
			session_id = excluded.session_id,
			use_count = history.use_count + 1`,
		prompt, s.now().Unix(), nullableString(cwd), nullableString(sessionID))
	if err != nil {
		return fmt.Errorf("store: append history: %w", err)
	}
	return nil
}

// RecentHistory returns the newest prompts, most recent first, capped at the
// legacy limit. A limit of zero or less returns no rows.
func (s *Store) RecentHistory(ctx context.Context, limit int) ([]string, error) {
	limit = capLimit(limit)
	if limit == 0 || s.history == nil {
		return nil, nil
	}
	rows, err := s.history.QueryContext(ctx, `
		SELECT h.prompt FROM history AS h
		WHERE `+readableHistoryRow+`
		ORDER BY h.created_at DESC, h.id DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: read recent history: %w", err)
	}
	return scanPrompts(rows)
}

// SearchHistory returns the newest prompts matching every whitespace-delimited
// term, using FTS5 MATCH. Each term is tokenized into letter/digit runs and
// quoted as a prefix phrase, so FTS operators in user input (AND, OR, NEAR,
// quotes, colons, '*') are literal text and can never change the expression.
// Results are capped at the legacy limit.
func (s *Store) SearchHistory(ctx context.Context, query string, limit int) ([]string, error) {
	limit = capLimit(limit)
	expression, ok := ftsMatchExpression(query)
	if limit == 0 || !ok || s.history == nil {
		return nil, nil
	}
	rows, err := s.history.QueryContext(ctx, `
		SELECT h.prompt FROM history_fts
		JOIN history AS h ON h.id = history_fts.rowid
		WHERE history_fts MATCH ? AND `+readableHistoryRow+`
		ORDER BY h.created_at DESC, h.id DESC
		LIMIT ?`, expression, limit)
	if err != nil {
		return nil, fmt.Errorf("store: search history: %w", err)
	}
	return scanPrompts(rows)
}

func (s *Store) historyStatusVersion() int {
	for _, status := range s.schemas {
		if status.DB == "history" {
			return status.Version
		}
	}
	return 0
}

func scanPrompts(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close() error
}) ([]string, error) {
	defer rows.Close()
	var prompts []string
	for rows.Next() {
		var prompt string
		if err := rows.Scan(&prompt); err != nil {
			return nil, fmt.Errorf("store: scan prompt: %w", err)
		}
		prompts = append(prompts, prompt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read prompts: %w", err)
	}
	return prompts, nil
}

func capLimit(limit int) int {
	if limit <= 0 {
		return 0
	}
	if limit > historyResultCap {
		return historyResultCap
	}
	return limit
}

// normalizePrompt is the canonical stored form: CRLF/CR folded to LF, trailing
// whitespace stripped from every line, outer whitespace trimmed, so terminal
// padding does not create byte-distinct duplicates.
func normalizePrompt(prompt string) string {
	prompt = strings.ReplaceAll(prompt, "\r\n", "\n")
	prompt = strings.ReplaceAll(prompt, "\r", "\n")
	lines := strings.Split(prompt, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t\v\f")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// ftsMatchExpression builds the MATCH expression: every whitespace-delimited
// term as one quoted prefix phrase of its letter/digit runs, phrases ANDed.
func ftsMatchExpression(query string) (string, bool) {
	var phrases []string
	for _, term := range strings.Fields(query) {
		tokens := alnumRuns(term)
		if len(tokens) == 0 {
			continue
		}
		phrases = append(phrases, `"`+strings.Join(tokens, " ")+`"*`)
	}
	if len(phrases) == 0 {
		return "", false
	}
	return strings.Join(phrases, " "), true
}

func alnumRuns(term string) []string {
	var runs []string
	var current strings.Builder
	flush := func() {
		if current.Len() > 0 {
			runs = append(runs, current.String())
			current.Reset()
		}
	}
	for _, r := range term {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			current.WriteRune(r)
			continue
		}
		flush()
	}
	flush()
	return runs
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}
