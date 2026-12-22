package config

import (
	"fmt"
	"strings"
)

// builtinRoles are the roles the native subset knows by name. Custom chat
// roles are allowed through modelRoles.
var builtinRoles = map[string]bool{
	"default": true, "smol": true, "slow": true, "vision": true, "plan": true,
	"commit": true, "tiny": true, "memory": true, "task": true,
	"advisor": true, "widget": true, "image": true, "web": true,
	"speech": true, "dictation": true, "judge": true,
}

// ResolveRole resolves a role alias ("default", "@slow", "*") to its primary
// model. Roles explicitly cleared with null are an error, never a default.
func (c *Config) ResolveRole(role string) (ResolvedModel, error) {
	models, skipped, err := c.resolveRole(role)
	if err != nil {
		return ResolvedModel{}, err
	}
	if len(models) == 0 {
		return ResolvedModel{}, roleFailure(role, skipped)
	}
	return models[0], nil
}

// ResolveRoleChain returns the primary model followed by resolvable entries
// from retry.fallbackChains. Entries that fail are skipped and returned so the
// caller (doctor) can report them; they never fail the whole chain.
func (c *Config) ResolveRoleChain(role string) ([]ResolvedModel, []SkippedModel, error) {
	primary, skipped, err := c.resolveRole(role)
	if err != nil {
		return nil, skipped, err
	}
	if len(primary) == 0 {
		return nil, skipped, roleFailure(role, skipped)
	}
	models := []ResolvedModel{primary[0]}
	seen := map[string]bool{models[0].Key: true}

	for _, key := range c.chainKeys(role, models[0]) {
		for _, entry := range c.Retry.FallbackChains[key] {
			expanded := []string{entry}
			if isRoleAlias(entry) {
				patterns, err := c.rolePatterns(aliasRole(entry), map[string]bool{})
				if err != nil {
					skipped = append(skipped, SkippedModel{Key: entry, Reason: err.Error()})
					continue
				}
				expanded = patterns
			}
			_, level := splitThinkingSuffix(entry)
			for _, pattern := range expanded {
				if pattern != entry && level != "" {
					if _, has := splitThinkingSuffix(pattern); has == "" {
						pattern += ":" + level
					}
				}
				model, err := c.Resolve(pattern)
				if err != nil {
					skipped = append(skipped, SkippedModel{Key: pattern, Reason: err.Error()})
					continue
				}
				if seen[model.Key] {
					continue
				}
				seen[model.Key] = true
				models = append(models, model)
			}
		}
	}
	return models, skipped, nil
}

// chainKeys lists fallback-chain keys that apply to a role, most specific
// first: the role itself, the resolved model, then a provider wildcard.
func (c *Config) chainKeys(role string, primary ResolvedModel) []string {
	keys := []string{}
	if _, ok := c.Retry.FallbackChains[role]; ok {
		keys = append(keys, role)
	} else if role != "default" {
		if _, ok := c.Retry.FallbackChains["default"]; ok {
			keys = append(keys, "default")
		}
	}
	modelKeyNoLevel := primary.Provider + "/" + primary.Model
	for _, key := range []string{primary.Key, modelKeyNoLevel} {
		if _, ok := c.Retry.FallbackChains[key]; ok {
			keys = append(keys, key)
		}
	}
	if _, ok := c.Retry.FallbackChains[primary.Provider+"/*"]; ok {
		keys = append(keys, primary.Provider+"/*")
	}
	return dedupe(keys)
}

// resolveRole expands a role into ordered candidate selectors and resolves the
// first usable one. It records every candidate it had to skip.
func (c *Config) resolveRole(role string) ([]ResolvedModel, []SkippedModel, error) {
	role = normalizeRole(role)
	if role == "" {
		return nil, nil, fmt.Errorf("config: empty model role")
	}
	if c.roleNulls[role] {
		return nil, nil, fmt.Errorf("config: model role %q is explicitly cleared (null) in this config", role)
	}
	patterns, err := c.rolePatterns(role, map[string]bool{})
	if err != nil {
		return nil, nil, err
	}
	var models []ResolvedModel
	var skipped []SkippedModel
	scope := len(c.EnabledModels) > 0
	for _, pattern := range patterns {
		model, err := c.Resolve(pattern)
		if err != nil {
			skipped = append(skipped, SkippedModel{Key: pattern, Reason: err.Error()})
			continue
		}
		if scope && !c.inScope(model.Provider, model.Model) {
			skipped = append(skipped, SkippedModel{Key: pattern, Reason: "outside enabledModels scope"})
			continue
		}
		models = append(models, model)
	}
	if len(models) > 0 {
		return models, skipped, nil
	}
	// An unset role with an allow-list falls back to the first in-scope model.
	if len(patterns) == 0 && scope {
		for _, pattern := range c.EnabledModels {
			model, err := c.Resolve(pattern)
			if err != nil {
				skipped = append(skipped, SkippedModel{Key: pattern, Reason: err.Error()})
				continue
			}
			models = append(models, model)
			break
		}
		if len(models) == 0 {
			// Globs and bare ids are not selectors Resolve takes, so pick the
			// first model the scope lets through, as the picker lists them:
			// only from providers the user has a credential for.
			available := func(string) bool { return true }
			if c.keyAvailable != nil {
				available = c.keyAvailable()
			}
			for _, m := range c.PickerModels(available) {
				if model, err := c.resolveProviderModel(m.Provider, m.Model); err == nil {
					models, skipped = append(models, model), nil
					break
				}
			}
		}
	}
	return models, skipped, nil
}

// rolePatterns expands role aliases and inheritance into concrete selectors.
func (c *Config) rolePatterns(role string, visited map[string]bool) ([]string, error) {
	role = normalizeRole(role)
	if visited[role] {
		return nil, fmt.Errorf("config: model role alias cycle at %q", role)
	}
	next := make(map[string]bool, len(visited)+1)
	for k, v := range visited {
		next[k] = v
	}
	next[role] = true

	configured, hasConfigured := c.ModelRoles[role]
	if !hasConfigured || strings.TrimSpace(configured) == "" {
		// Documented inheritance: smol/slow inherit an explicit default; tiny
		// and widget resolve through smol; memory through tiny; advisor uses a
		// configured slow; task/vision/commit/plan inherit default.
		switch role {
		case "smol", "slow":
			if def, ok := c.ModelRoles["default"]; ok && def != "" {
				return c.expandPatternList(def, next)
			}
		case "advisor":
			if slow, ok := c.ModelRoles["slow"]; ok && slow != "" && !c.roleNulls["slow"] {
				return c.expandPatternList(slow, next)
			}
		case "tiny", "widget":
			if c.roleNulls["smol"] {
				return nil, nil
			}
			return c.rolePatterns("smol", next)
		case "memory":
			if c.roleNulls["tiny"] {
				return nil, nil
			}
			return c.rolePatterns("tiny", next)
		case "task", "vision", "commit", "plan":
			if def, ok := c.ModelRoles["default"]; ok && def != "" {
				return c.expandPatternList(def, next)
			}
		}
		return nil, nil
	}
	return c.expandPatternList(configured, next)
}

func (c *Config) expandPatternList(value string, visited map[string]bool) ([]string, error) {
	var out []string
	for _, pattern := range splitPatterns(value) {
		if !isRoleAlias(pattern) {
			out = append(out, pattern)
			continue
		}
		base, level := splitThinkingSuffix(pattern)
		alias := normalizeRole(aliasRole(base))
		if c.roleNulls[alias] {
			continue
		}
		nested, err := c.rolePatterns(alias, visited)
		if err != nil {
			return nil, err
		}
		for _, candidate := range nested {
			if _, has := splitThinkingSuffix(candidate); level != "" && has == "" {
				candidate += ":" + level
			}
			out = append(out, candidate)
		}
	}
	return out, nil
}

func normalizeRole(role string) string {
	role = strings.TrimSpace(role)
	if role == "*" {
		return "default"
	}
	role = strings.TrimPrefix(role, "@")
	role = strings.TrimPrefix(role, "pi/")
	return role
}

func aliasRole(pattern string) string {
	base, _ := splitThinkingSuffix(strings.TrimSpace(pattern))
	return base
}

func isRoleAlias(value string) bool {
	value = strings.TrimSpace(value)
	return value == "*" || strings.HasPrefix(value, "@") || strings.HasPrefix(value, "pi/")
}

func splitPatterns(value string) []string {
	var out []string
	for _, part := range strings.Split(value, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func roleFailure(role string, skipped []SkippedModel) error {
	if len(skipped) == 0 {
		return fmt.Errorf("config: no model is configured for role %q", role)
	}
	reasons := make([]string, 0, len(skipped))
	for _, s := range skipped {
		reasons = append(reasons, s.Key+": "+s.Reason)
	}
	return fmt.Errorf("config: no usable model for role %q (%s)", role, strings.Join(reasons, "; "))
}

// inScope reports whether provider/model matches the enabledModels allow-list.
func (c *Config) inScope(provider, model string) bool {
	if len(c.EnabledModels) == 0 {
		return true
	}
	full := provider + "/" + model
	for _, pattern := range c.EnabledModels {
		pattern = aliasRole(pattern)
		if globMatch(pattern, full) || (!strings.Contains(pattern, "/") && globMatch(pattern, model)) {
			return true
		}
	}
	return false
}

// globMatch matches "*" wildcards anywhere in pattern.
func globMatch(pattern, value string) bool {
	if pattern == value {
		return true
	}
	if !strings.Contains(pattern, "*") {
		return false
	}
	parts := strings.Split(pattern, "*")
	pos := 0
	for i, part := range parts {
		if part == "" {
			continue
		}
		idx := strings.Index(value[pos:], part)
		if idx < 0 {
			return false
		}
		if i == 0 && !strings.HasPrefix(pattern, "*") && idx != 0 {
			return false
		}
		pos += idx + len(part)
	}
	if !strings.HasSuffix(pattern, "*") && !strings.HasSuffix(value, parts[len(parts)-1]) {
		return false
	}
	return true
}

func dedupe(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := values[:0]
	for _, v := range values {
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}
