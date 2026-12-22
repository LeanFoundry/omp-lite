package modeldiscovery

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"omp-lite/internal/config"
)

// Strategy is omp's ModelRefreshStrategy.
type Strategy int

const (
	// Offline applies cached rosters and never fetches.
	Offline Strategy = iota
	// OnlineIfUncached fetches when no usable cached roster exists.
	OnlineIfUncached
	// Online always fetches.
	Online
)

const (
	// cacheTTL is omp's DEFAULT_CACHE_TTL_MS.
	cacheTTL = 2 * time.Hour
	// retryAfter is omp's NON_AUTHORITATIVE_RETRY_MS: how long a roster written
	// after a failed or empty fetch stands before the next fetch.
	retryAfter = 5 * time.Minute
	// providerTimeout bounds one provider's fetch.
	providerTimeout = 15 * time.Second
	// cacheWriteTimeout bounds one cache write.
	cacheWriteTimeout = 5 * time.Second
)

// Options configure Refresh.
type Options struct {
	Strategy Strategy
	// Providers limits the run to these table ids; empty means the whole table.
	Providers []string
	// Key returns provider's API key. ok is false when there is none to use;
	// a provider that requires one is then not fetched.
	Key func(ctx context.Context, provider string) (key string, ok bool)
	// AgentDir holds omp's models.db and lite/models-cache.db.
	AgentDir string
	// HTTP is the client for /models requests; nil means a 10 s timeout client.
	HTTP *http.Client
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// NoApply refreshes the cache without calling SetDiscovered.
	NoApply bool
}

// Result is one provider's outcome.
type Result struct {
	Provider string
	// Source is "cache" or "live" when the provider has models, else "".
	Source string
	// Models is the roster applied to the config.
	Models []config.DiscoveredModel
	// Err is a failed fetch, or a skipped one that needs the user to act
	// (Skipped is then set); the cached roster, if any, was still applied.
	Err error
	// Skipped marks a provider that was not fetched because omp-lite cannot map
	// its listing (commandcode without an api route table).
	Skipped bool

	// prune is whether the roster replaces the catalog's models (omp's payload
	// authoritative bit); seedBase is the base path of the provider's seed rows.
	prune    bool
	seedBase string
}

// Refresh discovers the models of the table's providers, applies them to cfg
// with SetDiscovered (from this goroutine, after all fetches finish) and
// returns one Result per provider in table order. Providers run concurrently.
// Cache trouble never fails a provider.
func Refresh(ctx context.Context, cfg *config.Config, opts Options) []Result {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	hc := opts.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: fetchTimeout}
	}
	var selected []Provider
	for _, p := range Providers {
		if len(opts.Providers) == 0 || containsID(opts.Providers, p.ID) {
			selected = append(selected, p)
		}
	}
	c := openCache(opts.AgentDir)
	defer c.close()

	results := make([]Result, len(selected))
	var wg sync.WaitGroup
	for i, p := range selected {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = refreshProvider(ctx, cfg, c, hc, now, opts, p)
		}()
	}
	wg.Wait()
	if !opts.NoApply {
		for i, p := range selected {
			if r := results[i]; r.Source != "" {
				cfg.SetDiscovered(p.ID, r.Models, r.prune && p.Authoritative, r.seedBase)
			}
		}
	}
	return results
}

func containsID(list []string, id string) bool {
	for _, v := range list {
		if v == id {
			return true
		}
	}
	return false
}

func shouldFetch(strategy Strategy, row *cachedRow, now time.Time) bool {
	switch strategy {
	case Offline:
		return false
	case Online:
		return true
	}
	if row == nil {
		return true
	}
	age := now.Sub(time.UnixMilli(row.UpdatedAt))
	if age < 0 || age > cacheTTL {
		return true
	}
	return !row.Authoritative && age >= retryAfter
}

func refreshProvider(ctx context.Context, cfg *config.Config, c *cache, hc *http.Client, now func() time.Time, opts Options, p Provider) Result {
	res := Result{Provider: p.ID}
	base := p.BaseURL
	if configured := cfg.Providers[p.ID].BaseURL; configured != "" {
		base = configured
	}
	row := c.read(ctx, p.ID, base, now())
	if p.ID == "commandcode" {
		res.seedBase, _ = commandCodeURLs(base)
	}
	useCached := func() {
		if row != nil {
			res.Source, res.Models, res.prune = "cache", row.Models, row.Prune
		}
	}
	if !shouldFetch(opts.Strategy, row, now()) {
		useCached()
		return res
	}
	var key string
	if opts.Key != nil {
		key, _ = opts.Key(ctx, p.ID)
	}
	if p.RequiresKey && key == "" {
		useCached()
		return res
	}
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, providerTimeout)
	defer cancel()
	// The cache write must outlive the fetch's deadline and a caller that
	// cancels once the roster has arrived.
	write := func(row cachedRow) {
		wctx, wcancel := context.WithTimeout(context.WithoutCancel(caller), cacheWriteTimeout)
		defer wcancel()
		_ = c.write(wctx, p.ID, row)
	}
	var models []config.DiscoveredModel
	var err error
	if p.ID == "commandcode" {
		models, err = fetchCommandCode(ctx, hc, base, key, cfg.ModelCatalog())
	} else {
		models, err = fetchGeneric(ctx, hc, base, key)
	}
	if err != nil {
		res.Err = redact(err.Error(), key)
		if err == errNoRoutes {
			res.Skipped = true
		}
		if row != nil && !res.Skipped && caller.Err() == nil {
			// Keep the prior roster, and its say over pruning, as a snapshot
			// that is not fresh-authoritative, so it backs off for retryAfter.
			write(cachedRow{Models: row.Models, UpdatedAt: now().UnixMilli(), Prune: row.Prune})
		}
		useCached()
		return res
	}
	// A successful roster, empty or not, is the provider's whole catalog, as
	// in omp. An empty one is not pinned as fresh-authoritative, so the retry
	// that recovers a transient empty response stays short (omp #6620).
	res.Source, res.Models, res.prune = "live", models, true
	write(cachedRow{Models: models, UpdatedAt: now().UnixMilli(), Authoritative: len(models) > 0, Prune: true})
	// While omp's row is fresh, later listings resolve to it (it carries
	// limits and ladders omp-lite cannot compute), so refresh applies it too.
	if omp := c.readOmp(ctx, p.ID); omp != nil && !shouldFetch(OnlineIfUncached, omp, now()) {
		res.Models, res.prune = omp.Models, omp.Prune
	}
	return res
}

func redact(msg, key string) error {
	if len(key) >= 8 {
		msg = strings.ReplaceAll(msg, key, "********")
	}
	return errors.New(msg)
}
