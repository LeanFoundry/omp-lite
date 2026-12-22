package rankembed_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"omp-lite/internal/rankembed"
	"omp-lite/internal/testutil"
)

const (
	testKey    = "sk-test-secret-key"
	rankModel  = "rank-model"
	embedModel = "embed-model"
)

func newClient(t *testing.T, handler http.HandlerFunc) (*rankembed.Client, *testutil.Server) {
	t.Helper()
	server := testutil.NewServer(t, handler)
	client, err := rankembed.New(rankembed.Options{
		Provider: "acme",
		BaseURL:  server.URL + "/v1",
		KeyFor:   func(context.Context, string) (string, error) { return testKey, nil },
	})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return client, server
}

func decodeBody(t *testing.T, server *testutil.Server) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal([]byte(server.LastBody()), &body); err != nil {
		t.Fatalf("decode request body %q: %v", server.LastBody(), err)
	}
	return body
}

func TestRerankPostsRequestAndPreservesOrder(t *testing.T) {
	providerBody := `{"results":[{"index":2,"relevance_score":0.9},{"index":0,"relevance_score":0.5},{"index":1,"relevance_score":0.1}],"usage":{"total_tokens":9}}`
	client, server := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/rerank" {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(providerBody))
	})

	response, err := client.Rerank(context.Background(), rankembed.RerankRequest{
		Model:     rankModel,
		Query:     "  best doc  ",
		Documents: []string{"alpha", "beta", "gamma"},
	})
	if err != nil {
		t.Fatalf("rerank: %v", err)
	}
	if got := server.LastHeaders().Get("Authorization"); got != "Bearer "+testKey {
		t.Errorf("authorization = %q", got)
	}
	body := decodeBody(t, server)
	if body["model"] != rankModel {
		t.Errorf("model = %v", body["model"])
	}
	if body["query"] != "best doc" {
		t.Errorf("query = %v", body["query"])
	}
	if _, present := body["top_n"]; present {
		t.Errorf("top_n should be omitted, body = %s", server.LastBody())
	}
	if string(response.Raw) != providerBody {
		t.Errorf("raw response changed: %s", response.Raw)
	}
	want := []rankembed.RerankResult{{Index: 2, Score: 0.9}, {Index: 0, Score: 0.5}, {Index: 1, Score: 0.1}}
	if len(response.Results) != len(want) {
		t.Fatalf("results = %+v", response.Results)
	}
	for i := range want {
		if response.Results[i] != want[i] {
			t.Fatalf("results[%d] = %+v, want %+v", i, response.Results[i], want[i])
		}
	}
	if string(response.Usage) != `{"total_tokens":9}` {
		t.Errorf("usage = %s", response.Usage)
	}
}

func TestRerankSendsTopN(t *testing.T) {
	client, server := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"index":1,"relevance_score":0.8}]}`))
	})
	if _, err := client.Rerank(context.Background(), rankembed.RerankRequest{
		Model:     rankModel,
		Query:     "q",
		Documents: []string{"one", "two"},
		TopN:      1,
	}); err != nil {
		t.Fatalf("rerank: %v", err)
	}
	if body := decodeBody(t, server); body["top_n"] != float64(1) {
		t.Errorf("top_n = %v", body["top_n"])
	}
}

func TestRerankValidation(t *testing.T) {
	calls := 0
	client, _ := newClient(t, func(http.ResponseWriter, *http.Request) { calls++ })
	large := strings.Repeat("x", rankembed.MaxDocumentBytes+1)
	many := make([]string, rankembed.MaxDocuments+1)
	for i := range many {
		many[i] = "doc"
	}
	cases := []struct {
		name string
		req  rankembed.RerankRequest
	}{
		{"no model", rankembed.RerankRequest{Query: "q", Documents: []string{"a"}}},
		{"empty query", rankembed.RerankRequest{Model: rankModel, Query: "  ", Documents: []string{"a"}}},
		{"no documents", rankembed.RerankRequest{Model: rankModel, Query: "q"}},
		{"too many documents", rankembed.RerankRequest{Model: rankModel, Query: "q", Documents: many}},
		{"empty document", rankembed.RerankRequest{Model: rankModel, Query: "q", Documents: []string{""}}},
		{"oversized document", rankembed.RerankRequest{Model: rankModel, Query: "q", Documents: []string{large}}},
		{"negative top_n", rankembed.RerankRequest{Model: rankModel, Query: "q", Documents: []string{"a"}, TopN: -1}},
		{"top_n over count", rankembed.RerankRequest{Model: rankModel, Query: "q", Documents: []string{"a"}, TopN: 2}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := client.Rerank(context.Background(), testCase.req)
			if err == nil {
				t.Fatal("expected an error")
			}
			if kind := rankembed.KindOf(err); kind != "validation" {
				t.Fatalf("kind = %q, err = %v", kind, err)
			}
		})
	}
	if calls != 0 {
		t.Fatalf("validation made %d network calls", calls)
	}
}

func TestRerankNegativeTopNMessage(t *testing.T) {
	client, _ := newClient(t, func(http.ResponseWriter, *http.Request) {})
	_, err := client.Rerank(context.Background(), rankembed.RerankRequest{Model: rankModel, Query: "q", Documents: []string{"a"}, TopN: -1})
	if err == nil || !strings.Contains(err.Error(), "top_n must not be negative") {
		t.Fatalf("err = %v", err)
	}
}

func TestRerankInvalidResponses(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"not an object", `[]`},
		{"missing results", `{"usage":{}}`},
		{"index out of range", `{"results":[{"index":3,"relevance_score":0.5}]}`},
		{"missing index", `{"results":[{"relevance_score":0.5}]}`},
		{"missing score", `{"results":[{"index":0}]}`},
		{"error object", `{"error":{"message":"upstream failed"}}`},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(testCase.body))
			})
			_, err := client.Rerank(context.Background(), rankembed.RerankRequest{
				Model: rankModel,
				Query: "q", Documents: []string{"a", "b", "c"},
			})
			if err == nil {
				t.Fatal("expected an error")
			}
			if kind := rankembed.KindOf(err); kind != "server" {
				t.Fatalf("kind = %q, err = %v", kind, err)
			}
		})
	}
}

func TestEmbeddingsSendsStringAndArray(t *testing.T) {
	providerBody := `{"data":[{"index":0,"embedding":[0.1,0.2,0.3]}],"usage":{"total_tokens":2}}`
	t.Run("string", func(t *testing.T) {
		client, server := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/embeddings" {
				t.Errorf("path = %q", r.URL.Path)
			}
			_, _ = w.Write([]byte(providerBody))
		})
		response, err := client.Embed(context.Background(), rankembed.EmbeddingRequest{
			Model: embedModel, Inputs: []string{"hello"}, Single: true,
		})
		if err != nil {
			t.Fatalf("embed: %v", err)
		}
		body := decodeBody(t, server)
		if body["input"] != "hello" {
			t.Errorf("input = %#v", body["input"])
		}
		if body["encoding_format"] != "float" {
			t.Errorf("encoding_format = %v", body["encoding_format"])
		}
		if response.VectorCount != 1 || len(response.Dimensions) != 1 || response.Dimensions[0] != 3 {
			t.Errorf("summary = %+v", response)
		}
		if string(response.Raw) != providerBody {
			t.Errorf("raw response changed")
		}
	})

	t.Run("array", func(t *testing.T) {
		client, server := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[0.1,0.2]},{"index":1,"embedding":[0.3,0.4]},{"index":2,"embedding":[0.1,0.2,0.3]}]}`))
		})
		response, err := client.Embed(context.Background(), rankembed.EmbeddingRequest{
			Model: embedModel, Inputs: []string{"a", "b", "c"},
		})
		if err != nil {
			t.Fatalf("embed: %v", err)
		}
		body := decodeBody(t, server)
		input, ok := body["input"].([]any)
		if !ok || len(input) != 3 {
			t.Errorf("input = %#v", body["input"])
		}
		if body["model"] != embedModel {
			t.Errorf("model = %v", body["model"])
		}
		if response.VectorCount != 3 {
			t.Errorf("vector count = %d", response.VectorCount)
		}
		if len(response.Dimensions) != 2 || response.Dimensions[0] != 2 || response.Dimensions[1] != 3 {
			t.Errorf("dimensions = %v", response.Dimensions)
		}
	})
}

func TestEmbeddingsValidation(t *testing.T) {
	calls := 0
	client, _ := newClient(t, func(http.ResponseWriter, *http.Request) { calls++ })
	many := make([]string, rankembed.MaxEmbeddingItems+1)
	for i := range many {
		many[i] = "text"
	}
	large := strings.Repeat("x", rankembed.MaxEmbeddingItemBytes+1)
	cases := []struct {
		name string
		req  rankembed.EmbeddingRequest
	}{
		{"no model", rankembed.EmbeddingRequest{Inputs: []string{"a"}}},
		{"no inputs", rankembed.EmbeddingRequest{Model: embedModel}},
		{"single with several inputs", rankembed.EmbeddingRequest{Model: embedModel, Inputs: []string{"a", "b"}, Single: true}},
		{"too many inputs", rankembed.EmbeddingRequest{Model: embedModel, Inputs: many}},
		{"empty input", rankembed.EmbeddingRequest{Model: embedModel, Inputs: []string{""}}},
		{"oversized input", rankembed.EmbeddingRequest{Model: embedModel, Inputs: []string{large}}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := client.Embed(context.Background(), testCase.req)
			if err == nil {
				t.Fatal("expected an error")
			}
			if kind := rankembed.KindOf(err); kind != "validation" {
				t.Fatalf("kind = %q, err = %v", kind, err)
			}
		})
	}
	if calls != 0 {
		t.Fatalf("validation made %d network calls", calls)
	}
}

func TestEmbeddingsInvalidResponses(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"too few vectors", `{"data":[{"index":0,"embedding":[0.1]}]}`},
		{"duplicate index", `{"data":[{"index":0,"embedding":[0.1]},{"index":0,"embedding":[0.2]}]}`},
		{"index out of range", `{"data":[{"index":2,"embedding":[0.1]},{"index":1,"embedding":[0.2]}]}`},
		{"empty vector", `{"data":[{"index":0,"embedding":[]},{"index":1,"embedding":[0.2]}]}`},
		{"missing vector", `{"data":[{"index":0},{"index":1,"embedding":[0.2]}]}`},
		{"error object", `{"error":"boom"}`},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(testCase.body))
			})
			_, err := client.Embed(context.Background(), rankembed.EmbeddingRequest{
				Model: embedModel, Inputs: []string{"a", "b"},
			})
			if err == nil {
				t.Fatal("expected an error")
			}
			if kind := rankembed.KindOf(err); kind != "server" {
				t.Fatalf("kind = %q, err = %v", kind, err)
			}
		})
	}
}

func TestErrorMappingAndRedaction(t *testing.T) {
	cases := []struct {
		status int
		kind   string
	}{
		{http.StatusUnauthorized, "auth"},
		{http.StatusForbidden, "auth"},
		{http.StatusTooManyRequests, "rate_limit"},
		{http.StatusBadRequest, "validation"},
		{http.StatusRequestTimeout, "timeout"},
		{http.StatusPaymentRequired, "validation"},
		{http.StatusInternalServerError, "server"},
		{http.StatusBadGateway, "server"},
	}
	for _, testCase := range cases {
		t.Run(http.StatusText(testCase.status), func(t *testing.T) {
			client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(testCase.status)
				_, _ = w.Write([]byte(`{"error":{"message":"rejected ` + testKey + ` for this request"}}`))
			})
			_, err := client.Rerank(context.Background(), rankembed.RerankRequest{
				Model: rankModel,
				Query: "q", Documents: []string{"a"},
			})
			if err == nil {
				t.Fatal("expected an error")
			}
			var classified *rankembed.Error
			if !errors.As(err, &classified) {
				t.Fatalf("err type = %T", err)
			}
			if classified.Kind != testCase.kind {
				t.Errorf("kind = %q, want %q", classified.Kind, testCase.kind)
			}
			if classified.StatusCode != testCase.status {
				t.Errorf("status = %d", classified.StatusCode)
			}
			if strings.Contains(err.Error(), testKey) {
				t.Fatalf("credential leaked: %s", err)
			}
			if !strings.Contains(err.Error(), "[redacted]") {
				t.Errorf("missing redaction marker: %s", err)
			}
		})
	}
}

func TestSuccessBodyErrorMessageIsRedacted(t *testing.T) {
	client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"error":{"message":"upstream rejected ` + testKey + `"}}`))
	})
	_, err := client.Embed(context.Background(), rankembed.EmbeddingRequest{
		Model: embedModel, Inputs: []string{"a"},
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), testKey) {
		t.Fatalf("credential leaked: %s", err)
	}
	if kind := rankembed.KindOf(err); kind != "server" {
		t.Fatalf("kind = %q", kind)
	}
}

func TestErrorBodyIsCapped(t *testing.T) {
	client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(strings.Repeat("x", 5000)))
	})
	_, err := client.Embed(context.Background(), rankembed.EmbeddingRequest{
		Model: embedModel, Inputs: []string{"a"},
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if runes := len([]rune(err.Error())); runes > 700 {
		t.Fatalf("error message is not capped: %d runes", runes)
	}
}

func TestCredentialFailures(t *testing.T) {
	server := testutil.NewServer(t, func(http.ResponseWriter, *http.Request) {
		t.Error("provider must not be called without a credential")
	})
	cases := []struct {
		name string
		key  rankembed.KeyFunc
	}{
		{"empty", func(context.Context, string) (string, error) { return "  ", nil }},
		{"error", func(context.Context, string) (string, error) {
			return testKey, errors.New("rejected credential " + testKey)
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			client, err := rankembed.New(rankembed.Options{Provider: "acme", BaseURL: server.URL + "/v1", KeyFor: testCase.key})
			if err != nil {
				t.Fatalf("new client: %v", err)
			}
			_, err = client.Rerank(context.Background(), rankembed.RerankRequest{Model: rankModel, Query: "q", Documents: []string{"a"}})
			if err == nil {
				t.Fatal("expected an error")
			}
			if kind := rankembed.KindOf(err); kind != "auth" {
				t.Fatalf("kind = %q, err = %v", kind, err)
			}
			if strings.Contains(err.Error(), testKey) {
				t.Fatalf("credential leaked: %s", err)
			}
		})
	}
}

func TestNewRequiresKeyFunc(t *testing.T) {
	if _, err := rankembed.New(rankembed.Options{}); err == nil {
		t.Fatal("expected an error for a nil KeyFor")
	}
}

func TestRequestTimeoutClassification(t *testing.T) {
	client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte(`{"data":[]}`))
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := client.Embed(ctx, rankembed.EmbeddingRequest{
		Model: embedModel, Inputs: []string{"a"},
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if kind := rankembed.KindOf(err); kind != "timeout" {
		t.Fatalf("kind = %q, err = %v", kind, err)
	}
}

func TestEmbeddingsReportsProviderModel(t *testing.T) {
	for name, testCase := range map[string]struct{ body, want string }{
		"provider model": {`{"model":"embed-model-snapshot","data":[{"index":0,"embedding":[0.1]}]}`, "embed-model-snapshot"},
		"no model":       {`{"data":[{"index":0,"embedding":[0.1]}]}`, embedModel},
	} {
		t.Run(name, func(t *testing.T) {
			client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(testCase.body))
			})
			response, err := client.Embed(context.Background(), rankembed.EmbeddingRequest{
				Model: embedModel, Inputs: []string{"a"},
			})
			if err != nil {
				t.Fatalf("embed: %v", err)
			}
			if response.Model != testCase.want {
				t.Errorf("model = %q, want %q", response.Model, testCase.want)
			}
		})
	}
}

func TestHugeErrorBodyIsNotFullyExpanded(t *testing.T) {
	body := strings.Repeat("x", 48<<20)
	client, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, body)
	})
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := client.Embed(context.Background(), rankembed.EmbeddingRequest{
		Model: embedModel, Inputs: []string{"a"},
	})
	runtime.ReadMemStats(&after)
	if err == nil || rankembed.KindOf(err) != "server" {
		t.Fatalf("err = %v", err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 16<<20 {
		t.Fatalf("a 48 MiB error body allocated %d MiB", allocated>>20)
	}
}

// No gateway is built in: without an address the call says what to set.
func TestCallWithoutAGatewayAddressIsRefused(t *testing.T) {
	client, err := rankembed.New(rankembed.Options{KeyFor: func(context.Context, string) (string, error) { return testKey, nil }})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Embed(context.Background(), rankembed.EmbeddingRequest{Model: embedModel, Inputs: []string{"a"}})
	if err == nil || !strings.Contains(err.Error(), "baseUrl") || rankembed.KindOf(err) != "validation" {
		t.Fatalf("err = %v", err)
	}
}
