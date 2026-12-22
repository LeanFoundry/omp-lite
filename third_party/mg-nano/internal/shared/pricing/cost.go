package pricing

import (
	"errors"
	"slices"
	"strings"
	"time"
)

// Usage is what one call consumed. Token classes are disjoint: Input counts
// uncached input only and Reasoning counts reasoning tokens that are not in
// Output.
type Usage struct {
	Input        int64
	Output       int64
	Reasoning    int64
	CacheRead    int64
	CacheWrite5m int64
	CacheWrite1h int64
	// Units counts non-token units by rate key (Request, Image, AudioInput,
	// AudioOutput, Character, Query, WebSearch).
	Units map[string]float64
}

// PromptTokens is the total prompt size that prompt_tokens_over compares
// against: uncached input plus cache reads and writes.
func (u Usage) PromptTokens() int64 {
	return u.Input + u.CacheRead + u.CacheWrite5m + u.CacheWrite1h
}

// Context carries the request facts the conditions of a rate set test.
type Context struct {
	// ServiceTier is "", priority, flex or batch.
	ServiceTier string
	// Start is the request start time, which the window condition tests: a
	// call is priced by the windows it started in. A zero Start is in no
	// window.
	Start time.Time
	// Size is the requested image size as WxH and Quality the requested image
	// quality, as the client sent them ("" when it named none: the size
	// conditions then see DefaultSize and the quality conditions
	// DefaultQuality). They are compared case-insensitively.
	Size    string
	Quality string
}

// Breakdown is the cost of one call.
type Breakdown struct {
	// Components maps a rate key to its cost, for every class with usage and a rate.
	Components map[string]float64
	Total      float64
	// Tier is the name of the matched rate set, empty for the base set.
	Tier string
	// Unpriced lists, sorted, the classes that had usage but no rate and no
	// fallback rate, so their cost is not in Total.
	Unpriced []string
}

// Cost prices usage with the first rate set of doc whose condition matches.
// Reasoning falls back to the output rate, and cache reads and writes to the
// input rate, when the set does not list them.
func Cost(doc *Document, usage Usage, ctx Context) (Breakdown, error) {
	if doc == nil || len(doc.RateSets) == 0 || doc.UnitTokens <= 0 {
		return Breakdown{}, errors.New("pricing: no usable price document")
	}
	set := match(doc, usage, ctx)
	if set == nil {
		return Breakdown{}, errors.New("pricing: no rate set matches and the document has no base set")
	}
	b := Breakdown{Components: map[string]float64{}, Tier: set.Name}
	unit := float64(doc.UnitTokens)
	tokens := []struct {
		class    string
		count    int64
		fallback string
	}{
		{Input, usage.Input, ""},
		{Output, usage.Output, ""},
		{Reasoning, usage.Reasoning, Output},
		{CacheRead, usage.CacheRead, Input},
		{CacheWrite5m, usage.CacheWrite5m, Input},
		{CacheWrite1h, usage.CacheWrite1h, Input},
	}
	for _, t := range tokens {
		if t.count == 0 {
			continue
		}
		rate, ok := set.Rates[t.class]
		if !ok && t.fallback != "" {
			rate, ok = set.Rates[t.fallback]
		}
		if !ok {
			b.Unpriced = append(b.Unpriced, t.class)
			continue
		}
		b.add(t.class, float64(t.count)*rate/unit)
	}
	for _, class := range unitClasses {
		count := usage.Units[class]
		if count == 0 {
			continue
		}
		rate, ok := set.Rates[class]
		if !ok {
			b.Unpriced = append(b.Unpriced, class)
			continue
		}
		b.add(class, count*rate)
	}
	slices.Sort(b.Unpriced)
	return b, nil
}

func (b *Breakdown) add(class string, cost float64) {
	b.Components[class] = cost
	b.Total += cost
}

// match returns the first rate set whose condition holds, or nil.
func match(doc *Document, usage Usage, ctx Context) *RateSet {
	prompt := usage.PromptTokens()
	size := strings.ToLower(strings.TrimSpace(ctx.Size))
	if size == "" {
		size = DefaultSize
	}
	quality := strings.ToLower(strings.TrimSpace(ctx.Quality))
	if quality == "" {
		quality = DefaultQuality
	}
	for i := range doc.RateSets {
		rs := &doc.RateSets[i]
		w := rs.When
		if w.empty() {
			return rs
		}
		if w.PromptTokensOver != nil && prompt <= *w.PromptTokensOver {
			continue
		}
		if w.ServiceTier != "" && w.ServiceTier != ctx.ServiceTier {
			continue
		}
		if w.Window != "" && !doc.Windows[w.Window].Contains(ctx.Start) {
			continue
		}
		if w.Size != "" && w.Size != size {
			continue
		}
		if w.Quality != "" && w.Quality != quality {
			continue
		}
		return rs
	}
	return nil
}
