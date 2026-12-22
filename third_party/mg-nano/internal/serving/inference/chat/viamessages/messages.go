package viamessages

import (
	"encoding/json"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
)

// messageKeys are the members of an OpenAI chat message the translation
// reads. The ignoredMessageKeys are accepted and dropped: clients echo them
// back from earlier responses and they carry nothing Anthropic needs.
var (
	messageKeys        = map[string]bool{"role": true, "content": true, "tool_calls": true, "tool_call_id": true, "name": true, "cache_control": true, "thinking_blocks": true}
	ignoredMessageKeys = map[string]bool{"refusal": true, "annotations": true, "reasoning_content": true, "provider_specific_fields": true, "audio": true}
)

// translateMessages splits the OpenAI messages into Anthropic messages and
// system blocks. System and developer messages become system blocks; tool
// messages become tool_result blocks of a user turn; consecutive messages of
// one role are merged into one turn, as Anthropic requires alternating roles.
// Content types the translation does not know are rejected.
func translateMessages(raw json.RawMessage, client openaicompat.Object) (json.RawMessage, []json.RawMessage, error) {
	items, ok := openaicompat.Array(raw)
	if !ok {
		return nil, nil, unsupported("messages", "messages must be a list")
	}
	var system []json.RawMessage
	var rest []openaicompat.Object
	for _, it := range items {
		m, isObj := openaicompat.Members(it)
		if !isObj {
			return nil, nil, unsupported("messages", "every message must be an object")
		}
		for _, f := range m {
			if !messageKeys[f.Key] && !ignoredMessageKeys[f.Key] {
				return nil, nil, unsupported("messages", "the message member %s is not supported with this model", f.Key)
			}
		}
		switch role := m.GetString("role"); role {
		case "system", "developer":
			blocks, err := systemBlocks(m)
			if err != nil {
				return nil, nil, err
			}
			system = append(system, blocks...)
		case "user", "assistant", "tool":
			rest = append(rest, m)
		default:
			return nil, nil, unsupported("messages", "the message role %q is not supported with this model", role)
		}
	}
	if len(rest) == 0 {
		return nil, nil, invalid("messages must contain at least one message that is not a system message")
	}
	toolsRaw, _ := client.Get("tools")
	tools, _ := openaicompat.Array(toolsRaw)
	if len(tools) == 0 {
		for _, m := range rest {
			tc, _ := m.Get("tool_calls")
			if m.GetString("role") == "tool" || openaicompat.Truthy(tc) {
				return nil, nil, invalid("the messages contain tool calls or tool results, so the request must define tools")
			}
		}
	}

	type turn struct {
		role   string
		blocks []json.RawMessage
	}
	var turns []turn
	for i, m := range rest {
		role := m.GetString("role")
		var blocks []json.RawMessage
		var err error
		switch role {
		case "user":
			blocks, err = userBlocks(m)
		case "tool":
			blocks, err = toolResultBlock(m)
			role = "user"
		case "assistant":
			blocks, err = assistantBlocks(m, i == len(rest)-1)
		}
		if err != nil {
			return nil, nil, err
		}
		if len(turns) > 0 && turns[len(turns)-1].role == role {
			turns[len(turns)-1].blocks = append(turns[len(turns)-1].blocks, blocks...)
			continue
		}
		turns = append(turns, turn{role: role, blocks: blocks})
	}
	msgs := make([]json.RawMessage, 0, len(turns))
	for _, t := range turns {
		if len(t.blocks) == 0 {
			return nil, nil, invalid("a message has no content")
		}
		obj := openaicompat.Object{openaicompat.F("role", t.role), openaicompat.F("content", t.blocks)}
		data, _ := obj.MarshalJSON()
		msgs = append(msgs, data)
	}
	return openaicompat.Marshal(msgs), system, nil
}

// textBlock is {"type":"text","text":s} plus cache_control when set.
func textBlock(s string, cacheControl json.RawMessage) json.RawMessage {
	b := openaicompat.Object{openaicompat.F("type", "text"), openaicompat.F("text", s)}
	if !openaicompat.IsNull(cacheControl) {
		b.SetRaw("cache_control", normalize(cacheControl))
	}
	data, _ := b.MarshalJSON()
	return data
}

func systemBlocks(m openaicompat.Object) ([]json.RawMessage, error) {
	content, _ := m.Get("content")
	cc, _ := m.Get("cache_control")
	if s, ok := openaicompat.String(content); ok {
		if s == "" {
			return nil, nil
		}
		return []json.RawMessage{textBlock(s, cc)}, nil
	}
	parts, ok := openaicompat.Array(content)
	if !ok || !openaicompat.IsNull(cc) {
		return nil, unsupported("messages", "a system message must have text content, as a string or a list of text parts")
	}
	var out []json.RawMessage
	for _, p := range parts {
		b, err := textPart(p)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

// textPart translates a {"type":"text","text":…,"cache_control"?} part.
func textPart(p json.RawMessage) (json.RawMessage, error) {
	b, ok := openaicompat.Members(p)
	if !ok || b.GetString("type") != "text" {
		return nil, unsupported("messages", "this content part type is not supported with this model")
	}
	for _, f := range b {
		if f.Key != "type" && f.Key != "text" && f.Key != "cache_control" {
			return nil, unsupported("messages", "the text part member %s is not supported with this model", f.Key)
		}
	}
	text, isStr := openaicompat.String(mustGet(b, "text"))
	if !isStr {
		return nil, unsupported("messages", "a text part must have a string text")
	}
	return textBlock(text, mustGet(b, "cache_control")), nil
}

func userBlocks(m openaicompat.Object) ([]json.RawMessage, error) {
	content, _ := m.Get("content")
	cc, _ := m.Get("cache_control")
	if s, ok := openaicompat.String(content); ok {
		return []json.RawMessage{textBlock(s, cc)}, nil
	}
	parts, ok := openaicompat.Array(content)
	if !ok || !openaicompat.IsNull(cc) {
		return nil, unsupported("messages", "a user message must have content, as a string or a list of parts")
	}
	var out []json.RawMessage
	for _, p := range parts {
		b, _ := openaicompat.Members(p)
		if b.GetString("type") == "image_url" {
			img, err := imageBlock(b)
			if err != nil {
				return nil, err
			}
			out = append(out, img)
			continue
		}
		t, err := textPart(p)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// imageBlock converts image_url to an Anthropic image source: a base64 data
// URL becomes a base64 source, an http or https URL a url source.
func imageBlock(b openaicompat.Object) (json.RawMessage, error) {
	for _, f := range b {
		if f.Key != "type" && f.Key != "image_url" {
			return nil, unsupported("messages", "the image part member %s is not supported with this model", f.Key)
		}
	}
	iu, _ := b.Get("image_url")
	url, ok := openaicompat.String(iu)
	if !ok {
		obj, isObj := openaicompat.Members(iu)
		if !isObj {
			return nil, unsupported("messages", "image_url must be a string or an object")
		}
		for _, f := range obj {
			if f.Key != "url" {
				return nil, unsupported("messages", "the image_url member %s is not supported with this model", f.Key)
			}
		}
		url, ok = openaicompat.String(mustGet(obj, "url"))
		if !ok {
			return nil, unsupported("messages", "image_url needs a url")
		}
	}
	var source openaicompat.Object
	if strings.HasPrefix(url, "data:") {
		header, data, found := strings.Cut(url, ",")
		mediaType, isBase64 := strings.CutSuffix(strings.TrimPrefix(header, "data:"), ";base64")
		if !found || !isBase64 || mediaType == "" {
			return nil, unsupported("messages", "an image data URL must be base64 with a media type")
		}
		source = openaicompat.Object{openaicompat.F("type", "base64"), openaicompat.F("media_type", mediaType), openaicompat.F("data", data)}
	} else if strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://") {
		source = openaicompat.Object{openaicompat.F("type", "url"), openaicompat.F("url", url)}
	} else {
		return nil, unsupported("messages", "an image URL must be an http, https or base64 data URL")
	}
	img := openaicompat.Object{openaicompat.F("type", "image"), openaicompat.F("source", source)}
	data, _ := img.MarshalJSON()
	return data, nil
}

func toolResultBlock(m openaicompat.Object) ([]json.RawMessage, error) {
	if cc, _ := m.Get("cache_control"); !openaicompat.IsNull(cc) {
		return nil, unsupported("messages", "cache_control on a tool message is not supported with this model")
	}
	content, _ := m.Get("content")
	s, ok := openaicompat.String(content)
	if !ok {
		return nil, unsupported("messages", "a tool message must have string content")
	}
	id, ok := openaicompat.String(mustGet(m, "tool_call_id"))
	if !ok {
		return nil, unsupported("messages", "a tool message needs a tool_call_id")
	}
	b := openaicompat.Object{openaicompat.F("type", "tool_result"), openaicompat.F("tool_use_id", id), openaicompat.F("content", s)}
	data, _ := b.MarshalJSON()
	return []json.RawMessage{data}, nil
}

// assistantBlocks converts an assistant message: thinking blocks echoed from
// an earlier response, text, and tool_calls. The text of the final message
// is right-stripped, as Anthropic rejects trailing whitespace in a final
// assistant turn.
func assistantBlocks(m openaicompat.Object, last bool) ([]json.RawMessage, error) {
	if cc, _ := m.Get("cache_control"); !openaicompat.IsNull(cc) {
		return nil, unsupported("messages", "cache_control on an assistant message is not supported with this model")
	}
	strip := func(s string) string {
		if last {
			return strings.TrimRight(s, " \t\n\r\v\f")
		}
		return s
	}
	var out []json.RawMessage
	if tb, has := m.Get("thinking_blocks"); has && !openaicompat.IsNull(tb) {
		blocks, ok := openaicompat.Array(tb)
		if !ok {
			return nil, unsupported("messages", "thinking_blocks must be a list")
		}
		for _, raw := range blocks {
			b, isObj := openaicompat.Members(raw)
			if !isObj || (b.GetString("type") != "thinking" && b.GetString("type") != "redacted_thinking") {
				return nil, unsupported("messages", "thinking_blocks may only hold thinking and redacted_thinking blocks")
			}
			out = append(out, normalize(raw))
		}
	}
	content, _ := m.Get("content")
	if s, ok := openaicompat.String(content); ok {
		if s != "" {
			out = append(out, textBlock(strip(s), nil))
		}
	} else if parts, ok := openaicompat.Array(content); ok {
		for _, p := range parts {
			b, isObj := openaicompat.Members(p)
			if !isObj || b.GetString("type") != "text" || b.Has("cache_control") {
				return nil, unsupported("messages", "an assistant message may only have text parts without cache_control")
			}
			t, err := textPart(p)
			if err != nil {
				return nil, err
			}
			if last {
				text, _ := openaicompat.String(mustGet(b, "text"))
				t = textBlock(strip(text), nil)
			}
			out = append(out, t)
		}
	} else if !openaicompat.IsNull(content) {
		return nil, unsupported("messages", "an assistant message must have content as a string or a list of text parts")
	}
	tcRaw, _ := m.Get("tool_calls")
	if openaicompat.IsNull(tcRaw) {
		return out, nil
	}
	calls, ok := openaicompat.Array(tcRaw)
	if !ok {
		return nil, unsupported("messages", "tool_calls must be a list")
	}
	for _, c := range calls {
		call, isObj := openaicompat.Members(c)
		if !isObj {
			return nil, unsupported("messages", "every tool call must be an object")
		}
		for _, f := range call {
			if f.Key != "id" && f.Key != "type" && f.Key != "function" && f.Key != "index" {
				return nil, unsupported("messages", "the tool call member %s is not supported with this model", f.Key)
			}
		}
		fn, _ := openaicompat.Members(mustGet(call, "function"))
		id, idOK := openaicompat.String(mustGet(call, "id"))
		name, nameOK := openaicompat.String(mustGet(fn, "name"))
		args, argsOK := openaicompat.String(mustGet(fn, "arguments"))
		if !idOK || !nameOK || !argsOK || !json.Valid([]byte(args)) {
			return nil, unsupported("messages", "a tool call needs an id, a function name and JSON arguments")
		}
		b := openaicompat.Object{openaicompat.F("type", "tool_use"), openaicompat.F("id", id), openaicompat.F("name", name),
			openaicompat.FRaw("input", normalize(json.RawMessage(args)))}
		data, _ := b.MarshalJSON()
		out = append(out, data)
	}
	return out, nil
}
