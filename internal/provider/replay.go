package provider

import (
	"encoding/json"

	"omp-lite/internal/agent"
)

// noToolResult answers a call whose result never reached the transcript.
const noToolResult = "No result: the call was interrupted before it returned one."

// pairToolCalls returns messages in the shape every provider accepts: each tool
// call carries a JSON object and is answered directly after its assistant
// message. A missing result is made up, a result nobody asked for is dropped,
// and messages that sat between a call and its result follow the results. The
// input is not changed.
func pairToolCalls(messages []agent.Message) []agent.Message {
	out := make([]agent.Message, 0, len(messages))
	for i := 0; i < len(messages); i++ {
		msg := messages[i]
		if msg.Role == agent.RoleTool {
			continue // no assistant message claimed it
		}
		if msg.Role != agent.RoleAssistant {
			out = append(out, msg)
			continue
		}
		var ids []string
		msg.Content = append([]agent.ContentPart(nil), msg.Content...)
		for j, part := range msg.Content {
			if part.Type != "tool_call" || part.ToolCall == nil {
				continue
			}
			call := *part.ToolCall
			var object map[string]json.RawMessage
			if json.Unmarshal([]byte(call.Arguments), &object) != nil || object == nil {
				call.Arguments = "{}"
			}
			msg.Content[j].ToolCall = &call
			ids = append(ids, call.ID)
		}
		out = append(out, msg)
		if len(ids) == 0 {
			continue
		}
		results := map[string][]agent.ContentPart{} // a result and the images behind it
		var later []agent.Message
		for ; i+1 < len(messages) && messages[i+1].Role != agent.RoleAssistant; i++ {
			next := messages[i+1]
			if next.Role != agent.RoleTool {
				later = append(later, next)
				continue
			}
			var id string // of the result the following images belong to
			for _, part := range next.Content {
				switch {
				case part.Type == "tool_result" && part.ToolResult != nil:
					id = ""
					if _, seen := results[part.ToolResult.ToolCallID]; !seen {
						id = part.ToolResult.ToolCallID
						results[id] = []agent.ContentPart{part}
					}
				case part.Type == "image" && id != "":
					results[id] = append(results[id], part)
				}
			}
		}
		for _, id := range ids {
			parts, ok := results[id]
			if !ok {
				parts = []agent.ContentPart{{Type: "tool_result", ToolResult: &agent.ToolResult{ToolCallID: id, Content: noToolResult, IsError: true}}}
			}
			out = append(out, agent.Message{Role: agent.RoleTool, Content: parts})
		}
		out = append(out, later...)
	}
	return out
}
