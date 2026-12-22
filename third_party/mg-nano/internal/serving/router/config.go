package router

import (
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// pattern is one wildcard model group, such as "openai/*". Deployments whose
// groups are the same text share an entry.
type pattern struct {
	group string
	// literal is the number of characters outside the wildcards; the pattern
	// with the most literal text matches first.
	literal int
	re      *regexp.Regexp
	deps    []*settings.Deployment
}

// config is everything the router derives from one settings version.
type config struct {
	v *settings.Version

	patterns []*pattern
	// teamPatterns holds each team's TeamPublicName wildcards.
	teamPatterns map[string][]*pattern
	// wildcardIDs are the ids of deployments of a wildcard group. They serve
	// many models, so a failure on one model must not cool them down.
	wildcardIDs map[string]bool
}

// number reads a numeric setting: int, int64, float64, json.Number (bodies
// are decoded with UseNumber) or a numeric string.
func number(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	}
	return 0, false
}

// seconds reads a duration setting: a number of seconds or a duration string
// such as "30s".
func seconds(v any) (float64, bool) {
	if f, ok := number(v); ok {
		return f, true
	}
	if s, ok := v.(string); ok {
		d, err := time.ParseDuration(strings.TrimSpace(s))
		return d.Seconds(), err == nil
	}
	return 0, false
}

// duration converts seconds to a Duration, saturating instead of
// overflowing.
func duration(seconds float64) time.Duration {
	d := seconds * float64(time.Second)
	switch {
	case d >= math.MaxInt64:
		return time.Duration(math.MaxInt64)
	case d <= math.MinInt64:
		return time.Duration(math.MinInt64)
	}
	return time.Duration(d)
}

// buildConfig reads a settings version.
func buildConfig(v *settings.Version) *config {
	cfg := &config{
		v:            v,
		teamPatterns: map[string][]*pattern{},
		wildcardIDs:  map[string]bool{},
	}
	for _, d := range v.Deployments {
		if strings.Contains(d.Group, "*") {
			cfg.wildcardIDs[d.ID] = true
			cfg.patterns = addPattern(cfg.patterns, d.Group, d)
		}
		if team := d.Info.TeamID; team != "" && strings.Contains(d.Info.TeamPublicName, "*") {
			cfg.teamPatterns[team] = addPattern(cfg.teamPatterns[team], d.Info.TeamPublicName, d)
		}
	}
	sortPatterns(cfg.patterns)
	for _, list := range cfg.teamPatterns {
		sortPatterns(list)
	}
	return cfg
}

// addPattern adds d to the entry for name, creating it when missing.
func addPattern(list []*pattern, name string, d *settings.Deployment) []*pattern {
	for _, p := range list {
		if p.group == name {
			p.deps = append(p.deps, d)
			return list
		}
	}
	parts := strings.Split(name, "*")
	literal := 0
	for i := range parts {
		literal += len(parts[i])
		parts[i] = regexp.QuoteMeta(parts[i])
	}
	re := regexp.MustCompile("(?s)^" + strings.Join(parts, "(.*)") + "$")
	return append(list, &pattern{group: name, literal: literal, re: re, deps: []*settings.Deployment{d}})
}

// sortPatterns puts the most specific pattern first: the one with the most
// literal text. Ties keep insertion order.
func sortPatterns(list []*pattern) {
	sort.SliceStable(list, func(i, j int) bool { return list[i].literal > list[j].literal })
}
