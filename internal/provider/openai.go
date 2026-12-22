package provider

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
)

// openAITransport speaks Chat Completions to the embedded gateway, which
// calls the model's own API: one chat completion request streamed as SSE
// `data:` chunks ending in `[DONE]`.
type openAITransport struct {
	model config.ResolvedModel
}

type oaContentPart struct {
	Type     string      `json:"type"`
	Text     string      `json:"text,omitempty"`
	ImageURL *oaImageURL `json:"image_url,omitempty"`
}

type oaImageURL struct {
	URL string `json:"url"`
}

type oaToolCall struct {
	ID       string         `json:"id"`
	Type     string         `json:"type"`
	Function oaToolFunction `json:"function"`
}

type oaToolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments,omitempty"`
}

type oaMessage struct {
	Role       string       `json:"role"`
	Content    any          `json:"content,omitempty"`
	ToolCalls  []oaToolCall `json:"tool_calls,omitempty"`
	ToolCallID string       `json:"tool_call_id,omitempty"`
	// ThinkingBlocks and ReasoningItems are the gateway's reasoning state of
	// an Anthropic or Responses model, sent back on its assistant message.
	ThinkingBlocks []oaThinkingBlock `json:"thinking_blocks,omitempty"`
	ReasoningItems json.RawMessage   `json:"reasoning_items,omitempty"`
}

type oaThinkingBlock struct {
	Type string `json:"type"` // thinking | redacted_thinking
	// Thinking is nil on a redacted block, which Anthropic rejects with one.
	Thinking  *string `json:"thinking,omitempty"`
	Signature string  `json:"signature,omitempty"`
	Data      string  `json:"data,omitempty"` // redacted_thinking: opaque payload
}

type oaTool struct {
	Type     string           `json:"type"`
	Function oaToolDefinition `json:"function"`
}

type oaToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type oaStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type oaRequest struct {
	Model           string           `json:"model"`
	Messages        []oaMessage      `json:"messages"`
	Tools           []oaTool         `json:"tools,omitempty"`
	Stream          bool             `json:"stream"`
	StreamOptions   *oaStreamOptions `json:"stream_options,omitempty"`
	MaxTokens       int              `json:"max_tokens,omitempty"`
	ReasoningEffort string           `json:"reasoning_effort,omitempty"`
}

// chatRoute is where one Chat Completions request goes: the embedded gateway,
// or with the nogateway build tag the provider itself.
type chatRoute struct {
	url    string
	model  string // the model name the request carries
	client *http.Client
	bearer string // API key the request carries itself; empty through the gateway
}

// Stream performs one Chat Completions request on the route of the model.
func (t *openAITransport) Stream(ctx context.Context, req Request) error {
	if req.Stream == nil {
		return errNoStream
	}
	body, err := t.buildRequest(req)
	if err != nil {
		return terminal(req.Stream, err)
	}
	model := t.model
	model.Model, model.BaseURL = t.modelID(req), t.baseURL(req)
	rt, err := route(model, req.APIKey)
	if err != nil {
		return terminal(req.Stream, err)
	}
	body.Model = rt.model
	encoded, err := json.Marshal(body)
	if err != nil {
		return terminal(req.Stream, &Error{Kind: "validation", Message: "encode request: " + err.Error()})
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, rt.url, bytes.NewReader(encoded))
	if err != nil {
		return terminal(req.Stream, &Error{Kind: "validation", Message: redactSecrets(err.Error(), req.APIKey), Retryable: false})
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if rt.bearer != "" {
		httpReq.Header.Set("Authorization", "Bearer "+rt.bearer)
	}

	resp, err := rt.client.Do(httpReq)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return terminal(req.Stream, transportError(err, req.APIKey))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := readErrorBody(resp.Body)
		httpErr := httpError(resp.StatusCode, openAIErrorDetail(detail), req.APIKey)
		httpErr.RetryAfter = retryAfter(resp.Header)
		httpErr.NoReplay = noReplay(resp.Header)
		return terminal(req.Stream, httpErr)
	}
	return t.readStream(ctx, resp.Body, req)
}

func (t *openAITransport) baseURL(req Request) string {
	if req.Model.BaseURL != "" {
		return req.Model.BaseURL
	}
	return t.model.BaseURL
}

func (t *openAITransport) buildRequest(req Request) (*oaRequest, error) {
	out := &oaRequest{
		Model:         t.modelID(req),
		Stream:        true,
		StreamOptions: &oaStreamOptions{IncludeUsage: true},
		MaxTokens:     t.model.MaxTokens,
	}
	if req.Model.MaxTokens > 0 {
		out.MaxTokens = req.Model.MaxTokens
	}
	if out.MaxTokens == 0 && t.model.API == "anthropic-messages" {
		// Messages requires a limit; without one the gateway's is 4096.
		out.MaxTokens = 8192
	}
	level := req.Model.Thinking
	if level == "" {
		level = t.model.Thinking
	}
	if effort := reasoningEffort(level); effort != "" {
		out.ReasoningEffort = effort
	}
	if req.System != "" {
		out.Messages = append(out.Messages, oaMessage{Role: "system", Content: req.System})
	}
	// A tool message is text on the wire, so the images of a run of results
	// follow it in a user message, as omp sends them.
	vision := slices.Contains(req.Model.Input, "image")
	var images []agent.ContentPart
	attach := func() {
		if len(images) > 0 {
			content := append([]agent.ContentPart{{Type: "text", Text: "Attached image(s) from tool result:"}}, images...)
			out.Messages = append(out.Messages, oaMessage{Role: "user", Content: oaContent(content)})
			images = nil
		}
	}
	messages := pairToolCalls(req.Messages)
	omit := 0
	if vision {
		omit = oldImages(messages)
	}
	for _, msg := range messages {
		if msg.Role != agent.RoleTool {
			attach()
		}
		switch msg.Role {
		case agent.RoleSystem:
			out.Messages = append(out.Messages, oaMessage{Role: "system", Content: textOf(msg.Content)})
		case agent.RoleAssistant:
			m := oaMessage{Role: "assistant"}
			var text strings.Builder
			for _, part := range msg.Content {
				// Reasoning state goes back only to the provider and model that
				// made it. Only reasoning parts name one.
				if part.Provider != "" && (part.Provider != cmp.Or(req.Model.Provider, t.model.Provider) || part.Model != out.Model) {
					continue
				}
				switch part.Type {
				case "thinking":
					switch t.model.API {
					case "anthropic-messages":
						// Anthropic accepts a thinking block only with its signature.
						if part.Signature != "" {
							m.ThinkingBlocks = append(m.ThinkingBlocks, oaThinkingBlock{Type: "thinking", Thinking: &part.Text, Signature: part.Signature})
						}
					case "openai-responses", "azure-openai-responses":
						m.ReasoningItems = part.Reasoning
					}
				case "redacted_thinking":
					// Anthropic needs its redacted blocks back, as the signed ones.
					if t.model.API == "anthropic-messages" && part.Data != "" {
						m.ThinkingBlocks = append(m.ThinkingBlocks, oaThinkingBlock{Type: "redacted_thinking", Data: part.Data})
					}
				case "text":
					text.WriteString(part.Text)
				case "tool_call":
					if part.ToolCall == nil {
						continue
					}
					m.ToolCalls = append(m.ToolCalls, oaToolCall{
						ID:       part.ToolCall.ID,
						Type:     "function",
						Function: oaToolFunction{Name: part.ToolCall.Name, Arguments: part.ToolCall.Arguments},
					})
				}
			}
			if text.Len() > 0 {
				m.Content = text.String()
			}
			if m.Content != nil || len(m.ToolCalls) > 0 {
				out.Messages = append(out.Messages, m)
			}
		case agent.RoleTool:
			for _, part := range msg.Content {
				switch {
				case part.Type == "tool_result" && part.ToolResult != nil:
					out.Messages = append(out.Messages, oaMessage{
						Role:       "tool",
						ToolCallID: part.ToolResult.ToolCallID,
						Content:    part.ToolResult.Content,
					})
				case part.Type == "image" && omit > 0:
					omit--
					last := &out.Messages[len(out.Messages)-1]
					last.Content = fmt.Sprintf("%s\n%s", last.Content, omittedImage)
				case part.Type == "image" && vision:
					images = append(images, part)
				case part.Type == "image":
					// pairToolCalls puts a result ahead of its images.
					last := &out.Messages[len(out.Messages)-1]
					last.Content = fmt.Sprintf("%s\n[image omitted: model does not support vision]", last.Content)
				}
			}
		default:
			parts := slices.Clone(msg.Content)
			for i := range parts {
				if parts[i].Type == "image" && omit > 0 {
					omit--
					parts[i] = agent.ContentPart{Type: "text", Text: "\n" + omittedImage}
				}
			}
			out.Messages = append(out.Messages, oaMessage{Role: string(msg.Role), Content: oaContent(parts)})
		}
	}
	attach()
	for _, tool := range req.Tools {
		parameters, err := schemaJSON(tool.Schema)
		if err != nil {
			return nil, &Error{
				Kind:      "validation",
				Message:   fmt.Sprintf("tool %q schema: %v", tool.Name, err),
				Retryable: false,
			}
		}
		out.Tools = append(out.Tools, oaTool{
			Type: "function",
			Function: oaToolDefinition{
				Name:        tool.Name,
				Description: tool.Description,
				Parameters:  parameters,
			},
		})
	}
	return out, nil
}

func (t *openAITransport) modelID(req Request) string {
	if req.Model.Model != "" {
		return req.Model.Model
	}
	return t.model.Model
}

func (t *openAITransport) readStream(ctx context.Context, body io.Reader, req Request) error {
	reader := bufio.NewReaderSize(body, 64*1024)
	tools := map[int]*oaPendingTool{}
	var order []int
	usageSent := false
	filtered := false
	truncated := false // the response was cut at the output token limit

	flushTools := func() error {
		for _, index := range order {
			tool := tools[index]
			if tool == nil {
				continue
			}
			args := tool.args.String()
			// On a cut-off response, no arguments means they never arrived.
			if strings.TrimSpace(args) == "" && !truncated {
				args = "{}"
			}
			if err := emit(req.Stream, agent.StreamEvent{
				Type: "tool_call",
				ToolCall: &agent.ToolCall{
					ID:        tool.id,
					Name:      tool.name,
					Arguments: args,
				},
			}); err != nil {
				return err
			}
		}
		tools = map[int]*oaPendingTool{}
		order = nil
		return nil
	}

	for {
		frame, err := ReadFrame(reader)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if errors.Is(err, io.EOF) {
				return terminal(req.Stream, &Error{
					StatusCode: 200,
					Kind:       "network",
					Message:    "stream ended before [DONE]",
					Retryable:  true,
				})
			}
			return terminal(req.Stream, &Error{
				StatusCode: 200,
				Kind:       "network",
				Message:    redactSecrets(err.Error(), req.APIKey),
				Retryable:  true,
			})
		}
		data := strings.TrimSpace(frame.Data)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			if err := flushTools(); err != nil {
				return err
			}
			if filtered {
				return terminal(req.Stream, &Error{
					StatusCode: 200,
					Kind:       "validation",
					Message:    "provider stopped the response with content_filter",
					Retryable:  false,
				})
			}
			done := agent.StreamEvent{Type: "done"}
			if truncated {
				done.StopReason = "length"
			}
			return emit(req.Stream, done)
		}

		var chunk oaChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return terminal(req.Stream, &Error{
				StatusCode: 200,
				Kind:       "validation",
				Message:    redactSecrets("malformed stream event: "+snippet(data), req.APIKey),
				Retryable:  false,
			})
		}
		if chunk.Error != nil {
			return terminal(req.Stream, chunkError(chunk.Error, req.APIKey))
		}
		for _, choice := range chunk.Choices {
			// Some gateways mirror one reasoning text into both fields.
			reasoning := choice.Delta.ReasoningContent
			if reasoning == "" {
				reasoning = choice.Delta.Reasoning
			}
			if err := emitText(req.Stream, "thinking", reasoning); err != nil {
				return err
			}
			if err := emitText(req.Stream, "text", choice.Delta.Content); err != nil {
				return err
			}
			for _, block := range choice.Delta.ThinkingBlocks {
				if block.Type == "redacted_thinking" {
					if err := emitText(req.Stream, "redacted_thinking", block.Data); err != nil {
						return err
					}
					continue
				}
				if err := emitText(req.Stream, "signature", block.Signature); err != nil {
					return err
				}
			}
			if len(choice.Delta.ReasoningItems) > 0 && string(choice.Delta.ReasoningItems) != "null" {
				if err := emitText(req.Stream, "reasoning", string(choice.Delta.ReasoningItems)); err != nil {
					return err
				}
			}
			for _, call := range choice.Delta.ToolCalls {
				index := 0
				switch {
				case call.Index != nil:
					index = *call.Index
				case len(order) > 0:
					// Some servers omit index: a chunk with a new id starts a
					// fresh call, any other chunk continues the latest one.
					index = order[len(order)-1]
					if prev := tools[index]; call.ID != "" && prev.id != "" && prev.id != call.ID {
						index = -len(order) - 1
					}
				}
				tool := tools[index]
				if tool == nil {
					tool = &oaPendingTool{}
					tools[index] = tool
					order = append(order, index)
				}
				if call.ID != "" {
					tool.id = call.ID
				}
				if call.Function.Name != "" {
					tool.name = call.Function.Name
				}
				tool.args.WriteString(call.Function.Arguments)
			}
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				truncated = truncated || *choice.FinishReason == "length"
				if err := flushTools(); err != nil {
					return err
				}
				// The usage chunk may still follow; the error ends the stream at [DONE].
				filtered = filtered || *choice.FinishReason == "content_filter"
			}
		}
		if chunk.Usage != nil && !usageSent {
			usageSent = true
			cached, written := 0, 0
			if chunk.Usage.PromptTokensDetails != nil {
				cached = chunk.Usage.PromptTokensDetails.CachedTokens
				written = chunk.Usage.PromptTokensDetails.CacheWriteTokens
			}
			usage := &agent.Usage{
				InputTokens:      uncachedPromptTokens(chunk.Usage.PromptTokens, cached+written),
				OutputTokens:     chunk.Usage.CompletionTokens,
				CacheReadTokens:  cached,
				CacheWriteTokens: written,
			}
			if err := emit(req.Stream, agent.StreamEvent{Type: "usage", Usage: usage}); err != nil {
				return err
			}
		}
	}
}

// uncachedPromptTokens converts OpenAI's cache-inclusive prompt_tokens into
// the native Usage contract: InputTokens is the uncached prompt, while
// CacheReadTokens and CacheWriteTokens carry the cached portion. Providers that omit cache
// details keep their prompt count unchanged.
func uncachedPromptTokens(prompt, cached int) int {
	if cached <= 0 {
		return prompt
	}
	if cached >= prompt {
		return 0
	}
	return prompt - cached
}

type oaPendingTool struct {
	id   string
	name string
	args strings.Builder
}

type oaChunk struct {
	Error   *oaChunkError `json:"error"`
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			// The gateway's reasoning state: thinking text and signature
			// of an Anthropic model, or a Responses model's items.
			ThinkingBlocks []oaThinkingBlock `json:"thinking_blocks"`
			ReasoningItems json.RawMessage   `json:"reasoning_items"`
			ToolCalls      []struct {
				Index    *int   `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
			// CacheWriteTokens is the gateway's (and OpenRouter's) count of
			// prompt tokens written to the cache.
			CacheWriteTokens int `json:"cache_write_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

type oaChunkError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code"` // a string, or a number from some providers
}

func chunkError(e *oaChunkError, apiKey string) *Error {
	code := ""
	if e.Code != nil {
		code = fmt.Sprint(e.Code)
	}
	label := strings.ToLower(e.Type + " " + code)
	retryable := true
	switch {
	case strings.Contains(label, "invalid_request"),
		strings.Contains(label, "content_filter"),
		strings.Contains(label, "context_length"),
		strings.Contains(label, "insufficient_quota"),
		strings.Contains(label, "authentication"),
		strings.Contains(label, "permission"),
		strings.Contains(label, "not_found"):
		retryable = false
	}
	if promptRefusal.MatchString(e.Message) {
		retryable = false
	}
	kind := "server"
	if !retryable {
		kind = "validation"
	}
	message := e.Message
	if message == "" {
		message = strings.TrimSpace(e.Type + " " + code)
	}
	if message == "" {
		message = "provider stream error"
	}
	return &Error{Kind: kind, Message: redactSecrets(message, apiKey), Retryable: retryable}
}

// openAIErrorDetail extracts the human message from an OpenAI error envelope,
// tolerating flat `{message:...}` and bare-string error bodies.
func openAIErrorDetail(body string) string {
	var envelope struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal([]byte(body), &envelope) == nil {
		if len(envelope.Error) > 0 {
			var object struct {
				Message string `json:"message"`
			}
			if json.Unmarshal(envelope.Error, &object) == nil && object.Message != "" {
				return object.Message
			}
			var text string
			if json.Unmarshal(envelope.Error, &text) == nil && text != "" {
				return text
			}
		}
		if envelope.Message != "" {
			return envelope.Message
		}
	}
	return body
}

// readErrorBody bounds an error response so a misbehaving gateway cannot make
// a failure unbounded.
func readErrorBody(body io.Reader) string {
	data, err := io.ReadAll(io.LimitReader(body, 8<<10))
	if err != nil && len(data) == 0 {
		return ""
	}
	return string(data)
}

func snippet(data string) string {
	data = strings.TrimSpace(data)
	if len(data) > 200 {
		return cutUTF8(data, 200) + "..."
	}
	return data
}

func reasoningEffort(level string) string {
	switch level {
	case "", "off", "auto", "inherit":
		return ""
	default:
		return level
	}
}

func textOf(parts []agent.ContentPart) string {
	var text strings.Builder
	for _, part := range parts {
		if part.Type == "text" {
			text.WriteString(part.Text)
		}
	}
	return text.String()
}

// maxRequestImages bounds the encoded images of one request: the gateway
// refuses a body over 32 MB, which also holds the text.
const maxRequestImages = 24 << 20

const omittedImage = "[image omitted: older images are left out of a large request]"

// oldImages is how many of the oldest images a request leaves out. Passing the
// limit drops to half of it at once, so the start of the request, which the
// prompt cache keys on, changes rarely.
func oldImages(messages []agent.Message) int {
	var sizes []int
	first, sum := 0, 0
	for _, msg := range messages {
		for _, part := range msg.Content {
			if part.Type != "image" {
				continue
			}
			sizes = append(sizes, len(part.Data))
			if sum += len(part.Data); sum > maxRequestImages {
				for first < len(sizes)-1 && sum > maxRequestImages/2 {
					sum -= sizes[first]
					first++
				}
			}
		}
	}
	return first
}

func oaContent(parts []agent.ContentPart) any {
	var out []oaContentPart
	var text strings.Builder
	for _, part := range parts {
		switch part.Type {
		case "text":
			text.WriteString(part.Text)
		case "image":
			media := part.MediaType
			if media == "" {
				media = "image/png"
			}
			out = append(out, oaContentPart{
				Type:     "image_url",
				ImageURL: &oaImageURL{URL: "data:" + media + ";base64," + part.Data},
			})
		}
	}
	if len(out) == 0 {
		return text.String()
	}
	if text.Len() > 0 {
		out = append([]oaContentPart{{Type: "text", Text: text.String()}}, out...)
	}
	return out
}

func schemaJSON(schema string) (json.RawMessage, error) {
	schema = strings.TrimSpace(schema)
	if schema == "" {
		return json.RawMessage(`{"type":"object","properties":{}}`), nil
	}
	var value any
	if err := json.Unmarshal([]byte(schema), &value); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(encoded), nil
}
