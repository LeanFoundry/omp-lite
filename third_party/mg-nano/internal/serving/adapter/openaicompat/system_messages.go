package openaicompat

import (
	"encoding/json"
	"strings"
)

// Values of params.system_messages.
const (
	// SystemAsDeveloper sends each system message of a Responses input as a
	// developer message, in its place.
	SystemAsDeveloper = "developer"
	// SystemAsInstructions moves the text of each system message of a
	// Responses input into instructions, after the client's instructions.
	SystemAsInstructions = "instructions"
)

// RewriteSystemMessages applies params.system_messages to a Responses body,
// for upstreams that refuse system messages in input (the Codex backend
// answers 400 "System messages are not allowed" to an item with type
// "message" and role "system"). An item is a system message when its role is
// "system" and its type is "message" or absent. With SystemAsInstructions a
// message whose content is not text only (an image, a file) becomes a
// developer message instead. The moved texts are joined with a blank line.
// A body without such items, or with a string input, is left as it is.
func RewriteSystemMessages(body *Object, t Target) {
	if t.SystemMessages == "" {
		return
	}
	raw, ok := body.Get("input")
	if !ok {
		return
	}
	list, ok := Array(raw)
	if !ok {
		return
	}
	out := make([]json.RawMessage, 0, len(list))
	var moved []string
	changed := false
	for _, item := range list {
		o, ok := Members(item)
		if !ok || o.GetString("role") != "system" {
			out = append(out, item)
			continue
		}
		if kind := o.GetString("type"); kind != "" && kind != "message" {
			out = append(out, item)
			continue
		}
		changed = true
		if t.SystemMessages == SystemAsInstructions {
			if text, ok := messageText(o); ok {
				moved = append(moved, text)
				continue
			}
		}
		o.Set("role", "developer")
		out = append(out, Marshal(o))
	}
	if !changed {
		return
	}
	body.Set("input", out)
	if len(moved) == 0 {
		return
	}
	if existing := body.GetString("instructions"); existing != "" {
		moved = append([]string{existing}, moved...)
	}
	body.Set("instructions", strings.Join(moved, "\n\n"))
}

// messageText returns the text of a message whose content is a string or a
// list of text parts (input_text, output_text or text), joined with newlines.
func messageText(m Object) (string, bool) {
	content, ok := m.Get("content")
	if !ok {
		return "", false
	}
	if s, ok := String(content); ok {
		return s, true
	}
	parts, ok := Array(content)
	if !ok {
		return "", false
	}
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		p, ok := Members(part)
		if !ok {
			return "", false
		}
		switch p.GetString("type") {
		case "input_text", "output_text", "text":
		default:
			return "", false
		}
		raw, _ := p.Get("text")
		s, ok := String(raw)
		if !ok {
			return "", false
		}
		texts = append(texts, s)
	}
	return strings.Join(texts, "\n"), true
}
