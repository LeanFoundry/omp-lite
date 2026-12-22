package tools_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/rankembed"
	"omp-lite/internal/session"
	"omp-lite/internal/testutil"
	"omp-lite/internal/tools"
)

const rankTestKey = "sk-tools-secret"

func rankConfig(server *testutil.Server) *config.Config {
	return &config.Config{
		Providers:  map[string]config.ProviderConfig{"acme": {BaseURL: server.URL + "/v1"}},
		Rerank:     config.GatewayModel{Provider: "acme", Model: "rank-model"},
		Embeddings: config.GatewayModel{Provider: "acme", Model: "embed-model"},
	}
}

func rankRegistry(t *testing.T, server *testutil.Server, key string) (*tools.Registry, *session.Session) {
	t.Helper()
	cfg := rankConfig(server)
	registry := tools.NewRegistry()
	err := tools.RegisterRankEmbed(registry, tools.RankEmbedDeps{
		Config: cfg,
		KeyFor: func(context.Context, string) (string, error) { return key, nil },
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	sess, err := session.Create(session.Options{Root: t.TempDir(), Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return registry, sess
}

func toolContext(sess *session.Session) *tools.Context {
	return &tools.Context{Cwd: sess.Dir(), SessionID: sess.Dir(), Artifacts: sess.Artifacts()}
}

func artifactContent(t *testing.T, sess *session.Session, savedPath string) string {
	t.Helper()
	path := savedPath
	if !filepath.IsAbs(path) {
		path = filepath.Join(sess.Dir(), filepath.FromSlash(savedPath))
	}
	return testutil.ReadFile(t, path)
}

func summaryMap(t *testing.T, result agent.ToolResult) map[string]any {
	t.Helper()
	var summary map[string]any
	if err := json.Unmarshal([]byte(result.Content), &summary); err != nil {
		t.Fatalf("decode summary %q: %v", result.Content, err)
	}
	return summary
}

func mustJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return data
}

func TestRegisterRankEmbed(t *testing.T) {
	server := testutil.NewServer(t, func(http.ResponseWriter, *http.Request) {})
	registry, _ := rankRegistry(t, server, rankTestKey)

	names := make([]string, 0)
	for _, tool := range registry.Tools() {
		names = append(names, tool.Name)
		if tool.Schema == "" || tool.Description == "" {
			t.Errorf("%s is missing schema or description", tool.Name)
		}
	}
	for _, want := range []string{"rerank", "embeddings"} {
		found := false
		for _, name := range names {
			if name == want {
				found = true
			}
		}
		if !found {
			t.Errorf("missing tool %q in %v", want, names)
		}
	}
}

func TestRegisterRankEmbedErrors(t *testing.T) {
	if err := tools.RegisterRankEmbed(nil, tools.RankEmbedDeps{}); err == nil {
		t.Fatal("expected an error for a nil registry")
	}
	server := testutil.NewServer(t, func(http.ResponseWriter, *http.Request) {})
	cfg := rankConfig(server)
	if err := tools.RegisterRankEmbed(tools.NewRegistry(), tools.RankEmbedDeps{Config: cfg}); err == nil {
		t.Fatal("expected an error for a missing KeyFor")
	}
	deps := tools.RankEmbedDeps{
		Config: cfg,
		KeyFor: func(context.Context, string) (string, error) { return rankTestKey, nil },
	}
	registry := tools.NewRegistry()
	if err := tools.RegisterRankEmbed(registry, deps); err != nil {
		t.Fatalf("first registration: %v", err)
	}
	if err := tools.RegisterRankEmbed(registry, deps); err == nil {
		t.Fatal("expected a duplicate registration error")
	}
}

func TestRerankToolWritesFullArtifact(t *testing.T) {
	providerBody := `{"results":[{"index":2,"relevance_score":0.9},{"index":0,"relevance_score":0.5}],"usage":{"total_tokens":7}}`
	server := testutil.NewServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/rerank" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(providerBody))
	})
	registry, sess := rankRegistry(t, server, rankTestKey)

	result, err := registry.Call(context.Background(), "rerank", mustJSON(t, map[string]any{
		"query":     "which document",
		"documents": []string{"alpha document", "beta document", "gamma document"},
	}), toolContext(sess))
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if result.IsError {
		t.Fatalf("tool failed: %s", result.Content)
	}
	var requestBody map[string]any
	if err := json.Unmarshal([]byte(server.LastBody()), &requestBody); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if requestBody["model"] != "rank-model" {
		t.Errorf("model = %v", requestBody["model"])
	}
	summary := summaryMap(t, result)
	if summary["model"] != "rank-model" {
		t.Errorf("summary model = %v", summary["model"])
	}
	if summary["resultCount"] != float64(2) {
		t.Errorf("resultCount = %v", summary["resultCount"])
	}
	if summary["truncated"] != false {
		t.Errorf("truncated = %v", summary["truncated"])
	}
	results, ok := summary["results"].([]any)
	if !ok || len(results) != 2 {
		t.Fatalf("results = %#v", summary["results"])
	}
	first := results[0].(map[string]any)
	second := results[1].(map[string]any)
	if first["index"] != float64(2) || second["index"] != float64(0) {
		t.Errorf("order changed: %#v", results)
	}
	if strings.Contains(result.Content, "alpha document") || strings.Contains(result.Content, "gamma document") {
		t.Errorf("document text leaked into the transcript: %s", result.Content)
	}
	savedPath, _ := summary["savedPath"].(string)
	if savedPath == "" {
		t.Fatal("missing savedPath")
	}
	if want := filepath.Join(sess.Dir(), "artifacts") + string(filepath.Separator); !strings.HasPrefix(savedPath, want) {
		t.Errorf("savedPath = %q", savedPath)
	}
	if got := artifactContent(t, sess, savedPath); got != providerBody {
		t.Errorf("artifact content = %q, want %q", got, providerBody)
	}
}

func TestRerankToolArtifactFallback(t *testing.T) {
	providerBody := `{"results":[{"index":0,"relevance_score":1}]}`
	server := testutil.NewServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(providerBody))
	})
	registry, sess := rankRegistry(t, server, rankTestKey)

	result, err := registry.Call(context.Background(), "rerank", mustJSON(t, map[string]any{
		"query": "q", "documents": []string{"only"},
	}), &tools.Context{Cwd: sess.Dir()})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if result.IsError {
		t.Fatalf("tool failed: %s", result.Content)
	}
	summary := summaryMap(t, result)
	savedPath, _ := summary["savedPath"].(string)
	if !filepath.IsAbs(savedPath) {
		t.Fatalf("fallback savedPath is not absolute: %q", savedPath)
	}
	t.Cleanup(func() { _ = os.Remove(savedPath) })
	if got := testutil.ReadFile(t, savedPath); got != providerBody {
		t.Errorf("fallback artifact = %q", got)
	}
}

func TestEmbeddingsToolDefaultModel(t *testing.T) {
	providerBody := `{"data":[{"object":"embedding","index":0,"embedding":[0.1,0.2,0.3]}],"model":"embed-model","usage":{"prompt_tokens":1,"total_tokens":1}}`
	server := testutil.NewServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(providerBody))
	})
	registry, sess := rankRegistry(t, server, rankTestKey)

	result, err := registry.Call(context.Background(), "embeddings",
		mustJSON(t, map[string]any{"input": "hello"}), toolContext(sess))
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if result.IsError {
		t.Fatalf("tool failed: %s", result.Content)
	}
	var requestBody map[string]any
	if err := json.Unmarshal([]byte(server.LastBody()), &requestBody); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if requestBody["model"] != "embed-model" {
		t.Errorf("request model = %v", requestBody["model"])
	}
	if requestBody["input"] != "hello" {
		t.Errorf("request input = %#v", requestBody["input"])
	}
	summary := summaryMap(t, result)
	if summary["model"] != "embed-model" {
		t.Errorf("summary model = %v", summary["model"])
	}
	if summary["vectorCount"] != float64(1) {
		t.Errorf("vectorCount = %v", summary["vectorCount"])
	}
	dimensions, ok := summary["dimensions"].([]any)
	if !ok || len(dimensions) != 1 || dimensions[0] != float64(3) {
		t.Errorf("dimensions = %#v", summary["dimensions"])
	}
	if strings.Contains(result.Content, "0.1,") || strings.Contains(result.Content, `"embedding"`) {
		t.Errorf("vectors leaked into the transcript: %s", result.Content)
	}
	savedPath := summary["savedPath"].(string)
	if got := artifactContent(t, sess, savedPath); got != providerBody {
		t.Errorf("artifact content = %q", got)
	}
}

func TestEmbeddingsToolArrayAndLargeModel(t *testing.T) {
	providerBody := `{"data":[{"index":1,"embedding":[0.1,0.2]},{"index":0,"embedding":[0.3,0.4]}]}`
	server := testutil.NewServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(providerBody))
	})
	registry, sess := rankRegistry(t, server, rankTestKey)

	result, err := registry.Call(context.Background(), "embeddings", mustJSON(t, map[string]any{
		"input": []string{"first", "second"},
		"model": "embed-large",
	}), toolContext(sess))
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if result.IsError {
		t.Fatalf("tool failed: %s", result.Content)
	}
	var requestBody map[string]any
	if err := json.Unmarshal([]byte(server.LastBody()), &requestBody); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if requestBody["model"] != "embed-large" {
		t.Errorf("request model = %v", requestBody["model"])
	}
	input, ok := requestBody["input"].([]any)
	if !ok || len(input) != 2 {
		t.Errorf("request input = %#v", requestBody["input"])
	}
	summary := summaryMap(t, result)
	if summary["vectorCount"] != float64(2) {
		t.Errorf("vectorCount = %v", summary["vectorCount"])
	}
	if summary["savedPath"] == "" {
		t.Error("missing savedPath")
	}
}

func TestRankEmbedToolRejections(t *testing.T) {
	calls := 0
	server := testutil.NewServer(t, func(http.ResponseWriter, *http.Request) { calls++ })
	registry, sess := rankRegistry(t, server, rankTestKey)

	largeDocument := strings.Repeat("x", rankembed.MaxDocumentBytes+1)
	largeEmbedding := strings.Repeat("x", rankembed.MaxEmbeddingItemBytes+1)
	manyDocuments := make([]string, rankembed.MaxDocuments+1)
	manyInputs := make([]string, rankembed.MaxEmbeddingItems+1)
	for i := range manyDocuments {
		manyDocuments[i] = "doc"
	}
	for i := range manyInputs {
		manyInputs[i] = "text"
	}
	cases := []struct {
		name   string
		tool   string
		args   any
		expect string
	}{
		{"top_n zero", "rerank", map[string]any{"query": "q", "documents": []string{"a"}, "top_n": 0}, "minimum"},
		{"no documents", "rerank", map[string]any{"query": "q", "documents": []string{}}, "minimum 1"},
		{"too many documents", "rerank", map[string]any{"query": "q", "documents": manyDocuments}, "maximum 100"},
		{"oversized document", "rerank", map[string]any{"query": "q", "documents": []string{largeDocument}}, "exceeds 65536 bytes"},
		{"top_n over count", "rerank", map[string]any{"query": "q", "documents": []string{"a"}, "top_n": 2}, "top_n cannot exceed"},
		{"too many embeddings", "embeddings", map[string]any{"input": manyInputs}, "maximum 256"},
		{"oversized embedding input", "embeddings", map[string]any{"input": largeEmbedding}, "exceeds 32768 bytes"},
		{"empty embedding input", "embeddings", map[string]any{"input": ""}, "shorter than 1"},
		{"input wrong type", "embeddings", map[string]any{"input": 5}, "expected string or array"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			result, err := registry.Call(context.Background(), testCase.tool, mustJSON(t, testCase.args), toolContext(sess))
			if err != nil {
				t.Fatalf("call: %v", err)
			}
			if !result.IsError {
				t.Fatalf("expected a rejection, got %s", result.Content)
			}
			if !strings.Contains(result.Content, testCase.expect) {
				t.Errorf("content %q does not contain %q", result.Content, testCase.expect)
			}
		})
	}
	if calls != 0 {
		t.Fatalf("rejections made %d network calls", calls)
	}
}

func TestRankEmbedToolErrorRedaction(t *testing.T) {
	server := testutil.NewServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited ` + rankTestKey + `"}}`))
	})
	registry, sess := rankRegistry(t, server, rankTestKey)

	result, err := registry.Call(context.Background(), "embeddings",
		mustJSON(t, map[string]any{"input": "hello"}), toolContext(sess))
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if !result.IsError {
		t.Fatalf("expected an error, got %s", result.Content)
	}
	if !strings.Contains(result.Content, "rate_limit") {
		t.Errorf("missing classification: %s", result.Content)
	}
	if strings.Contains(result.Content, rankTestKey) {
		t.Fatalf("credential leaked: %s", result.Content)
	}
	if !strings.Contains(result.Content, "[redacted]") {
		t.Errorf("missing redaction marker: %s", result.Content)
	}
}

func TestRankEmbedToolMalformedResponse(t *testing.T) {
	server := testutil.NewServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":"not-an-array"}`))
	})
	registry, sess := rankRegistry(t, server, rankTestKey)

	result, err := registry.Call(context.Background(), "rerank", mustJSON(t, map[string]any{
		"query": "q", "documents": []string{"a"},
	}), toolContext(sess))
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if !result.IsError {
		t.Fatalf("expected an error, got %s", result.Content)
	}
	if !strings.Contains(result.Content, "invalid") && !strings.Contains(result.Content, "cannot decode") {
		t.Errorf("unexpected message: %s", result.Content)
	}
	if strings.Contains(result.Content, rankTestKey) {
		t.Fatalf("credential leaked: %s", result.Content)
	}
}
