package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
)

func TestOpenAIRequestShape(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer fixture-key" {
			t.Errorf("authorization = %q", got)
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &captured); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	model := config.ResolvedModel{
		Key: "fixture/text:high", Provider: "fixture", Model: "text",
		API: "openai-completions", BaseURL: srv.URL + "/v1", MaxTokens: 2048, Thinking: "high",
	}
	p := fixtureProvider(t, "openai-completions", model, model.BaseURL)
	toolSchema := `{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`
	messages := []agent.Message{
		{Role: agent.RoleUser, Content: []agent.ContentPart{
			{Type: "text", Text: "look"},
			{Type: "image", MediaType: "image/jpeg", Data: "AAAA"},
		}},
		{Role: agent.RoleAssistant, Content: []agent.ContentPart{
			{Type: "text", Text: "reading"},
			{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "call_1", Name: "read", Arguments: `{"path":"a"}`}},
		}},
		{Role: agent.RoleTool, Content: []agent.ContentPart{
			{Type: "tool_result", ToolResult: &agent.ToolResult{ToolCallID: "call_1", Content: "body"}},
		}},
	}
	events, err := runRequest(t, context.Background(), p, Request{
		APIKey:   "fixture-key",
		System:   "system prompt",
		Messages: messages,
		Tools:    []agent.Tool{{Name: "read", Description: "read a file", Schema: toolSchema, Approval: "read"}},
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if len(events) != 1 || events[0].Type != "done" {
		t.Fatalf("events = %+v", events)
	}

	if got := captured["model"]; got != "text" {
		t.Fatalf("model = %v", got)
	}
	if got := captured["max_tokens"]; got != float64(2048) {
		t.Fatalf("max_tokens = %v", got)
	}
	if got := captured["reasoning_effort"]; got != "high" {
		t.Fatalf("reasoning_effort = %v", got)
	}
	options, _ := captured["stream_options"].(map[string]any)
	if options["include_usage"] != true {
		t.Fatalf("stream_options = %v", captured["stream_options"])
	}
	rawMessages, _ := captured["messages"].([]any)
	if len(rawMessages) != 4 {
		t.Fatalf("messages = %d, want 4: %v", len(rawMessages), rawMessages)
	}
	system, _ := rawMessages[0].(map[string]any)
	if system["role"] != "system" || system["content"] != "system prompt" {
		t.Fatalf("system message = %v", system)
	}
	user, _ := rawMessages[1].(map[string]any)
	content, ok := user["content"].([]any)
	if !ok || len(content) != 2 {
		t.Fatalf("user content = %v", user["content"])
	}
	imagePart, _ := content[1].(map[string]any)
	imageURL, _ := imagePart["image_url"].(map[string]any)
	if imageURL["url"] != "data:image/jpeg;base64,AAAA" {
		t.Fatalf("image url = %v", imageURL["url"])
	}
	assistant, _ := rawMessages[2].(map[string]any)
	calls, _ := assistant["tool_calls"].([]any)
	if len(calls) != 1 {
		t.Fatalf("tool_calls = %v", assistant["tool_calls"])
	}
	call, _ := calls[0].(map[string]any)
	function, _ := call["function"].(map[string]any)
	if call["id"] != "call_1" || function["name"] != "read" || function["arguments"] != `{"path":"a"}` {
		t.Fatalf("tool call = %v", call)
	}
	toolResult, _ := rawMessages[3].(map[string]any)
	if toolResult["role"] != "tool" || toolResult["tool_call_id"] != "call_1" || toolResult["content"] != "body" {
		t.Fatalf("tool result = %v", toolResult)
	}
	tools, _ := captured["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v", captured["tools"])
	}
	tool, _ := tools[0].(map[string]any)
	definition, _ := tool["function"].(map[string]any)
	if definition["name"] != "read" {
		t.Fatalf("tool definition = %v", definition)
	}
	parameters, _ := definition["parameters"].(map[string]any)
	if parameters["type"] != "object" {
		t.Fatalf("parameters = %v", definition["parameters"])
	}
}

func TestOpenAISplitFramesAndComments(t *testing.T) {
	chunks := []string{
		": keepalive\n\n",
		"event: message\ndata: {\"choices\":[{\"delta\":{\"content\":\"he\"}}]}\n\n",
		"data: {\"choices\":[{\"delta\":{\"content\":\"llo\"}}]}\n\n",
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
		"data: [DONE]\n\n",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// Split every frame across writes, including inside JSON tokens.
		for _, chunk := range chunks {
			for len(chunk) > 0 {
				n := 5
				if len(chunk) < n {
					n = len(chunk)
				}
				io.WriteString(w, chunk[:n])
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				chunk = chunk[n:]
			}
		}
	}))
	defer srv.Close()

	model := config.ResolvedModel{Key: "fixture/text", Model: "text", API: "openai-completions", BaseURL: srv.URL + "/v1"}
	p := fixtureProvider(t, "openai-completions", model, model.BaseURL)
	events, err := runRequest(t, context.Background(), p, Request{})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("events = %+v", events)
	}
	if events[0].Type != "text" || events[0].Delta != "he" || events[1].Delta != "llo" || events[2].Type != "done" {
		t.Fatalf("events = %+v", events)
	}
}

func TestOpenAIAbortMidStream(t *testing.T) {
	fixture := loadFixture(t, "openai-completions")
	var target Case
	for _, c := range fixture.Cases {
		if c.ID == "abort-mid-stream" {
			target = c
		}
	}
	if len(target.Chunks) < 2 {
		t.Fatal("abort fixture missing")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, target.Chunks[0])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	model := config.ResolvedModel{Key: "fixture/text", Model: "text", API: "openai-completions", BaseURL: srv.URL + "/v1"}
	p := fixtureProvider(t, "openai-completions", model, model.BaseURL)
	events, err := runRequest(t, ctx, p, Request{
		Stream: func(ev agent.StreamEvent) error {
			if ev.Type == "text" {
				cancel()
			}
			return nil
		},
	})
	if err == nil {
		t.Fatal("expected context error")
	}
	classified := Classify(err)
	if classified.Kind != "aborted" || classified.Retryable {
		t.Fatalf("abort classification = %+v", classified)
	}
	for _, ev := range events {
		if ev.Type == "done" || ev.Type == "error" {
			t.Fatalf("abort emitted %+v", ev)
		}
	}
	if len(events) != 1 || events[0].Type != "text" || events[0].Delta != "first" {
		t.Fatalf("events = %+v", events)
	}
}

func TestOpenAIInBandStreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		io.WriteString(w, "data: {\"error\":{\"message\":\"upstream exploded\",\"type\":\"server_error\"}}\n\n")
	}))
	defer srv.Close()

	model := config.ResolvedModel{Key: "fixture/text", Model: "text", API: "openai-completions", BaseURL: srv.URL + "/v1"}
	p := fixtureProvider(t, "openai-completions", model, model.BaseURL)
	events, err := runRequest(t, context.Background(), p, Request{})
	if err == nil {
		t.Fatal("expected stream error")
	}
	classified := Classify(err)
	if !classified.Retryable || !strings.Contains(classified.Message, "upstream exploded") {
		t.Fatalf("classified = %+v", classified)
	}
	if len(events) != 2 || events[0].Delta != "ok" || events[1].Type != "error" || !events[1].Retryable {
		t.Fatalf("events = %+v", events)
	}
}

func TestOpenAIStreamErrorWithOnlyCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"error\":{\"code\":\"rate_limit_exceeded\"}}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	model := config.ResolvedModel{Key: "fixture/text", Model: "text", API: "openai-completions", BaseURL: srv.URL + "/v1"}
	p := fixtureProvider(t, "openai-completions", model, model.BaseURL)
	_, err := runRequest(t, context.Background(), p, Request{})
	if err == nil {
		t.Fatal("expected stream error")
	}
	if got := Classify(err).Message; !strings.Contains(got, "rate_limit_exceeded") {
		t.Fatalf("message = %q", got)
	}
}

func TestOpenAIMirroredReasoningFieldsEmitOnce(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"think\",\"reasoning\":\"think\"}}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	model := config.ResolvedModel{Key: "fixture/text", Model: "text", API: "openai-completions", BaseURL: srv.URL + "/v1"}
	p := fixtureProvider(t, "openai-completions", model, model.BaseURL)
	events, err := runRequest(t, context.Background(), p, Request{})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var thinking string
	for _, ev := range events {
		if ev.Type == "thinking" {
			thinking += ev.Delta
		}
	}
	if thinking != "think" {
		t.Fatalf("thinking = %q", thinking)
	}
}

func TestSnippetKeepsWholeRunes(t *testing.T) {
	got := snippet(strings.Repeat("a", 199) + "é tail")
	if !utf8.ValidString(got) {
		t.Fatalf("snippet is not valid UTF-8: %q", got)
	}
	if got != strings.Repeat("a", 199)+"..." {
		t.Fatalf("snippet = %q", got)
	}
}

func TestOpenAIListModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		io.WriteString(w, `{"data":[{"id":"alpha"},{"id":"beta"}]}`)
	}))
	defer srv.Close()

	client, ok := fixtureProvider(t, "openai-completions", config.ResolvedModel{Model: "text"}, srv.URL+"/v1").(APIClient)
	if !ok {
		t.Fatal("openai transport is not an APIClient")
	}
	ids, err := client.ListModels(context.Background(), ListRequest{APIKey: "fixture-key"})
	if err != nil {
		t.Fatalf("list models: %v", err)
	}
	if strings.Join(ids, ",") != "alpha,beta" {
		t.Fatalf("ids = %v", ids)
	}
}

func TestOpenAIToolCallsWithoutIndexStaySeparate(t *testing.T) {
	chunks := []string{
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"id\":\"call_a\",\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a\\\"}\"}}]}}]}\n\n",
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"id\":\"call_b\",\"type\":\"function\",\"function\":{\"name\":\"grep\",\"arguments\":\"{\\\"pattern\\\":\\\"b\\\"}\"}}]}}]}\n\n",
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n",
		"data: [DONE]\n\n",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range chunks {
			io.WriteString(w, chunk)
		}
	}))
	defer srv.Close()

	model := config.ResolvedModel{Key: "fixture/text", Model: "text", API: "openai-completions", BaseURL: srv.URL + "/v1"}
	p := fixtureProvider(t, "openai-completions", model, model.BaseURL)
	events, err := runRequest(t, context.Background(), p, Request{})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if len(events) != 3 || events[2].Type != "done" {
		t.Fatalf("events = %+v", events)
	}
	a, b := events[0].ToolCall, events[1].ToolCall
	if a == nil || a.ID != "call_a" || a.Name != "read" || a.Arguments != `{"path":"a"}` {
		t.Fatalf("first call = %+v", a)
	}
	if b == nil || b.ID != "call_b" || b.Name != "grep" || b.Arguments != `{"pattern":"b"}` {
		t.Fatalf("second call = %+v", b)
	}
}
