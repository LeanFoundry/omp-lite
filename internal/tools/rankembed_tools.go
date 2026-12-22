package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/rankembed"
)

// RankEmbedDeps wires the rerank and embeddings tools to the session
// configuration. KeyFor resolves a provider credential and must never log it;
// HTTPClient nil installs the bounded default.
type RankEmbedDeps struct {
	Config     *config.Config
	KeyFor     rankembed.KeyFunc
	HTTPClient *http.Client
}

// RegisterRankEmbed registers rerank and embeddings. A tool whose config.yml
// section names no provider and model answers with its setup steps.
func RegisterRankEmbed(r *Registry, deps RankEmbedDeps) error {
	if r == nil {
		return errors.New("tools: nil registry")
	}
	if deps.Config == nil {
		return errors.New("tools: rerank and embeddings need Config")
	}
	client := func(gateway config.GatewayModel) (*rankembed.Client, error) {
		return rankembed.New(rankembed.Options{
			Provider:   gateway.Provider,
			BaseURL:    deps.Config.GatewayAddress(gateway),
			KeyFor:     deps.KeyFor,
			HTTPClient: deps.HTTPClient,
		})
	}
	rerank := &rerankHandler{model: deps.Config.Rerank.Model}
	embeddings := &embeddingsHandler{model: deps.Config.Embeddings.Model}
	var err error
	if deps.Config.Rerank.Ready() {
		if rerank.client, err = client(deps.Config.Rerank); err != nil {
			return err
		}
		err = r.Register(rerank)
	} else {
		err = r.Register(needsSetup(rerank.Tool(), "rerank", "rerank:\n  provider: <name of a provider in models.yml>\n  model: <its rerank model>"))
	}
	if err != nil {
		return err
	}
	if !deps.Config.Embeddings.Ready() {
		return r.Register(needsSetup(embeddings.Tool(), "embeddings", "embeddings:\n  provider: <name of a provider in models.yml>\n  model: <its embedding model>"))
	}
	if embeddings.client, err = client(deps.Config.Embeddings); err != nil {
		return err
	}
	return r.Register(embeddings)
}

const rerankSchema = `{
  "type": "object",
  "properties": {
    "query": {"type": "string", "minLength": 1},
    "documents": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 100},
    "top_n": {"type": ["integer", "null"], "minimum": 1}
  },
  "required": ["query", "documents"],
  "additionalProperties": false
}`

const embeddingsSchema = `{
  "type": "object",
  "properties": {
    "input": {"type": ["string", "array"], "minLength": 1, "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 256},
    "model": {"type": ["string", "null"], "minLength": 1, "description": "Another embedding model of this gateway; omit for the configured one."}
  },
  "required": ["input"],
  "additionalProperties": false
}`

type rerankHandler struct {
	client *rankembed.Client
	model  string
}

func (h *rerankHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:        "rerank",
		Label:       "Rerank",
		Description: "Rank documents by relevance to a query with a rerank model. Returns document indices and relevance scores; the full response is saved as JSON, without repeating document text in chat.",
		Schema:      rerankSchema,
		Approval:    "read",
	}
}

type rerankArgs struct {
	Query     string   `json:"query"`
	Documents []string `json:"documents"`
	TopN      *int     `json:"top_n"`
}

type rerankSummary struct {
	Model       string                   `json:"model"`
	SavedPath   string                   `json:"savedPath"`
	ResultCount int                      `json:"resultCount"`
	Results     []rankembed.RerankResult `json:"results"`
	Truncated   bool                     `json:"truncated"`
	Usage       json.RawMessage          `json:"usage,omitempty"`
}

func (h *rerankHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args rerankArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.ToolResult{Content: "rerank: invalid arguments: " + err.Error(), IsError: true}, nil
	}
	topN := 0
	if args.TopN != nil {
		topN = *args.TopN
	}
	response, err := h.client.Rerank(ctx, rankembed.RerankRequest{
		Model:     h.model,
		Query:     args.Query,
		Documents: args.Documents,
		TopN:      topN,
	})
	if err != nil {
		return rankEmbedFailure("rerank", err), nil
	}
	savedPath, err := writeArtifact(tc, fmt.Sprintf("rerank-%d.json", nextArtifactID()), string(response.Raw))
	if err != nil {
		return rankEmbedFailure("rerank", fmt.Errorf("save artifact: %w", err)), nil
	}

	results := response.Results
	if results == nil {
		results = []rankembed.RerankResult{}
	}
	truncated := false
	if len(results) > 100 {
		results = results[:100]
		truncated = true
	}
	summary := rerankSummary{
		Model:       response.Model,
		SavedPath:   savedPath,
		ResultCount: len(response.Results),
		Results:     results,
		Truncated:   truncated,
		Usage:       response.Usage,
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		return agent.ToolResult{Content: "rerank: cannot encode summary: " + err.Error(), IsError: true}, nil
	}
	return agent.ToolResult{Content: string(encoded)}, nil
}

type embeddingsHandler struct {
	client *rankembed.Client
	model  string
}

func (h *embeddingsHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:        "embeddings",
		Label:       "Embeddings",
		Description: "Embed text with an embedding model. Saves the complete OpenAI-compatible numeric-vector response to a JSON file and returns its path, vector count and dimensions, not huge vectors in chat. Does not modify memory settings.",
		Schema:      embeddingsSchema,
		Approval:    "read",
	}
}

type embeddingsArgs struct {
	Input json.RawMessage `json:"input"`
	Model *string         `json:"model"`
}

type embeddingsSummary struct {
	Model       string          `json:"model"`
	SavedPath   string          `json:"savedPath"`
	VectorCount int             `json:"vectorCount"`
	Dimensions  []int           `json:"dimensions"`
	Usage       json.RawMessage `json:"usage,omitempty"`
}

func (h *embeddingsHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args embeddingsArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.ToolResult{Content: "embeddings: invalid arguments: " + err.Error(), IsError: true}, nil
	}
	inputs, single, err := embeddingInput(args.Input)
	if err != nil {
		return agent.ToolResult{Content: "embeddings: " + err.Error(), IsError: true}, nil
	}
	model := h.model
	if args.Model != nil {
		model = *args.Model
	}
	response, err := h.client.Embed(ctx, rankembed.EmbeddingRequest{
		Model:  model,
		Inputs: inputs,
		Single: single,
	})
	if err != nil {
		return rankEmbedFailure("embeddings", err), nil
	}
	savedPath, err := writeArtifact(tc, fmt.Sprintf("embeddings-%d.json", nextArtifactID()), string(response.Raw))
	if err != nil {
		return rankEmbedFailure("embeddings", fmt.Errorf("save artifact: %w", err)), nil
	}
	summary := embeddingsSummary{
		Model:       response.Model,
		SavedPath:   savedPath,
		VectorCount: response.VectorCount,
		Dimensions:  response.Dimensions,
		Usage:       response.Usage,
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		return agent.ToolResult{Content: "embeddings: cannot encode summary: " + err.Error(), IsError: true}, nil
	}
	return agent.ToolResult{Content: string(encoded)}, nil
}

// embeddingInput decodes the union input field into texts plus the wire shape
// the caller asked for.
func embeddingInput(raw json.RawMessage) ([]string, bool, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return []string{text}, true, nil
	}
	var texts []string
	if err := json.Unmarshal(raw, &texts); err == nil {
		return texts, false, nil
	}
	return nil, false, errors.New("input must be a string or an array of strings")
}

// rankEmbedFailure renders a redacted, classified failure as a tool result.
func rankEmbedFailure(tool string, err error) agent.ToolResult {
	if rankembed.KindOf(err) != "" {
		return agent.ToolResult{Content: err.Error(), IsError: true}
	}
	return agent.ToolResult{Content: fmt.Sprintf("%s: %v", tool, err), IsError: true}
}
