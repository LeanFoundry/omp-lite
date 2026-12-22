package openaicompat

import (
	"bytes"
	"encoding/json"
	"maps"
	"math"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
	"github.com/LeanFoundry/mg-nano/internal/shared/pricing"
)

// deepSeekCacheHit is the DeepSeek usage field for cached prompt tokens.
const deepSeekCacheHit = "prompt_cache_hit_tokens"

func countOf(o Object, key string) (int64, bool) {
	v, has := o.Get(key)
	f, isNum := Number(v)
	return int64(f), has && isNum
}

func nested(o Object, key string) Object {
	raw, _ := o.Get(key)
	m, _ := Members(raw)
	return m
}

// clampUncached divides a prompt total into disjoint classes: the cache read
// and write counts, cut to the total so inconsistent provider counts cannot
// make the uncached part negative, and the uncached part.
func clampUncached(total, cached, written int64) (input, read, write int64) {
	read = min(max(cached, 0), total)
	write = min(max(written, 0), total-read)
	return total - read - write, read, write
}

// ChatUsage converts the usage object of an OpenAI Chat Completions response
// (or a compatible provider) into disjoint token classes. ok is false when
// raw is not an object.
//
//   - CacheRead is prompt_tokens_details.cached_tokens, overridden by
//     DeepSeek's cache hit count, overridden by an Anthropic-style
//     cache_read_input_tokens.
//   - CacheWrite5m is prompt_tokens_details.cache_write_tokens (OpenRouter),
//     else cache_creation_input_tokens.
//   - Input is prompt_tokens minus both; DeepSeek's prompt_cache_miss_tokens
//     (DeepSeek's cache miss count) is Input when the provider reports it.
//   - Reasoning is completion_tokens_details.reasoning_tokens and Output is
//     completion_tokens minus that count.
//
// The service tier is a member of the response object, not of usage; the
// caller sets Usage.ServiceTier with stream.NormalizeServiceTier.
func ChatUsage(raw json.RawMessage) (stream.Usage, bool) {
	u, ok := Members(raw)
	if !ok {
		return stream.Usage{}, false
	}
	prompt, _ := countOf(u, "prompt_tokens")
	completion, _ := countOf(u, "completion_tokens")
	details := nested(u, "prompt_tokens_details")
	cached, _ := countOf(details, "cached_tokens")
	written, _ := countOf(details, "cache_write_tokens")
	hit, hasHit := countOf(u, deepSeekCacheHit)
	if hasHit {
		cached = hit
	}
	if n, ok := countOf(u, "cache_read_input_tokens"); ok {
		cached = n
	}
	if _, ok := details.Get("cache_write_tokens"); !ok {
		written, _ = countOf(u, "cache_creation_input_tokens")
	}
	input, read, write := clampUncached(prompt, cached, written)
	if miss, hasMiss := countOf(u, "prompt_cache_miss_tokens"); hasHit && hasMiss {
		input = min(max(miss, 0), prompt-read-write)
	}
	reasoning, _ := countOf(nested(u, "completion_tokens_details"), "reasoning_tokens")
	reasoning = min(max(reasoning, 0), completion)
	return stream.Usage{
		Input:        input,
		Output:       completion - reasoning,
		Reasoning:    reasoning,
		CacheRead:    read,
		CacheWrite5m: write,
		Known:        true,
		Final:        true,
	}, true
}

// ResponsesUsage converts the usage object of an OpenAI Responses response
// into disjoint token classes: CacheRead is input_tokens_details.cached_tokens,
// Input is input_tokens minus it, Reasoning is
// output_tokens_details.reasoning_tokens and Output is output_tokens minus
// that count. ok is false when raw is not an object. The service tier is a
// member of the response object; the caller sets Usage.ServiceTier.
func ResponsesUsage(raw json.RawMessage) (stream.Usage, bool) {
	u, ok := Members(raw)
	if !ok {
		return stream.Usage{}, false
	}
	input, _ := countOf(u, "input_tokens")
	output, _ := countOf(u, "output_tokens")
	cached, _ := countOf(nested(u, "input_tokens_details"), "cached_tokens")
	uncached, read, _ := clampUncached(input, cached, 0)
	reasoning, _ := countOf(nested(u, "output_tokens_details"), "reasoning_tokens")
	reasoning = min(max(reasoning, 0), output)
	return stream.Usage{
		Input:     uncached,
		Output:    output - reasoning,
		Reasoning: reasoning,
		CacheRead: read,
		Known:     true,
		Final:     true,
	}, true
}

// ResponsesSearchCalls counts the web searches in the output items of an
// OpenAI Responses object: one per web_search_call item whose action is a
// search (an item without an action is a search too) and whose status is
// not failed. open_page and find_in_page actions are not billed.
func ResponsesSearchCalls(output json.RawMessage) int {
	items, _ := Array(output)
	n := 0
	for _, raw := range items {
		item, ok := Members(raw)
		if !ok || item.GetString("type") != "web_search_call" || item.GetString("status") == "failed" {
			continue
		}
		if action, has := item.Get("action"); has && !IsNull(action) {
			if a, isObj := Members(action); isObj && a.GetString("type") != "search" {
				continue
			}
		}
		n++
	}
	return n
}

// ResponsesObjectUsage reads the usage of an OpenAI Responses object: the
// token classes of its usage member, its service tier, and the web_search
// units of its output items. ok is false when the object reports neither a
// usage object nor a search.
func ResponsesObjectUsage(obj Object) (stream.Usage, bool) {
	raw, _ := obj.Get("usage")
	u, ok := ResponsesUsage(raw)
	output, _ := obj.Get("output")
	searches := ResponsesSearchCalls(output)
	if !ok && searches == 0 {
		return stream.Usage{}, false
	}
	u.Final = true
	u.ServiceTier = stream.NormalizeServiceTier(obj.GetString("service_tier"))
	if searches > 0 {
		u.AddUnit(pricing.WebSearch, float64(searches))
	}
	return u, true
}

// ChatSearches is the number of web searches an accepted Chat Completions
// answer ran. Chat Completions reports no search count: the usage object
// holds tokens only and the url_citation annotations list sources, not
// searches. OpenAI documents that its Chat Completions search models always
// search before they respond and bills one web search per call, so a call to
// one is one search. A search model is recognised by web_search_options in
// the request the provider received, which OpenAI refuses on any other
// model, or by the model id of its search models (gpt-4o-search-preview,
// gpt-4o-mini-search-preview, gpt-5-search-api). Other providers report
// their own search counts, or none, and are not counted.
func ChatSearches(provider, model string, hasWebSearchOptions bool) int {
	if provider != "openai" {
		return 0
	}
	if hasWebSearchOptions || strings.Contains(model, "search-preview") || strings.Contains(model, "search-api") {
		return 1
	}
	return 0
}

// WithSearches returns u with searches web_search units added. u is
// unchanged when searches is 0 or when the provider has reported no usage:
// AddUnit would mark the usage known, and a stream that ends before its
// usage chunk would then be charged as a successful call instead of being
// recorded as unknown usage.
func WithSearches(u stream.Usage, searches int) stream.Usage {
	if searches > 0 && u.Known {
		u.Units = maps.Clone(u.Units)
		u.AddUnit(pricing.WebSearch, float64(searches))
	}
	return u
}

// OpenRouterCost sets the reported cost of u from the usage object of an
// OpenRouter answer: usage.cost, plus usage.cost_details.upstream_inference_cost
// when usage.is_byok is true (a BYOK call's cost is only OpenRouter's fee). It
// does nothing for another provider, or when cost is absent, not a number, not
// finite or negative. It never marks the usage known.
func OpenRouterCost(u *stream.Usage, provider string, usage json.RawMessage) {
	if provider != "openrouter" {
		return
	}
	o, ok := Members(usage)
	if !ok {
		return
	}
	v, has := o.Get("cost")
	cost, isNum := Number(v)
	if !has || !isNum || !validCost(cost) {
		return
	}
	var upstream float64
	if byok, _ := o.Get("is_byok"); string(byok) == "true" {
		raw, _ := nested(o, "cost_details").Get("upstream_inference_cost")
		if f, _ := Number(raw); validCost(f) {
			upstream = f
		}
	}
	u.ReportedCost, u.ReportedUpstream, u.CostReported = cost+upstream, upstream, true
}

// WithoutReportedCost returns an OpenRouter usage object without cost,
// is_byok and cost_details: they are the provider's price of the call, and the
// client is told the gateway's own cost (x-mg-cost). It returns usage as is
// for another provider or when none of the three is present.
func WithoutReportedCost(usage json.RawMessage, provider string) json.RawMessage {
	o, ok := Members(usage)
	if provider != "openrouter" || !ok {
		return usage
	}
	n := len(o)
	for _, k := range []string{"cost", "is_byok", "cost_details"} {
		o.Delete(k)
	}
	if len(o) == n {
		return usage
	}
	out, _ := o.MarshalJSON()
	return out
}

// DropReportedCost applies WithoutReportedCost to the usage member of obj and
// reports whether it changed obj.
func DropReportedCost(obj *Object, provider string) bool {
	raw, ok := obj.Get("usage")
	if !ok {
		return false
	}
	out := WithoutReportedCost(raw, provider)
	if bytes.Equal(out, raw) {
		return false
	}
	obj.SetRaw("usage", out)
	return true
}

func validCost(f float64) bool { return f >= 0 && !math.IsInf(f, 0) && !math.IsNaN(f) }
