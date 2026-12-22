package loop

import (
	"fmt"
	"strings"
	"sync/atomic"

	"omp-lite/internal/config"
	"omp-lite/internal/provider"
)

// ModelSwitcher walks the configured role chain. Next returns false when the
// failure is not retryable or the chain is exhausted; every skipped entry is
// recorded for doctor output.
type ModelSwitcher interface {
	Current() config.ResolvedModel
	Next(err error) (config.ResolvedModel, bool)
	// Reset returns to the primary model; a turn calls it first so one
	// transient failure does not pin later turns to a fallback.
	Reset()
}

// ModelChain is the ordered model walk for one role. The first entry is the
// serving model; Next advances only for a classified retryable failure.
//
// Ordering is deliberate:
//  1. explicit modelRoles entries for the role, in configuration order;
//  2. implicit session candidates (enabledModels), which only apply when the
//     role did not pin that model;
//  3. retry.fallbackChains entries, in configuration order.
//
// An explicit model override replaces the role list. It gains fallbacks only
// from a chain configured for that selector (or its model/provider key), never
// from the role's or the default chain.
type ModelChain struct {
	cfg     *config.Config
	models  []config.ResolvedModel
	index   atomic.Int32 // Next writes on the turn goroutine, Current is read by the UI
	skipped []string
}

var _ ModelSwitcher = (*ModelChain)(nil)

// NewModelChain resolves the role (or override) into an ordered chain.
func NewModelChain(cfg *config.Config, role, override string) (*ModelChain, error) {
	if cfg == nil {
		return nil, fmt.Errorf("model chain: nil config")
	}
	role = normalizeChainRole(role)
	override = strings.TrimSpace(override)

	builder := &chainBuilder{cfg: cfg, seen: map[string]bool{}, skippedSeen: map[string]bool{}}
	if override != "" {
		if err := builder.buildOverride(override); err != nil {
			return nil, err
		}
	} else {
		if err := builder.buildRole(role); err != nil {
			return nil, err
		}
	}
	if len(builder.models) == 0 {
		if override != "" {
			return nil, fmt.Errorf("model chain: no usable model for override %q", override)
		}
		return nil, fmt.Errorf("model chain: no usable model for role %q", role)
	}
	return &ModelChain{cfg: cfg, models: builder.models, skipped: builder.skipped}, nil
}

// Current is the serving model.
func (c *ModelChain) Current() config.ResolvedModel {
	if c == nil {
		return config.ResolvedModel{}
	}
	i := int(c.index.Load())
	if i < 0 || i >= len(c.models) {
		return config.ResolvedModel{}
	}
	return c.models[i]
}

// Next advances to the next model when err is retryable and a fallback
// remains. Non-retryable failures leave the chain untouched.
func (c *ModelChain) Next(err error) (config.ResolvedModel, bool) {
	if c == nil || len(c.models) == 0 || int(c.index.Load())+1 >= len(c.models) {
		return config.ResolvedModel{}, false
	}
	if c.cfg != nil && !c.cfg.Retry.ModelFallback {
		return config.ResolvedModel{}, false
	}
	if !provider.Retryable(err) {
		return config.ResolvedModel{}, false
	}
	return c.models[c.index.Add(1)], true
}

// Reset makes the primary model the serving one again.
func (c *ModelChain) Reset() {
	if c != nil {
		c.index.Store(0)
	}
}

// Skipped lists selectors the chain could not resolve, in discovery order.
// Doctor output uses it; the value never contains a credential.
func (c *ModelChain) Skipped() []string {
	if c == nil {
		return nil
	}
	return append([]string(nil), c.skipped...)
}

type chainBuilder struct {
	cfg         *config.Config
	models      []config.ResolvedModel
	seen        map[string]bool
	skipped     []string
	skippedSeen map[string]bool
}

func (b *chainBuilder) add(model config.ResolvedModel) {
	if model.Key == "" || b.seen[model.Key] {
		return
	}
	b.seen[model.Key] = true
	b.models = append(b.models, model)
}

func (b *chainBuilder) skip(key, _ string) {
	key = strings.TrimSpace(key)
	if key == "" || b.skippedSeen[key] {
		return
	}
	b.skippedSeen[key] = true
	b.skipped = append(b.skipped, key)
}

func (b *chainBuilder) buildRole(role string) error {
	// 1. Explicit role entries, in their configured order. A pattern that
	// cannot resolve is skipped so one stale entry does not disable the role.
	for _, pattern := range splitSelectors(b.cfg.ModelRoles[role]) {
		model, err := b.cfg.Resolve(pattern)
		if err != nil {
			b.skip(pattern, err.Error())
			continue
		}
		b.add(model)
	}

	// An unset role still has documented inheritance (for example smol and
	// slow follow default). Resolve it as the implicit role candidate.
	if len(b.models) == 0 {
		model, err := b.cfg.ResolveRole(role)
		if err != nil {
			b.skip(role, err.Error())
		} else {
			b.add(model)
		}
	}

	// 2. Implicit session candidates (enabledModels) follow the explicit role
	// entries. They widen the chain; they never replace a pinned role model.
	for _, selector := range b.cfg.EnabledModels {
		model, err := b.cfg.Resolve(selector)
		if err != nil {
			b.skip(selector, err.Error())
			continue
		}
		b.add(model)
	}

	// 3. Configured fallbacks, in configuration order.
	primary := config.ResolvedModel{}
	if len(b.models) > 0 {
		primary = b.models[0]
	}
	for _, key := range roleChainKeys(b.cfg, role, primary) {
		for _, entry := range b.cfg.Retry.FallbackChains[key] {
			model, err := b.cfg.Resolve(entry)
			if err != nil {
				b.skip(entry, err.Error())
				continue
			}
			b.add(model)
		}
	}
	return nil
}

// roleChainKeys mirrors the documented chain-key precedence: the role itself,
// the default chain for an unconfigured role, then the primary model, its
// provider/model key and the provider wildcard.
func roleChainKeys(cfg *config.Config, role string, primary config.ResolvedModel) []string {
	var keys []string
	if _, ok := cfg.Retry.FallbackChains[role]; ok {
		keys = append(keys, role)
	} else if role != "default" {
		if _, ok := cfg.Retry.FallbackChains["default"]; ok {
			keys = append(keys, "default")
		}
	}
	if primary.Provider != "" && primary.Model != "" {
		keys = append(keys,
			primary.Key,
			primary.Provider+"/"+primary.Model,
			primary.Provider+"/*",
		)
	}
	seen := make(map[string]bool, len(keys))
	out := keys[:0]
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, key)
	}
	return out
}

func (b *chainBuilder) buildOverride(override string) error {
	primary, err := b.cfg.Resolve(override)
	if err != nil {
		return fmt.Errorf("model chain: override %q: %w", override, err)
	}
	b.add(primary)

	for _, key := range overrideChainKeys(override, primary) {
		for _, entry := range b.cfg.Retry.FallbackChains[key] {
			model, resolveErr := b.cfg.Resolve(entry)
			if resolveErr != nil {
				b.skip(entry, resolveErr.Error())
				continue
			}
			b.add(model)
		}
	}
	return nil
}

// overrideChainKeys lists the fallback-chain keys an explicit override may
// use, most specific first. The role/default keys are intentionally absent:
// an override without its own configured chain must stay a single model.
func overrideChainKeys(override string, primary config.ResolvedModel) []string {
	keys := []string{override}
	if role := overrideRole(override); role != "" {
		keys = append(keys, role)
	}
	keys = append(keys,
		primary.Key,
		primary.Provider+"/"+primary.Model,
		primary.Provider+"/*",
	)
	seen := make(map[string]bool, len(keys))
	out := keys[:0]
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, key)
	}
	return out
}

func overrideRole(override string) string {
	if override == "*" {
		return "default"
	}
	if strings.HasPrefix(override, "@") || strings.HasPrefix(override, "pi/") {
		return normalizeChainRole(override)
	}
	return ""
}

func normalizeChainRole(role string) string {
	role = strings.TrimSpace(role)
	if role == "" || role == "*" {
		return "default"
	}
	role = strings.TrimPrefix(role, "@")
	role = strings.TrimPrefix(role, "pi/")
	return role
}

func splitSelectors(value string) []string {
	var out []string
	for _, part := range strings.Split(value, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
