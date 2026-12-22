package viamessages

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
)

// Options are the translation inputs that are not in the client body.
type Options struct {
	// Model is the provider model id.
	Model string
	// Stream is the client's stream flag.
	Stream bool
	// MaxOutputTokens is the deployment's declared output limit, the
	// max_tokens sent when the client sets none. 0 means defaultMaxTokens.
	MaxOutputTokens int64
	// ExtraBody is the deployment's extra_body, merged into the provider
	// body last.
	ExtraBody map[string]any
	// DropParams are deployment request keys removed from the final body.
	DropParams map[string]bool
}

// Built is a translated provider request.
type Built struct {
	// Body is the compact JSON Messages request.
	Body []byte
	// Betas are the anthropic-beta values the body needs.
	Betas []string
	// JSONMode is true when response_format is served through the
	// json_tool_call tool: the tool call input is returned as message text.
	JSONMode bool
	// IncludeUsage is stream_options.include_usage.
	IncludeUsage bool
}

const (
	// jsonToolName is the tool that carries a JSON response_format on models
	// without native structured output.
	jsonToolName = "json_tool_call"
	// defaultMaxTokens is the max_tokens Messages requires when neither the
	// client nor the deployment gives a limit.
	defaultMaxTokens = 4096
	// thinkingExtraTokens is added to a thinking budget to form max_tokens
	// when the client sets none: the answer needs room after the thinking.
	thinkingExtraTokens   = 4096
	structuredOutputsBeta = "structured-outputs-2025-11-13"
)

// reasoningBudgets maps reasoning_effort to a thinking budget in tokens for
// models that take manual thinking. Anthropic rejects budgets below 1024, so
// minimal gets the minimum.
var reasoningBudgets = map[string]int{"minimal": 1024, "low": 1024, "medium": 2048, "high": 4096, "xhigh": 8192, "max": 16384}

// adaptiveEfforts maps reasoning_effort to output_config.effort for models
// that take adaptive thinking only; Anthropic has no minimal level.
var adaptiveEfforts = map[string]string{"minimal": "low", "low": "low", "medium": "medium", "high": "high", "xhigh": "xhigh", "max": "max"}

// claudeVersion finds the family and version in a Claude model id, such as
// claude-opus-4-6, claude-sonnet-5-5-20261001 or claude-fable-5. A date
// suffix is not a minor version.
var claudeVersion = regexp.MustCompile(`(opus|sonnet|haiku|fable|mythos)[-_.]?(\d{1,2})(?:[-_.](\d{1,2}))?(?:\D|$)`)

// adaptiveThinking reports whether model takes adaptive thinking with
// output_config.effort (Claude 4.6 and later, Fable, Mythos) and whether it
// accepts the xhigh effort (all of them except 4.6). Claude 4.7 and later
// reject thinking.type enabled with a 400.
func adaptiveThinking(model string) (adaptive, xhigh bool) {
	lower := strings.ToLower(model)
	if m := claudeVersion.FindStringSubmatch(lower); m != nil {
		major, _ := strconv.Atoi(m[2])
		minor, _ := strconv.Atoi(m[3])
		if major == 4 && minor == 6 {
			return true, false
		}
		return major > 4 || (major == 4 && minor > 6), true
	}
	if strings.Contains(lower, "fable") || strings.Contains(lower, "mythos") {
		return true, true
	}
	return false, false
}

// droppedParams are OpenAI parameters Anthropic has no equivalent for. With
// drop_unsupported_params they are removed; otherwise CheckRequest rejects a
// request that sets them.
var droppedParams = []string{"n", "presence_penalty", "frequency_penalty", "logit_bias", "seed", "logprobs", "top_logprobs"}

// ignoredParams are accepted and not sent: caching and safety hints of the
// OpenAI API that change nothing in the answer, and the gateway's own
// members.
var ignoredParams = map[string]bool{
	"store": true, "prompt_cache_key": true, "prompt_cache_retention": true,
	"service_tier": true, "safety_identifier": true, "metadata": true,
	"extra_body": true, "extra_headers": true, "stream_options": true,
}

// rejectedParams are request members the translation cannot express.
var rejectedParams = map[string]bool{
	"functions": true, "function_call": true,
	"context_management": true, "speed": true, "cache_control": true,
	"audio": true, "modalities": true, "prediction": true, "mcp_servers": true,
	"output_format": true, "output_config": true,
}

// handledParams are the members BuildRequest maps itself.
var handledParams = map[string]bool{
	"model": true, "messages": true, "stream": true, "user": true,
	"temperature": true, "top_p": true, "stop": true, "max_tokens": true,
	"max_completion_tokens": true, "response_format": true, "tools": true,
	"tool_choice": true, "parallel_tool_calls": true, "reasoning_effort": true,
	"thinking": true, "web_search_options": true,
}

// outputFormatModels are the models that take structured output through
// Anthropic's output_format instead of the json tool.
var outputFormatModels = []string{
	"sonnet-4.5", "sonnet-4-5", "opus-4.1", "opus-4-1", "opus-4.5", "opus-4-5",
	"opus-4.6", "opus-4-6", "opus-4.7", "opus-4-7", "sonnet-4.6", "sonnet-4-6",
	"sonnet_4.6", "sonnet_4_6",
}

// CheckRequest returns the client error for a request that sets an OpenAI
// parameter Anthropic cannot honor while dropUnsupported is off.
func CheckRequest(dropUnsupported bool, obj map[string]any) *adapter.ProviderError {
	if dropUnsupported {
		return nil
	}
	for _, k := range droppedParams {
		v := obj[k]
		if v == nil {
			continue
		}
		if n, isNum := v.(float64); k == "n" && isNum && n == 1 {
			continue
		}
		return openaicompat.ParamError(k, "parameter "+k+" is not supported with this model; remove it or enable drop_unsupported_params")
	}
	return nil
}

// BuildRequest translates the request kwargs of an OpenAI Chat Completions
// call (the client body over the deployment's defaults, without connection
// params) into the Anthropic Messages body. The messages and the OpenAI
// parameters Anthropic knows are mapped; the parameters in droppedParams and
// ignoredParams are not sent; any other member is passed on as written so a
// provider feature can be used without a gateway change.
func BuildRequest(client openaicompat.Object, o Options) (*Built, error) {
	for _, f := range client {
		if rejectedParams[f.Key] && !openaicompat.IsNull(f.Value) {
			return nil, unsupported(f.Key, "the parameter %s is not supported with this model", f.Key)
		}
	}
	get := func(k string) (json.RawMessage, bool) {
		raw, ok := client.Get(k)
		if !ok || openaicompat.IsNull(raw) {
			return nil, false
		}
		return raw, true
	}
	built := &Built{}
	if so, ok := get("stream_options"); ok {
		m, _ := openaicompat.Members(so)
		inc, _ := m.Get("include_usage")
		built.IncludeUsage = string(bytes.TrimSpace(inc)) == "true"
	}

	msgsRaw, ok := get("messages")
	if !ok {
		return nil, unsupported("messages", "messages is required")
	}
	messages, system, err := translateMessages(msgsRaw, client)
	if err != nil {
		return nil, err
	}

	thinkingRaw, hasThinking := get("thinking")
	effortRaw, hasEffort := get("reasoning_effort")
	var effortThinking, effortConfig openaicompat.Object
	if hasEffort {
		effort, _ := openaicompat.String(effortRaw)
		budget, known := reasoningBudgets[effort]
		if !known {
			return nil, unsupported("reasoning_effort", "reasoning_effort %q is not supported with this model; use minimal, low, medium, high, xhigh or max", effort)
		}
		if adaptive, xhigh := adaptiveThinking(o.Model); adaptive {
			level := adaptiveEfforts[effort]
			if level == "xhigh" && !xhigh {
				level = "high"
			}
			effortThinking = openaicompat.Object{openaicompat.F("type", "adaptive")}
			effortConfig = openaicompat.Object{openaicompat.F("effort", level)}
		} else {
			// Anthropic needs budget_tokens below max_tokens: shrink the
			// budget to fit a client limit, and leave thinking off when
			// less than the 1024-token minimum remains.
			if limit, ok := clientTokenLimit(get); ok && budget > limit-1024 {
				budget = limit - 1024
			}
			if budget >= 1024 {
				effortThinking = openaicompat.Object{openaicompat.F("type", "enabled"), openaicompat.F("budget_tokens", budget)}
			} else {
				hasEffort = false
			}
		}
	}
	thinkingEnabled := hasEffort
	if hasThinking {
		t, isObj := openaicompat.Members(thinkingRaw)
		if !isObj {
			return nil, unsupported("thinking", "thinking must be an object")
		}
		if t.GetString("type") == "enabled" {
			thinkingEnabled = true
		}
	}

	out := openaicompat.Object{openaicompat.F("model", o.Model), openaicompat.FRaw("messages", messages)}
	_, clientMaxTokens := get("max_tokens")
	_, clientMaxCompletion := get("max_completion_tokens")

	if v, ok := get("temperature"); ok {
		out.SetRaw("temperature", v)
	}
	if v, ok := get("top_p"); ok {
		out.SetRaw("top_p", v)
	}
	if v, ok := get("stop"); ok {
		stops, err := mapStop(v)
		if err != nil {
			return nil, err
		}
		if stops != nil {
			out.Set("stop_sequences", stops)
		}
	}
	if v, ok := get("max_tokens"); ok {
		out.SetRaw("max_tokens", v)
	}
	if v, ok := get("max_completion_tokens"); ok {
		out.SetRaw("max_tokens", v)
	}
	if v, ok := get("user"); ok {
		if s, isStr := openaicompat.String(v); isStr && validUserID(s) {
			out.Set("metadata", openaicompat.Object{openaicompat.F("user_id", s)})
		}
	}
	if v, ok := get("response_format"); ok {
		jsonMode, beta, err := mapResponseFormat(&out, v, o.Model, thinkingEnabled)
		if err != nil {
			return nil, err
		}
		built.JSONMode = jsonMode
		if beta {
			built.Betas = append(built.Betas, structuredOutputsBeta)
		}
	}
	if v, ok := get("tools"); ok {
		if err := mapTools(&out, v); err != nil {
			return nil, err
		}
	}
	if v, ok := get("web_search_options"); ok {
		if err := addWebSearchTool(&out, v); err != nil {
			return nil, err
		}
	}
	toolChoice, hasChoice := get("tool_choice")
	parallel, hasParallel := get("parallel_tool_calls")
	if hasChoice || hasParallel {
		if err := mapToolChoice(&out, toolChoice, hasChoice, parallel, hasParallel); err != nil {
			return nil, err
		}
	}
	if hasEffort {
		out.Set("thinking", effortThinking)
		if effortConfig != nil && !hasThinking {
			out.Set("output_config", effortConfig)
		}
	}
	if hasThinking {
		out.SetRaw("thinking", thinkingRaw)
	}
	// Messages needs max_tokens above the thinking budget: without a client
	// limit it is the budget plus room for the answer.
	if thinkingEnabled && !clientMaxTokens && !clientMaxCompletion {
		raw, _ := out.Get("thinking")
		t, _ := openaicompat.Members(raw)
		if b, ok := t.Get("budget_tokens"); ok && !openaicompat.IsNull(b) {
			n, isInt := intValue(b)
			if !isInt {
				return nil, unsupported("thinking", "thinking.budget_tokens must be an integer")
			}
			out.Set("max_tokens", n+thinkingExtraTokens)
		}
	}

	dropped := map[string]bool{}
	for _, k := range droppedParams {
		dropped[k] = true
	}
	for _, f := range client {
		if handledParams[f.Key] || ignoredParams[f.Key] || dropped[f.Key] || out.Has(f.Key) {
			continue
		}
		if openaicompat.IsNull(f.Value) {
			continue
		}
		out.SetRaw(f.Key, normalize(f.Value))
	}
	if len(system) > 0 {
		out.Set("system", system)
	}
	if !out.Has("max_tokens") {
		if o.MaxOutputTokens > 0 {
			out.Set("max_tokens", o.MaxOutputTokens)
		} else {
			out.Set("max_tokens", defaultMaxTokens)
		}
	}
	if o.Stream {
		out.Set("stream", true)
	}

	openaicompat.MergeExtraBody(&out, o.ExtraBody)
	openaicompat.DropParams(&out, openaicompat.Target{DropParams: o.DropParams})
	data, _ := out.MarshalJSON()
	built.Body = data
	return built, nil
}

// clientTokenLimit is the client's output limit; max_completion_tokens wins
// over max_tokens, as in the request built from them.
func clientTokenLimit(get func(string) (json.RawMessage, bool)) (int, bool) {
	limit, found := 0, false
	for _, k := range []string{"max_tokens", "max_completion_tokens"} {
		if raw, ok := get(k); ok {
			if n, isInt := intValue(raw); isInt {
				limit, found = n, true
			}
		}
	}
	return limit, found
}

func intValue(raw json.RawMessage) (int, bool) {
	n, err := strconv.Atoi(string(bytes.TrimSpace(raw)))
	return n, err == nil
}

// mapStop maps stop to stop_sequences. Anthropic rejects blank sequences, so
// they are removed.
func mapStop(raw json.RawMessage) ([]string, error) {
	if s, ok := openaicompat.String(raw); ok {
		if strings.TrimSpace(s) == "" {
			return nil, nil
		}
		return []string{s}, nil
	}
	items, ok := openaicompat.Array(raw)
	if !ok {
		return nil, unsupported("stop", "stop must be a string or a list of strings")
	}
	var out []string
	for _, it := range items {
		s, isStr := openaicompat.String(it)
		if !isStr {
			return nil, unsupported("stop", "every stop sequence must be a string")
		}
		if strings.TrimSpace(s) == "" {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

var (
	emailPattern = regexp.MustCompile(`^[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}\n?$`)
	phonePattern = regexp.MustCompile(`^\+?[\d\s\(\)-]{7,}\n?$`)
)

// validUserID reports whether s may be sent as the Anthropic metadata
// user_id, which must not identify a person: an email address or a phone
// number is not sent.
func validUserID(s string) bool {
	return !emailPattern.MatchString(s) && !phonePattern.MatchString(s)
}

// mapTools appends the client's function tools in Anthropic form: name,
// input_schema, type "custom", cache_control and description. function.strict
// is not sent.
func mapTools(out *openaicompat.Object, raw json.RawMessage) error {
	items, ok := openaicompat.Array(raw)
	if !ok {
		return unsupported("tools", "tools must be a list")
	}
	// An empty client list stays an empty list.
	tools := []json.RawMessage{}
	if prev, has := out.Get("tools"); has {
		if list, isList := openaicompat.Array(prev); isList {
			tools = append(tools, list...)
		}
	}
	for _, it := range items {
		t, isObj := openaicompat.Members(it)
		if !isObj || t.GetString("type") != "function" {
			return unsupported("tools", "only function tools are supported with this model")
		}
		for _, f := range t {
			if f.Key != "type" && f.Key != "function" && f.Key != "cache_control" {
				return unsupported("tools", "the tool member %s is not supported with this model", f.Key)
			}
		}
		fnRaw, _ := t.Get("function")
		fn, isObj := openaicompat.Members(fnRaw)
		if !isObj {
			return unsupported("tools", "a function tool needs a function object")
		}
		for _, f := range fn {
			if f.Key != "name" && f.Key != "description" && f.Key != "parameters" && f.Key != "strict" {
				return unsupported("tools", "the function member %s is not supported with this model", f.Key)
			}
		}
		name, isStr := openaicompat.String(mustGet(fn, "name"))
		if !isStr {
			return unsupported("tools", "a function tool needs a string name")
		}
		schema := json.RawMessage(`{"type":"object","properties":{}}`)
		if p, has := fn.Get("parameters"); has {
			s, err := inputSchema(p)
			if err != nil {
				return err
			}
			schema = s
		}
		tool := openaicompat.Object{openaicompat.F("name", name), openaicompat.FRaw("input_schema", schema), openaicompat.F("type", "custom")}
		if cc, has := t.Get("cache_control"); has && !openaicompat.IsNull(cc) {
			tool.SetRaw("cache_control", normalize(cc))
		}
		if d, has := fn.Get("description"); has && !openaicompat.IsNull(d) {
			tool.SetRaw("description", normalize(d))
		}
		data, _ := tool.MarshalJSON()
		tools = append(tools, data)
	}
	out.Set("tools", tools)
	return nil
}

func mustGet(o openaicompat.Object, k string) json.RawMessage {
	v, _ := o.Get(k)
	return v
}

// inputSchemaKeys are the members of a Messages tool input_schema; others
// are removed.
var inputSchemaKeys = map[string]bool{
	"type": true, "properties": true, "additionalProperties": true,
	"required": true, "$defs": true, "strict": true,
}

// inputSchema builds a tool input_schema from the function parameters: only
// the inputSchemaKeys are kept, in order. The parameters must describe an
// object.
func inputSchema(raw json.RawMessage) (json.RawMessage, error) {
	obj, isObj := openaicompat.Members(normalize(raw))
	if !isObj {
		return nil, unsupported("tools", "function parameters must be an object")
	}
	if t, _ := openaicompat.String(mustGet(obj, "type")); t != "object" {
		return nil, unsupported("tools", "function parameters must have type object")
	}
	out := make(openaicompat.Object, 0, len(obj))
	for _, f := range obj {
		if inputSchemaKeys[f.Key] {
			out = append(out, f)
		}
	}
	return out.MarshalJSON()
}

// mapToolChoice maps tool_choice and parallel_tool_calls to Messages
// tool_choice (disable_parallel_tool_use is the negation of
// parallel_tool_calls).
func mapToolChoice(out *openaicompat.Object, choice json.RawMessage, hasChoice bool, parallel json.RawMessage, hasParallel bool) error {
	var tc openaicompat.Object
	isNone := false
	if hasChoice {
		if s, ok := openaicompat.String(choice); ok {
			switch s {
			case "auto":
				tc = openaicompat.Object{openaicompat.F("type", "auto")}
			case "required":
				tc = openaicompat.Object{openaicompat.F("type", "any")}
			case "none":
				tc = openaicompat.Object{openaicompat.F("type", "none")}
				isNone = true
			default:
				return unsupported("tool_choice", "tool_choice %q is not supported with this model", s)
			}
		} else if m, ok := openaicompat.Members(choice); ok {
			if fnRaw, has := m.Get("function"); has {
				fn, _ := openaicompat.Members(fnRaw)
				name, isStr := openaicompat.String(mustGet(fn, "name"))
				if !isStr {
					return unsupported("tool_choice", "a tool_choice function needs a name")
				}
				tc = openaicompat.Object{openaicompat.F("type", "tool"), openaicompat.F("name", name)}
			} else {
				switch m.GetString("type") {
				case "auto":
					tc = openaicompat.Object{openaicompat.F("type", "auto")}
				case "required", "any":
					tc = openaicompat.Object{openaicompat.F("type", "any")}
				case "none":
					tc = openaicompat.Object{openaicompat.F("type", "none")}
					isNone = true
				default:
					return unsupported("tool_choice", "this tool_choice object is not supported with this model")
				}
			}
		} else {
			return unsupported("tool_choice", "tool_choice must be a string or an object")
		}
	}
	if hasParallel && !isNone {
		p := string(bytes.TrimSpace(parallel))
		if p != "true" && p != "false" {
			return unsupported("parallel_tool_calls", "parallel_tool_calls must be a boolean")
		}
		if tc == nil {
			tc = openaicompat.Object{openaicompat.F("type", "auto")}
		}
		tc.Set("disable_parallel_tool_use", p == "false")
	}
	if tc != nil {
		out.Set("tool_choice", tc)
	}
	return nil
}

// mapResponseFormat maps response_format. A model with native structured
// output gets output_format; any other model gets the json_tool_call tool
// that the response translation turns back into message text. It reports
// whether the json tool is used and whether the structured-outputs beta is
// needed.
func mapResponseFormat(out *openaicompat.Object, raw json.RawMessage, model string, thinkingEnabled bool) (bool, bool, error) {
	rf, ok := openaicompat.Members(raw)
	if !ok {
		return false, false, unsupported("response_format", "response_format must be an object")
	}
	typ := rf.GetString("type")
	if typ != "json_schema" && typ != "json_object" && typ != "text" {
		return false, false, unsupported("response_format", "response_format type %q is not supported with this model", typ)
	}
	var schema json.RawMessage
	if typ == "json_schema" {
		if s, has := rf.Get("response_schema"); has && !openaicompat.IsNull(s) {
			schema = s
		} else if js, has := rf.Get("json_schema"); has {
			m, _ := openaicompat.Members(js)
			schema, _ = m.Get("schema")
		}
		if openaicompat.IsNull(schema) {
			return false, false, unsupported("response_format", "a json_schema response_format needs a schema")
		}
	}
	lower := strings.ToLower(model)
	outputFormat := false
	for _, m := range outputFormatModels {
		if strings.Contains(lower, m) {
			outputFormat = true
			break
		}
	}
	if outputFormat {
		if schema == nil {
			return true, false, nil
		}
		filtered, err := filterOutputSchema(schema)
		if err != nil {
			return false, false, err
		}
		out.Set("output_format", openaicompat.Object{openaicompat.F("type", "json_schema"), openaicompat.FRaw("schema", filtered)})
		return true, true, nil
	}
	if schema == nil {
		return false, false, nil
	}
	obj, isObj := openaicompat.Members(normalize(schema))
	if !isObj {
		return false, false, unsupported("response_format", "the response schema must be an object")
	}
	inputSchema := openaicompat.Object{openaicompat.F("type", "object")}
	for _, f := range obj {
		inputSchema.SetRaw(f.Key, f.Value)
	}
	if !thinkingEnabled {
		out.Set("tool_choice", openaicompat.Object{openaicompat.F("name", jsonToolName), openaicompat.F("type", "tool")})
	}
	tool := openaicompat.Object{openaicompat.F("name", jsonToolName), openaicompat.F("input_schema", inputSchema)}
	data, _ := tool.MarshalJSON()
	var tools []json.RawMessage
	if prev, has := out.Get("tools"); has {
		tools, _ = openaicompat.Array(prev)
	}
	out.Set("tools", append(tools, data))
	return true, false, nil
}

// maxNormalizeDepth is how deep normalize rewrites nested client values;
// anything nested deeper is passed on as written.
const maxNormalizeDepth = 64

// normalize re-encodes raw compactly: member order kept, strings unescaped
// to raw UTF-8, numbers as written. It is linear in len(raw).
func normalize(raw json.RawMessage) json.RawMessage {
	return openaicompat.NormalizeJSON(raw, maxNormalizeDepth)
}
