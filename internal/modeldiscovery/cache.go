package modeldiscovery

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"omp-lite/internal/config"
)

const (
	// ompCacheVersion is CACHE_SCHEMA_VERSION in
	// packages/catalog/src/model-cache.ts.
	ompCacheVersion = 15
	busyTimeoutMS   = 5000
)

// omp's model_cache and model_cache_freshness columns (initializeDb in
// model-cache.ts). A models.db whose tables lack one of them is not read.
var (
	ompCacheColumns = []string{
		"provider_id", "version", "materialization_policy", "updated_at", "authoritative", "static_fingerprint",
		"header_omitted_model_ids", "unrestorable_header_model_ids", "header_restore_version", "models_hash", "models",
	}
	ompFreshnessColumns = []string{
		"provider_id", "materialization_policy", "payload_updated_at", "updated_at", "authoritative",
	}
)

// cachedRow is a provider's cached roster. UpdatedAt is Unix milliseconds.
// Authoritative is the freshness bit: it decides when the roster is fetched
// again. Prune is the payload's bit: it decides whether the roster replaces the
// catalog's models, and survives a failed fetch that re-stores the roster.
type cachedRow struct {
	Models        []config.DiscoveredModel
	UpdatedAt     int64
	Authoritative bool
	Prune         bool
}

// cache reads omp's models.db (read-only, never created or changed) and reads
// and writes omp-lite's own models-cache.db.
type cache struct {
	ompPath  string
	litePath string

	omp *sql.DB // nil when models.db is absent or lacks omp's tables

	mu   sync.Mutex
	lite *sql.DB
}

// openCache opens what exists; it never fails, a cache that cannot be used
// reads as empty.
func openCache(agentDir string) *cache {
	c := &cache{
		ompPath:  filepath.Join(agentDir, "models.db"),
		litePath: filepath.Join(agentDir, "lite", "models-cache.db"),
	}
	if sqliteLinked {
		c.omp = openOmpCache(c.ompPath)
	}
	return c
}

func (c *cache) close() {
	if c.omp != nil {
		c.omp.Close()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lite != nil {
		c.lite.Close()
		c.lite = nil
	}
}

func fileDSN(path string, query url.Values) string {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: query.Encode()}
	return u.String()
}

// walMode reports whether the SQLite file at path says it is in WAL mode: the
// file format version bytes of its header (offsets 18 and 19) are 2.
func walMode(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	header := make([]byte, 20)
	if _, err := io.ReadFull(f, header); err != nil {
		return false
	}
	return header[18] == 2 || header[19] == 2
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// openOmpCache opens omp's models.db read-only, and only when the file exists
// and holds both cache tables with omp's columns. It never creates a file: a
// read-only connection to a WAL database without -wal and -shm files would
// create both and could not remove them. So such a database (nothing in a WAL
// to miss) opens immutable; with both files present (omp is running) it opens
// read-only; with only one, it is not read.
func openOmpCache(path string) *sql.DB {
	if info, err := os.Stat(path); err != nil || info.IsDir() {
		return nil
	}
	query := url.Values{}
	query.Set("mode", "ro")
	if walMode(path) {
		wal, shm := exists(path+"-wal"), exists(path+"-shm")
		switch {
		case wal != shm:
			return nil
		case !wal:
			query.Set("immutable", "1")
		}
	}
	query.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeoutMS))
	query.Add("_pragma", "query_only(1)")
	db, err := sql.Open("sqlite", fileDSN(path, query))
	if err != nil {
		return nil
	}
	db.SetMaxOpenConns(2)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !hasColumns(ctx, db, "model_cache", ompCacheColumns) || !hasColumns(ctx, db, "model_cache_freshness", ompFreshnessColumns) {
		db.Close()
		return nil
	}
	return db
}

// hasColumns reports whether table exists with at least the given columns.
func hasColumns(ctx context.Context, db *sql.DB, table string, want []string) bool {
	var n int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?", table).Scan(&n); err != nil || n != 1 {
		return false
	}
	rows, err := db.QueryContext(ctx, "SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		return false
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var name string
		if rows.Scan(&name) != nil {
			return false
		}
		got = append(got, name)
	}
	if rows.Err() != nil {
		return false
	}
	for _, column := range want {
		if !slices.Contains(got, column) {
			return false
		}
	}
	return true
}

// liteDB opens omp-lite's cache. Without create it returns nil when the file
// is absent; with it, the file and its table are created.
func (c *cache) liteDB(ctx context.Context, create bool) *sql.DB {
	if !sqliteLinked {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lite != nil {
		return c.lite
	}
	mode := "rw"
	if create {
		if err := os.MkdirAll(filepath.Dir(c.litePath), 0o755); err != nil {
			return nil
		}
		mode = "rwc"
	} else if info, err := os.Stat(c.litePath); err != nil || info.IsDir() {
		return nil
	}
	query := url.Values{}
	query.Set("mode", mode)
	query.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeoutMS))
	query.Add("_pragma", "journal_mode(WAL)")
	query.Add("_pragma", "synchronous(NORMAL)")
	db, err := sql.Open("sqlite", fileDSN(c.litePath, query))
	if err != nil {
		return nil
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS discovered_models (
		provider_id TEXT PRIMARY KEY, updated_at INTEGER NOT NULL, authoritative INTEGER NOT NULL,
		payload_authoritative INTEGER NOT NULL, models TEXT NOT NULL)`); err != nil {
		db.Close()
		return nil
	}
	c.lite = db
	return db
}

// cachedModel is a model in a cached roster: omp's field names, so the same
// parser reads omp's rows and omp-lite's. omp's compat and other keys are
// ignored. A limit of null (omp's "unknown") reads and writes as 0.
type cachedModel struct {
	ID            string                 `json:"id"`
	Name          string                 `json:"name"`
	API           string                 `json:"api"`
	Provider      string                 `json:"provider"`
	BaseURL       string                 `json:"baseUrl"`
	Reasoning     bool                   `json:"reasoning"`
	Thinking      *config.ThinkingConfig `json:"thinking,omitempty"`
	Input         []string               `json:"input"`
	Cost          config.CostConfig      `json:"cost"`
	ContextWindow *int                   `json:"contextWindow"`
	MaxTokens     *int                   `json:"maxTokens"`
}

func limitPtr(n int) *int {
	if n <= 0 {
		return nil
	}
	return &n
}

func encodeModels(provider string, models []config.DiscoveredModel) (string, error) {
	out := make([]cachedModel, 0, len(models))
	for _, m := range models {
		out = append(out, cachedModel{
			ID: m.ID, Name: m.Name, API: m.API, Provider: provider, BaseURL: m.BaseURL, Reasoning: m.Reasoning,
			Thinking: m.Thinking, Input: m.Input, Cost: m.Cost, ContextWindow: limitPtr(m.ContextWindow), MaxTokens: limitPtr(m.MaxTokens),
		})
	}
	data, err := json.Marshal(out)
	return string(data), err
}

// decodeModels reads a cached roster; a row that is not an object with an id
// is skipped. ok is false when the payload is not a JSON array.
func decodeModels(payload string) ([]config.DiscoveredModel, bool) {
	var raw []json.RawMessage
	if json.Unmarshal([]byte(payload), &raw) != nil {
		return nil, false
	}
	models := make([]config.DiscoveredModel, 0, len(raw))
	for _, item := range raw {
		var m cachedModel
		if json.Unmarshal(item, &m) != nil || m.ID == "" {
			continue
		}
		d := config.DiscoveredModel{
			ID: m.ID, Name: m.Name, API: m.API, BaseURL: m.BaseURL, Reasoning: m.Reasoning,
			Thinking: m.Thinking, Input: m.Input, Cost: m.Cost,
		}
		if m.ContextWindow != nil {
			d.ContextWindow = *m.ContextWindow
		}
		if m.MaxTokens != nil {
			d.MaxTokens = *m.MaxTokens
		}
		models = append(models, d)
	}
	return models, true
}

// fetchedFrom reports whether models come from a fetch of base: every one sits
// on it, or for commandcode on one of its two paths.
func fetchedFrom(provider, base string, models []config.DiscoveredModel) bool {
	base = strings.TrimSuffix(strings.TrimSpace(base), "/")
	other := base
	if provider == "commandcode" {
		base, other = commandCodeURLs(base)
	}
	return !slices.ContainsFunc(models, func(m config.DiscoveredModel) bool {
		return m.BaseURL != "" && m.BaseURL != base && m.BaseURL != other
	})
}

// read returns provider's cached roster, nil when there is none. omp-lite's row
// is none when it was fetched from another base than the current one. omp's row
// wins while it needs no refetch, because omp's rows carry limits and thinking
// ladders omp-lite cannot compute; otherwise the newer of the two rows wins.
func (c *cache) read(ctx context.Context, provider, base string, now time.Time) *cachedRow {
	omp := c.readOmp(ctx, provider)
	if omp != nil && !shouldFetch(OnlineIfUncached, omp, now) {
		return omp
	}
	if lite := c.readLite(ctx, provider); lite != nil && fetchedFrom(provider, base, lite.Models) && (omp == nil || lite.UpdatedAt > omp.UpdatedAt) {
		return lite
	}
	return omp
}

// readOmp ports omp's readCache for its app-<version> rows: of the provider's
// current-schema rows the newest by effective time wins (the later rowid on a tie), where a freshness
// side row replaces the payload row's time and authority while its
// payload_updated_at still names that payload (rowState in model-cache.ts).
// The side row governs freshness only: Prune is the payload row's own bit.
func (c *cache) readOmp(ctx context.Context, provider string) *cachedRow {
	if c.omp == nil {
		return nil
	}
	tx, err := c.omp.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT m.rowid, m.updated_at, m.authoritative,
		f.payload_updated_at, f.updated_at, f.authoritative
		FROM model_cache m LEFT JOIN model_cache_freshness f
		ON f.provider_id = m.provider_id AND f.materialization_policy = m.materialization_policy
		WHERE m.provider_id = ? AND m.version = ? AND m.materialization_policy LIKE 'app-%'`, provider, ompCacheVersion)
	if err != nil {
		return nil
	}
	var rowid int64
	var best *cachedRow
	for rows.Next() {
		var id, updated, auth int64
		var fPayload, fUpdated, fAuth sql.NullInt64
		if rows.Scan(&id, &updated, &auth, &fPayload, &fUpdated, &fAuth) != nil {
			continue
		}
		state := cachedRow{UpdatedAt: updated, Authoritative: auth == 1, Prune: auth == 1}
		if fUpdated.Valid && fPayload.Valid && fPayload.Int64 == updated && fAuth.Valid {
			state.UpdatedAt, state.Authoritative = fUpdated.Int64, fAuth.Int64 == 1
		}
		if best == nil || state.UpdatedAt > best.UpdatedAt || (state.UpdatedAt == best.UpdatedAt && id > rowid) {
			best, rowid = &state, id
		}
	}
	rows.Close()
	if best == nil {
		return nil
	}
	var payload string
	if tx.QueryRowContext(ctx, "SELECT models FROM model_cache WHERE rowid = ?", rowid).Scan(&payload) != nil {
		return nil
	}
	models, ok := decodeModels(payload)
	if !ok {
		return nil
	}
	best.Models = models
	return best
}

func (c *cache) readLite(ctx context.Context, provider string) *cachedRow {
	db := c.liteDB(ctx, false)
	if db == nil {
		return nil
	}
	var row cachedRow
	var auth, prune int64
	var payload string
	err := db.QueryRowContext(ctx, "SELECT updated_at, authoritative, payload_authoritative, models FROM discovered_models WHERE provider_id = ?", provider).
		Scan(&row.UpdatedAt, &auth, &prune, &payload)
	if err != nil {
		return nil
	}
	models, ok := decodeModels(payload)
	if !ok {
		return nil
	}
	row.Models, row.Authoritative, row.Prune = models, auth == 1, prune == 1
	return &row
}

// write stores provider's roster in omp-lite's cache. omp's models.db is never
// written.
func (c *cache) write(ctx context.Context, provider string, row cachedRow) error {
	payload, err := encodeModels(provider, row.Models)
	if err != nil {
		return err
	}
	db := c.liteDB(ctx, true)
	if db == nil {
		return fmt.Errorf("cache unavailable")
	}
	_, err = db.ExecContext(ctx, `INSERT OR REPLACE INTO discovered_models (provider_id, updated_at, authoritative, payload_authoritative, models)
		VALUES (?, ?, ?, ?, ?)`, provider, row.UpdatedAt, b2i(row.Authoritative), b2i(row.Prune), payload)
	return err
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
