// Package ompwire turns omp-lite's agent records and stream events into omp's
// wire shapes (packages/coding-agent/src/modes/rpc/wire): the messages of
// content.ts and the session events of events.ts. The json print mode, rpc and
// acp consume it.
package ompwire

import (
	"encoding/json"
	"strings"
	"time"

	"omp-lite/internal/agent"
)

// Meta describes the model a message came from and the loop's retry limit.
type Meta struct {
	Key        string // provider/model[:effort], as the loop names it
	Provider   string
	Model      string
	API        string
	MaxRetries int
}

// Message is an omp transcript message: UserMessage, AssistantMessage or
// ToolResultMessage.
type Message interface{ role() string }

// TextContent is omp's text content block.
type TextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ThinkingContent is omp's thinking content block.
type ThinkingContent struct {
	Type              string `json:"type"`
	Thinking          string `json:"thinking"`
	ThinkingSignature string `json:"thinkingSignature,omitempty"`
}

// ImageContent is omp's inline image block.
type ImageContent struct {
	Type     string `json:"type"`
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
}

// ToolCall is omp's tool call block; Arguments is always a JSON object.
type ToolCall struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// UsageCost is omp's cost breakdown; omp-lite reports zeros.
type UsageCost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
	Total      float64 `json:"total"`
}

// Usage is omp's token accounting.
type Usage struct {
	Input       int       `json:"input"`
	Output      int       `json:"output"`
	CacheRead   int       `json:"cacheRead"`
	CacheWrite  int       `json:"cacheWrite"`
	TotalTokens int       `json:"totalTokens"`
	Cost        UsageCost `json:"cost"`
}

// UserMessage is omp's user message.
type UserMessage struct {
	Role      string `json:"role"`
	Content   []any  `json:"content"`
	Steering  bool   `json:"steering,omitempty"`
	Timestamp int64  `json:"timestamp"`
}

// AssistantMessage is omp's assistant message.
type AssistantMessage struct {
	Role         string `json:"role"`
	Content      []any  `json:"content"`
	API          string `json:"api"`
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	Usage        Usage  `json:"usage"`
	StopReason   string `json:"stopReason"`
	ErrorMessage string `json:"errorMessage,omitempty"`
	Timestamp    int64  `json:"timestamp"`
}

// ToolResultMessage is omp's tool result message.
type ToolResultMessage struct {
	Role       string `json:"role"`
	ToolCallID string `json:"toolCallId"`
	ToolName   string `json:"toolName"`
	Content    []any  `json:"content"`
	IsError    bool   `json:"isError"`
	Timestamp  int64  `json:"timestamp"`
}

// CompactionSummaryMessage is omp's compaction summary message. omp-lite does
// not record the token counts omp requires, so tokensBefore is 0.
type CompactionSummaryMessage struct {
	Role         string `json:"role"`
	Summary      string `json:"summary"`
	TokensBefore int    `json:"tokensBefore"`
	Timestamp    int64  `json:"timestamp"`
}

func (UserMessage) role() string              { return "user" }
func (AssistantMessage) role() string         { return "assistant" }
func (ToolResultMessage) role() string        { return "toolResult" }
func (CompactionSummaryMessage) role() string { return "compactionSummary" }

func millis(t time.Time) int64 {
	if t.IsZero() {
		t = time.Now()
	}
	return t.UnixMilli()
}

func newUser(text string, t time.Time, steering bool) UserMessage {
	return UserMessage{Role: "user", Content: []any{TextContent{Type: "text", Text: text}}, Steering: steering, Timestamp: millis(t)}
}

func newAssistant(meta Meta, t time.Time) AssistantMessage {
	return AssistantMessage{
		Role: "assistant", Content: []any{}, API: meta.API, Provider: meta.Provider, Model: meta.Model,
		StopReason: "stop", Timestamp: millis(t),
	}
}

func newToolResult(id, name, text string, isError bool, t time.Time) ToolResultMessage {
	return ToolResultMessage{
		Role: "toolResult", ToolCallID: id, ToolName: name, IsError: isError, Timestamp: millis(t),
		Content: []any{TextContent{Type: "text", Text: text}},
	}
}

// argsObject returns raw as a JSON object; anything else becomes {}.
func argsObject(raw string) json.RawMessage {
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &object) != nil || object == nil {
		return json.RawMessage("{}")
	}
	return json.RawMessage(raw)
}

func toolCall(call *agent.ToolCall) ToolCall {
	return ToolCall{Type: "toolCall", ID: call.ID, Name: call.Name, Arguments: argsObject(call.Arguments)}
}

func wireUsage(u *agent.Usage) Usage {
	if u == nil {
		return Usage{}
	}
	return Usage{
		Input: u.InputTokens, Output: u.OutputTokens, CacheRead: u.CacheReadTokens, CacheWrite: u.CacheWriteTokens,
		TotalTokens: u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheWriteTokens,
	}
}

func userContent(parts []agent.ContentPart) []any {
	out := []any{}
	for _, part := range parts {
		switch part.Type {
		case "text":
			out = append(out, TextContent{Type: "text", Text: part.Text})
		case "image":
			out = append(out, ImageContent{Type: "image", Data: part.Data, MimeType: part.MediaType})
		}
	}
	return out
}

// summaryBanner heads the compaction summary text the session writes; omp's
// summary field holds the text without it.
const summaryBanner = "Compaction summary\n\n"

// Messages converts transcript records to omp messages. An assistant message
// takes the usage event the loop writes right after it.
func Messages(records []agent.TranscriptRecord, meta Meta) []Message {
	var out []Message
	names := map[string]string{} // tool call id -> tool name
	last := -1                   // index of the latest assistant message in out
	for _, rec := range records {
		if rec.Event != nil && rec.Event.Type == "usage" && last >= 0 {
			msg := out[last].(AssistantMessage)
			msg.Usage = wireUsage(rec.Event.Usage)
			out[last] = msg
			continue
		}
		// The loop writes this event right after the answer a cancel cut short.
		if rec.Event != nil && rec.Event.Type == "error" && rec.Event.Error == "aborted" && last >= 0 && last == len(out)-1 {
			msg := out[last].(AssistantMessage)
			msg.StopReason, msg.ErrorMessage = "aborted", abortedText
			out[last] = msg
			continue
		}
		if rec.Message == nil {
			continue
		}
		msg := rec.Message
		switch msg.Role {
		case agent.RoleUser:
			out = append(out, UserMessage{Role: "user", Content: userContent(msg.Content), Timestamp: millis(msg.Time)})
		case agent.RoleSystem: // the only system record in a transcript is the compaction summary
			var texts []string
			for _, part := range msg.Content {
				if part.Type == "text" {
					texts = append(texts, part.Text)
				}
			}
			out = append(out, CompactionSummaryMessage{Role: "compactionSummary", Summary: strings.TrimPrefix(strings.Join(texts, "\n"), summaryBanner), Timestamp: millis(msg.Time)})
		case agent.RoleAssistant:
			asst := newAssistant(meta, msg.Time)
			for _, part := range msg.Content {
				switch part.Type {
				case "text":
					asst.Content = append(asst.Content, TextContent{Type: "text", Text: part.Text})
				case "thinking":
					asst.Content = append(asst.Content, ThinkingContent{Type: "thinking", Thinking: part.Text, ThinkingSignature: part.Signature})
				case "tool_call":
					if part.ToolCall != nil {
						names[part.ToolCall.ID] = part.ToolCall.Name
						asst.Content = append(asst.Content, toolCall(part.ToolCall))
						asst.StopReason = "toolUse"
					}
				}
			}
			out = append(out, asst)
			last = len(out) - 1
		case agent.RoleTool:
			for _, part := range msg.Content {
				if part.ToolResult == nil {
					continue
				}
				res := part.ToolResult
				out = append(out, newToolResult(res.ToolCallID, names[res.ToolCallID], res.Content, res.IsError, msg.Time))
			}
		}
	}
	return out
}
