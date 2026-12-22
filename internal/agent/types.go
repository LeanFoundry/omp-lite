// Package agent holds the language-neutral contracts that the Go and Rust
// candidates both implement in M0: messages, tool calls, stream events, and
// session records. The JSON wire shapes are pinned by
// protocol/transcript.schema.json.
package agent

import (
	"encoding/json"
	"time"
)

// Role is a transcript author.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
	RoleSystem    Role = "system"
)

// ContentPart is one element of a message body: text, thinking, image, or a
// tool call/result reference.
type ContentPart struct {
	Type       string      `json:"type"` // text | thinking | redacted_thinking | image | tool_call | tool_result
	Text       string      `json:"text,omitempty"`
	Signature  string      `json:"signature,omitempty"` // thinking: provider signature, replayed with the text
	MediaType  string      `json:"mediaType,omitempty"`
	Data       string      `json:"data,omitempty"` // base64 for image payloads; the opaque payload of redacted_thinking
	ToolCall   *ToolCall   `json:"toolCall,omitempty"`
	ToolResult *ToolResult `json:"toolResult,omitempty"`

	// Reasoning is a Responses model's opaque reasoning items (thinking
	// parts only), replayed on the next request.
	Reasoning json.RawMessage `json:"reasoning,omitempty"`
	// Provider and Model name the model that made a thinking or
	// redacted_thinking part, the only one its reasoning state goes back to.
	// Both are empty in transcripts written before they were recorded.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
}

// ToolCall is a model-requested invocation. Arguments stays raw JSON so a
// streaming provider can deliver partial text before the object closes.
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolResult is what a tool returns into the transcript.
type ToolResult struct {
	ToolCallID string `json:"toolCallId"`
	Content    string `json:"content"`
	IsError    bool   `json:"isError,omitempty"`
	// EndTurn ends the turn after this result, with no further model request.
	EndTurn bool `json:"-"`
	// Image is an image part the tool returns with its text. The loop stores
	// it behind the result, a shape older transcript readers already know.
	Image *ContentPart `json:"-"`
}

// Message is one transcript entry.
type Message struct {
	Role    Role          `json:"role"`
	Content []ContentPart `json:"content"`
	Time    time.Time     `json:"time"`
}

// StreamEvent is one normalized provider delta. Provider transports translate
// their wire format into this shape; the agent loop and UI consume only this.
// Only the schema's streamEvent shape (types text, thinking, tool_call, usage,
// done, error; fields type, delta, toolCall, usage, error, retryable) may be
// appended to the transcript. signature, reasoning, steer, tool_update and
// tool_result events, and the IsError, Replace, Model and StopReason fields, are
// in-process only.
type StreamEvent struct {
	Type      string    `json:"type"` // text | thinking | signature | redacted_thinking | reasoning | tool_call | usage | done | error | steer | tool_update | tool_result
	Delta     string    `json:"delta,omitempty"`
	ToolCall  *ToolCall `json:"toolCall,omitempty"`
	Usage     *Usage    `json:"usage,omitempty"`
	Error     string    `json:"error,omitempty"`
	Retryable bool      `json:"retryable,omitempty"`
	// ErrorKind is the provider error class (auth, rate_limit, ...) of an
	// error event a transport ends with; it stays off the wire.
	ErrorKind string `json:"-"`
	// RetryAfter is the delay the provider asked for on an error event; it
	// stays off the wire.
	RetryAfter time.Duration `json:"-"`
	// NoReplay is the provider's x-should-retry: false on an error event; it
	// stays off the wire.
	NoReplay bool `json:"-"`
	// RetryAttempt is set on an error event the loop retries on the same
	// model: the number of that retry, which starts after RetryDelay. Both
	// stay off the wire.
	RetryAttempt int           `json:"-"`
	RetryDelay   time.Duration `json:"-"`
	// IsError marks a tool_result event whose tool reported failure.
	IsError bool `json:"isError,omitempty"`
	// Replace marks a tool_update whose Delta is the whole output so far, not
	// a chunk to append.
	Replace bool `json:"replace,omitempty"`
	// Model is the model key a fallback switch moved to; it is set only on the
	// text delta that announces the switch.
	Model string `json:"model,omitempty"`
	// StopReason is "length" on the done event of a response cut at the output
	// token limit, and empty otherwise.
	StopReason string `json:"-"`
}

// Usage is provider-reported token accounting.
type Usage struct {
	InputTokens      int `json:"inputTokens"`
	OutputTokens     int `json:"outputTokens"`
	CacheReadTokens  int `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int `json:"cacheWriteTokens,omitempty"`
}

// Tool is the native tool contract: static JSON Schema, an approval class,
// and a streaming execute operation.
type Tool struct {
	Name        string `json:"name"`
	Label       string `json:"label,omitempty"`
	Description string `json:"description"`
	Schema      string `json:"schema"`   // JSON Schema document
	Approval    string `json:"approval"` // read | write | shell
}

// SessionHeader is the first JSONL record of a native session transcript.
// Native sessions live under ~/.omp/agent/lite/sessions and never touch the
// legacy v3 JSONL store.
type SessionHeader struct {
	Version   int       `json:"version"`
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"createdAt"`
	Cwd       string    `json:"cwd"`
	Provider  string    `json:"provider,omitempty"`
	Model     string    `json:"model,omitempty"`
}

// TranscriptRecord is a single JSONL record: header, message, or event.
// ID is stable across readers: the writer assigns it once when appending.
type TranscriptRecord struct {
	Type    string         `json:"type"` // header | message | event
	ID      string         `json:"id,omitempty"`
	Header  *SessionHeader `json:"header,omitempty"`
	Message *Message       `json:"message,omitempty"`
	Event   *StreamEvent   `json:"event,omitempty"`
	Time    time.Time      `json:"time"`
}
