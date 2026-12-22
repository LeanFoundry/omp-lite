package secrets

import (
	"strings"
	"testing"

	"omp-lite/internal/agent"
)

func TestMessagesObfuscatesWithoutMutating(t *testing.T) {
	o := scanner()
	key := "AKIAIOSFODNN7EXAMPLE"
	call := &agent.ToolCall{ID: "1", Name: "bash", Arguments: `{"command":"echo ` + key + `"}`}
	result := &agent.ToolResult{ToolCallID: "1", Content: "found " + key}
	msgs := []agent.Message{
		{Role: agent.RoleUser, Content: []agent.ContentPart{{Type: "text", Text: "use " + key}}},
		{Role: agent.RoleAssistant, Content: []agent.ContentPart{
			{Type: "thinking", Text: "thinking about " + key},
			{Type: "tool_call", ToolCall: call},
		}},
		{Role: agent.RoleTool, Content: []agent.ContentPart{{Type: "tool_result", ToolResult: result}}},
		{Role: agent.RoleUser, Content: []agent.ContentPart{{Type: "image", MediaType: "image/png", Data: key}}},
		{Role: agent.RoleUser, Content: []agent.ContentPart{{Type: "text", Text: "clean"}}},
	}
	out := o.Messages(msgs)
	if text := out[0].Content[0].Text; strings.Contains(text, key) || !strings.Contains(text, "$$AWSACCESSKEY_") {
		t.Errorf("text = %q", text)
	}
	if out[1].Content[0].Text != "thinking about "+key {
		t.Errorf("thinking must pass through: %q", out[1].Content[0].Text)
	}
	if args := out[1].Content[1].ToolCall.Arguments; strings.Contains(args, key) || !strings.Contains(args, "$$AWSACCESSKEY_") {
		t.Errorf("arguments = %q", args)
	}
	if content := out[2].Content[0].ToolResult.Content; strings.Contains(content, key) {
		t.Errorf("tool result = %q", content)
	}
	if out[3].Content[0].Data != key {
		t.Error("image data must pass through")
	}
	// The input is untouched, including the shared call and result.
	if msgs[0].Content[0].Text != "use "+key || call.Arguments != `{"command":"echo `+key+`"}` || result.Content != "found "+key {
		t.Fatal("input messages were mutated")
	}
	// Unchanged input comes back as the same slice.
	clean := msgs[4:]
	if got := o.Messages(clean); &got[0] != &clean[0] {
		t.Error("an unchanged slice must be returned as is")
	}
	var nilObf *Obfuscator
	if got := nilObf.Messages(msgs); &got[0] != &msgs[0] {
		t.Error("nil obfuscator must return the input")
	}
}

func TestMessagesKeepsLengthAndOrder(t *testing.T) {
	o := scanner()
	text := func(role agent.Role, s string) agent.Message {
		return agent.Message{Role: role, Content: []agent.ContentPart{{Type: "text", Text: s}}}
	}
	in := []agent.Message{
		text(agent.RoleUser, "use AKIAIOSFODNN7EXAMPLE"),
		text(agent.RoleAssistant, "ok"),
		text(agent.RoleUser, "clean"),
		text(agent.RoleAssistant, "also fine"),
	}
	out := o.Messages(in)
	if len(out) != len(in) {
		t.Fatalf("len(out) = %d, want %d: %+v", len(out), len(in), out)
	}
	for i, want := range []string{"", "ok", "clean", "also fine"} {
		if want != "" && out[i].Content[0].Text != want {
			t.Errorf("out[%d] = %q, want %q", i, out[i].Content[0].Text, want)
		}
	}
	if strings.Contains(out[0].Content[0].Text, "AKIA") {
		t.Errorf("out[0] = %q", out[0].Content[0].Text)
	}
}
