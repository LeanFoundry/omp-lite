package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"omp-lite/internal/config"
)

func usageHookApp(baseURL, apiKey string) *app {
	return &app{cfg: &config.Config{Providers: map[string]config.ProviderConfig{
		"commandcode": {API: "openai-completions", BaseURL: baseURL, APIKey: apiKey,
			Models: []config.ModelConfig{{ID: "deepseek/x", Reasoning: true}}},
		"acme": {API: "openai-completions", BaseURL: baseURL, APIKey: apiKey,
			Models: []config.ModelConfig{{ID: "a"}}},
	}}}
}

func usageServer(t *testing.T, whoamiStatus int, requests *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer lit-key-123" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/alpha/whoami":
			if whoamiStatus != 0 {
				w.WriteHeader(whoamiStatus)
				return
			}
			_, _ = w.Write([]byte(`{"user":{"id":"u1"}}`))
		case "/alpha/billing/credits":
			_, _ = w.Write([]byte(`{"credits":{"monthlyCredits":1,"planId":"pro"},"windowLimits":{"fiveHour":{"used":4,"cap":10}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestUsageReportFetchesCommandCodeQuota(t *testing.T) {
	t.Setenv("COMMANDCODE_API_KEY", "")
	var requests atomic.Int32
	srv := usageServer(t, 0, &requests)
	a := usageHookApp(srv.URL+"/provider/v1", "lit-key-123")
	report, err := a.usageReport(context.Background(), "commandcode/deepseek/x:high")
	if err != nil || report == nil || report.PlanType != "pro" || len(report.Limits) != 1 || report.Limits[0].UsedFraction != 0.4 {
		t.Fatalf("report = %+v, err = %v", report, err)
	}
	if requests.Load() != 2 {
		t.Fatalf("requests = %d, want 2", requests.Load())
	}
}

func TestUsageReportHidesOnRejectedKey(t *testing.T) {
	t.Setenv("COMMANDCODE_API_KEY", "")
	var requests atomic.Int32
	srv := usageServer(t, http.StatusUnauthorized, &requests)
	a := usageHookApp(srv.URL+"/provider/v1", "lit-key-123")
	if report, err := a.usageReport(context.Background(), "commandcode/deepseek/x"); report != nil || err != nil {
		t.Fatalf("401 = %+v, %v, want nil, nil", report, err)
	}
}

func TestUsageReportPassesOtherErrorsThrough(t *testing.T) {
	t.Setenv("COMMANDCODE_API_KEY", "")
	var requests atomic.Int32
	srv := usageServer(t, http.StatusInternalServerError, &requests)
	a := usageHookApp(srv.URL+"/provider/v1", "lit-key-123")
	if report, err := a.usageReport(context.Background(), "commandcode/deepseek/x"); report != nil || err == nil {
		t.Fatalf("500 = %+v, %v, want an error", report, err)
	}
}

func TestUsageReportSkipsOtherProvidersAndMissingKeys(t *testing.T) {
	t.Setenv("COMMANDCODE_API_KEY", "")
	t.Setenv("ACME_API_KEY", "")
	var requests atomic.Int32
	srv := usageServer(t, 0, &requests)
	a := usageHookApp(srv.URL+"/provider/v1", "lit-key-123")
	if report, err := a.usageReport(context.Background(), "acme/a"); report != nil || err != nil {
		t.Fatalf("other provider = %+v, %v", report, err)
	}
	if report, err := a.usageReport(context.Background(), "nope/model"); report != nil || err != nil {
		t.Fatalf("unresolvable model = %+v, %v", report, err)
	}
	if report, err := (&app{}).usageReport(context.Background(), "commandcode/deepseek/x"); report != nil || err != nil {
		t.Fatalf("no config = %+v, %v", report, err)
	}
	noKey := usageHookApp(srv.URL+"/provider/v1", "")
	if report, err := noKey.usageReport(context.Background(), "commandcode/deepseek/x"); report != nil || err != nil {
		t.Fatalf("missing key = %+v, %v", report, err)
	}
	if requests.Load() != 0 {
		t.Fatalf("requests = %d, want none", requests.Load())
	}
}

// A key command that yields a new key per call, against an endpoint that
// rejects every key, stops after a few attempts.
func TestUsageReportStopsAfterAFewRejectedKeys(t *testing.T) {
	t.Setenv("COMMANDCODE_API_KEY", "")
	t.Setenv("COMMAND_CODE_API_KEY", "")
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	a := usageHookApp(srv.URL+"/provider/v1", "!date +%s%N")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if report, err := a.usageReport(ctx, "commandcode/deepseek/x"); report != nil || err != nil {
		t.Fatalf("report = %+v, err = %v, want nil, nil", report, err)
	}
	if n := requests.Load(); n > 3 {
		t.Fatalf("requests = %d, want at most 3", n)
	}
}

// A stored key the quota endpoint rejects with 401 is skipped for the next
// stored key, so the status line shows the quota of the key that works.
func TestUsageReportTriesNextStoredKey(t *testing.T) {
	t.Setenv("COMMANDCODE_API_KEY", "")
	t.Setenv("COMMAND_CODE_API_KEY", "")
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer good-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/alpha/whoami" {
			_, _ = w.Write([]byte(`{"user":{"id":"u1"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"credits":{"monthlyCredits":1,"planId":"pro"},"windowLimits":{"fiveHour":{"used":4,"cap":10}}}`))
	}))
	t.Cleanup(srv.Close)
	a, db := loginApp(t, loginCatalog("", ""), "providers:\n  commandcode:\n    api: openai-completions\n    baseUrl: "+srv.URL+"/provider/v1\n    models:\n      - id: deepseek/x\n")
	for _, key := range []string{"revoked-key", "good-key"} {
		if _, err := db.Exec(`INSERT INTO auth_credentials (provider, credential_type, data) VALUES ('commandcode', 'api_key', ?)`, `{"key":"`+key+`","source":"login"}`); err != nil {
			t.Fatal(err)
		}
	}
	report, err := a.usageReport(context.Background(), "commandcode/deepseek/x")
	if err != nil || report == nil || report.PlanType != "pro" {
		t.Fatalf("report = %+v, err = %v", report, err)
	}
	if requests.Load() != 3 {
		t.Fatalf("requests = %d, want 3 (one rejected whoami, then whoami and credits)", requests.Load())
	}
}
