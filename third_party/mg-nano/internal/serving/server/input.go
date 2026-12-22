package server

import (
	"fmt"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
)

// ValidateInput checks the shared container shapes before adapters translate them.
// Provider-specific option support remains the responsibility of each adapter.
func ValidateInput(api string, obj map[string]any) *Rejection {
	if raw, exists := obj["stream"]; exists {
		if _, ok := raw.(bool); !ok {
			return InvalidInput("stream must be a boolean")
		}
	}
	for _, key := range []string{"metadata", "extra_body", "extra_headers"} {
		if raw := obj[key]; raw != nil {
			if _, ok := raw.(map[string]any); !ok {
				return InvalidInput(key + " must be an object")
			}
		}
	}
	for _, key := range []string{"tools", "tool_calls"} {
		if raw := obj[key]; raw != nil {
			items, ok := raw.([]any)
			if !ok {
				return InvalidInput(key + " must be an array")
			}
			for _, item := range items {
				if _, ok := item.(map[string]any); !ok {
					return InvalidInput(key + " items must be objects")
				}
			}
		}
	}
	key := "messages"
	if api == adapter.APIResponses {
		key = "input"
		if _, ok := obj[key].(string); ok {
			return nil
		}
		// A stored prompt template stands in for the input.
		if obj[key] == nil && obj["prompt"] != nil {
			return nil
		}
	}
	items, ok := obj[key].([]any)
	if !ok {
		return InvalidInput(key + " must be an array")
	}
	for i, item := range items {
		message, ok := item.(map[string]any)
		if !ok {
			return InvalidInput(fmt.Sprintf("%s[%d] must be an object", key, i))
		}
		if role, exists := message["role"]; exists {
			if _, ok := role.(string); !ok {
				return InvalidInput("message role must be a string")
			}
		}
		content := message["content"]
		if content == nil {
			continue
		}
		switch content := content.(type) {
		case string:
		case []any:
			for _, block := range content {
				if _, ok := block.(map[string]any); !ok {
					return InvalidInput("message content blocks must be objects")
				}
			}
		default:
			return InvalidInput("message content must be a string or array")
		}
	}
	return nil
}
