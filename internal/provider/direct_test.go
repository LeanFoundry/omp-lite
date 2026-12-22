package provider

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"omp-lite/internal/config"
)

// A provider's Retry-After reaches the classified error on both routes; 120 s
// is past the 60 s the gateway's router waits out itself.
func TestOpenAIHTTPErrorCarriesRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"message":"slow down"}}`)
	}))
	defer srv.Close()

	model := config.ResolvedModel{Key: "fixture/text", Model: "text", API: "openai-completions", BaseURL: srv.URL + "/v1"}
	p := fixtureProvider(t, "openai-completions", model, model.BaseURL)
	_, err := runRequest(t, context.Background(), p, Request{})
	if got := Classify(err).RetryAfter; got != 120*time.Second {
		t.Fatalf("RetryAfter = %v, want 120s (err %v)", got, err)
	}
}

// x-should-retry: false reaches the retry policy in both builds.
func TestOpenAIHTTPErrorCarriesShouldRetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Should-Retry", "false")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"message":"out of quota"}}`)
	}))
	defer srv.Close()

	model := config.ResolvedModel{Key: "fixture/text", Model: "text", API: "openai-completions", BaseURL: srv.URL + "/v1"}
	p := fixtureProvider(t, "openai-completions", model, model.BaseURL)
	_, err := runRequest(t, context.Background(), p, Request{})
	if !Classify(err).NoReplay {
		t.Fatalf("NoReplay is false (err %v)", err)
	}
}
