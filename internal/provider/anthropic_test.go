//go:build !nogateway

package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
)

func TestAnthropicRequestShape(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("x-api-key"); got != "fixture-key" {
			t.Errorf("x-api-key = %q", got)
		}
		if got := r.Header.Get("anthropic-version"); got == "" {
			t.Errorf("anthropic-version = %q", got)
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &captured); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	model := config.ResolvedModel{
		Key: "fixture/dual:high", Provider: "fixture", Model: "dual",
		API: "anthropic-messages", BaseURL: srv.URL + "/v1", MaxTokens: 8192, Thinking: "high",
	}
	p := fixtureProvider(t, "anthropic-messages", model, model.BaseURL)
	messages := []agent.Message{
		{Role: agent.RoleUser, Content: []agent.ContentPart{
			{Type: "text", Text: "look"},
			{Type: "image", MediaType: "image/png", Data: "BBBB"},
		}},
		{Role: agent.RoleAssistant, Content: []agent.ContentPart{
			{Type: "text", Text: "reading"},
			{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "toolu_1", Name: "read", Arguments: `{"path":"a"}`}},
			{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "toolu_2", Name: "read", Arguments: `{"path":"b"}`}},
		}},
		{Role: agent.RoleTool, Content: []agent.ContentPart{
			{Type: "tool_result", ToolResult: &agent.ToolResult{ToolCallID: "toolu_1", Content: "body"}},
		}},
		{Role: agent.RoleTool, Content: []agent.ContentPart{
			{Type: "tool_result", ToolResult: &agent.ToolResult{ToolCallID: "toolu_2", Content: "body2"}},
		}},
	}
	events, err := runRequest(t, context.Background(), p, Request{
		APIKey:   "fixture-key",
		System:   "system prompt",
		Messages: messages,
		Tools:    []agent.Tool{{Name: "read", Description: "read a file", Schema: `{"type":"object"}`}},
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if len(events) == 0 || events[len(events)-1].Type != "done" {
		t.Fatalf("events = %+v", events)
	}

	// The gateway sends the system prompt as text blocks.
	if system, _ := json.Marshal(captured["system"]); string(system) != `[{"text":"system prompt","type":"text"}]` {
		t.Fatalf("system = %s", system)
	}
	if captured["max_tokens"] != float64(8192) {
		t.Fatalf("max_tokens = %v", captured["max_tokens"])
	}
	thinking, _ := captured["thinking"].(map[string]any)
	if thinking["type"] != "enabled" || thinking["budget_tokens"] != float64(4096) {
		t.Fatalf("thinking = %v", captured["thinking"])
	}
	rawMessages, _ := captured["messages"].([]any)
	if len(rawMessages) != 3 {
		t.Fatalf("messages = %v", rawMessages)
	}
	user, _ := rawMessages[0].(map[string]any)
	userContent, _ := user["content"].([]any)
	if len(userContent) != 2 {
		t.Fatalf("user content = %v", userContent)
	}
	image, _ := userContent[1].(map[string]any)
	source, _ := image["source"].(map[string]any)
	if image["type"] != "image" || source["media_type"] != "image/png" || source["data"] != "BBBB" {
		t.Fatalf("image block = %v", image)
	}
	assistant, _ := rawMessages[1].(map[string]any)
	assistantContent, _ := assistant["content"].([]any)
	if len(assistantContent) != 3 {
		t.Fatalf("assistant content = %v", assistantContent)
	}
	toolUse, _ := assistantContent[1].(map[string]any)
	input, _ := toolUse["input"].(map[string]any)
	if toolUse["type"] != "tool_use" || toolUse["id"] != "toolu_1" || input["path"] != "a" {
		t.Fatalf("tool use = %v", toolUse)
	}
	toolTurn, _ := rawMessages[2].(map[string]any)
	if toolTurn["role"] != "user" {
		t.Fatalf("tool result role = %v", toolTurn["role"])
	}
	toolContent, _ := toolTurn["content"].([]any)
	if len(toolContent) != 2 {
		t.Fatalf("consecutive tool results were not merged: %v", toolContent)
	}
	toolResult, _ := toolContent[0].(map[string]any)
	if toolResult["type"] != "tool_result" || toolResult["tool_use_id"] != "toolu_1" {
		t.Fatalf("tool result = %v", toolResult)
	}
	secondResult, _ := toolContent[1].(map[string]any)
	if secondResult["tool_use_id"] != "toolu_2" {
		t.Fatalf("second tool result = %v", secondResult)
	}
	tools, _ := captured["tools"].([]any)
	tool, _ := tools[0].(map[string]any)
	if tool["name"] != "read" {
		t.Fatalf("tools = %v", captured["tools"])
	}
	schema, _ := tool["input_schema"].(map[string]any)
	if schema["type"] != "object" {
		t.Fatalf("input_schema = %v", tool["input_schema"])
	}
}

func TestAnthropicPingUnknownAndSignature(t *testing.T) {
	chunks := []string{
		"event: ping\ndata: {\"type\":\"ping\"}\n\n",
		"event: future\ndata: {\"type\":\"future_event\",\"value\":1}\n\n",
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"plan\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig-abc\"}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range chunks {
			// Split inside frames to exercise reassembly.
			for len(chunk) > 0 {
				n := 7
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

	model := config.ResolvedModel{Key: "fixture/dual", Model: "dual", API: "anthropic-messages", BaseURL: srv.URL + "/v1"}
	p := fixtureProvider(t, "anthropic-messages", model, model.BaseURL)
	events, err := runRequest(t, context.Background(), p, Request{})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if len(events) != 5 {
		t.Fatalf("events = %+v", events)
	}
	if events[0].Type != "thinking" || events[0].Delta != "plan" {
		t.Fatalf("thinking = %+v", events[0])
	}
	if events[1].Type != "signature" || events[1].Delta != "sig-abc" {
		t.Fatalf("signature = %+v", events[1])
	}
	if events[2].Type != "text" || events[2].Delta != "hi" {
		t.Fatalf("text = %+v", events[2])
	}
	if events[3].Type != "usage" || events[3].Usage.InputTokens != 5 || events[3].Usage.OutputTokens != 2 {
		t.Fatalf("usage = %+v", events[3])
	}
	if events[4].Type != "done" {
		t.Fatalf("terminal = %+v", events[4])
	}
}

func TestAnthropicUsageCacheTotals(t *testing.T) {
	chunks := []string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":1,\"cache_read_input_tokens\":3,\"cache_creation_input_tokens\":2}}}\n\n",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range chunks {
			io.WriteString(w, chunk)
		}
	}))
	defer srv.Close()

	model := config.ResolvedModel{Key: "fixture/dual", Model: "dual", API: "anthropic-messages", BaseURL: srv.URL + "/v1"}
	p := fixtureProvider(t, "anthropic-messages", model, model.BaseURL)
	events, err := runRequest(t, context.Background(), p, Request{})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var usage *agent.Usage
	for _, ev := range events {
		if ev.Type == "usage" {
			usage = ev.Usage
		}
	}
	if usage == nil {
		t.Fatalf("no usage event: %+v", events)
	}
	if usage.InputTokens != 10 || usage.OutputTokens != 5 || usage.CacheReadTokens != 3 || usage.CacheWriteTokens != 2 {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestAnthropicAbortMidStream(t *testing.T) {
	fixture := loadFixture(t, "anthropic-messages")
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

	model := config.ResolvedModel{Key: "fixture/dual", Model: "dual", API: "anthropic-messages", BaseURL: srv.URL + "/v1"}
	p := fixtureProvider(t, "anthropic-messages", model, model.BaseURL)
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
	if Classify(err).Kind != "aborted" {
		t.Fatalf("classification = %+v", Classify(err))
	}
	if len(events) != 1 || events[0].Type != "text" || events[0].Delta != "first" {
		t.Fatalf("events = %+v", events)
	}
}

func TestAnthropicErrorEvent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"overloaded\"}}\n\n")
	}))
	defer srv.Close()

	model := config.ResolvedModel{Key: "fixture/dual", Model: "dual", API: "anthropic-messages", BaseURL: srv.URL + "/v1"}
	p := fixtureProvider(t, "anthropic-messages", model, model.BaseURL)
	events, err := runRequest(t, context.Background(), p, Request{})
	if err == nil {
		t.Fatal("expected error")
	}
	classified := Classify(err)
	if !classified.Retryable || classified.Message != "overloaded" {
		t.Fatalf("classified = %+v", classified)
	}
	if len(events) != 1 || events[0].Type != "error" || !events[0].Retryable {
		t.Fatalf("events = %+v", events)
	}

	// Anthropic refuses a key with HTTP 401; the loop rotates keys on kind auth.
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"bad token"}}`)
	}))
	defer authSrv.Close()
	authModel := config.ResolvedModel{Key: "fixture/dual", Model: "dual", API: "anthropic-messages", BaseURL: authSrv.URL + "/v1"}
	authProvider := fixtureProvider(t, "anthropic-messages", authModel, authModel.BaseURL)
	_, authErr := runRequest(t, context.Background(), authProvider, Request{})
	if authErr == nil || Classify(authErr).Retryable || Classify(authErr).Kind != "auth" {
		t.Fatalf("auth event = %+v", Classify(authErr))
	}
}

func TestAnthropicRefusal(t *testing.T) {
	chunks := []string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":4,\"output_tokens\":1}}}\n\n",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"refusal\"},\"usage\":{\"output_tokens\":2}}\n\n",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range chunks {
			io.WriteString(w, chunk)
		}
	}))
	defer srv.Close()

	model := config.ResolvedModel{Key: "fixture/dual", Model: "dual", API: "anthropic-messages", BaseURL: srv.URL + "/v1"}
	p := fixtureProvider(t, "anthropic-messages", model, model.BaseURL)
	events, err := runRequest(t, context.Background(), p, Request{})
	if err == nil {
		t.Fatal("expected refusal error")
	}
	classified := Classify(err)
	if classified.Retryable || classified.Kind != "validation" {
		t.Fatalf("classified = %+v", classified)
	}
	for _, ev := range events {
		if ev.Type == "done" {
			t.Fatalf("refusal emitted done: %+v", events)
		}
	}
	var sawUsage, sawError bool
	for _, ev := range events {
		if ev.Type == "usage" && ev.Usage.InputTokens == 4 && ev.Usage.OutputTokens == 2 {
			sawUsage = true
		}
		if ev.Type == "error" && !ev.Retryable {
			sawError = true
		}
	}
	if !sawUsage || !sawError {
		t.Fatalf("events = %+v", events)
	}
}

func TestAnthropicListModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.Header.Get("x-api-key") != "fixture-key" {
			t.Errorf("x-api-key = %q", r.Header.Get("x-api-key"))
		}
		io.WriteString(w, `{"data":[{"id":"claude-alpha"},{"id":"claude-beta"}]}`)
	}))
	defer srv.Close()

	client, ok := fixtureProvider(t, "anthropic-messages", config.ResolvedModel{Model: "dual"}, srv.URL+"/v1").(APIClient)
	if !ok {
		t.Fatal("anthropic transport is not an APIClient")
	}
	ids, err := client.ListModels(context.Background(), ListRequest{APIKey: "fixture-key"})
	if err != nil {
		t.Fatalf("list models: %v", err)
	}
	if strings.Join(ids, ",") != "claude-alpha,claude-beta" {
		t.Fatalf("ids = %v", ids)
	}
}

func TestAnthropicRoundTripsThinkingSignature(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &captured)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"plan\"}}\n\n")
		io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig-abc\"}}\n\n")
		io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	model := config.ResolvedModel{Key: "fixture/dual:high", Model: "dual", API: "anthropic-messages", BaseURL: srv.URL + "/v1", Thinking: "high"}
	p := fixtureProvider(t, "anthropic-messages", model, model.BaseURL)
	messages := []agent.Message{
		{Role: agent.RoleUser, Content: []agent.ContentPart{{Type: "text", Text: "go"}}},
		{Role: agent.RoleAssistant, Content: []agent.ContentPart{
			{Type: "thinking", Text: "plan", Signature: "sig-abc"},
			{Type: "thinking", Text: "unsigned"},
			{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "toolu_1", Name: "read", Arguments: `{}`}},
		}},
		{Role: agent.RoleTool, Content: []agent.ContentPart{
			{Type: "tool_result", ToolResult: &agent.ToolResult{ToolCallID: "toolu_1", Content: "body"}},
		}},
	}
	tools := []agent.Tool{{Name: "read", Schema: `{"type":"object"}`}}
	events, err := runRequest(t, context.Background(), p, Request{Messages: messages, Tools: tools})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var signature string
	for _, ev := range events {
		if ev.Type == "signature" {
			signature = ev.Delta
		}
	}
	if signature != "sig-abc" {
		t.Fatalf("signature event = %q, events = %+v", signature, events)
	}
	raw, _ := captured["messages"].([]any)
	assistant, _ := raw[1].(map[string]any)
	content, _ := assistant["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("assistant content = %v", content)
	}
	first, _ := content[0].(map[string]any)
	if first["type"] != "thinking" || first["thinking"] != "plan" || first["signature"] != "sig-abc" {
		t.Fatalf("leading block = %v", first)
	}
}

func TestAnthropicRoundTripsRedactedThinking(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &captured)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"redacted_thinking\",\"data\":\"opaque-1\"}}\n\n")
		io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	model := config.ResolvedModel{Key: "fixture/dual:high", Model: "dual", API: "anthropic-messages", BaseURL: srv.URL + "/v1", Thinking: "high"}
	p := fixtureProvider(t, "anthropic-messages", model, model.BaseURL)
	messages := []agent.Message{
		{Role: agent.RoleUser, Content: []agent.ContentPart{{Type: "text", Text: "go"}}},
		{Role: agent.RoleAssistant, Content: []agent.ContentPart{
			{Type: "redacted_thinking", Data: "opaque-0"},
			{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "toolu_1", Name: "read", Arguments: `{}`}},
		}},
		{Role: agent.RoleTool, Content: []agent.ContentPart{
			{Type: "tool_result", ToolResult: &agent.ToolResult{ToolCallID: "toolu_1", Content: "body"}},
		}},
	}
	tools := []agent.Tool{{Name: "read", Schema: `{"type":"object"}`}}
	events, err := runRequest(t, context.Background(), p, Request{Messages: messages, Tools: tools})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var redacted []string
	for _, ev := range events {
		if ev.Type == "redacted_thinking" {
			redacted = append(redacted, ev.Delta)
		}
	}
	if len(redacted) != 1 || redacted[0] != "opaque-1" {
		t.Fatalf("redacted_thinking events = %v, events = %+v", redacted, events)
	}
	raw, _ := captured["messages"].([]any)
	assistant, _ := raw[1].(map[string]any)
	content, _ := assistant["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("assistant content = %v", content)
	}
	first, _ := content[0].(map[string]any)
	if len(first) != 2 || first["type"] != "redacted_thinking" || first["data"] != "opaque-0" {
		t.Fatalf("leading block = %v, want only type and data", first)
	}
}

func TestAnthropicCoalescesAdjacentUserTurns(t *testing.T) {
	var captured struct {
		Messages []struct {
			Role    string           `json:"role"`
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &captured)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()
	model := config.ResolvedModel{Key: "fixture/m", Model: "m", MaxTokens: 1000}
	p := fixtureProvider(t, "anthropic-messages", model, srv.URL)
	user := func(text string) agent.Message {
		return agent.Message{Role: agent.RoleUser, Content: []agent.ContentPart{{Type: "text", Text: text}}}
	}
	_, err := runRequest(t, context.Background(), p, Request{Tools: []agent.Tool{{Name: "read"}}, Messages: []agent.Message{
		user("go"),
		{Role: agent.RoleAssistant, Content: []agent.ContentPart{{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "t1", Name: "read", Arguments: `{}`}}}},
		{Role: agent.RoleTool, Content: []agent.ContentPart{{Type: "tool_result", ToolResult: &agent.ToolResult{ToolCallID: "t1", Content: "ok"}}}},
		user("steer one"),
		user("steer two"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	out := captured.Messages
	if len(out) != 3 {
		t.Fatalf("messages = %+v", out)
	}
	var texts []string
	for _, block := range out[2].Content {
		if block["type"] == "text" {
			texts = append(texts, block["text"].(string))
		}
	}
	if out[2].Role != "user" || out[2].Content[0]["type"] != "tool_result" || strings.Join(texts, "|") != "steer one|steer two" {
		t.Fatalf("merged turn = %+v", out[2])
	}
	for i := 1; i < len(out); i++ {
		if out[i].Role == out[i-1].Role {
			t.Fatalf("roles do not alternate: %+v", out)
		}
	}
}

func TestAnthropicStartBlockPayloads(t *testing.T) {
	chunks := []string{
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"plan\"}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"hi\"}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
		// A proxy that inlines the whole input and sends no deltas.
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"read\",\"input\":{\"path\":\"a\"}}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":2}\n\n",
		// The native shape: an empty input in the start block, arguments as deltas.
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":3,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_2\",\"name\":\"read\",\"input\":{}}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":3,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"b\\\"}\"}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":3}\n\n",
		// No input at all anywhere.
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":4,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_3\",\"name\":\"ls\",\"input\":{}}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":4}\n\n",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range chunks {
			io.WriteString(w, chunk)
		}
	}))
	defer srv.Close()

	model := config.ResolvedModel{Key: "fixture/dual", Model: "dual", API: "anthropic-messages", BaseURL: srv.URL + "/v1"}
	p := fixtureProvider(t, "anthropic-messages", model, model.BaseURL)
	events, err := runRequest(t, context.Background(), p, Request{})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var got []string
	for _, ev := range events {
		switch ev.Type {
		case "thinking", "text":
			got = append(got, ev.Type+":"+ev.Delta)
		case "tool_call":
			got = append(got, "tool_call:"+ev.ToolCall.ID+":"+ev.ToolCall.Arguments)
		}
	}
	want := []string{
		"thinking:plan", "text:hi",
		`tool_call:toolu_1:{"path":"a"}`,
		`tool_call:toolu_2:{"path":"b"}`,
		"tool_call:toolu_3:{}",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("events = %q, want %q", got, want)
	}
}

func TestAnthropicThinkingBudgetRespectsDeclaredMaxTokens(t *testing.T) {
	var captured struct {
		MaxTokens int `json:"max_tokens"`
		Thinking  *struct {
			BudgetTokens int `json:"budget_tokens"`
		} `json:"thinking"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured.Thinking = nil
		_ = json.Unmarshal(body, &captured)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()
	cases := []struct {
		name                string
		maxTokens           int
		thinking            string
		wantMax, wantBudget int
	}{
		{"max effort on a 16384 model", 16384, "max", 16384, 15360},
		{"fits unchanged", 32000, "max", 32000, 16384},
		{"4000 model at high", 4000, "high", 4000, 2976},
		{"too small for thinking", 1500, "high", 1500, 0},
		{"no declared limit", 0, "max", 8192, 7168},
		{"no declared limit, no thinking", 0, "", 8192, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := config.ResolvedModel{Key: "fixture/m", Model: "m", MaxTokens: tc.maxTokens, Thinking: tc.thinking}
			p := fixtureProvider(t, "anthropic-messages", model, srv.URL)
			if _, err := runRequest(t, context.Background(), p, Request{}); err != nil {
				t.Fatal(err)
			}
			budget := 0
			if captured.Thinking != nil {
				budget = captured.Thinking.BudgetTokens
			}
			if captured.MaxTokens != tc.wantMax || budget != tc.wantBudget {
				t.Errorf("max_tokens %d budget %d, want %d %d", captured.MaxTokens, budget, tc.wantMax, tc.wantBudget)
			}
		})
	}
}

func TestAnthropicProxyBaseKeepsItsPath(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()
	for base, want := range map[string]string{
		"/v1/anthropic": "/v1/anthropic/messages",
		"/anthropic":    "/anthropic/v1/messages",
		"":              "/v1/messages",
	} {
		model := config.ResolvedModel{Key: "fixture/m", Model: "m", MaxTokens: 1000}
		p := fixtureProvider(t, "anthropic-messages", model, srv.URL+base)
		if _, err := runRequest(t, context.Background(), p, Request{}); err != nil {
			t.Fatal(err)
		}
		if path != want {
			t.Errorf("base %q: upstream path %s, want %s", base, path, want)
		}
	}
}
