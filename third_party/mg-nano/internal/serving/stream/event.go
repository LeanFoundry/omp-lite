// Package stream holds the server-sent event type that adapters produce,
// the Anthropic Messages state machines that check a Messages event
// sequence (proposal page 10), and the observed usage.
package stream

// Event is one server-sent event for the client.
//
// A named event (DataOnly false) is an Anthropic Messages event: the SSE
// `event:` name and the JSON object from its `data:` lines. Data holds a
// complete JSON object whose "type" equals Name.
//
// A data-only event (DataOnly true) has no `event:` line, as OpenAI Chat
// Completions chunks and the closing `data: [DONE]` have. Name must be
// empty and Data is the payload as written: a JSON object, or the literal
// [DONE].
//
// A keepalive (Keepalive true) carries no data: it marks a pause the
// handler fills with the protocol's own keepalive, an SSE comment on Chat
// Completions and Responses and a ping event on Messages. Adapters return it
// while the gateway itself works for the client (a web search) and the
// provider stream is idle.
type Event struct {
	Name      string
	Data      []byte
	DataOnly  bool
	Keepalive bool
}

// Empty reports whether e is the zero Event, which adapters return together
// with an error; it is never written.
func (e Event) Empty() bool {
	return e.Name == "" && !e.DataOnly && !e.Keepalive
}

// Usage is the token usage observed for one provider attempt, in the
// disjoint token classes the price documents use: Input counts uncached
// input only, Output counts output tokens that are not reasoning tokens,
// Reasoning counts reasoning tokens reported separately by the provider, and
// the cache classes are never part of Input. The adapter that reads a
// provider usage object converts it at that point:
//
//   - Anthropic: input_tokens is Input; cache_read_input_tokens is CacheRead;
//     cache_creation.ephemeral_5m/1h_input_tokens are CacheWrite5m/1h, and a
//     cache_creation_input_tokens total without the split is CacheWrite5m;
//     output_tokens is Output (thinking is billed as output, Reasoning stays 0);
//     server_tool_use.web_search_requests is the web_search unit count.
//   - OpenAI Chat Completions and compatible: Input is prompt_tokens minus
//     prompt_tokens_details.cached_tokens (and cache_write_tokens when
//     present); CacheRead is cached_tokens; Output is completion_tokens minus
//     completion_tokens_details.reasoning_tokens; Reasoning is that count.
//     DeepSeek's cache hit and miss counts map to
//     CacheRead/Input.
//   - OpenAI Responses: the same with input_tokens, output_tokens,
//     input_tokens_details.cached_tokens and
//     output_tokens_details.reasoning_tokens. Each web_search_call output item
//     of a search action that did not fail is one web_search unit. Chat
//     Completions reports no search count (see openaicompat.ChatSearches).
//
// Calls that are not billed by tokens (images, speech, transcription, rerank,
// search, web searches) report Units instead, or next to the tokens.
//
// Missing usage is never the same as zero usage: Known is false until the
// provider reported any usage, a token count or a unit count, and Final is
// true only after the usage that closes the message was observed.
type Usage struct {
	Input        int64
	Output       int64
	Reasoning    int64
	CacheRead    int64
	CacheWrite5m int64
	CacheWrite1h int64

	// ServiceTier is the tier the provider says served the call, normalized
	// to "", "priority", "flex" or "batch"; other values ("default", "auto",
	// "standard") are "".
	ServiceTier string

	// Units counts what the price document prices per unit instead of per
	// token, by its rate key: request, image, audio_input and audio_output
	// (seconds), character, query and web_search. Units never enter Total,
	// so token rate limits count tokens only. Use AddUnit to set a count.
	Units map[string]float64

	// ReportedCost is the cost in USD the provider itself reported for the
	// call (OpenRouter's usage.cost, plus the upstream inference cost of a
	// BYOK call). It is meaningful only when CostReported is true; accounting
	// then uses it as the provider's base cost instead of the price document.
	// ReportedUpstream is the part of ReportedCost a BYOK call's own provider
	// key paid; the provider fee does not apply to it.
	ReportedCost     float64
	ReportedUpstream float64
	CostReported     bool

	Known bool
	Final bool
}

// AddUnit adds n to the count of the unit key and marks the usage known.
func (u *Usage) AddUnit(key string, n float64) {
	if u.Units == nil {
		u.Units = map[string]float64{}
	}
	u.Units[key] += n
	u.Known = true
}

// Prompt is the prompt size: uncached input plus cache reads and writes.
func (u Usage) Prompt() int64 { return u.Input + u.CacheRead + u.CacheWrite5m + u.CacheWrite1h }

// Completion is Output plus Reasoning.
func (u Usage) Completion() int64 { return u.Output + u.Reasoning }

// Total is the sum of every class.
func (u Usage) Total() int64 { return u.Prompt() + u.Completion() }
