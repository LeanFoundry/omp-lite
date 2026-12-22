package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"omp-lite/internal/config"
)

// ListModels enumerates the provider's models. It asks the provider
// directly: a catalog fetch, not a model request for the gateway.
func (t *openAITransport) ListModels(ctx context.Context, req ListRequest) ([]string, error) {
	if t.model.API == "anthropic-messages" {
		return listAnthropicModels(ctx, t.model, req)
	}
	return listOpenAIModels(ctx, t.model, req)
}

func listOpenAIModels(ctx context.Context, model config.ResolvedModel, req ListRequest) ([]string, error) {
	base := strings.TrimSpace(req.BaseURL)
	if base == "" {
		base = model.BaseURL
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, apiEndpoint(base, "/models"), nil)
	if err != nil {
		return nil, &Error{Kind: "validation", Message: redactSecrets(err.Error(), req.APIKey), Retryable: false}
	}
	httpReq.Header.Set("Accept", "application/json")
	if key := strings.TrimSpace(req.APIKey); key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := requestClient(req.HTTP).Do(httpReq)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, Classify(ctxErr)
		}
		return nil, transportError(err, req.APIKey)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, httpError(resp.StatusCode, openAIErrorDetail(readErrorBody(resp.Body)), req.APIKey)
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, &Error{Kind: "validation", Message: "decode model list: " + err.Error(), Retryable: false}
	}
	ids := make([]string, 0, len(payload.Data)+len(payload.Models))
	for _, item := range payload.Data {
		if item.ID != "" {
			ids = append(ids, item.ID)
		}
	}
	for _, item := range payload.Models {
		if item.ID != "" {
			ids = append(ids, item.ID)
		}
	}
	return ids, nil
}

const anthropicVersion = "2023-06-01"

func listAnthropicModels(ctx context.Context, model config.ResolvedModel, req ListRequest) ([]string, error) {
	base := strings.TrimSpace(req.BaseURL)
	if base == "" {
		base = model.BaseURL
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, apiEndpoint(base, "/models"), nil)
	if err != nil {
		return nil, &Error{Kind: "validation", Message: redactSecrets(err.Error(), req.APIKey), Retryable: false}
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("anthropic-version", anthropicVersion)
	if key := strings.TrimSpace(req.APIKey); key != "" {
		httpReq.Header.Set("x-api-key", key)
	}
	resp, err := requestClient(req.HTTP).Do(httpReq)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, Classify(ctxErr)
		}
		return nil, transportError(err, req.APIKey)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, httpError(resp.StatusCode, anthropicErrorDetail(readErrorBody(resp.Body)), req.APIKey)
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, &Error{Kind: "validation", Message: "decode model list: " + err.Error(), Retryable: false}
	}
	ids := make([]string, 0, len(payload.Data)+len(payload.Models))
	for _, item := range payload.Data {
		if item.ID != "" {
			ids = append(ids, item.ID)
		}
	}
	for _, item := range payload.Models {
		if item.ID != "" {
			ids = append(ids, item.ID)
		}
	}
	return ids, nil
}

// anthropicErrorDetail extracts the message from an Anthropic error envelope.
func anthropicErrorDetail(body string) string {
	var envelope struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(body), &envelope) == nil {
		if envelope.Error.Message != "" {
			return envelope.Error.Message
		}
		if envelope.Message != "" {
			return envelope.Message
		}
	}
	return body
}
