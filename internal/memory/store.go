package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// Retain stores one fact. Normalized duplicate text in the same scope and
// project updates the existing row's text, tags, source and updated_at instead
// of inserting a second row. Credential-looking text is refused with
// ErrSecret; empty, oversized and over-long text are refused too.
func (s *Store) Retain(ctx context.Context, fact Fact) (RetainResult, error) {
	text := normalizeFactText(fact.Text)
	if text == "" {
		return RetainResult{}, ErrEmptyText
	}
	if len(text) > MaxFactBytes || strings.Count(text, "\n")+1 > MaxFactLines {
		return RetainResult{}, fmt.Errorf("%w: %d bytes, %d lines (max %d bytes, %d lines)",
			ErrTooLarge, len(text), strings.Count(text, "\n")+1, MaxFactBytes, MaxFactLines)
	}
	if kind, found := DetectSecret(text); found {
		return RetainResult{}, fmt.Errorf("%w: looks like %s", ErrSecret, kind)
	}
	for _, field := range append([]string{fact.Source}, fact.Tags...) {
		if kind, found := DetectSecret(field); found {
			return RetainResult{}, fmt.Errorf("%w: source or tag looks like %s", ErrSecret, kind)
		}
	}
	scope, err := normalizeScope(fact.Scope)
	if err != nil {
		return RetainResult{}, err
	}
	project := ""
	if scope == ScopeProject {
		project = strings.TrimSpace(fact.Project)
		if project == "" {
			return RetainResult{}, ErrProjectRequired
		}
	}
	tags := normalizeTags(fact.Tags)
	tagText := strings.Join(tags, ",")
	source := clip(strings.TrimSpace(fact.Source), maxSourceLen)
	hash := normalizedHash(text)

	now := s.now().UnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RetainResult{}, fmt.Errorf("memory: retain: %w", err)
	}
	defer tx.Rollback()

	var (
		id        int64
		createdAt int64
		updatedAt int64
	)
	err = tx.QueryRowContext(ctx,
		`SELECT id, created_at, updated_at FROM facts WHERE scope = ? AND project_key = ? AND hash = ?`,
		scope, project, hash).Scan(&id, &createdAt, &updatedAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		result, execErr := tx.ExecContext(ctx,
			`INSERT INTO facts (scope, project_key, text, hash, tags, source, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			scope, project, text, hash, tagText, source, now, now)
		if execErr != nil {
			return RetainResult{}, fmt.Errorf("memory: retain: %w", execErr)
		}
		if id, err = result.LastInsertId(); err != nil {
			return RetainResult{}, fmt.Errorf("memory: retain: %w", err)
		}
		createdAt, updatedAt = now, now
		if err := tx.Commit(); err != nil {
			return RetainResult{}, fmt.Errorf("memory: retain: %w", err)
		}
		return RetainResult{ID: id, Inserted: true, CreatedAt: fromMillis(createdAt), UpdatedAt: fromMillis(updatedAt)}, nil
	case err != nil:
		return RetainResult{}, fmt.Errorf("memory: retain: %w", err)
	}

	// A repeat retain must be observable through updated_at even when two
	// calls land in the same millisecond.
	if now <= updatedAt {
		now = updatedAt + 1
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE facts SET text = ?, tags = ?, source = ?, updated_at = ? WHERE id = ?`,
		text, tagText, source, now, id); err != nil {
		return RetainResult{}, fmt.Errorf("memory: retain: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return RetainResult{}, fmt.Errorf("memory: retain: %w", err)
	}
	return RetainResult{ID: id, Inserted: false, CreatedAt: fromMillis(createdAt), UpdatedAt: fromMillis(now)}, nil
}

// Recall returns ranked facts matching q. Every snippet is redacted for
// credential material. An empty query returns no hits and no error. When the
// MATCH expression finds nothing, an exact substring fallback recalls
// identifiers whose punctuation FTS5 tokenizes apart. A positive BudgetBytes
// caps the summed snippet bytes; the last hit is clipped to fit.
func (s *Store) Recall(ctx context.Context, q Query) ([]Hit, error) {
	text := strings.TrimSpace(q.Text)
	if text == "" {
		return nil, nil
	}
	scope, err := normalizeScope(q.Scope)
	if err != nil {
		return nil, err
	}
	limit := normalizeLimit(q.Limit)
	project := strings.TrimSpace(q.Project)
	tags, err := queryTags(q.Tags)
	if err != nil {
		return nil, err
	}

	var hits []Hit
	if terms := queryTerms(text); len(terms) > 0 {
		hits, err = s.searchFTS(ctx, ftsExpression(terms), scope, project, tags, MaxRecallLimit*4)
		if err != nil {
			return nil, err
		}
		hits = rankByCoverage(terms, hits, limit)
	}
	// The substring fallback serves one-word queries with punctuation or
	// digits (identifiers such as "!!" or "v2.0.0-rc1"); plain words stay with
	// the word search, so "hi" does not match "history".
	if len(hits) == 0 && !strings.ContainsFunc(text, unicode.IsSpace) && strings.ContainsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) }) {
		hits, err = s.searchLike(ctx, text, scope, project, tags, limit)
		if err != nil {
			return nil, err
		}
	}
	return applyBudget(hits, q.BudgetBytes), nil
}

// Recent returns the newest facts, most recently updated first, for callers
// that synthesize context without a search query (reflect). It obeys the same
// scope isolation, tag filter and byte budget as Recall.
func (s *Store) Recent(ctx context.Context, q Query) ([]Hit, error) {
	scope, err := normalizeScope(q.Scope)
	if err != nil {
		return nil, err
	}
	limit := normalizeLimit(q.Limit)
	project := strings.TrimSpace(q.Project)
	tags, err := queryTags(q.Tags)
	if err != nil {
		return nil, err
	}

	where, args := scopeWhere(scope, project)
	tagWhere, tagArgs := tagWhere(tags)
	args = append(args, tagArgs...)
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx,
		`SELECT f.id, f.scope, f.project_key, f.text, f.tags, f.source, f.created_at, f.updated_at
		 FROM facts AS f
		 WHERE `+where+tagWhere+`
		 ORDER BY f.updated_at DESC, f.id DESC
		 LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("memory: recent: %w", err)
	}
	defer rows.Close()
	var hits []Hit
	for rows.Next() {
		hit, scanErr := scanFact(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		hit.Snippet, hit.Truncated = clipFact(hit.Text)
		hits = append(hits, redactHit(hit))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memory: recent: %w", err)
	}
	return applyBudget(hits, q.BudgetBytes), nil
}

// Forget deletes the rows the filter names and reports how many were removed.
func (s *Store) Forget(ctx context.Context, filter ForgetFilter) (int64, error) {
	if filter.ID > 0 {
		result, err := s.db.ExecContext(ctx, `DELETE FROM facts WHERE id = ?`, filter.ID)
		if err != nil {
			return 0, fmt.Errorf("memory: forget: %w", err)
		}
		return result.RowsAffected()
	}
	scope, err := normalizeScope(filter.Scope)
	if err != nil {
		return 0, fmt.Errorf("memory: forget needs an id, a scope or all: %w", err)
	}
	if scope == ScopeGlobal {
		result, err := s.db.ExecContext(ctx, `DELETE FROM facts WHERE scope = 'global'`)
		if err != nil {
			return 0, fmt.Errorf("memory: forget: %w", err)
		}
		return result.RowsAffected()
	}
	project := strings.TrimSpace(filter.Project)
	if project == "" {
		return 0, ErrProjectRequired
	}
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM facts WHERE scope = 'project' AND project_key = ?`, project)
	if err != nil {
		return 0, fmt.Errorf("memory: forget: %w", err)
	}
	return result.RowsAffected()
}

// ForgetAll deletes every fact. It exists for test resets and for an explicit
// user wipe; callers that want targeted deletion use Forget.
func (s *Store) ForgetAll(ctx context.Context) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("memory: forget all: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `DELETE FROM facts`)
	if err != nil {
		return 0, fmt.Errorf("memory: forget all: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("memory: forget all: %w", err)
	}
	// AUTOINCREMENT keeps a high-water mark; reset it so a wiped store starts
	// at id 1 again.
	if _, err := tx.ExecContext(ctx, `DELETE FROM sqlite_sequence WHERE name = 'facts'`); err != nil {
		return 0, fmt.Errorf("memory: forget all: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("memory: forget all: %w", err)
	}
	return deleted, nil
}

// PromptContext returns an advisory block of recalled facts for project (the
// process working directory when empty), or "" when nothing matches or budget
// is not positive. The block is bounded by budget bytes and never contains a
// raw transcript: only stored facts, one line each.
func (s *Store) PromptContext(ctx context.Context, project, query string, budget int) (string, error) {
	if budget <= 0 || strings.TrimSpace(query) == "" {
		return "", nil
	}
	project = strings.TrimSpace(project)
	if project == "" {
		if cwd, err := os.Getwd(); err == nil {
			project = filepath.Clean(cwd)
		}
	}
	hits, err := s.Recall(ctx, Query{
		Text:        query,
		Scope:       ScopeProject,
		Project:     project,
		Limit:       DefaultRecallLimit,
		BudgetBytes: budget,
	})
	if err != nil {
		return "", err
	}
	if len(hits) == 0 {
		return "", nil
	}

	const (
		header = "<memory-context>\nAdvisory facts recalled from native memory; they may be stale or unrelated. Verify before relying on them.\n"
		footer = "</memory-context>"
	)
	if budget <= len(header)+len(footer) {
		return "", nil
	}
	var b strings.Builder
	b.Grow(budget)
	b.WriteString(header)
	for _, hit := range hits {
		body := strings.ReplaceAll(oneLine(hit.Snippet), "<", "&lt;") // a fact cannot forge the block's tags
		if body == "" {
			continue
		}
		line := "- [" + hit.Scope + "] " + body + "\n"
		if b.Len()+len(line)+len(footer) > budget {
			break
		}
		b.WriteString(line)
	}
	if b.Len() == len(header) {
		return "", nil
	}
	b.WriteString(footer)
	return b.String(), nil
}

func scanFact(rows *sql.Rows) (Hit, error) {
	var (
		hit       Hit
		project   string
		tags      string
		createdAt int64
		updatedAt int64
	)
	if err := rows.Scan(&hit.ID, &hit.Scope, &project, &hit.Text, &tags, &hit.Source, &createdAt, &updatedAt); err != nil {
		return Hit{}, fmt.Errorf("memory: scan fact: %w", err)
	}
	hit.Project = project
	hit.Tags = splitTags(tags)
	hit.CreatedAt = fromMillis(createdAt)
	hit.UpdatedAt = fromMillis(updatedAt)
	return hit, nil
}

// redactHit removes credential-looking text from what a caller can display.
// Retain already refuses such text; this is defense in depth for rows written
// by another build or process.
func redactHit(hit Hit) Hit {
	hit.Text = RedactSecrets(hit.Text)
	hit.Snippet = RedactSecrets(hit.Snippet)
	hit.Source = RedactSecrets(hit.Source)
	for i, tag := range hit.Tags {
		hit.Tags[i] = RedactSecrets(tag)
	}
	return hit
}

func fromMillis(ms int64) time.Time {
	return time.UnixMilli(ms).UTC()
}
