package config

import (
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Provider-level models.yml keys the native subset understands.
var providerKeys = map[string]bool{
	"baseUrl": true, "api": true, "auth": true, "apiKey": true,
	"models": true, "modelOverrides": true,
}

// Ignored provider-level keys (wire shaping the native subset does not use).
var providerIgnored = map[string]bool{
	"headers": true, "authHeader": true, "disableStrictTools": true,
	"discovery": true, "type": true, "transport": true, "compat": true,
	"requestMetadata": true, "guardrailIdentifier": true,
	"remoteCompaction": true, "modelSettings": true, "providerIcons": true,
}

// Model-level keys the native subset understands.
var modelKeys = map[string]bool{
	"id": true, "api": true, "reasoning": true, "thinking": true,
	"input": true, "contextWindow": true, "maxTokens": true, "cost": true,
}

var modelIgnored = map[string]bool{
	"name": true, "maxContextWindow": true, "compat": true,
	"headers": true, "supportsTools": true, "voice": true,
	"speechFormats": true, "imageInputDecoder": true, "imageCountBudget": true,
	"snapcompact": true, "tokenizer": true, "omitMaxOutputTokens": true,
	"cost": false,
}

func applyModelsDoc(cfg *Config, file string, root *yaml.Node) error {
	pairs, err := mappingPairs(root)
	if err != nil {
		return fmt.Errorf("config: %s: %w", file, err)
	}
	for _, p := range pairs {
		if p.key != "providers" {
			cfg.recordUnknown(file, p.key, "unsupported models.yml section (ignored)")
			continue
		}
		if isNullNode(p.val) {
			continue
		}
		providers, err := mappingPairs(p.val)
		if err != nil {
			return fmt.Errorf("config: %s: providers: %w", file, err)
		}
		for _, entry := range providers {
			if err := applyProvider(cfg, file, entry.key, entry.val); err != nil {
				return err
			}
		}
	}
	return nil
}

func applyProvider(cfg *Config, file, name string, n *yaml.Node) error {
	provider := cfg.Providers[name]
	if provider.ModelOverrides == nil {
		provider.ModelOverrides = map[string]ModelOverride{}
	}
	if isNullNode(n) {
		cfg.Providers[name] = provider
		return nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: providers.%s: %w", file, name, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "baseUrl":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: providers.%s.baseUrl: %w", file, name, err)
			}
			provider.BaseURL = strings.TrimSpace(v)
		case "api":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: providers.%s.api: %w", file, name, err)
			}
			provider.API = strings.TrimSpace(v)
		case "auth":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: providers.%s.auth: %w", file, name, err)
			}
			provider.Auth = strings.TrimSpace(v)
		case "apiKey":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: providers.%s.apiKey: %w", file, name, err)
			}
			provider.APIKey = strings.TrimSpace(v)
		case "models":
			if isNullNode(p.val) {
				provider.Models = nil
				continue
			}
			if p.val.Kind != yaml.SequenceNode {
				return fmt.Errorf("config: %s: providers.%s.models: expected a list", file, name)
			}
			models := make([]ModelConfig, 0, len(p.val.Content))
			for i, item := range p.val.Content {
				m, err := parseModel(file, name, i, item)
				if err != nil {
					cfg.recordSkipped(file, fmt.Sprintf("providers.%s.models[%d]", name, i), err)
					continue
				}
				models = append(models, m)
			}
			provider.Models = models
		case "modelOverrides":
			if isNullNode(p.val) {
				provider.ModelOverrides, provider.wildcards = map[string]ModelOverride{}, nil
				continue
			}
			entries, err := mappingPairs(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: providers.%s.modelOverrides: %w", file, name, err)
			}
			for _, e := range entries {
				override, err := parseOverride(file, name, e.key, e.val)
				if err != nil {
					cfg.recordSkipped(file, "providers."+name+".modelOverrides."+e.key, err)
					continue
				}
				existing, seen := provider.ModelOverrides[e.key]
				if !seen && strings.Contains(e.key, "*") {
					provider.wildcards = append(provider.wildcards, e.key)
				}
				provider.ModelOverrides[e.key] = mergeOverride(existing, override)
			}
		default:
			if providerIgnored[p.key] {
				cfg.recordUnknown(file, "providers."+name+"."+p.key, "unsupported provider key (ignored)")
				continue
			}
			cfg.recordUnknown(file, "providers."+name+"."+p.key, "unknown provider key (ignored)")
		}
	}
	cfg.Providers[name] = provider
	return nil
}

// recordSkipped reports a models.yml entry that does not parse; the rest of the
// file still loads.
func (c *Config) recordSkipped(file, path string, err error) {
	reason := strings.TrimPrefix(err.Error(), "config: "+file+": "+path)
	c.recordUnknown(file, path, "invalid, skipped: "+strings.TrimLeft(reason, ".: "))
}

// skippedModels names provider's invalid models.yml models for a "not found"
// error, as the missing model may be one of them.
func (c *Config) skippedModels(provider string) string {
	var skipped []string
	for _, entry := range c.unknown {
		if strings.Contains(entry, ":providers."+provider+".models[") {
			skipped = append(skipped, entry)
		}
	}
	if len(skipped) == 0 {
		return ""
	}
	return "; " + strings.Join(skipped, "; ")
}

func parseModel(file, provider string, index int, n *yaml.Node) (ModelConfig, error) {
	var m ModelConfig
	path := fmt.Sprintf("providers.%s.models[%d]", provider, index)
	if isNullNode(n) || n.Kind != yaml.MappingNode {
		return m, fmt.Errorf("config: %s: %s: expected a mapping", file, path)
	}
	pairs, _ := mappingPairs(n)
	for _, p := range pairs {
		switch p.key {
		case "id":
			v, err := decodeString(p.val)
			if err != nil || strings.TrimSpace(v) == "" {
				return m, fmt.Errorf("config: %s: %s.id: required non-empty string", file, path)
			}
			m.ID = strings.TrimSpace(v)
		case "name":
			v, err := decodeString(p.val)
			if err != nil {
				return m, fmt.Errorf("config: %s: %s.name: %w", file, path, err)
			}
			m.Name = strings.TrimSpace(v)
		case "api":
			v, err := decodeString(p.val)
			if err != nil {
				return m, fmt.Errorf("config: %s: %s.api: %w", file, path, err)
			}
			m.API = strings.TrimSpace(v)
		case "baseUrl":
			v, err := decodeString(p.val)
			if err != nil {
				return m, fmt.Errorf("config: %s: %s.baseUrl: %w", file, path, err)
			}
			m.baseURL = strings.TrimSpace(v)
		case "reasoning":
			v, err := decodeBool(p.val)
			if err != nil {
				return m, fmt.Errorf("config: %s: %s.reasoning: %w", file, path, err)
			}
			m.Reasoning = v
		case "thinking":
			t, err := parseThinking(file, path+".thinking", p.val)
			if err != nil {
				return m, err
			}
			m.Thinking = t
		case "input":
			list, err := decodeStrings(p.val)
			if err != nil {
				return m, fmt.Errorf("config: %s: %s.input: %w", file, path, err)
			}
			m.Input = list
		case "contextWindow":
			v, err := decodeInt(p.val)
			if err != nil || v < 0 {
				return m, fmt.Errorf("config: %s: %s.contextWindow: must be a non-negative integer", file, path)
			}
			m.ContextWindow = v
		case "maxTokens":
			v, err := decodeInt(p.val)
			if err != nil || v < 0 {
				return m, fmt.Errorf("config: %s: %s.maxTokens: must be a non-negative integer", file, path)
			}
			m.MaxTokens = v
		case "cost":
			cost, err := parseCost(p.val)
			if err != nil {
				return m, fmt.Errorf("config: %s: %s.cost: %w", file, path, err)
			}
			m.Cost = cost
		default:
			if modelIgnored[p.key] {
				continue
			}
			// Recorded from the Config, but parseModel has no Config handle;
			// unknown model keys are non-behavioral metadata here.
		}
	}
	if m.ID == "" {
		return m, fmt.Errorf("config: %s: %s: id is required", file, path)
	}
	return m, nil
}

func parseThinking(file, path string, n *yaml.Node) (*ThinkingConfig, error) {
	if isNullNode(n) {
		return nil, nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return nil, fmt.Errorf("config: %s: %s: %w", file, path, err)
	}
	t := &ThinkingConfig{}
	for _, p := range pairs {
		switch p.key {
		case "mode":
			v, err := decodeString(p.val)
			if err != nil {
				return nil, fmt.Errorf("config: %s: %s.mode: %w", file, path, err)
			}
			t.Mode = strings.TrimSpace(v)
		case "efforts":
			list, err := decodeStrings(p.val)
			if err != nil {
				return nil, fmt.Errorf("config: %s: %s.efforts: %w", file, path, err)
			}
			t.Efforts = list
		case "defaultLevel":
			v, err := decodeString(p.val)
			if err != nil {
				return nil, fmt.Errorf("config: %s: %s.defaultLevel: %w", file, path, err)
			}
			t.Default = strings.TrimSpace(v)
		case "requiresEffort":
			v, err := decodeBool(p.val)
			if err != nil {
				return nil, fmt.Errorf("config: %s: %s.requiresEffort: %w", file, path, err)
			}
			t.RequiresEffort = v
		default:
			// future keys are not behavior-changing here.
		}
	}
	return t, nil
}

func parseCost(n *yaml.Node) (CostConfig, error) {
	var cost CostConfig
	if isNullNode(n) {
		return cost, nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return cost, err
	}
	for _, p := range pairs {
		var dst *float64
		switch p.key {
		case "input":
			dst = &cost.Input
		case "output":
			dst = &cost.Output
		case "cacheRead":
			dst = &cost.CacheRead
		case "cacheWrite":
			dst = &cost.CacheWrite
		default:
			continue
		}
		if isNullNode(p.val) {
			continue
		}
		if err := p.val.Decode(dst); err != nil {
			return cost, fmt.Errorf("%s: expected a number", p.key)
		}
	}
	return cost, nil
}

func parseOverride(file, provider, id string, n *yaml.Node) (ModelOverride, error) {
	var o ModelOverride
	path := fmt.Sprintf("providers.%s.modelOverrides.%s", provider, id)
	if isNullNode(n) {
		return o, nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return o, fmt.Errorf("config: %s: %s: %w", file, path, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "api":
			v, err := decodeString(p.val)
			if err != nil {
				return o, fmt.Errorf("config: %s: %s.api: %w", file, path, err)
			}
			o.API = &v
		case "input":
			list, err := decodeStrings(p.val)
			if err != nil {
				return o, fmt.Errorf("config: %s: %s.input: %w", file, path, err)
			}
			o.Input = &list
		case "contextWindow":
			v, err := decodeInt(p.val)
			if err != nil {
				return o, fmt.Errorf("config: %s: %s.contextWindow: %w", file, path, err)
			}
			o.ContextWindow = &v
		case "maxTokens":
			v, err := decodeInt(p.val)
			if err != nil {
				return o, fmt.Errorf("config: %s: %s.maxTokens: %w", file, path, err)
			}
			o.MaxTokens = &v
		case "reasoning":
			v, err := decodeBool(p.val)
			if err != nil {
				return o, fmt.Errorf("config: %s: %s.reasoning: %w", file, path, err)
			}
			o.Reasoning = &v
		case "thinking":
			t, err := parseThinking(file, path+".thinking", p.val)
			if err != nil {
				return o, err
			}
			o.Thinking = t
		case "cost":
			cost, err := parseCost(p.val)
			if err != nil {
				return o, fmt.Errorf("config: %s: %s.cost: %w", file, path, err)
			}
			o.Cost = &cost
		default:
			// name/compat/name-like metadata is not behavior-changing here.
		}
	}
	return o, nil
}

func mergeOverride(base, next ModelOverride) ModelOverride {
	if next.API != nil {
		base.API = next.API
	}
	if next.Input != nil {
		base.Input = next.Input
	}
	if next.ContextWindow != nil {
		base.ContextWindow = next.ContextWindow
	}
	if next.MaxTokens != nil {
		base.MaxTokens = next.MaxTokens
	}
	if next.Reasoning != nil {
		base.Reasoning = next.Reasoning
	}
	if next.Thinking != nil {
		base.Thinking = next.Thinking
	}
	if next.Cost != nil {
		base.Cost = next.Cost
	}
	return base
}

// applyOverride patches a model's effective fields. The input is not mutated.
func applyOverride(m ModelConfig, o *ModelOverride) ModelConfig {
	if o == nil {
		return m
	}
	if o.API != nil {
		m.API = *o.API
	}
	if o.Input != nil {
		m.Input = append([]string(nil), (*o.Input)...)
	}
	if o.ContextWindow != nil {
		m.ContextWindow = *o.ContextWindow
	}
	if o.MaxTokens != nil {
		m.MaxTokens = *o.MaxTokens
	}
	if o.Reasoning != nil {
		m.Reasoning = *o.Reasoning
	}
	if o.Thinking != nil {
		m.Thinking = o.Thinking
	}
	if o.Cost != nil {
		m.Cost = *o.Cost
		m.Pricing = Pricing{}
	}
	return m
}

// Resolve resolves "provider/model[:effort]", "*" or "@role" against
// configured providers, then the catalog supplied by SetCatalog.
func (c *Config) Resolve(key string) (ResolvedModel, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return ResolvedModel{}, fmt.Errorf("config: empty model selector")
	}
	if key == "*" || strings.HasPrefix(key, "@") || strings.HasPrefix(key, "pi/") {
		role := strings.TrimPrefix(strings.TrimPrefix(key, "@"), "pi/")
		if key == "*" {
			role = "default"
		}
		role, level := splitThinkingSuffix(role)
		model, err := c.ResolveRole(role)
		if err != nil {
			return ResolvedModel{}, err
		}
		if level != "" {
			model, err = c.withThinking(model, level, true)
		}
		return model, err
	}

	base, level := splitThinkingSuffix(key)
	provider, modelID, ok := strings.Cut(base, "/")
	if !ok || provider == "" || modelID == "" {
		return ResolvedModel{}, fmt.Errorf("config: model selector %q must be \"provider/model[:effort]\"", key)
	}
	model, err := c.resolveProviderModel(provider, modelID)
	if err != nil {
		return ResolvedModel{}, err
	}
	if level != "" {
		model, err = c.withThinking(model, level, true)
	}
	return model, err
}

// PickerModel is one selectable row of the interactive model picker.
type PickerModel struct {
	Provider      string
	Model         string
	Name          string // display name; empty = model id
	ContextWindow int    // tokens; 0 = unknown
	Cost          CostConfig
	Efforts       []string // supported thinking efforts; empty = no level to pick
	Thinking      string   // the level the model starts with; empty = off
	// RequiresEffort marks a model that has no "off" level.
	RequiresEffort bool
}

// PickerModels lists every model Resolve can resolve from a configured
// provider: its models.yml models, then its catalog models, inside the
// enabledModels scope. A provider only the catalog defines joins when
// available accepts it (nil accepts none); a models.yml provider is always
// listed. Providers come in name order. Models whose api has no native
// transport fail to resolve and are left out.
func (c *Config) PickerModels(available func(provider string) bool) []PickerModel {
	providers := make([]string, 0, len(c.Providers))
	for name := range c.Providers {
		providers = append(providers, name)
	}
	if available != nil {
		for name := range c.catalog {
			if _, configured := c.Providers[name]; !configured && available(name) {
				providers = append(providers, name)
			}
		}
	}
	sort.Strings(providers)
	var out []PickerModel
	for _, provider := range providers {
		for _, id := range c.modelIDs(provider) {
			if !c.inScope(provider, id) {
				continue
			}
			resolved, err := c.resolveProviderModel(provider, id)
			if err != nil {
				continue
			}
			ladder := modelThinking(c, resolved)
			out = append(out, PickerModel{
				Provider:      provider,
				Model:         id,
				Name:          resolved.Name,
				ContextWindow: resolved.ContextWindow,
				Cost:          resolved.Cost,
				Efforts:       thinkingEfforts(ladder),
				Thinking:      resolved.Thinking,

				RequiresEffort: ladder != nil && ladder.RequiresEffort,
			})
		}
	}
	return out
}

// modelIDs lists a provider's model ids: its models.yml models, then its
// catalog models, without repeats.
func (c *Config) modelIDs(provider string) []string {
	seen := map[string]bool{}
	var ids []string
	for _, list := range [][]ModelConfig{c.Providers[provider].Models, c.catalog[provider]} {
		for _, m := range list {
			if !seen[m.ID] {
				seen[m.ID] = true
				ids = append(ids, m.ID)
			}
		}
	}
	return ids
}

// ListedModel is one row of `omp-lite models`.
type ListedModel struct {
	Provider      string
	ID            string
	Name          string // the model id when none is configured
	ContextWindow int    // tokens; 0 = unknown
	MaxTokens     int    // tokens; 0 = unknown
	Reasoning     bool
	Efforts       []string // supported thinking efforts; empty = none
	Input         []string
	Cost          CostConfig
	Pricing       Pricing
}

// ListedModels lists every model Resolve can resolve from a provider that
// available accepts, models.yml and catalog providers alike, in provider-name
// order. enabledModels does not scope it: that setting narrows model cycling,
// not what a provider offers. Models whose api has no native transport fail to
// resolve and are left out.
func (c *Config) ListedModels(available func(provider string) bool) []ListedModel {
	names := map[string]bool{}
	for name := range c.Providers {
		names[name] = true
	}
	for name := range c.catalog {
		names[name] = true
	}
	providers := make([]string, 0, len(names))
	for name := range names {
		providers = append(providers, name)
	}
	sort.Strings(providers)
	var out []ListedModel
	for _, provider := range providers {
		if !available(provider) {
			continue
		}
		for _, id := range c.modelIDs(provider) {
			resolved, err := c.resolveProviderModel(provider, id)
			if err != nil {
				continue
			}
			name := resolved.Name
			if name == "" {
				name = id
			}
			out = append(out, ListedModel{
				Provider:      provider,
				ID:            id,
				Name:          name,
				ContextWindow: resolved.ContextWindow,
				MaxTokens:     resolved.MaxTokens,
				Reasoning:     resolved.Reasoning,
				Efforts:       thinkingEfforts(modelThinking(c, resolved)),
				Input:         resolved.Input,
				Cost:          resolved.Cost,
				Pricing:       resolved.Pricing,
			})
		}
	}
	return out
}

func (c *Config) resolveProviderModel(provider, modelID string) (ResolvedModel, error) {
	p, hasProvider := c.Providers[provider]
	var match ModelConfig
	found := false
	fromCatalog := false
	for _, m := range p.Models {
		if m.ID == modelID {
			match = m
			found = true
			break
		}
	}
	if !found {
		for _, m := range c.catalog[provider] {
			if m.ID == modelID {
				match = m
				found = true
				fromCatalog = true
				break
			}
		}
	}
	if !found {
		if !hasProvider && len(c.catalog[provider]) == 0 {
			return ResolvedModel{}, fmt.Errorf("config: provider %q is not defined in models.yml or the model catalog", provider)
		}
		return ResolvedModel{}, fmt.Errorf("config: model %q not found for provider %q%s", modelID, provider, c.skippedModels(provider))
	}
	effective := applyOverride(match, pickOverride(p, modelID))
	if effective.Cost == (CostConfig{}) || effective.ContextWindow == 0 || effective.MaxTokens == 0 {
		if ref, ok := c.reference(modelID); ok {
			if effective.Cost == (CostConfig{}) {
				effective.Cost = ref.Cost
				effective.Pricing = ref.Pricing
			}
			if effective.ContextWindow == 0 {
				effective.ContextWindow = ref.ContextWindow
			}
			if effective.MaxTokens == 0 {
				effective.MaxTokens = ref.MaxTokens
			}
		}
	}

	api := effective.API
	if api == "" {
		api = p.API
	}
	if api == "" {
		return ResolvedModel{}, fmt.Errorf("config: model %q has no api configured", provider+"/"+modelID)
	}
	if !apiSupported(provider, api) {
		return ResolvedModel{}, fmt.Errorf("config: model %q uses api %q, which the native transports do not support (%s do, without OAuth)", provider+"/"+modelID, api, supportedAPIList())
	}
	baseURL := effective.baseURL
	if baseURL == "" || (fromCatalog && p.BaseURL != "") {
		baseURL = p.BaseURL
	}
	if baseURL == "" && !hasProvider {
		baseURL = ""
	}
	thinking := c.pickThinking(effective, "")
	return ResolvedModel{
		Key:           modelKey(provider, modelID, thinking),
		Provider:      provider,
		Model:         modelID,
		Name:          effective.Name,
		Thinking:      thinking,
		Reasoning:     effective.Reasoning,
		API:           api,
		BaseURL:       baseURL,
		APIKey:        p.APIKey,
		Input:         effectiveInput(effective.Input),
		ContextWindow: effective.ContextWindow,
		MaxTokens:     effective.MaxTokens,
		Cost:          effective.Cost,
		Pricing:       effective.Pricing,
	}, nil
}

// pickThinking chooses the thinking level for a model: an explicit level wins;
// otherwise config defaultThinkingLevel when the model supports it; otherwise
// the model's own declared default. A model that requires an effort never gets
// "off" or no level.
func (c *Config) pickThinking(m ModelConfig, explicit string) string {
	level := c.configuredThinking(m, explicit)
	if m.Reasoning && (level == "" || level == "off") {
		return requiredEffort(m.Thinking, level)
	}
	return level
}

// requiredEffort is what level ("off" or none) becomes on a model with t's
// ladder: level itself when thinking can be off, else the model's default
// effort, or its lowest one.
func requiredEffort(t *ThinkingConfig, level string) string {
	if t == nil || !t.RequiresEffort {
		return level
	}
	if t.Default != "" && t.Default != "off" {
		return t.Default
	}
	for _, effort := range []string{"minimal", "low", "medium", "high", "xhigh", "max"} {
		if containsString(t.Efforts, effort) {
			return effort
		}
	}
	return level
}

func (c *Config) configuredThinking(m ModelConfig, explicit string) string {
	if explicit != "" {
		return explicit
	}
	if !m.Reasoning {
		return ""
	}
	efforts := thinkingEfforts(m.Thinking)
	level := c.DefaultThinking
	if level == "auto" || level == "inherit" {
		level = ""
	}
	if level == "off" || (level != "" && (len(efforts) == 0 || containsString(efforts, level))) {
		return level
	}
	if m.Thinking != nil && m.Thinking.Default != "" {
		return m.Thinking.Default
	}
	return ""
}

func (c *Config) withThinking(model ResolvedModel, level string, explicit bool) (ResolvedModel, error) {
	if !thinkingLevels[level] {
		return ResolvedModel{}, fmt.Errorf("config: unknown thinking level %q for %s", level, model.Key)
	}
	ladder := modelThinking(c, model)
	efforts := thinkingEfforts(ladder)
	if explicit && level != "off" && level != "auto" && level != "inherit" && !model.Reasoning {
		return ResolvedModel{}, fmt.Errorf("config: model %s/%s does not support thinking (level %q)", model.Provider, model.Model, level)
	}
	if explicit && level != "off" && level != "auto" && level != "inherit" && len(efforts) > 0 && !containsString(efforts, level) {
		return ResolvedModel{}, fmt.Errorf("config: model %s/%s does not support thinking level %q (efforts: %s)", model.Provider, model.Model, level, strings.Join(efforts, ", "))
	}
	if level == "off" {
		level = requiredEffort(ladder, level)
	}
	model.Thinking = level
	model.Key = modelKey(model.Provider, model.Model, level)
	return model, nil
}

func modelThinking(c *Config, model ResolvedModel) *ThinkingConfig {
	p := c.Providers[model.Provider]
	var match ModelConfig
	found := false
	for _, m := range p.Models {
		if m.ID == model.Model {
			match = m
			found = true
			break
		}
	}
	if !found {
		for _, m := range c.catalog[model.Provider] {
			if m.ID == model.Model {
				match = m
				found = true
				break
			}
		}
	}
	if !found {
		return nil
	}
	effective := applyOverride(match, pickOverride(p, model.Model))
	return effective.Thinking
}

// matchesOverrideKey matches id against a modelOverrides key whose "*" stands
// for any run of characters, "/" included (omp's matchesModelOverrideKey).
func matchesOverrideKey(key, id string) bool {
	parts := strings.Split(key, "*")
	head, tail := parts[0], parts[len(parts)-1]
	if len(id) < len(head)+len(tail) || !strings.HasPrefix(id, head) || !strings.HasSuffix(id, tail) {
		return false
	}
	rest := id[len(head) : len(id)-len(tail)]
	for _, part := range parts[1 : len(parts)-1] {
		at := strings.Index(rest, part)
		if at < 0 {
			return false
		}
		rest = rest[at+len(part):]
	}
	return true
}

// pickOverride is the override of model id: every matching wildcard key in file
// order, with the model's own key on top; nil when no key matches.
func pickOverride(p ProviderConfig, id string) *ModelOverride {
	var layered ModelOverride
	found := false
	for _, key := range p.wildcards {
		if matchesOverrideKey(key, id) {
			layered, found = mergeOverride(layered, p.ModelOverrides[key]), true
		}
	}
	if own, ok := p.ModelOverrides[id]; ok {
		layered, found = mergeOverride(layered, own), true
	}
	if !found {
		return nil
	}
	return &layered
}

func thinkingEfforts(t *ThinkingConfig) []string {
	if t == nil {
		return nil
	}
	return t.Efforts
}

func effectiveInput(in []string) []string {
	if len(in) == 0 {
		return []string{"text"}
	}
	return append([]string(nil), in...)
}

func modelKey(provider, model, thinking string) string {
	key := provider + "/" + model
	if thinking != "" {
		key += ":" + thinking
	}
	return key
}

// splitThinkingSuffix splits a selector like provider/model:high.
func splitThinkingSuffix(selector string) (base, level string) {
	i := strings.LastIndexByte(selector, ':')
	if i < 0 {
		return selector, ""
	}
	candidate := selector[i+1:]
	if !thinkingLevels[candidate] {
		return selector, ""
	}
	return selector[:i], candidate
}

func containsString(list []string, value string) bool {
	for _, v := range list {
		if v == value {
			return true
		}
	}
	return false
}
