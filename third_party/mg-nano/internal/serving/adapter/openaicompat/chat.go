package openaicompat

import (
	"encoding/json"
	"regexp"
)

// Helpers shared by the adapters that call an OpenAI-compatible Chat
// Completions provider: inference/messages/viachat (Messages translated to
// Chat Completions) and inference/chat/native (Chat Completions passed through).

// ConnectionParams are the keys of a deployment's params that configure the
// connection or the gateway itself. They are never sent to the provider as
// request fields; every other key is a request default.
var ConnectionParams = map[string]bool{
	"base_url": true, "api_key": true, "api_version": true, "azure_ad_token": true,
	"extra_headers": true, "extra_body": true, "drop_params": true, "system_messages": true,
	"timeout": true, "stream_timeout": true,
	"drop_unsupported_params": true, "modify_params": true, "cooldown": true,
}

var thinkTag = regexp.MustCompile(`(?s)^<(?:think|thinking|budget:thinking)>(.*?)</(?:think|thinking|budget:thinking)>(.*)$`)

// ReasoningOf returns the message's reasoning_content, else reasoning, else a
// leading think tag split off the content. reasoning is the raw value (nil
// when there is none); content is the message content left after the split.
func ReasoningOf(msg Object) (reasoning, content json.RawMessage) {
	content, _ = msg.Get("content")
	for _, key := range []string{"reasoning_content", "reasoning"} {
		if raw, ok := msg.Get(key); ok {
			return raw, content
		}
	}
	if s, ok := String(content); ok && s != "" {
		if m := thinkTag.FindStringSubmatch(s); m != nil {
			return Marshal(m[1]), Marshal(m[2])
		}
	}
	return nil, content
}
