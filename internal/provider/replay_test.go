package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
)

// anthropicCapture sends messages as an Anthropic model through the gateway and
// returns the messages the API received, one line per content block.
func anthropicCapture(t *testing.T, messages []agent.Message) []string {
	t.Helper()
	var captured struct {
		Messages []struct {
			Role    string           `json:"role"`
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &captured); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()
	model := config.ResolvedModel{Key: "fixture/dual", Model: "dual", API: "anthropic-messages", BaseURL: srv.URL + "/v1", Input: []string{"text", "image"}}
	p := fixtureProvider(t, "anthropic-messages", model, model.BaseURL)
	tools := []agent.Tool{{Name: "read", Schema: `{"type":"object"}`}}
	if _, err := runRequest(t, context.Background(), p, Request{Model: model, Messages: messages, Tools: tools}); err != nil {
		t.Fatalf("stream: %v", err)
	}
	var out []string
	for _, m := range captured.Messages {
		for _, block := range m.Content {
			line := m.Role + " " + block["type"].(string)
			switch block["type"] {
			case "text":
				line += " " + block["text"].(string)
			case "tool_use":
				input, _ := json.Marshal(block["input"])
				line += " " + block["id"].(string) + " " + string(input)
			case "tool_result":
				line += " " + block["tool_use_id"].(string) + " " + block["content"].(string)
			}
			out = append(out, line)
		}
	}
	return out
}

func said(role agent.Role, text string) agent.Message {
	return agent.Message{Role: role, Content: []agent.ContentPart{{Type: "text", Text: text}}}
}

func called(calls ...agent.ToolCall) agent.Message {
	msg := agent.Message{Role: agent.RoleAssistant}
	for i := range calls {
		msg.Content = append(msg.Content, agent.ContentPart{Type: "tool_call", ToolCall: &calls[i]})
	}
	return msg
}

func answered(id, content string) agent.Message {
	return agent.Message{Role: agent.RoleTool, Content: []agent.ContentPart{
		{Type: "tool_result", ToolResult: &agent.ToolResult{ToolCallID: id, Content: content}},
	}}
}

// A transcript damaged by a cut-off response, an exit during a tool or a user
// message appended mid-turn must still be replayable.
func TestReplayRepairsDamagedToolHistory(t *testing.T) {
	got := anthropicCapture(t, []agent.Message{
		said(agent.RoleUser, "go"),
		called(agent.ToolCall{ID: "cut", Name: "read", Arguments: `{"path":"a`}, agent.ToolCall{ID: "list", Name: "read", Arguments: `[1]`}),
		answered("cut", "bad arguments"),
		answered("list", "bad arguments"),
		called(agent.ToolCall{ID: "lost", Name: "read", Arguments: `{}`}, agent.ToolCall{ID: "late", Name: "read", Arguments: `{}`}),
		said(agent.RoleUser, "bash output"),
		answered("late", "late result"),
		answered("orphan", "nobody asked"),
		answered("late", "twice"),
		said(agent.RoleAssistant, "ok"),
		called(agent.ToolCall{ID: "exit", Name: "read", Arguments: `{}`}),
		said(agent.RoleUser, "resume"),
	})
	want := []string{
		"user text go",
		"assistant tool_use cut {}",
		"assistant tool_use list {}",
		"user tool_result cut bad arguments",
		"user tool_result list bad arguments",
		"assistant tool_use lost {}",
		"assistant tool_use late {}",
		"user tool_result lost " + "No result: the call was interrupted before it returned one.",
		"user tool_result late late result",
		"user text bash output",
		"assistant text ok",
		"assistant tool_use exit {}",
		"user tool_result exit " + "No result: the call was interrupted before it returned one.",
		"user text resume",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("messages:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Signatures, redacted blocks and reasoning items are bound to the model that
// made them; a part that names no origin predates the record of one.
func TestReplaySendsReasoningOnlyToItsOrigin(t *testing.T) {
	reasoned := func(provider, model, signature string) agent.Message {
		origin := func(part agent.ContentPart) agent.ContentPart {
			part.Provider, part.Model = provider, model
			return part
		}
		return agent.Message{Role: agent.RoleAssistant, Content: []agent.ContentPart{
			origin(agent.ContentPart{Type: "thinking", Text: "plan", Signature: signature, Reasoning: json.RawMessage(`["` + signature + `"]`)}),
			origin(agent.ContentPart{Type: "redacted_thinking", Data: "redacted-" + signature}),
			{Type: "text", Text: "ok"},
		}}
	}
	messages := []agent.Message{
		reasoned("fixture", "dual", "same"),
		reasoned("other", "dual", "foreign-provider"),
		reasoned("fixture", "older", "foreign-model"),
		reasoned("", "", "unrecorded"),
	}
	for api, want := range map[string]string{
		"anthropic-messages": `same redacted-same | | | unrecorded redacted-unrecorded`,
		"openai-responses":   `["same"] | | | ["unrecorded"]`,
	} {
		model := config.ResolvedModel{Key: "fixture/dual", Provider: "fixture", Model: "dual", API: api, BaseURL: "http://127.0.0.1:1"}
		p := fixtureProvider(t, api, model, model.BaseURL)
		body, err := p.(*openAITransport).buildRequest(Request{Model: model, Messages: messages})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, m := range body.Messages {
			var state []string
			for _, block := range m.ThinkingBlocks {
				state = append(state, block.Signature+block.Data)
			}
			if m.ReasoningItems != nil {
				state = append(state, string(m.ReasoningItems))
			}
			got = append(got, strings.Join(state, " "))
		}
		if joined := strings.Join(strings.Fields(strings.Join(got, " | ")), " "); joined != want {
			t.Errorf("%s: replayed %q, want %q", api, joined, want)
		}
	}
}

// A response cut at the output token limit says so on its done event, and a
// call that got no arguments is not passed on as one with an empty object.
func TestLengthFinishReasonReachesDone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_a\",\"type\":\"function\",\"function\":{\"name\":\"read\"}}]}}]}\n\n")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	p := &openAITransport{model: config.ResolvedModel{Model: "text"}}
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got []string
	err = p.readStream(context.Background(), resp.Body, Request{Stream: func(ev agent.StreamEvent) error {
		line := ev.Type + " " + ev.StopReason
		if ev.ToolCall != nil {
			line += ev.ToolCall.Arguments
		}
		got = append(got, line)
		return nil
	}})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if want := "tool_call |done length"; strings.Join(got, "|") != want {
		t.Fatalf("events = %q, want %q", strings.Join(got, "|"), want)
	}
}

// Tool results are text on the wire, so their images follow the run of results
// in a user message, as omp sends them; a model without vision gets a note.
func TestReplaySendsToolImages(t *testing.T) {
	picture := func(id, data string) agent.Message {
		msg := answered(id, "[image "+id+"]")
		msg.Content = append(msg.Content, agent.ContentPart{Type: "image", MediaType: "image/png", Data: data})
		return msg
	}
	messages := []agent.Message{
		said(agent.RoleUser, "look"),
		called(agent.ToolCall{ID: "a", Name: "read", Arguments: "{}"}, agent.ToolCall{ID: "b", Name: "read", Arguments: "{}"}),
		picture("a", "AAAA"),
		picture("b", "BBBB"),
		said(agent.RoleAssistant, "seen"),
		called(agent.ToolCall{ID: "c", Name: "read", Arguments: "{}"}),
		picture("c", "CCCC"),
	}
	image := func(data string) string {
		return `{"type":"image_url","image_url":{"url":"data:image/png;base64,` + data + `"}}`
	}
	attached := func(images ...string) string {
		return `user [{"type":"text","text":"Attached image(s) from tool result:"},` + strings.Join(images, ",") + `]`
	}
	note := `\n[image omitted: model does not support vision]"`
	for _, tc := range []struct {
		input []string
		want  []string
	}{
		{[]string{"text", "image"}, []string{
			`user "look"`, `assistant null`, `tool "[image a]"`, `tool "[image b]"`, attached(image("AAAA"), image("BBBB")),
			`assistant "seen"`, `assistant null`, `tool "[image c]"`, attached(image("CCCC")),
		}},
		{[]string{"text"}, []string{
			`user "look"`, `assistant null`, `tool "[image a]` + note, `tool "[image b]` + note,
			`assistant "seen"`, `assistant null`, `tool "[image c]` + note,
		}},
	} {
		model := config.ResolvedModel{Model: "text", API: "openai-completions", Input: tc.input}
		body, err := (&openAITransport{model: model}).buildRequest(Request{Model: model, Messages: messages})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, m := range body.Messages {
			content, _ := json.Marshal(m.Content)
			got = append(got, m.Role+" "+string(content))
		}
		if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
			t.Errorf("input %v:\n%s\nwant:\n%s", tc.input, strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
		}
	}
}

// The gateway folds that user message into the turn that holds the results.
func TestToolImagesReachAnthropic(t *testing.T) {
	result := answered("a", "[image a.png]")
	result.Content = append(result.Content, agent.ContentPart{Type: "image", MediaType: "image/png", Data: "AAAA"})
	got := anthropicCapture(t, []agent.Message{
		said(agent.RoleUser, "look"),
		called(agent.ToolCall{ID: "a", Name: "read", Arguments: "{}"}),
		result,
	})
	want := []string{
		"user text look",
		"assistant tool_use a {}",
		"user tool_result a [image a.png]",
		"user text Attached image(s) from tool result:",
		"user image",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("messages:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Some providers send a number as the error code of a stream chunk.
func TestStreamErrorWithNumericCodeIsRetryable(t *testing.T) {
	p := &openAITransport{}
	body := strings.NewReader("data: {\"error\":{\"code\":502,\"message\":\"bad gateway\"}}\n\n")
	err := p.readStream(context.Background(), body, Request{Stream: func(agent.StreamEvent) error { return nil }})
	if got := Classify(err); !got.Retryable || got.Message != "bad gateway" {
		t.Fatalf("error = %+v", got)
	}
}

// The gateway refuses a body over 32 MB, and every later request of the
// session would hold the same images: the oldest are left out in time.
func TestOldImagesAreLeftOutOfALargeRequest(t *testing.T) {
	picture := agent.ContentPart{Type: "image", MediaType: "image/png", Data: strings.Repeat("A", 5<<20)}
	messages := []agent.Message{{Role: agent.RoleUser, Content: []agent.ContentPart{{Type: "text", Text: "look"}, picture}}}
	shown := func() (images, notes int) {
		model := config.ResolvedModel{Model: "m", API: "openai-completions", Input: []string{"text", "image"}}
		body, err := (&openAITransport{model: model}).buildRequest(Request{Model: model, Messages: messages})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > 25<<20 {
			t.Fatalf("request of %d MB", len(raw)>>20)
		}
		return strings.Count(string(raw), `"type":"image_url"`), strings.Count(string(raw), omittedImage)
	}
	var got []string
	for i := range 6 {
		images, notes := shown()
		got = append(got, fmt.Sprintf("%d+%d", images, notes))
		id := fmt.Sprint("c", i)
		result := answered(id, "[image]")
		result.Content = append(result.Content, picture)
		messages = append(messages, called(agent.ToolCall{ID: id, Name: "read", Arguments: "{}"}), result)
	}
	// Dropping to half at once keeps the start of the request, and with it the
	// prompt cache, unchanged for the next images.
	if want := "1+0 2+0 3+0 4+0 2+3 3+3"; strings.Join(got, " ") != want {
		t.Fatalf("images+notes = %v, want %s", got, want)
	}
	if len(messages[0].Content) != 2 || messages[0].Content[1].Type != "image" {
		t.Fatal("the stored messages were changed")
	}
}
