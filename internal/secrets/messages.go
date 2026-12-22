package secrets

import "omp-lite/internal/agent"

// Messages returns msgs with secrets in text parts, tool results and tool-call
// arguments replaced by placeholders. Thinking parts pass through unchanged:
// the provider replays a signed thinking block or a reasoning item only to the
// API that produced it, and rewriting it would break its signature. Images
// carry no text and pass through too. The input is never
// mutated: a changed message gets its own part slice and a changed part its own
// copy, and an unchanged slice is returned as is.
func (o *Obfuscator) Messages(msgs []agent.Message) []agent.Message {
	if o == nil {
		return msgs
	}
	var out []agent.Message
	for i, msg := range msgs {
		var parts []agent.ContentPart
		for j, part := range msg.Content {
			changed, ok := o.part(part)
			if !ok {
				continue
			}
			if parts == nil {
				parts = append([]agent.ContentPart(nil), msg.Content...)
			}
			parts[j] = changed
		}
		if parts == nil {
			continue
		}
		if out == nil {
			out = append([]agent.Message(nil), msgs...)
		}
		msg.Content = parts
		out[i] = msg
	}
	if out == nil {
		return msgs
	}
	return out
}

// part returns the obfuscated copy of a part, or false when nothing changed.
func (o *Obfuscator) part(part agent.ContentPart) (agent.ContentPart, bool) {
	switch part.Type {
	case "text":
		if text := o.Obfuscate(part.Text); text != part.Text {
			part.Text = text
			return part, true
		}
	case "tool_call":
		if part.ToolCall == nil {
			break
		}
		if args := o.ObfuscateJSON(part.ToolCall.Arguments); args != part.ToolCall.Arguments {
			call := *part.ToolCall
			call.Arguments = args
			part.ToolCall = &call
			return part, true
		}
	case "tool_result":
		if part.ToolResult == nil {
			break
		}
		if content := o.Obfuscate(part.ToolResult.Content); content != part.ToolResult.Content {
			result := *part.ToolResult
			result.Content = content
			part.ToolResult = &result
			return part, true
		}
	}
	return part, false
}
