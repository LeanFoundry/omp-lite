package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// searchFTS runs the FTS5 MATCH query with the scope and tag filters. bm25
// ranks the text column first and tags far behind, so a tag match alone cannot
// outrank a text match.
func (s *Store) searchFTS(ctx context.Context, expression, scope, project string, tags []string, limit int) ([]Hit, error) {
	where, args := scopeWhere(scope, project)
	tagClause, tagArgs := tagWhere(tags)
	query := `SELECT f.id, f.scope, f.project_key, f.text, f.tags, f.source, f.created_at, f.updated_at,
			snippet(facts_fts, 0, '', '', '…', 32),
			bm25(facts_fts, 1.0, 0.2)
		FROM facts_fts
		JOIN facts AS f ON f.id = facts_fts.rowid
		WHERE facts_fts MATCH ? AND ` + where + tagClause + `
		ORDER BY bm25(facts_fts, 1.0, 0.2), f.updated_at DESC, f.id DESC
		LIMIT ?`
	params := make([]any, 0, len(args)+len(tagArgs)+2)
	params = append(params, expression)
	params = append(params, args...)
	params = append(params, tagArgs...)
	params = append(params, limit)

	rows, err := s.db.QueryContext(ctx, query, params...)
	if err != nil {
		return nil, fmt.Errorf("memory: recall: %w", err)
	}
	defer rows.Close()

	var hits []Hit
	for rows.Next() {
		var (
			hit       Hit
			tagsText  string
			snippet   string
			createdAt int64
			updatedAt int64
		)
		if err := rows.Scan(&hit.ID, &hit.Scope, &hit.Project, &hit.Text, &tagsText, &hit.Source,
			&createdAt, &updatedAt, &snippet, &hit.Rank); err != nil {
			return nil, fmt.Errorf("memory: recall: %w", err)
		}
		hit.Tags = splitTags(tagsText)
		hit.Snippet = snippet
		hit.Truncated = oneLine(snippet) != oneLine(hit.Text)
		hit.CreatedAt = fromMillis(createdAt)
		hit.UpdatedAt = fromMillis(updatedAt)
		hits = append(hits, redactHit(hit))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memory: recall: %w", err)
	}
	return hits, nil
}

// searchLike is the exact-substring fallback. FTS5 tokenizes punctuation away,
// so a query such as "!!" or one whose tokens do not match still recalls a
// stored identifier that contains it verbatim.
func (s *Store) searchLike(ctx context.Context, text, scope, project string, tags []string, limit int) ([]Hit, error) {
	where, args := scopeWhere(scope, project)
	tagClause, tagArgs := tagWhere(tags)
	query := `SELECT f.id, f.scope, f.project_key, f.text, f.tags, f.source, f.created_at, f.updated_at
		FROM facts AS f
		WHERE instr(lower(f.text), lower(?)) > 0 AND ` + where + tagClause + `
		ORDER BY f.updated_at DESC, f.id DESC
		LIMIT ?`
	params := make([]any, 0, len(args)+len(tagArgs)+2)
	params = append(params, text)
	params = append(params, args...)
	params = append(params, tagArgs...)
	params = append(params, limit)

	rows, err := s.db.QueryContext(ctx, query, params...)
	if err != nil {
		return nil, fmt.Errorf("memory: recall: %w", err)
	}
	defer rows.Close()

	var hits []Hit
	for rows.Next() {
		hit, err := scanFact(rows)
		if err != nil {
			return nil, err
		}
		hit.Snippet, hit.Truncated = clipFact(hit.Text)
		hits = append(hits, redactHit(hit))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memory: recall: %w", err)
	}
	return hits, nil
}

// scopeWhere returns the SQL filter that enforces scope isolation. A project
// recall sees its own rows plus global rows; a global recall sees global rows
// only. A project recall with no project key degrades to global-only instead
// of matching every project.
func scopeWhere(scope, project string) (string, []any) {
	if scope == ScopeGlobal || project == "" {
		return "f.scope = 'global'", nil
	}
	return "(f.scope = 'global' OR (f.scope = 'project' AND f.project_key = ?))", []any{project}
}

// tagWhere requires every requested tag (AND), matched as a whole stored tag.
func tagWhere(tags []string) (string, []any) {
	var clause strings.Builder
	args := make([]any, 0, len(tags))
	for _, tag := range tags {
		clause.WriteString(" AND instr(',' || f.tags || ',', ',' || ? || ',') > 0")
		args = append(args, tag)
	}
	return clause.String(), args
}

// applyBudget keeps ranked hits until the summed snippet bytes reach budget,
// clipping the last snippet to the remaining room and skipping one that cannot
// be clipped to fit while a shorter one still might. A non-positive budget means
// no cap.
func applyBudget(hits []Hit, budget int) []Hit {
	if budget <= 0 || len(hits) == 0 {
		return hits
	}
	const minSnippet = 32
	used := 0
	out := hits[:0]
	for _, hit := range hits {
		remaining := budget - used
		if remaining <= 0 {
			break
		}
		if len(hit.Snippet) > remaining {
			if remaining < minSnippet {
				continue
			}
			hit.Snippet = clip(hit.Snippet, remaining)
			hit.Truncated = true
		}
		used += len(hit.Snippet)
		out = append(out, hit)
		if len(hit.Snippet) >= remaining {
			break
		}
	}
	return out
}

// queryTerm is one whitespace-delimited query word as its lowercased
// letter/digit runs: written is what FTS5 is asked for, tokens is the folded
// form coverage compares. prefix lets the last run match a longer stored word.
type queryTerm struct {
	written []string
	tokens  []string
	prefix  bool
}

// queryTerms splits a query into terms, dropping common English words and
// repeats so they neither match nor count toward coverage.
func queryTerms(query string) []queryTerm {
	var terms []queryTerm
	seen := map[string]bool{}
	for _, word := range strings.Fields(strings.ToLower(query)) {
		tokens := alnumRuns(word)
		if len(tokens) == 0 || (len(tokens) == 1 && stopWords[tokens[0]]) {
			continue
		}
		// FTS5 folds what it is given by its own tables (Latin diacritics
		// only), so it gets the word unfolded, and only the same spelling is a
		// repeat.
		written := letterRuns(norm.NFC.String(word))
		key := strings.Join(written, " ")
		if seen[key] {
			continue
		}
		seen[key] = true
		terms = append(terms, queryTerm{written: written, tokens: tokens, prefix: utf8.RuneCountInString(written[len(written)-1]) >= 3})
	}
	return terms
}

// ftsExpression ORs the terms, each quoted as a phrase (prefix phrase when
// term.prefix), so FTS operators in user input stay literal text.
func ftsExpression(terms []queryTerm) string {
	phrases := make([]string, len(terms))
	for i, term := range terms {
		phrases[i] = `"` + strings.Join(term.written, " ") + `"`
		if term.prefix {
			phrases[i] += "*"
		}
	}
	return strings.Join(phrases, " OR ")
}

// coverage counts the terms that occur in a fact's text or tags, matching as
// FTS does: consecutive tokens within one column, the last one by prefix when
// term.prefix.
func coverage(terms []queryTerm, hit Hit) int {
	columns := [][]string{
		alnumRuns(strings.ToLower(hit.Text)),
		alnumRuns(strings.ToLower(strings.Join(hit.Tags, " "))),
	}
	n := 0
	for _, term := range terms {
		if slices.ContainsFunc(columns, func(words []string) bool { return hasTerm(words, term) }) {
			n++
		}
	}
	return n
}

// hasTerm reports whether term's tokens occur consecutively in words.
func hasTerm(words []string, term queryTerm) bool {
	k := len(term.tokens)
	for i := 0; i+k <= len(words); i++ {
		if slices.Equal(words[i:i+k-1], term.tokens[:k-1]) &&
			(words[i+k-1] == term.tokens[k-1] || term.prefix && strings.HasPrefix(words[i+k-1], term.tokens[k-1])) {
			return true
		}
	}
	return false
}

// rankByCoverage keeps the hits that match at least half of the terms
// (rounded up) and orders them by how many they match, bm25
// breaking ties, then cuts to limit.
func rankByCoverage(terms []queryTerm, hits []Hit, limit int) []Hit {
	need := (len(terms) + 1) / 2
	type scored struct {
		hit Hit
		n   int
	}
	var kept []scored
	for _, hit := range hits {
		if n := coverage(terms, hit); n >= need {
			kept = append(kept, scored{hit, n})
		}
	}
	slices.SortStableFunc(kept, func(a, b scored) int { return b.n - a.n })
	out := make([]Hit, 0, min(len(kept), limit))
	for _, k := range kept[:min(len(kept), limit)] {
		out = append(out, k.hit)
	}
	return out
}

// stopWords are common English words that carry no topic.
var stopWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`a about after all also am an and any are as at be been before but by can could did do does doing done for from get got had has have how i if in into is it its just like me my no not now of on or our please should so some than that the their them then there these they this to up us use using was we were what when where which while who why will with would you your
		hi hello hey thanks thank ok okay yes`) {
		stopWords[w] = true
	}
}

// alnumRuns splits term into letter/digit runs, folding diacritics (NFD,
// dropping U+0300-U+036F, then NFC). It folds more than FTS5 unicode61 does, so
// use it only to compare two texts that both went through it.
func alnumRuns(term string) []string {
	folded := strings.Map(func(r rune) rune {
		switch {
		case isDiacritic(r):
			return -1
		case r == 'ς':
			return 'σ' // FTS5 folds case, so both sigmas are one letter
		}
		return r
	}, norm.NFD.String(term))
	return letterRuns(norm.NFC.String(folded))
}

func isDiacritic(r rune) bool { return r >= 0x300 && r <= 0x36f }

// letterRuns splits term into runs of letters, digits and diacritics.
func letterRuns(term string) []string {
	return strings.FieldsFunc(term, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !isDiacritic(r)
	})
}

// normalizeFactText is the stored form: CRLF/CR folded to LF, trailing spaces
// and tabs stripped from every line, outer whitespace trimmed.
func normalizeFactText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t\v\f")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// normalizedHash is the dedupe key: case-folded, whitespace-collapsed text.
func normalizedHash(text string) string {
	folded := strings.Join(strings.Fields(strings.ToLower(text)), " ")
	sum := sha256.Sum256([]byte(folded))
	return hex.EncodeToString(sum[:])
}

func normalizeScope(scope string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", ScopeProject:
		return ScopeProject, nil
	case ScopeGlobal:
		return ScopeGlobal, nil
	default:
		return "", fmt.Errorf("%w: %q (use project or global)", ErrInvalidScope, scope)
	}
}

func normalizeLimit(limit int) int {
	if limit <= 0 {
		return DefaultRecallLimit
	}
	if limit > MaxRecallLimit {
		return MaxRecallLimit
	}
	return limit
}

// normalizeTags lowercases, trims, de-duplicates and caps tags for storage or
// filtering. The stored form is comma-joined with no spaces.
func normalizeTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(tags))
	out := make([]string, 0, len(tags))
	for _, raw := range tags {
		tag := strings.ToLower(strings.TrimSpace(raw))
		tag = clip(tag, maxTagLen)
		if tag == "" || strings.ContainsRune(tag, ',') || seen[tag] {
			continue
		}
		seen[tag] = true
		out = append(out, tag)
		if len(out) == maxTags {
			break
		}
	}
	return out
}

// queryTags normalizes a tag filter and rejects one that normalization would
// loosen: a dropped tag removes an AND clause and widens the result.
func queryTags(tags []string) ([]string, error) {
	out := normalizeTags(tags)
	wanted := make(map[string]bool, len(tags))
	for _, raw := range tags {
		if tag := clip(strings.ToLower(strings.TrimSpace(raw)), maxTagLen); tag != "" {
			wanted[tag] = true
		}
	}
	if len(wanted) != len(out) {
		return nil, fmt.Errorf("%w: tags must not contain commas, and at most %d distinct tags are allowed", ErrInvalidTags, maxTags)
	}
	return out, nil
}

func splitTags(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	parts := strings.Split(text, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// clipFact is the 240-byte one-line snippet of a stored fact and whether it
// is shorter than the fact.
func clipFact(text string) (string, bool) {
	line := oneLine(text)
	snippet := clip(line, 240)
	return snippet, snippet != line
}

// oneLine collapses all whitespace so a fact can sit on one advisory line.
func oneLine(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// clip truncates s to at most max bytes on a rune boundary, marking a cut with
// "..." inside the budget.
func clip(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	if max <= 3 {
		return runePrefix(s, max)
	}
	return runePrefix(s, max-3) + "..."
}

func runePrefix(s string, n int) string {
	if n >= len(s) {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
