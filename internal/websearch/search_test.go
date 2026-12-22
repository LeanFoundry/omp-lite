package websearch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testClient(t *testing.T, routes []Route, key string, client *http.Client) *Client {
	t.Helper()
	engine, err := NewClient(routes, key, client)
	if err != nil {
		t.Fatal(err)
	}
	engine.Backoff = 0
	return engine
}

func TestSearchPerplexitySuccess(t *testing.T) {
	var path, auth, body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		auth = r.Header.Get("Authorization")
		data, _ := io.ReadAll(r.Body)
		body = string(data)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"title":"Native core","url":"https://example.test/n","snippet":"excerpt","date":"2026-12-01"}]}`))
	}))
	defer server.Close()

	engine := testClient(t, []Route{{Model: ModelPerplexity, BaseURL: server.URL}}, "secret-key", server.Client())
	var updates []Update
	engine.Progress = func(update Update) { updates = append(updates, update) }
	response, err := engine.Search(context.Background(), Params{Query: "native", Limit: new(3), URLs: []string{"https://example.test/hint"}})
	if err != nil {
		t.Fatal(err)
	}
	if path != "/perplexity/search" {
		t.Errorf("path = %q", path)
	}
	if auth != "Bearer secret-key" {
		t.Errorf("auth = %q", auth)
	}
	if !strings.Contains(body, `"max_results":3`) || !strings.Contains(body, "Also analyze these URLs") {
		t.Errorf("body = %s", body)
	}
	if response.Model != ModelPerplexity || len(response.Sources) != 1 {
		t.Errorf("response = %+v", response)
	}
	if !strings.Contains(response.Text, "1. Native core — https://example.test/n") {
		t.Errorf("text = %q", response.Text)
	}
	if len(updates) != 1 || !strings.HasPrefix(updates[0].Text, "Searching with ") {
		t.Errorf("updates = %+v", updates)
	}
}

func TestSearchFallbackOnlyAfterRetriesExhausted(t *testing.T) {
	var firstCalls, secondCalls atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		firstCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"upstream"}`))
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondCalls.Add(1)
		_, _ = w.Write([]byte(`{"results":[{"title":"Parallel","url":"https://example.test/p","excerpts":["one"]}]}`))
	}))
	defer second.Close()

	engine := testClient(t, []Route{
		{Model: ModelPerplexity, BaseURL: first.URL},
		{Model: ModelParallel, BaseURL: second.URL},
	}, "k", nil)
	engine.MaxRetries = 1
	var updates []Update
	engine.Progress = func(update Update) { updates = append(updates, update) }
	response, err := engine.Search(context.Background(), Params{Query: "q"})
	if err != nil {
		t.Fatal(err)
	}
	if firstCalls.Load() != 2 {
		t.Errorf("first calls = %d, want 2 (one retry)", firstCalls.Load())
	}
	if secondCalls.Load() != 1 {
		t.Errorf("second calls = %d", secondCalls.Load())
	}
	if response.Model != ModelParallel {
		t.Errorf("model = %q", response.Model)
	}
	if len(updates) != 2 || !strings.Contains(updates[1].Text, "Fallback: perplexity/search (HTTP 500) -> parallel/search.") {
		t.Errorf("updates = %+v", updates)
	}
	if len(response.Attempts) != 2 || response.Attempts[0].Outcome != "HTTP 500" || response.Attempts[1].Outcome != "completed" {
		t.Errorf("attempts = %+v", response.Attempts)
	}
}

func TestSearchRetries429ThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer server.Close()
	engine := testClient(t, []Route{{Model: ModelPerplexity, BaseURL: server.URL}}, "k", nil)
	if _, err := engine.Search(context.Background(), Params{Query: "q"}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Errorf("calls = %d", calls.Load())
	}
}

func TestSearch400StopsWithoutFallback(t *testing.T) {
	var firstCalls, secondCalls atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		firstCalls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"detail":"bad request"}`))
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondCalls.Add(1)
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer second.Close()
	engine := testClient(t, []Route{
		{Model: ModelPerplexity, BaseURL: first.URL},
		{Model: ModelParallel, BaseURL: second.URL},
	}, "k", nil)
	_, err := engine.Search(context.Background(), Params{Query: "q"})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "HTTP 400") || !strings.Contains(err.Error(), "bad request") {
		t.Errorf("err = %v", err)
	}
	if firstCalls.Load() != 1 {
		t.Errorf("first calls = %d, want 1 (no retry)", firstCalls.Load())
	}
	if secondCalls.Load() != 0 {
		t.Errorf("second calls = %d, want 0 (no fallback)", secondCalls.Load())
	}
}

func TestSearchNetworkErrorFallsBack(t *testing.T) {
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer second.Close()
	engine := testClient(t, []Route{
		{Model: ModelPerplexity, BaseURL: "http://127.0.0.1:1"},
		{Model: ModelParallel, BaseURL: second.URL},
	}, "k", &http.Client{Timeout: 2 * time.Second})
	engine.MaxRetries = 0
	response, err := engine.Search(context.Background(), Params{Query: "q"})
	if err != nil {
		t.Fatal(err)
	}
	if response.Model != ModelParallel {
		t.Errorf("model = %q", response.Model)
	}
	if response.Attempts[0].Outcome != "network error" {
		t.Errorf("attempts = %+v", response.Attempts)
	}
}

func TestSearchMalformedJSONStops(t *testing.T) {
	var secondCalls atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{not json}`))
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondCalls.Add(1)
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer second.Close()
	engine := testClient(t, []Route{
		{Model: ModelPerplexity, BaseURL: first.URL},
		{Model: ModelParallel, BaseURL: second.URL},
	}, "k", nil)
	_, err := engine.Search(context.Background(), Params{Query: "q"})
	if err == nil || !strings.Contains(err.Error(), "invalid JSON") {
		t.Fatalf("err = %v", err)
	}
	if secondCalls.Load() != 0 {
		t.Errorf("fallback after malformed JSON: %d calls", secondCalls.Load())
	}
}

func TestSearchRedactsCredential(t *testing.T) {
	const secret = "sk-super-secret"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid key ` + secret + `"}`))
	}))
	defer server.Close()
	engine := testClient(t, []Route{{Model: ModelPerplexity, BaseURL: server.URL}}, secret, nil)
	_, err := engine.Search(context.Background(), Params{Query: "q"})
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("credential leaked: %v", err)
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Errorf("err = %v", err)
	}
}

func TestSearchMissingKey(t *testing.T) {
	engine := testClient(t, []Route{{Model: ModelPerplexity, BaseURL: testBase}}, "", nil)
	_, err := engine.Search(context.Background(), Params{Query: "q"})
	if err == nil || !strings.Contains(err.Error(), "no credential") {
		t.Fatalf("err = %v", err)
	}
}

func TestSearchParallelSuccess(t *testing.T) {
	var path, body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		data, _ := io.ReadAll(r.Body)
		body = string(data)
		_, _ = w.Write([]byte(`{"results":[{"title":"Parallel source","url":"https://example.test/p","excerpts":["first excerpt","second excerpt"],"publish_date":"2026-11-20"}]}`))
	}))
	defer server.Close()
	engine := testClient(t, []Route{{Model: ModelParallel, BaseURL: server.URL}}, "k", nil)
	response, err := engine.Search(context.Background(), Params{Query: "q", Recency: "week"})
	if err != nil {
		t.Fatal(err)
	}
	if path != "/parallel/v1/search" {
		t.Errorf("path = %q", path)
	}
	for _, want := range []string{`"mode":"fast"`, `"search_queries":["q"]`, `"max_results":10`, "Prefer sources published within the past week"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q: %s", want, body)
		}
	}
	if response.Sources[0].Text != "first excerpt\n…\nsecond excerpt" || response.Sources[0].Date != "2026-11-20" {
		t.Errorf("source = %+v", response.Sources[0])
	}
}

func TestSearchStatusClassification(t *testing.T) {
	for _, status := range []int{408, 429, 500, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
			}))
			defer first.Close()
			var secondCalls atomic.Int32
			second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				secondCalls.Add(1)
				_, _ = w.Write([]byte(`{"results":[]}`))
			}))
			defer second.Close()
			engine := testClient(t, []Route{
				{Model: ModelPerplexity, BaseURL: first.URL},
				{Model: ModelParallel, BaseURL: second.URL},
			}, "k", nil)
			engine.MaxRetries = 0
			if _, err := engine.Search(context.Background(), Params{Query: "q"}); err != nil {
				t.Fatalf("retryable status did not fall back: %v", err)
			}
			if secondCalls.Load() != 1 {
				t.Errorf("fallback calls = %d", secondCalls.Load())
			}
		})
	}
	for _, status := range []int{401, 403, 404} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"detail":"provider said no"}`))
			}))
			defer first.Close()
			var secondCalls atomic.Int32
			second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				secondCalls.Add(1)
				_, _ = w.Write([]byte(`{"results":[]}`))
			}))
			defer second.Close()
			engine := testClient(t, []Route{
				{Model: ModelPerplexity, BaseURL: first.URL},
				{Model: ModelParallel, BaseURL: second.URL},
			}, "k", nil)
			_, err := engine.Search(context.Background(), Params{Query: "q"})
			if err == nil {
				t.Fatalf("HTTP %d was accepted", status)
			}
			if secondCalls.Load() != 0 {
				t.Errorf("fallback after HTTP %d", status)
			}
		})
	}
}

func TestSearchFixtureParity(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "web-search", "cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			ID             string          `json:"id"`
			Model          string          `json:"model"`
			Status         int             `json:"status"`
			Body           json.RawMessage `json:"body"`
			BodyRaw        string          `json:"bodyRaw"`
			NetworkFailure bool            `json:"networkFailure"`
			Expect         struct {
				ResultCount   int    `json:"resultCount"`
				FirstTitle    string `json:"firstTitle"`
				FallbackTitle string `json:"fallbackTitle"`
				JoinedText    string `json:"joinedText"`
				HasDate       bool   `json:"hasDate"`
				Text          string `json:"text"`
				Error         string `json:"error"`
			} `json:"expect"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatal("no parity cases")
	}
	for _, tc := range fixture.Cases {
		t.Run(tc.ID, func(t *testing.T) {
			base := "http://127.0.0.1:1"
			if !tc.NetworkFailure {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					status := tc.Status
					if status == 0 {
						status = http.StatusOK
					}
					w.WriteHeader(status)
					if tc.BodyRaw != "" {
						_, _ = w.Write([]byte(tc.BodyRaw))
					} else if len(tc.Body) > 0 {
						_, _ = w.Write(tc.Body)
					}
				}))
				defer server.Close()
				base = server.URL
			}
			engine := testClient(t, []Route{{Model: tc.Model, BaseURL: base}}, "k", nil)
			engine.MaxRetries = 0
			response, err := engine.Search(context.Background(), Params{Query: "parity"})
			if tc.Expect.Error != "" {
				if err == nil || !strings.Contains(err.Error(), tc.Expect.Error) {
					t.Fatalf("err = %v, want %q", err, tc.Expect.Error)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.Expect.Text != "" && response.Text != tc.Expect.Text {
				t.Errorf("text = %q, want %q", response.Text, tc.Expect.Text)
			}
			if len(response.Sources) != tc.Expect.ResultCount {
				t.Fatalf("sources = %d, want %d", len(response.Sources), tc.Expect.ResultCount)
			}
			if tc.Expect.FirstTitle != "" && response.Sources[0].Title != tc.Expect.FirstTitle {
				t.Errorf("first title = %q", response.Sources[0].Title)
			}
			if tc.Expect.FallbackTitle != "" && response.Sources[1].Title != tc.Expect.FallbackTitle {
				t.Errorf("fallback title = %q", response.Sources[1].Title)
			}
			if tc.Expect.JoinedText != "" && response.Sources[0].Text != tc.Expect.JoinedText {
				t.Errorf("joined text = %q", response.Sources[0].Text)
			}
			if tc.Expect.HasDate && response.Sources[0].Date == "" {
				t.Errorf("missing date")
			}
		})
	}
}

func TestSearchParentCancellation(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer server.Close()
	engine := testClient(t, []Route{{Model: ModelPerplexity, BaseURL: server.URL}}, "k", nil)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
		close(release)
	}()
	_, err := engine.Search(ctx, Params{Query: "q"})
	if err == nil {
		t.Fatal("expected cancellation")
	}
}

// A route that never answers gets its own deadline, so the next one still runs.
func TestSearchHangingRouteFallsBack(t *testing.T) {
	release := make(chan struct{})
	first := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { <-release }))
	defer first.Close()
	defer close(release)
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer second.Close()
	engine := testClient(t, []Route{
		{Model: ModelPerplexity, BaseURL: first.URL},
		{Model: ModelParallel, BaseURL: second.URL},
	}, "k", nil)
	engine.attemptTimeout = 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	response, err := engine.Search(ctx, Params{Query: "q"})
	if err != nil {
		t.Fatal(err)
	}
	if response.Model != ModelParallel || response.Attempts[0].Outcome != "network error" {
		t.Errorf("response = %+v", response)
	}
}
