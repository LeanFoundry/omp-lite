package config

import "strings"

// DiscoveredModel is one model a provider's live listing returned, as the
// model discovery package maps it. Zero values mean "not reported".
type DiscoveredModel struct {
	ID, Name, API, BaseURL string
	Reasoning              bool
	Thinking               *ThinkingConfig
	Input                  []string
	Cost                   CostConfig
	ContextWindow          int
	MaxTokens              int
}

// SetDiscovered lays a provider's discovered models over its catalog rows, as
// omp's model manager does with a live roster. A discovered model that shares
// an id with a catalog row merges into it (mergeDynamicModel); the others are
// appended. When authoritative the roster is the provider's whole catalog, so
// only the discovered ids and the catalog's discovery seeds stay. A seed is an
// authored row: it replaces a discovered row of the same id, and a non-empty
// seedBaseURL is its endpoint (omp: seeds take the configured base path).
// models.yml models still win in Resolve. It replaces an earlier call for the
// same provider, always merging against the catalog given to SetCatalog, and
// is not safe to call concurrently.
func (c *Config) SetDiscovered(provider string, models []DiscoveredModel, authoritative bool, seedBaseURL string) {
	var base []ModelConfig
	var seeds []string
	if c.modelCatalog != nil {
		base = catalogModels(c.modelCatalog.Providers[provider])
		seeds = c.modelCatalog.DiscoverySeeds[provider]
	}
	byID := make(map[string]DiscoveredModel, len(models))
	for _, d := range models {
		byID[d.ID] = d
	}
	merged := make([]ModelConfig, 0, len(base)+len(models))
	inBase := make(map[string]bool, len(base))
	for _, m := range base {
		inBase[m.ID] = true
		_, discovered := byID[m.ID]
		switch seed := containsString(seeds, m.ID); {
		case seed:
			if seedBaseURL != "" {
				m.baseURL = seedBaseURL
			}
			merged = append(merged, m)
		case discovered:
			merged = append(merged, mergeDiscovered(m, byID[m.ID]))
		case !authoritative:
			merged = append(merged, m)
		}
	}
	for _, d := range models {
		if d.ID == "" || inBase[d.ID] {
			continue
		}
		inBase[d.ID] = true
		merged = append(merged, mergeDiscovered(ModelConfig{}, byID[d.ID]))
	}
	c.catalog[provider] = merged
}

// mergeDiscovered ports omp's mergeDynamicModel for the fields omp-lite models:
// the discovered row replaces the catalog row's endpoint and fills it in where
// the listing says nothing.
func mergeDiscovered(row ModelConfig, d DiscoveredModel) ModelConfig {
	m := row
	m.ID = d.ID
	if d.API != "" {
		m.API = d.API
	}
	if d.BaseURL != "" {
		m.baseURL = d.BaseURL
	}
	name := strings.TrimSpace(d.Name)
	if name == "" || (name == d.ID && row.Name != "" && row.Name != d.ID) {
		name = row.Name
	}
	m.Name = name
	m.Reasoning = row.Reasoning || d.Reasoning
	// When the listing puts the model on another endpoint, the catalog row's
	// capabilities belong to the old one, so the listing's input stands alone.
	inputs := append(append([]string(nil), row.Input...), d.Input...)
	if d.BaseURL != "" && d.BaseURL != row.baseURL {
		inputs = d.Input
	}
	m.Input = []string{"text"}
	for _, in := range inputs {
		if in == "image" {
			m.Input = []string{"text", "image"}
			break
		}
	}
	m.Cost = CostConfig{
		Input:      preferPositive(d.Cost.Input, row.Cost.Input),
		Output:     preferPositive(d.Cost.Output, row.Cost.Output),
		CacheRead:  preferPositive(d.Cost.CacheRead, row.Cost.CacheRead),
		CacheWrite: preferPositive(d.Cost.CacheWrite, row.Cost.CacheWrite),
	}
	if m.Cost != row.Cost {
		m.Pricing.Status = ""
	}
	m.ContextWindow = preferLimit(d.ContextWindow, row.ContextWindow)
	m.MaxTokens = preferLimit(d.MaxTokens, row.MaxTokens)
	switch {
	case d.Thinking != nil:
		m.Thinking = &ThinkingConfig{Mode: d.Thinking.Mode, Efforts: append([]string(nil), d.Thinking.Efforts...), Default: d.Thinking.Default,
			RequiresEffort: d.Thinking.RequiresEffort || (row.Thinking != nil && row.Thinking.RequiresEffort)}
	case row.Thinking != nil:
		m.Thinking = row.Thinking
	}
	return m
}

// preferPositive is omp's preferDiscoveryCost: a zero price means "not
// reported", so the catalog's wins.
func preferPositive(discovered, fallback float64) float64 {
	if discovered > 0 {
		return discovered
	}
	return fallback
}

// preferLimit is omp's preferDiscoveryLimit: a missing limit, or the 4096
// many listings report for an unknown one, yields to a larger catalog value.
func preferLimit(discovered, fallback int) int {
	if discovered <= 0 || (discovered == 4096 && fallback > discovered) {
		return fallback
	}
	return discovered
}
