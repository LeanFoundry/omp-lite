package stream

import (
	"encoding/json"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/shared/pricing"
)

// NormalizeServiceTier maps a provider service tier to the values price
// documents use: "priority", "flex" or "batch" (any case). Every other value,
// including "default", "auto", "standard" and "scale", is "".
func NormalizeServiceTier(tier string) string {
	switch t := strings.ToLower(strings.TrimSpace(tier)); t {
	case "priority", "flex", "batch":
		return t
	}
	return ""
}

// wireUsage is an Anthropic usage object. Pointers keep absent counters
// unknown instead of zero.
type wireUsage struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreation            *struct {
		Ephemeral5m *int64 `json:"ephemeral_5m_input_tokens"`
		Ephemeral1h *int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	ServiceTier *string `json:"service_tier"`
	// ServerToolUse counts the tool runs Anthropic executed for the
	// message; web_search_requests is cumulative over the message. Only
	// searches are priced: web_fetch_requests and code execution runs are
	// not charged beyond their tokens and are left out on purpose.
	ServerToolUse *struct {
		WebSearchRequests *int64 `json:"web_search_requests"`
	} `json:"server_tool_use"`
}

// webSearches brings the web_search unit count of u up to the count the
// object reports. The count is cumulative within a message, so a smaller or
// repeated value adds nothing; searches that did not run (zero) add no unit.
func (w *wireUsage) webSearches(u *Usage) {
	if w.ServerToolUse == nil || w.ServerToolUse.WebSearchRequests == nil {
		return
	}
	if add := float64(*w.ServerToolUse.WebSearchRequests) - u.Units[pricing.WebSearch]; add > 0 {
		u.AddUnit(pricing.WebSearch, add)
	}
}

// cacheWrites returns the 5 minute and 1 hour cache write counts. The
// cache_creation split wins; a cache_creation_input_tokens total without the
// split counts as 5 minute writes. ok is false when the object reports none.
func (w *wireUsage) cacheWrites() (w5m, w1h int64, ok bool) {
	if c := w.CacheCreation; c != nil && (c.Ephemeral5m != nil || c.Ephemeral1h != nil) {
		return valueOrZero(c.Ephemeral5m), valueOrZero(c.Ephemeral1h), true
	}
	if w.CacheCreationInputTokens != nil {
		return *w.CacheCreationInputTokens, 0, true
	}
	return 0, 0, false
}

// start applies a message_start (or non-streaming) usage object to u.
func (w *wireUsage) start(u *Usage) {
	u.Known = true
	setIf(&u.Input, w.InputTokens)
	setIf(&u.Output, w.OutputTokens)
	setIf(&u.CacheRead, w.CacheReadInputTokens)
	if w5m, w1h, ok := w.cacheWrites(); ok {
		u.CacheWrite5m, u.CacheWrite1h = w5m, w1h
	}
	if w.ServiceTier != nil {
		u.ServiceTier = NormalizeServiceTier(*w.ServiceTier)
	}
	w.webSearches(u)
}

// delta applies a message_delta usage object to u. Counts are cumulative:
// output replaces the earlier value, and the input and cache classes keep
// the larger of the earlier and the reported value, so a provider that
// repeats zeros in message_delta cannot erase the counts of message_start.
func (w *wireUsage) delta(u *Usage) {
	if w.OutputTokens != nil {
		u.Known = true
		u.Output = *w.OutputTokens
	}
	setMax(&u.Input, w.InputTokens)
	setMax(&u.CacheRead, w.CacheReadInputTokens)
	if w5m, w1h, ok := w.cacheWrites(); ok {
		u.CacheWrite5m = max(u.CacheWrite5m, w5m)
		u.CacheWrite1h = max(u.CacheWrite1h, w1h)
	}
	if w.ServiceTier != nil {
		if t := NormalizeServiceTier(*w.ServiceTier); t != "" {
			u.ServiceTier = t
		}
	}
	w.webSearches(u)
}

// AnthropicUsage converts the usage object of an Anthropic Messages response
// into token classes. ok is false when raw is not a JSON object. The result
// is Known and Final: a complete message carries its final counts.
func AnthropicUsage(raw []byte) (Usage, bool) {
	var w wireUsage
	if !isObject(raw) || json.Unmarshal(raw, &w) != nil {
		return Usage{}, false
	}
	var u Usage
	w.start(&u)
	u.Final = true
	return u, true
}

func setIf(dst *int64, v *int64) {
	if v != nil {
		*dst = *v
	}
}

func setMax(dst *int64, v *int64) {
	if v != nil {
		*dst = max(*dst, *v)
	}
}

// valueOrZero returns *v, or 0 when v is nil.
func valueOrZero(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}
