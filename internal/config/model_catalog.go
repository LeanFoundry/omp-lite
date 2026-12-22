package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ModelCatalogFile is the name of omp-lite's model catalog in LiteDir. It is
// generated from omp's bundled catalog by scripts/gen-models-catalog.ts and
// ships beside the binary, so it can be refreshed without a rebuild.
const ModelCatalogFile = "models.json"

// ModelCatalogPath is the catalog location for a home directory.
func ModelCatalogPath(home string) string {
	return filepath.Join(LiteDir(home), ModelCatalogFile)
}

// ModelCatalog is a parsed models.json.
type ModelCatalog struct {
	Version     int                       `json:"version"`
	GeneratedAt string                    `json:"generatedAt"`
	Source      string                    `json:"source"`
	Providers   map[string][]catalogModel `json:"providers"`
	// References and Aliases map a lowercase model id (or scoped-id suffix
	// alias) to the "provider/id" of the model omp prices it like.
	References map[string]string `json:"references"`
	Aliases    map[string]string `json:"aliases"`
	// Suffixes are trailing markers stripped from an id before retrying.
	Suffixes []string `json:"suffixes"`
	// Logins is the /login API-key provider list; absent in catalogs
	// generated before it existed.
	Logins []LoginProvider `json:"logins"`
	// CustomProviders are the providers omp serves through provider-specific
	// code its generic transports lack (a credential exchange, request
	// headers); absent in catalogs generated before it existed.
	CustomProviders []string `json:"customProviders"`
	// EnvKeys maps a provider id to the environment variables omp reads its
	// API key from, in omp's order; absent in catalogs generated before it
	// existed.
	EnvKeys map[string][]string `json:"envKeys"`
	// APIRoutes maps a provider id to omp's api-routes table, which assigns
	// a transport to each model id live discovery returns; absent in catalogs
	// generated before it existed.
	APIRoutes map[string]CatalogRoutes `json:"apiRoutes"`
	// DiscoverySeeds maps a provider id to the authored seed model ids that
	// stay listed when an authoritative live roster replaces the catalog.
	DiscoverySeeds map[string][]string `json:"discoverySeeds"`
}

// CatalogRoutes is one provider's api-routes table.
type CatalogRoutes struct {
	Default string         `json:"default"`
	Routes  []CatalogRoute `json:"routes"`
}

// CatalogRoute assigns API to the ids it matches exactly or by prefix.
type CatalogRoute struct {
	API    string   `json:"api"`
	Exact  []string `json:"exact"`
	Prefix []string `json:"prefix"`
}

// RouteAPI ports omp's apiRouteFor: the api of the first route whose exact
// ids or prefixes (case-sensitive) match id, else the table's default. ok is
// false when the catalog has no table for provider or no route and no default
// applies.
func (c *ModelCatalog) RouteAPI(provider, id string) (api string, ok bool) {
	if c == nil {
		return "", false
	}
	table, found := c.APIRoutes[provider]
	if !found {
		return "", false
	}
	for _, route := range table.Routes {
		if containsString(route.Exact, id) {
			return route.API, true
		}
		for _, prefix := range route.Prefix {
			if strings.HasPrefix(id, prefix) {
				return route.API, true
			}
		}
	}
	return table.Default, table.Default != ""
}

type catalogModel struct {
	ID            string           `json:"id"`
	Name          string           `json:"name"`
	API           string           `json:"api"`
	BaseURL       string           `json:"baseUrl"`
	Reasoning     bool             `json:"reasoning"`
	Thinking      *catalogThinking `json:"thinking"`
	Input         []string         `json:"input"`
	Cost          CostConfig       `json:"cost"`
	ContextWindow int              `json:"contextWindow"`
	MaxTokens     int              `json:"maxTokens"`
	PricingStatus string           `json:"pricingStatus"`

	pricing Pricing // the longContext and timeBased tiers of cost, and pricingStatus
}

// UnmarshalJSON also keeps the cost tiers CostConfig has no field for.
func (m *catalogModel) UnmarshalJSON(data []byte) error {
	type plain catalogModel
	aux := struct {
		*plain
		Cost struct {
			CostConfig
			LongContext json.RawMessage `json:"longContext"`
			TimeBased   json.RawMessage `json:"timeBased"`
		} `json:"cost"`
	}{plain: (*plain)(m)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	m.Cost = aux.Cost.CostConfig
	m.pricing = Pricing{Status: m.PricingStatus, LongContext: aux.Cost.LongContext, TimeBased: aux.Cost.TimeBased}
	return nil
}

type catalogThinking struct {
	Mode         string   `json:"mode"`
	Efforts      []string `json:"efforts"`
	DefaultLevel string   `json:"defaultLevel"`
	// RequiresEffort marks a model whose thinking cannot be turned off.
	RequiresEffort bool `json:"requiresEffort"`
}

// LoadModelCatalog reads a models.json file.
func LoadModelCatalog(path string) (*ModelCatalog, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cat ModelCatalog
	if err := json.Unmarshal(data, &cat); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if cat.Version != 1 {
		return nil, fmt.Errorf("%s: unsupported catalog version %d", path, cat.Version)
	}
	return &cat, nil
}

// SetCatalog supplies the model catalog loaded by the caller (config never
// reads it itself). Resolve uses its providers for providers and models absent
// from models.yml, and its references to fill in the price and limits of a
// configured model that declares none, as omp does for custom models. A nil
// catalog leaves models.yml as the only source.
func (c *Config) SetCatalog(cat *ModelCatalog) {
	c.modelCatalog = cat
	c.catalog = map[string][]ModelConfig{}
	c.unsupported = c.unsupported[:0]
	c.refreshUnsupported()
	if cat == nil {
		return
	}
	for provider, entries := range cat.Providers {
		c.catalog[provider] = catalogModels(entries)
		c.recordCatalogUnsupported(provider)
	}
}

func catalogModels(entries []catalogModel) []ModelConfig {
	models := make([]ModelConfig, 0, len(entries))
	for _, entry := range entries {
		if entry.ID == "" {
			continue
		}
		models = append(models, entry.modelConfig())
	}
	return models
}

func (entry catalogModel) modelConfig() ModelConfig {
	m := ModelConfig{
		ID:            entry.ID,
		Name:          entry.Name,
		API:           entry.API,
		Reasoning:     entry.Reasoning,
		ContextWindow: entry.ContextWindow,
		MaxTokens:     entry.MaxTokens,
		baseURL:       entry.BaseURL,
		Cost:          entry.Cost,
		Pricing:       entry.pricing,
	}
	if entry.Input != nil {
		m.Input = append([]string(nil), entry.Input...)
	}
	if entry.Thinking != nil {
		m.Thinking = &ThinkingConfig{
			Mode:    entry.Thinking.Mode,
			Efforts: append([]string(nil), entry.Thinking.Efforts...),
			Default: entry.Thinking.DefaultLevel,

			RequiresEffort: entry.Thinking.RequiresEffort,
		}
	}
	return m
}

// ModelCatalog returns the catalog given to SetCatalog, or nil.
func (c *Config) ModelCatalog() *ModelCatalog { return c.modelCatalog }

// CatalogModelIDs returns the catalog model ids for a provider (for doctor).
func (c *Config) CatalogModelIDs(provider string) []string {
	models := c.catalog[provider]
	ids := make([]string, 0, len(models))
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	return ids
}

// reference returns the catalog model omp would price modelID like. It
// follows omp's resolveModelReference: the id as given, then without a
// :cloud/-cloud suffix, after its last "/", with ":" as "-", lowercased and
// without a trailing marker, each looked up exactly and then as a scoped-id
// alias. Bracketed reseller tags and model-like segments are not matched.
func (c *Config) reference(modelID string) (ModelConfig, bool) {
	cat := c.modelCatalog
	if cat == nil || strings.HasPrefix(modelID, "@") {
		return ModelConfig{}, false
	}
	seen := map[string]bool{}
	queue := []string{modelID}
	for i := 0; i < len(queue); i++ {
		candidate := strings.TrimSpace(queue[i])
		if candidate == "" || seen[candidate] {
			continue
		}
		seen[candidate] = true
		key := strings.ToLower(candidate)
		ref, ok := cat.References[key]
		if !ok {
			ref, ok = cat.Aliases[key]
		}
		if ok {
			if m, found := c.catalogModel(ref); found {
				return m, true
			}
		}
		for _, suffix := range []string{":cloud", "-cloud"} {
			if strings.HasSuffix(key, suffix) {
				queue = append(queue, candidate[:len(candidate)-len(suffix)])
			}
		}
		if slash := strings.LastIndex(candidate, "/"); slash != -1 {
			queue = append(queue, candidate[slash+1:])
		}
		queue = append(queue, strings.ReplaceAll(candidate, ":", "-"), key)
		longest := 0
		for _, suffix := range cat.Suffixes {
			if strings.HasSuffix(key, suffix) && len(suffix) > longest {
				longest = len(suffix)
			}
		}
		if longest > 0 && longest < len(candidate) {
			queue = append(queue, candidate[:len(candidate)-longest])
		}
	}
	return ModelConfig{}, false
}

// catalogModel finds a "provider/id" reference in the catalog.
func (c *Config) catalogModel(ref string) (ModelConfig, bool) {
	provider, id, _ := strings.Cut(ref, "/")
	for _, m := range c.catalog[provider] {
		if m.ID == id {
			return m, true
		}
	}
	return ModelConfig{}, false
}

// recordCatalogUnsupported records configured overrides that still point a
// catalog model at an api the native transports cannot speak.
func (c *Config) recordCatalogUnsupported(provider string) {
	p, hasProvider := c.Providers[provider]
	if !hasProvider {
		return
	}
	listed := make(map[string]bool, len(p.Models))
	for _, m := range p.Models {
		listed[m.ID] = true // refreshUnsupported already reports these
	}
	ids := make([]string, 0, len(p.ModelOverrides))
	for id := range p.ModelOverrides {
		if !strings.Contains(id, "*") {
			ids = append(ids, id)
		}
	}
	for _, m := range c.catalog[provider] {
		if _, own := p.ModelOverrides[m.ID]; !own {
			ids = append(ids, m.ID)
		}
	}
	for _, id := range ids {
		override := pickOverride(p, id)
		if listed[id] || override == nil {
			continue
		}
		effective := applyOverride(ModelConfig{ID: id}, override)
		api := effective.API
		if api == "" {
			api = p.API
		}
		if api == "" || apiSupported(provider, api) {
			continue
		}
		c.unsupported = append(c.unsupported, UnsupportedModel{
			Provider: provider,
			Model:    id,
			API:      api,
			Reason:   "catalog model with an unsupported api override",
		})
	}
}
