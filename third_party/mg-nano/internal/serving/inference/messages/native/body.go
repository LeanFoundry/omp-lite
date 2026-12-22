package native

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
)

// field is one top-level member of the provider body, kept in order.
type field struct {
	key string
	raw json.RawMessage
}

// optionalKeys are the client body fields that reach the provider besides
// messages, max_tokens and model, in the order they are written. Every
// other client body field is dropped, as is a null value.
var optionalKeys = []string{
	"metadata", "stop_sequences", "stream", "system", "temperature", "thinking",
	"tool_choice", "tools", "top_k", "top_p", "container",
	"inference_geo", "mcp_servers", "context_management", "output_format",
	"speed", "output_config", "cache_control",
}

// crash reports malformed client input: 400 invalid_request, nothing sent.
func crash(format string, args ...any) error {
	return openaicompat.RequestError(fmt.Sprintf(format, args...))
}

// built is the provider request body plus what the beta header needs.
type built struct {
	fields []field
	// The optional params that decide beta headers, as sent in the body.
	contextManagement json.RawMessage
	outputFormat      json.RawMessage
	speed             json.RawMessage
	tools             json.RawMessage
}

// buildBody builds the provider body for a native Messages request: the
// deployment's params under the client body (a client key, even null, wins),
// the optional-param filter, metadata validation and the Anthropic request
// adjustments below.
func buildBody(clientBody []byte, params map[string]any, model string, stream bool, dropParams map[string]bool) (*built, error) {
	var client map[string]json.RawMessage
	if err := json.Unmarshal(clientBody, &client); err != nil {
		return nil, crash("client body: %v", err)
	}
	value := func(key string) (json.RawMessage, error) {
		// A client key, even null, wins over the deployment's value.
		if raw, ok := client[key]; ok {
			return raw, nil
		}
		if v, ok := params[key]; ok {
			return json.Marshal(v)
		}
		return nil, nil
	}

	// Deployment tools first, then request tools; tool_choice comes from the
	// request when present, else the deployment's.
	tools, err := mergeTools(params["tools"], client["tools"])
	if err != nil {
		return nil, err
	}

	b := &built{}
	opt := make(map[string]json.RawMessage, len(optionalKeys))
	for _, key := range optionalKeys {
		var raw json.RawMessage
		switch key {
		case "stream":
			// The handler decided streaming from the client body, so the key
			// is always present.
			raw = json.RawMessage("false")
			if stream {
				raw = json.RawMessage("true")
			}
		case "tools":
			raw = tools
		default:
			if raw, err = value(key); err != nil {
				return nil, err
			}
		}
		if isNull(raw) {
			continue
		}
		opt[key] = raw
	}

	if raw, ok := opt["metadata"]; ok {
		md, err := validateMetadata(raw)
		if err != nil {
			return nil, err
		}
		opt["metadata"] = md
	}

	b.contextManagement = opt["context_management"]
	b.outputFormat = opt["output_format"]
	b.speed = opt["speed"]
	b.tools = opt["tools"]
	if err := checkContextManagement(b.contextManagement); err != nil {
		return nil, err
	}

	// Anthropic requires max_tokens.
	maxTokens, err := value("max_tokens")
	if err != nil {
		return nil, err
	}
	if isNull(maxTokens) {
		return nil, crash("max_tokens is required")
	}

	if err := translateAdaptiveThinking(model, opt); err != nil {
		return nil, err
	}
	if raw, ok := opt["system"]; ok {
		filtered, keep, err := filterBillingHeader(raw)
		if err != nil {
			return nil, err
		}
		if keep {
			opt["system"] = filtered
		} else {
			delete(opt, "system")
		}
	}
	// context_management in the OpenAI list format is rejected by
	// checkContextManagement before this point.

	messages, ok := client["messages"]
	if !ok {
		return nil, crash("messages is required")
	}
	if messages, err = cleanMessages(messages, !hasAdvisorTool(opt["tools"])); err != nil {
		return nil, err
	}

	modelRaw, _ := json.Marshal(model)
	b.fields = append(b.fields,
		field{"messages", messages},
		field{"max_tokens", maxTokens},
		field{"model", modelRaw},
	)
	for _, key := range optionalKeys {
		if raw, ok := opt[key]; ok {
			b.fields = append(b.fields, field{key, raw})
		}
	}
	for key := range dropParams {
		b.fields = removeField(b.fields, key)
	}
	return b, nil
}

// encode writes the fields as one JSON object.
func encode(fields []field) []byte {
	n := 2
	for _, f := range fields {
		n += len(f.key) + len(f.raw) + 4
	}
	out := make([]byte, 0, n)
	out = append(out, '{')
	for i, f := range fields {
		if i > 0 {
			out = append(out, ',')
		}
		k, _ := json.Marshal(f.key)
		out = append(out, k...)
		out = append(out, ':')
		out = append(out, f.raw...)
	}
	return append(out, '}')
}

// removeField deletes a top-level field.
func removeField(fields []field, key string) []field {
	out := fields[:0]
	for _, f := range fields {
		if f.key != key {
			out = append(out, f)
		}
	}
	return out
}

func isNull(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || string(raw) == "null"
}

func mergeTools(deployment any, client json.RawMessage) (json.RawMessage, error) {
	var depTools []json.RawMessage
	if deployment != nil {
		raw, err := json.Marshal(deployment)
		if err != nil {
			return nil, err
		}
		// A deployment tools value that is not a list is a configuration error.
		if !isNull(raw) && json.Unmarshal(raw, &depTools) != nil {
			return nil, errors.New("deployment params.tools is not a list")
		}
	}
	if len(depTools) == 0 {
		// Without deployment tools the request value is used as sent.
		return client, nil
	}
	var reqTools []json.RawMessage
	if !isNull(client) {
		if err := json.Unmarshal(client, &reqTools); err != nil {
			// Merging needs a list on both sides.
			return nil, crash("request tools is not a list while the deployment sets tools")
		}
	}
	return json.Marshal(append(depTools, reqTools...))
}

// validateMetadata keeps only metadata.user_id, which must be a string when
// present.
func validateMetadata(raw json.RawMessage) (json.RawMessage, error) {
	var md map[string]json.RawMessage
	if err := json.Unmarshal(raw, &md); err != nil || md == nil {
		return nil, crash("metadata must be an object")
	}
	uid, ok := md["user_id"]
	if !ok || isNull(uid) {
		return json.RawMessage("{}"), nil
	}
	var s string
	if err := json.Unmarshal(uid, &s); err != nil {
		return nil, crash("metadata.user_id must be a string")
	}
	out, _ := json.Marshal(map[string]string{"user_id": s})
	return out, nil
}

// checkContextManagement requires context_management to be an object whose
// edits, when present, are a list of objects. The beta headers are derived
// from the edits.
func checkContextManagement(raw json.RawMessage) error {
	if raw == nil {
		return nil
	}
	var cm map[string]json.RawMessage
	if json.Unmarshal(raw, &cm) != nil || cm == nil {
		return crash("context_management must be an object")
	}
	edits, ok := cm["edits"]
	if !ok {
		return nil
	}
	var list []map[string]json.RawMessage
	if json.Unmarshal(edits, &list) != nil {
		return crash("context_management.edits must be a list of objects")
	}
	for _, e := range list {
		if e == nil {
			return crash("context_management.edits must be a list of objects")
		}
	}
	return nil
}

// contextManagementBetas returns the beta values the context_management
// edits add.
func contextManagementBetas(raw json.RawMessage) []string {
	var cm struct {
		Edits []struct {
			Type any `json:"type"`
		} `json:"edits"`
	}
	if raw == nil || json.Unmarshal(raw, &cm) != nil {
		return nil
	}
	compact, other := false, false
	for _, e := range cm.Edits {
		if e.Type == "compact_20260112" {
			compact = true
		} else {
			other = true
		}
	}
	var out []string
	if compact {
		out = append(out, "compact-2026-01-12")
	}
	if other {
		out = append(out, "context-management-2025-06-27")
	}
	return out
}

// translateAdaptiveThinking rewrites legacy enabled thinking for Claude 4.6
// and 4.7 models, which only take adaptive thinking: thinking becomes
// {"type":"adaptive"} and output_config.effort is derived from budget_tokens,
// unless the caller set one.
func translateAdaptiveThinking(model string, opt map[string]json.RawMessage) error {
	if !isAdaptiveThinkingModel(model) {
		return nil
	}
	var thinking map[string]json.RawMessage
	if json.Unmarshal(opt["thinking"], &thinking) != nil || thinking == nil {
		return nil
	}
	var typ string
	if json.Unmarshal(thinking["type"], &typ) != nil || typ != "enabled" {
		return nil
	}
	var budget float64
	if raw := thinking["budget_tokens"]; !isNull(raw) && json.Unmarshal(raw, &budget) != nil {
		return crash("thinking.budget_tokens must be a number")
	}
	effort := "low"
	switch {
	case budget >= 24000:
		effort = "xhigh"
	case budget >= 10000:
		effort = "high"
	case budget >= 5000:
		effort = "medium"
	}
	opt["thinking"] = json.RawMessage(`{"type":"adaptive"}`)
	var cfg map[string]json.RawMessage
	if json.Unmarshal(opt["output_config"], &cfg) != nil || cfg == nil {
		cfg = map[string]json.RawMessage{}
	}
	if _, set := cfg["effort"]; !set {
		cfg["effort"], _ = json.Marshal(effort)
	}
	out, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	opt["output_config"] = out
	return nil
}

// isAdaptiveThinkingModel reports whether model is a Claude 4.6 or 4.7
// model that takes adaptive thinking only.
func isAdaptiveThinkingModel(model string) bool {
	lower := strings.ToLower(model)
	for _, v := range []string{
		"opus-4-6", "opus_4_6", "opus-4.6", "opus_4.6",
		"sonnet-4-6", "sonnet_4_6", "sonnet-4.6", "sonnet_4.6",
		"opus-4-7", "opus_4_7", "opus-4.7", "opus_4.7",
	} {
		if strings.Contains(lower, v) {
			return true
		}
	}
	return false
}

const billingHeaderPrefix = "x-anthropic-billing-header:"

// filterBillingHeader removes billing header text blocks from the system
// param. keep is false when nothing is left and the system param must be
// removed.
func filterBillingHeader(raw json.RawMessage) (json.RawMessage, bool, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if strings.HasPrefix(s, billingHeaderPrefix) || s == "" {
			return nil, false, nil
		}
		return raw, true, nil
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		// Other values are kept as sent; a non-empty object stays, an
		// empty one is dropped.
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) == nil {
			return raw, len(obj) > 0, nil
		}
		return raw, true, nil
	}
	kept := make([]json.RawMessage, 0, len(list))
	changed := false
	for _, item := range list {
		var block struct {
			Type any `json:"type"`
			Text any `json:"text"`
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(item, &obj) == nil && obj != nil {
			_ = json.Unmarshal(item, &block)
			if text, ok := block.Text.(string); ok && block.Type == "text" && strings.HasPrefix(text, billingHeaderPrefix) {
				changed = true
				continue
			}
		}
		kept = append(kept, item)
	}
	if len(kept) == 0 {
		return nil, false, nil
	}
	if !changed {
		return raw, true, nil
	}
	out, err := json.Marshal(kept)
	return out, true, err
}

// hasAdvisorTool reports whether tools contains the advisor tool.
func hasAdvisorTool(tools json.RawMessage) bool {
	var list []struct {
		Type any `json:"type"`
	}
	if json.Unmarshal(tools, &list) != nil {
		return false
	}
	for _, t := range list {
		if t.Type == "advisor_20260301" {
			return true
		}
	}
	return false
}

// blockInfo holds the content-block fields the strip rules inspect.
type blockInfo struct {
	isObject  bool
	typ       any
	name      any
	id        any
	toolUseID any
	signature json.RawMessage
	hasSig    bool
}

func inspectBlock(raw json.RawMessage) blockInfo {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return blockInfo{}
	}
	b := blockInfo{isObject: true}
	decode := func(key string) any {
		var v any
		if r, ok := obj[key]; ok {
			_ = json.Unmarshal(r, &v)
		}
		return v
	}
	b.typ, b.name, b.id, b.toolUseID = decode("type"), decode("name"), decode("id"), decode("tool_use_id")
	b.signature, b.hasSig = obj["signature"]
	return b
}

// message is one message of the list. obj and content are decoded on demand
// by parse, so messages the strips cannot touch are never decoded.
type message struct {
	raw     json.RawMessage
	parsed  bool
	obj     map[string]json.RawMessage // nil when the message is not an object
	content []json.RawMessage          // nil when content is not a list
}

func decodeMessages(raw json.RawMessage) ([]message, error) {
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, crash("messages is not a list")
	}
	out := make([]message, len(list))
	for i, r := range list {
		out[i].raw = r
	}
	return out, nil
}

// parse decodes the message object and its content list.
func (m *message) parse() {
	if m.parsed {
		return
	}
	m.parsed = true
	var obj map[string]json.RawMessage
	if json.Unmarshal(m.raw, &obj) != nil || obj == nil {
		return
	}
	m.obj = obj
	var content []json.RawMessage
	if c, ok := obj["content"]; ok && json.Unmarshal(c, &content) == nil && content != nil {
		m.content = content
	}
}

var (
	serverToolUseWord = []byte("server_tool_use")
	thinkingWord      = []byte("thinking")
	unicodeEscape     = []byte(`\u`)
)

// mayHold reports whether raw can contain the JSON string word. A \u escape
// can spell any string, so its presence always answers true.
func mayHold(raw, word []byte) bool {
	return bytes.Contains(raw, word) || bytes.Contains(raw, unicodeEscape)
}

// hasEmptyList reports whether raw contains "[" followed by optional JSON
// whitespace and "]" (also inside strings: a false positive only costs a
// full decode).
func hasEmptyList(raw []byte) bool {
	for i := 0; ; {
		j := bytes.IndexByte(raw[i:], '[')
		if j < 0 {
			return false
		}
		i += j + 1
		for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r') {
			i++
		}
		if i < len(raw) && raw[i] == ']' {
			return true
		}
	}
}

// mayStripThinking reports whether stripThinkingFrom can change a message
// with these bytes: it drops thinking blocks and removes messages left with
// an empty content list.
func mayStripThinking(raw []byte) bool {
	return mayHold(raw, thinkingWord) || hasEmptyList(raw)
}

// cleanMessages applies the advisor strip (when advisor is set) and the
// null-signature thinking strip in one decode of the messages list. Messages
// whose bytes cannot hold a block to strip are not decoded, and the bytes
// are returned unchanged when nothing is stripped.
func cleanMessages(raw json.RawMessage, advisor bool) (json.RawMessage, error) {
	advisor = advisor && mayHold(raw, serverToolUseWord)
	if !advisor && !mayStripThinking(raw) {
		// Nothing to strip; decodeMessages would only check the shape.
		if t := bytes.TrimSpace(raw); len(t) > 0 && t[0] != '[' && !isNull(t) {
			return nil, crash("messages is not a list")
		}
		return raw, nil
	}
	msgs, err := decodeMessages(raw)
	if err != nil {
		return nil, err
	}
	changed := false
	if advisor {
		if changed, err = stripAdvisorFrom(msgs); err != nil {
			return nil, err
		}
	}
	remove, thinkingChanged, err := stripThinkingFrom(msgs, nullSignatureThinking)
	if err != nil {
		return nil, err
	}
	if !changed && !thinkingChanged {
		return raw, nil
	}
	return encodeMessages(msgs, remove)
}

// stripAdvisorFrom removes advisor blocks from assistant messages:
// server_tool_use blocks named "advisor" with an id and the
// advisor_tool_result blocks that answer them. A message left with empty
// content is kept.
func stripAdvisorFrom(msgs []message) (bool, error) {
	changed := false
	for i := range msgs {
		m := &msgs[i]
		if !mayHold(m.raw, serverToolUseWord) {
			continue
		}
		m.parse()
		if m.obj == nil || m.content == nil {
			continue
		}
		var role any
		_ = json.Unmarshal(m.obj["role"], &role)
		if role != "assistant" {
			continue
		}
		ids := map[string]bool{}
		for _, c := range m.content {
			b := inspectBlock(c)
			if id, ok := b.id.(string); ok && id != "" && b.typ == "server_tool_use" && b.name == "advisor" {
				ids[id] = true
			}
		}
		if len(ids) == 0 {
			continue
		}
		kept := make([]json.RawMessage, 0, len(m.content))
		for _, c := range m.content {
			b := inspectBlock(c)
			id, _ := b.id.(string)
			tuid, _ := b.toolUseID.(string)
			if b.isObject && ((b.typ == "server_tool_use" && b.name == "advisor" && ids[id]) ||
				(b.typ == "advisor_tool_result" && ids[tuid])) {
				continue
			}
			kept = append(kept, c)
		}
		if err := m.setContent(kept); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

// thinkingFilter selects the content blocks a strip removes.
type thinkingFilter func(b blockInfo) bool

// nullSignatureThinking matches thinking blocks whose signature is missing,
// null or empty, which the provider rejects.
func nullSignatureThinking(b blockInfo) bool {
	return b.isObject && b.typ == "thinking" && (!b.hasSig || emptySignature(b.signature))
}

// allThinking matches thinking and redacted_thinking blocks.
func allThinking(b blockInfo) bool {
	return b.isObject && (b.typ == "thinking" || b.typ == "redacted_thinking")
}

// stripThinking removes the blocks drop matches from every message whose
// content is a list. A message whose list content ends up empty is removed
// from the conversation, including a message that arrived with an empty
// content list; removing a whole message can leave two same-role messages
// adjacent.
func stripThinking(raw json.RawMessage, drop thinkingFilter) (json.RawMessage, error) {
	msgs, err := decodeMessages(raw)
	if err != nil {
		return nil, err
	}
	remove, changed, err := stripThinkingFrom(msgs, drop)
	if err != nil {
		return nil, err
	}
	if !changed {
		return raw, nil
	}
	return encodeMessages(msgs, remove)
}

// stripThinkingFrom applies stripThinking's rule to decoded messages and
// returns which messages to remove.
func stripThinkingFrom(msgs []message, drop thinkingFilter) ([]bool, bool, error) {
	changed := false
	remove := make([]bool, len(msgs))
	for i := range msgs {
		m := &msgs[i]
		if !mayStripThinking(m.raw) {
			continue
		}
		m.parse()
		if m.obj == nil || m.content == nil {
			continue
		}
		kept := make([]json.RawMessage, 0, len(m.content))
		for _, c := range m.content {
			if !drop(inspectBlock(c)) {
				kept = append(kept, c)
			}
		}
		if len(kept) == 0 {
			remove[i], changed = true, true
			continue
		}
		if len(kept) != len(m.content) {
			if err := m.setContent(kept); err != nil {
				return nil, false, err
			}
			changed = true
		}
	}
	return remove, changed, nil
}

func (m *message) setContent(content []json.RawMessage) error {
	c, err := json.Marshal(content)
	if err != nil {
		return err
	}
	m.obj["content"] = c
	m.content = content
	m.raw, err = json.Marshal(m.obj)
	return err
}

func encodeMessages(msgs []message, remove []bool) (json.RawMessage, error) {
	out := make([]json.RawMessage, 0, len(msgs))
	for i, m := range msgs {
		if remove != nil && remove[i] {
			continue
		}
		out = append(out, m.raw)
	}
	return json.Marshal(out)
}

// emptySignature reports whether a signature value is null or "".
func emptySignature(raw json.RawMessage) bool {
	s := string(bytes.TrimSpace(raw))
	return s == "" || s == "null" || s == `""`
}
