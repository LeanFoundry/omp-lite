package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"omp-lite/internal/agent"
)

// AskOption is one selectable choice.
type AskOption struct {
	Label       string
	Description string
}

// AskRequest is one user question. Line mode, the TUI dialog, and any future
// web form all share this model.
type AskRequest struct {
	Question    string
	Options     []AskOption
	Multi       bool
	Recommended int // -1 when none
	Default     string
	Timeout     time.Duration
}

// AskAnswer is the user's response.
type AskAnswer struct {
	Text     string
	Selected []string
	Canceled bool
	TimedOut bool
	Skipped  bool
}

// Asker is the user-question surface. The line and interactive interfaces
// implement it and share one answer model.
type Asker interface {
	Ask(ctx context.Context, req AskRequest) (AskAnswer, error)
}

type askHandler struct {
	registry *Registry
}

type askArgs struct {
	Question    string   `json:"question"`
	HTML        string   `json:"html"`
	Options     []string `json:"options"`
	Multi       bool     `json:"multi"`
	Recommended *int     `json:"recommended"`
	Default     string   `json:"default"`
	Timeout     float64  `json:"timeout"`
}

const askSchema = `{
  "type": "object",
  "properties": {
    "question": {"type": "string"},
    "html": {"type": "string"},
    "options": {"type": "array", "items": {"type": "string"}},
    "multi": {"type": "boolean"},
    "recommended": {"type": "integer", "minimum": 0},
    "default": {"type": "string"},
    "timeout": {"type": "number", "minimum": 0}
  },
  "additionalProperties": false
}`

func (h *askHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:        "ask",
		Label:       "Ask",
		Description: "Ask the user one question: free text, a single choice, or multiple choices. Non-interactive sessions return an explicit default or no-answer result.",
		Schema:      askSchema,
		Approval:    "read",
	}
}

func (h *askHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args askArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("ask: invalid arguments: %v", err), IsError: true}, nil
	}
	question := strings.TrimSpace(args.Question)
	if question == "" && strings.TrimSpace(args.HTML) != "" {
		extracted, _ := ExtractHTMLText(strings.NewReader(args.HTML), 64<<10)
		question = strings.TrimSpace(extracted.Text)
	}
	if question == "" {
		return agent.ToolResult{Content: "ask: provide a question (or an HTML form with text)", IsError: true}, nil
	}
	recommended := -1
	if args.Recommended != nil && *args.Recommended >= 0 {
		recommended = *args.Recommended
	}
	if recommended >= len(args.Options) {
		return agent.ToolResult{Content: fmt.Sprintf("ask: recommended index %d is out of range for %d options", recommended, len(args.Options)), IsError: true}, nil
	}
	timeout := time.Duration(0)
	if args.Timeout > 0 {
		timeout = time.Duration(args.Timeout * float64(time.Second))
	}
	request := AskRequest{
		Question:    question,
		Options:     optionList(args.Options),
		Multi:       args.Multi,
		Recommended: recommended,
		Default:     args.Default,
		Timeout:     timeout,
	}

	var asker Asker
	if h.registry != nil {
		asker = h.registry.Asker()
	}
	if asker == nil {
		return nonInteractiveAnswer(request)
	}

	askCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		askCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	answer, err := asker.Ask(askCtx, request)
	if err != nil {
		if ctx.Err() != nil {
			return agent.ToolResult{Content: "ask: canceled", IsError: true}, nil
		}
		if timeout > 0 && askCtx.Err() != nil {
			if fallback, ok := fallbackAnswer(request); ok {
				return agent.ToolResult{Content: fallback}, nil
			}
			return agent.ToolResult{Content: "ask: timed out before the user answered; no answer was given", IsError: true}, nil
		}
		return agent.ToolResult{Content: fmt.Sprintf("ask: %v", err), IsError: true}, nil
	}
	switch {
	case answer.Canceled:
		return agent.ToolResult{Content: "ask: canceled by the user", IsError: true}, nil
	case answer.TimedOut:
		if fallback, ok := fallbackAnswer(request); ok {
			return agent.ToolResult{Content: fallback}, nil
		}
		return agent.ToolResult{Content: "ask: timed out before the user answered; no answer was given", IsError: true}, nil
	case answer.Skipped:
		return agent.ToolResult{Content: "ask: the user skipped the question", IsError: true}, nil
	}
	if len(answer.Selected) > 0 {
		return agent.ToolResult{Content: "answer: " + strings.Join(answer.Selected, ", ")}, nil
	}
	if strings.TrimSpace(answer.Text) == "" {
		return agent.ToolResult{Content: "ask: the user submitted an empty answer", IsError: true}, nil
	}
	return agent.ToolResult{Content: "answer: " + answer.Text}, nil
}

func optionList(options []string) []AskOption {
	out := make([]AskOption, 0, len(options))
	for _, option := range options {
		out = append(out, AskOption{Label: option})
	}
	return out
}

func fallbackAnswer(request AskRequest) (string, bool) {
	if request.Default != "" {
		return fmt.Sprintf("answer (recommended default after no response): %s", request.Default), true
	}
	if request.Recommended >= 0 && request.Recommended < len(request.Options) {
		return fmt.Sprintf("answer (recommended option after no response): %s", request.Options[request.Recommended].Label), true
	}
	return "", false
}

func nonInteractiveAnswer(request AskRequest) (agent.ToolResult, error) {
	if request.Default != "" {
		return agent.ToolResult{Content: "non-interactive session: used the default answer: " + request.Default}, nil
	}
	if request.Recommended >= 0 && request.Recommended < len(request.Options) {
		return agent.ToolResult{Content: "non-interactive session: used the recommended option: " + request.Options[request.Recommended].Label}, nil
	}
	return agent.ToolResult{
		Content: fmt.Sprintf("non-interactive session: no answer available for %q; ask again with a default or recommended option", request.Question),
		IsError: true,
	}, nil
}
