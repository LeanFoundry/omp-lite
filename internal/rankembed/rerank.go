package rankembed

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// RerankRequest is one rerank call. TopN of 0 omits top_n.
type RerankRequest struct {
	Model     string
	Query     string
	Documents []string
	TopN      int
}

// RerankResult is one validated provider result. Provider ordering is kept.
type RerankResult struct {
	Index int     `json:"index"`
	Score float64 `json:"relevance_score"`
}

// RerankResponse carries the validated results and the untouched provider
// JSON, which callers persist as an artifact.
type RerankResponse struct {
	Model   string
	Results []RerankResult
	Usage   json.RawMessage
	Raw     []byte
}

type rerankWireItem struct {
	Index *int     `json:"index"`
	Score *float64 `json:"relevance_score"`
}

type rerankWire struct {
	Results *[]rerankWireItem `json:"results"`
	Usage   json.RawMessage   `json:"usage"`
}

// Rerank ranks documents against a query with req.Model.
func (c *Client) Rerank(ctx context.Context, req RerankRequest) (*RerankResponse, error) {
	if req.Model == "" {
		return nil, validationError("rerank", "model is required")
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, validationError("rerank", "query is required")
	}
	if len(req.Documents) == 0 {
		return nil, validationError("rerank", "documents must contain at least one entry")
	}
	if len(req.Documents) > MaxDocuments {
		return nil, validationError("rerank", fmt.Sprintf("documents must not exceed %d entries (got %d)", MaxDocuments, len(req.Documents)))
	}
	for i, document := range req.Documents {
		if document == "" {
			return nil, validationError("rerank", fmt.Sprintf("document %d is empty", i))
		}
		if len(document) > MaxDocumentBytes {
			return nil, validationError("rerank", fmt.Sprintf("document %d exceeds %d bytes (got %d)", i, MaxDocumentBytes, len(document)))
		}
	}
	if req.TopN < 0 {
		return nil, validationError("rerank", "top_n must not be negative")
	}
	if req.TopN > len(req.Documents) {
		return nil, validationError("rerank", "top_n cannot exceed the document count")
	}

	body := struct {
		Model     string   `json:"model"`
		Query     string   `json:"query"`
		Documents []string `json:"documents"`
		TopN      *int     `json:"top_n,omitempty"`
	}{Model: req.Model, Query: query, Documents: req.Documents}
	if req.TopN > 0 {
		topN := req.TopN
		body.TopN = &topN
	}

	raw, redactMessage, err := c.post(ctx, "rerank", "/rerank", body)
	if err != nil {
		return nil, err
	}

	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil || probe == nil {
		return nil, invalidResponse("rerank", "provider returned a non-object response")
	}
	if providerError, ok := probe["error"]; ok && !isJSONNull(providerError) {
		return nil, invalidResponse("rerank", capMessage(redactMessage("provider returned an error object: "+providerMessage(providerError)), 200))
	}
	var wire rerankWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, invalidResponse("rerank", "cannot decode response: "+err.Error())
	}
	if wire.Results == nil {
		return nil, invalidResponse("rerank", "response is missing the results array")
	}
	results := make([]RerankResult, 0, len(*wire.Results))
	for i, item := range *wire.Results {
		if item.Index == nil {
			return nil, invalidResponse("rerank", fmt.Sprintf("result %d is missing an index", i))
		}
		if *item.Index < 0 || *item.Index >= len(req.Documents) {
			return nil, invalidResponse("rerank", fmt.Sprintf("result %d index %d is outside the document range", i, *item.Index))
		}
		if item.Score == nil {
			return nil, invalidResponse("rerank", fmt.Sprintf("result %d is missing relevance_score", i))
		}
		results = append(results, RerankResult{Index: *item.Index, Score: *item.Score})
	}
	return &RerankResponse{
		Model:   req.Model,
		Results: results,
		Usage:   boundedUsage(wire.Usage),
		Raw:     raw,
	}, nil
}

func validationError(op, message string) *Error {
	return &Error{Op: op, Kind: "validation", Message: message}
}

func invalidResponse(op, message string) *Error {
	return &Error{Op: op, Kind: "server", Message: capMessage(message, maxErrorRunes)}
}
