package rankembed

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// EmbeddingRequest is one embeddings call. Single sends the lone input as a
// JSON string, matching the provider's accepted shapes.
type EmbeddingRequest struct {
	Model  string
	Inputs []string
	Single bool
}

// EmbeddingResponse carries the validated response summary and the untouched
// provider JSON. Vectors are never returned through chat.
type EmbeddingResponse struct {
	Model       string
	VectorCount int
	Dimensions  []int
	Usage       json.RawMessage
	Raw         []byte
}

type embeddingWireItem struct {
	Index     *int       `json:"index"`
	Embedding *[]float64 `json:"embedding"`
}

type embeddingWire struct {
	Model string               `json:"model"`
	Data  *[]embeddingWireItem `json:"data"`
	Usage json.RawMessage      `json:"usage"`
}

// Embed converts inputs with req.Model.
func (c *Client) Embed(ctx context.Context, req EmbeddingRequest) (*EmbeddingResponse, error) {
	if req.Model == "" {
		return nil, validationError("embeddings", "model is required")
	}
	if len(req.Inputs) == 0 {
		return nil, validationError("embeddings", "input must not be empty")
	}
	if req.Single && len(req.Inputs) != 1 {
		return nil, validationError("embeddings", fmt.Sprintf("a single input needs exactly 1 item (got %d)", len(req.Inputs)))
	}
	if len(req.Inputs) > MaxEmbeddingItems {
		return nil, validationError("embeddings", fmt.Sprintf("input must not exceed %d items (got %d)", MaxEmbeddingItems, len(req.Inputs)))
	}
	for i, input := range req.Inputs {
		if input == "" {
			return nil, validationError("embeddings", fmt.Sprintf("input %d is empty", i))
		}
		if len(input) > MaxEmbeddingItemBytes {
			return nil, validationError("embeddings", fmt.Sprintf("input %d exceeds %d bytes (got %d)", i, MaxEmbeddingItemBytes, len(input)))
		}
	}

	var input any = req.Inputs
	if req.Single {
		input = req.Inputs[0]
	}
	body := struct {
		Model          string `json:"model"`
		Input          any    `json:"input"`
		EncodingFormat string `json:"encoding_format"`
	}{Model: req.Model, Input: input, EncodingFormat: "float"}

	raw, redactMessage, err := c.post(ctx, "embeddings", "/embeddings", body)
	if err != nil {
		return nil, err
	}

	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil || probe == nil {
		return nil, invalidResponse("embeddings", "provider returned a non-object response")
	}
	if providerError, ok := probe["error"]; ok && !isJSONNull(providerError) {
		return nil, invalidResponse("embeddings", capMessage(redactMessage("provider returned an error object: "+providerMessage(providerError)), 200))
	}
	var wire embeddingWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, invalidResponse("embeddings", "cannot decode response: "+err.Error())
	}
	if wire.Data == nil {
		return nil, invalidResponse("embeddings", "response is missing the data array")
	}
	count := len(req.Inputs)
	if len(*wire.Data) != count {
		return nil, invalidResponse("embeddings", fmt.Sprintf("expected %d vectors, got %d", count, len(*wire.Data)))
	}

	seen := make(map[int]bool, count)
	dimensions := make([]int, 0, 1)
	seenDimension := make(map[int]bool, 1)
	for i, item := range *wire.Data {
		if item.Index == nil {
			return nil, invalidResponse("embeddings", fmt.Sprintf("vector %d is missing an index", i))
		}
		index := *item.Index
		if index < 0 || index >= count {
			return nil, invalidResponse("embeddings", fmt.Sprintf("vector %d index %d is outside the input range", i, index))
		}
		if seen[index] {
			return nil, invalidResponse("embeddings", fmt.Sprintf("duplicate embedding index %d", index))
		}
		seen[index] = true
		if item.Embedding == nil || len(*item.Embedding) == 0 {
			return nil, invalidResponse("embeddings", fmt.Sprintf("vector %d is empty", index))
		}
		for _, value := range *item.Embedding {
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return nil, invalidResponse("embeddings", fmt.Sprintf("vector %d contains a non-finite value", index))
			}
		}
		size := len(*item.Embedding)
		if !seenDimension[size] {
			seenDimension[size] = true
			dimensions = append(dimensions, size)
		}
	}
	model := req.Model
	if provided := strings.TrimSpace(wire.Model); provided != "" {
		model = provided
	}
	return &EmbeddingResponse{
		Model:       model,
		VectorCount: count,
		Dimensions:  dimensions,
		Usage:       boundedUsage(wire.Usage),
		Raw:         raw,
	}, nil
}

// boundedUsage keeps provider usage JSON only when it stays small. The full
// response artifact still contains any larger usage object.
func boundedUsage(raw json.RawMessage) json.RawMessage {
	if isJSONNull(raw) || len(raw) > 4096 {
		return nil
	}
	return raw
}
