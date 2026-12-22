//go:build nogateway

package provider

import (
	"context"
	"net/http"
	"strings"

	"omp-lite/internal/config"
)

// route sends Chat Completions straight to the provider with its key. This
// build has no embedded gateway, so only openai-completions models load.
func route(m config.ResolvedModel, apiKey string) (chatRoute, error) {
	return chatRoute{url: apiEndpoint(m.BaseURL, "/chat/completions"), model: m.Model, client: http.DefaultClient, bearer: strings.TrimSpace(apiKey)}, nil
}

// CloseGateway does nothing: this build has no gateway.
func CloseGateway(context.Context) error { return nil }
