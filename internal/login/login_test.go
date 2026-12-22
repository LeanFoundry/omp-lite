package login

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omp-lite/internal/config"
)

type seen struct {
	method, path, body string
	header             http.Header
}

// serve answers every request with status and body, and records the last one.
func serve(t *testing.T, status int, body string) (*httptest.Server, *seen, *int) {
	t.Helper()
	var got seen
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		got = seen{r.Method, r.URL.RequestURI(), string(data), r.Header.Clone()}
		calls++
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &got, &calls
}

func provider(v *config.LoginValidate) config.LoginProvider {
	return config.LoginProvider{ID: "p", Name: "Prov", Validate: v}
}

func opts(srv *httptest.Server, env map[string]string) Options {
	o := Options{Getenv: func(k string) string { return env[k] }, Platform: "linux"}
	if srv != nil {
		o.Client = srv.Client()
	}
	return o
}

func TestValidateModelsEndpoint(t *testing.T) {
	srv, got, _ := serve(t, 200, `{}`)
	p := provider(&config.LoginValidate{Kind: "models-endpoint", URL: srv.URL + "/v1/models"})
	if _, err := Validate(context.Background(), p, "sk-1", opts(srv, nil)); err != nil {
		t.Fatal(err)
	}
	if got.method != "GET" || got.path != "/v1/models" || got.header.Get("Authorization") != "Bearer sk-1" {
		t.Fatalf("request = %+v", got)
	}

	bad, _, _ := serve(t, 401, `{"error":"nope"}`)
	p = provider(&config.LoginValidate{Kind: "models-endpoint", Label: "Label", URL: bad.URL})
	_, err := Validate(context.Background(), p, "sk-1", opts(bad, nil))
	if err == nil || !strings.Contains(err.Error(), `Label API key validation failed (401): {"error":"nope"}`) {
		t.Fatalf("err = %v", err)
	}
}

// A models-endpoint probe with a model passes only when the listing has it.
func TestValidateModelsEndpointRequiresItsModel(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		ok         bool
	}{
		{"listed", `{"data":[{"id":"a"},{"id":"m"}]}`, true},
		{"not listed", `{"data":[{"id":"a"}]}`, false},
		{"not a listing", `<html>`, false},
	} {
		srv, _, _ := serve(t, 200, tc.body)
		p := provider(&config.LoginValidate{Kind: "models-endpoint", Label: "Label", URL: srv.URL, Model: "m"})
		_, err := Validate(context.Background(), p, "sk-1", opts(srv, nil))
		if tc.ok {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		want := `Label API key validation failed: models endpoint does not list required model "m"; the key is not entitled to this login`
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, want)
		}
	}
}

func TestValidateSystemOne(t *testing.T) {
	srv, got, _ := serve(t, 200, `{}`)
	p := provider(&config.LoginValidate{Kind: "systemone", URL: srv.URL + "/v1/ask", Model: "m"})
	if _, err := Validate(context.Background(), p, "sk-1", opts(srv, nil)); err != nil {
		t.Fatal(err)
	}
	want := `{"model":"m","state":"API key validation.","questions":{"valid":{"type":"noul","instructions":"Is this a connectivity test?"}}}`
	if got.method != "POST" || got.path != "/v1/ask" || got.header.Get("Authorization") != "Bearer sk-1" ||
		got.header.Get("Content-Type") != "application/json" || got.body != want {
		t.Fatalf("request = %+v", got)
	}
}

func TestValidateModelsEndpointBaseURLEnv(t *testing.T) {
	srv, got, _ := serve(t, 200, ``)
	v := &config.LoginValidate{Kind: "models-endpoint", URL: "http://unused.invalid/models", BaseURLEnv: "BASE", BaseURLAppend: "/v1"}
	env := map[string]string{"BASE": " " + srv.URL + "/gw// "}
	if _, err := Validate(context.Background(), provider(v), "k", opts(srv, env)); err != nil {
		t.Fatal(err)
	}
	if got.path != "/gw/v1/models" {
		t.Fatalf("path = %q", got.path)
	}
	// An already-present suffix is not doubled, and baseUrlPath replaces /models.
	v.BaseURLPath = "/api/tags"
	env["BASE"] = srv.URL + "/v1"
	if _, err := Validate(context.Background(), provider(v), "k", opts(srv, env)); err != nil {
		t.Fatal(err)
	}
	if got.path != "/v1/api/tags" {
		t.Fatalf("path = %q", got.path)
	}
}

func TestValidateChatCompletions(t *testing.T) {
	srv, got, _ := serve(t, 200, `{}`)
	v := &config.LoginValidate{Kind: "chat-completions", BaseURL: srv.URL + "/v4", Model: "glm"}
	if _, err := Validate(context.Background(), provider(v), "sk-1", opts(srv, nil)); err != nil {
		t.Fatal(err)
	}
	if got.method != "POST" || got.path != "/v4/chat/completions" ||
		got.header.Get("Authorization") != "Bearer sk-1" || got.header.Get("Content-Type") != "application/json" {
		t.Fatalf("request = %+v", got)
	}
	if want := `{"model":"glm","messages":[{"role":"user","content":"ping"}],"max_tokens":1,"temperature":0}`; got.body != want {
		t.Fatalf("body = %s", got.body)
	}
	v.MaxTokensField, v.MaxTokens = "max_completion_tokens", 16
	if _, err := Validate(context.Background(), provider(v), "sk-1", opts(srv, nil)); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(got.body), &body); err != nil || body["max_completion_tokens"] != float64(16) || body["max_tokens"] != nil {
		t.Fatalf("body = %s (%v)", got.body, err)
	}
}

func TestValidateChatCompletionsTrimsTrailingSlash(t *testing.T) {
	srv, got, _ := serve(t, 200, `{}`)
	v := &config.LoginValidate{Kind: "chat-completions", BaseURL: srv.URL + "/v4/", Model: "glm"}
	if _, err := Validate(context.Background(), provider(v), "sk-1", opts(srv, nil)); err != nil {
		t.Fatal(err)
	}
	if got.path != "/v4/chat/completions" {
		t.Fatalf("path = %q", got.path)
	}
}

func TestValidateChatCompletionsToleratesModelDenied(t *testing.T) {
	denied, _, _ := serve(t, 401, `{"error":{"code":"invalid_model","message":"no access"}}`)
	v := &config.LoginValidate{Kind: "chat-completions", BaseURL: denied.URL, Model: "m"}
	if _, err := Validate(context.Background(), provider(v), "k", opts(denied, nil)); err == nil {
		t.Fatal("invalid_model without tolerateModelDenied must fail")
	}
	v.TolerateModelDenied = true
	if _, err := Validate(context.Background(), provider(v), "k", opts(denied, nil)); err != nil {
		t.Fatalf("tolerated: %v", err)
	}
	other, _, _ := serve(t, 401, `{"error":{"code":"invalid_api_key"}}`)
	v.BaseURL = other.URL
	if _, err := Validate(context.Background(), provider(v), "k", opts(other, nil)); err == nil {
		t.Fatal("another 401 code must fail")
	}
	typed, _, _ := serve(t, 403, `{"error":{"type":"invalid_model"}}`)
	v.BaseURL = typed.URL
	if _, err := Validate(context.Background(), provider(v), "k", opts(typed, nil)); err == nil {
		t.Fatal("a 403 is not tolerated")
	}
}

func TestValidateAnthropicMessages(t *testing.T) {
	srv, got, _ := serve(t, 200, `{}`)
	v := &config.LoginValidate{Kind: "anthropic-messages", BaseURL: srv.URL + "/anthropic/v1/", Model: "m", AnthropicVersion: "2023-06-01"}
	if _, err := Validate(context.Background(), provider(v), "sk-1", opts(srv, nil)); err != nil {
		t.Fatal(err)
	}
	if got.method != "POST" || got.path != "/anthropic/v1/messages" ||
		got.header.Get("x-api-key") != "sk-1" || got.header.Get("anthropic-version") != "2023-06-01" {
		t.Fatalf("request = %+v", got)
	}
	if want := `{"model":"m","messages":[{"role":"user","content":"ping"}],"max_tokens":1}`; got.body != want {
		t.Fatalf("body = %s", got.body)
	}
}

func TestValidateNoneSendsNothing(t *testing.T) {
	srv, _, calls := serve(t, 500, ``)
	for _, v := range []*config.LoginValidate{nil, {Kind: "none"}} {
		if _, err := Validate(context.Background(), provider(v), "k", opts(srv, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if *calls != 0 {
		t.Fatalf("%d requests", *calls)
	}
}

func TestValidateOptional(t *testing.T) {
	const skip = "Skipping Prov validation endpoint; continuing with provided API key."
	cases := []struct {
		name    string
		status  int
		body    string
		trust   bool
		wantErr bool
	}{
		{"server error is trusted", 500, "boom", false, false},
		{"not found is trusted", 404, "", false, false},
		{"401 rejects", 401, "", false, true},
		{"403 rejects", 403, "", false, true},
		{"403 trusted with trustForbidden", 403, "", true, false},
		{"401 still rejects with trustForbidden", 401, "", true, true},
		{"auth wording in a 500 rejects", 500, "invalid api key", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _ := serve(t, tc.status, tc.body)
			v := &config.LoginValidate{Kind: "models-endpoint", URL: srv.URL, Optional: true, TrustForbidden: tc.trust}
			notes, err := Validate(context.Background(), provider(v), "sk-test-key", opts(srv, nil))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %t", err, tc.wantErr)
			}
			if !tc.wantErr && (len(notes) != 1 || notes[0] != skip) {
				t.Fatalf("notes = %q", notes)
			}
		})
	}

	// A transport failure is trusted too; without optional it fails.
	srv, _, _ := serve(t, 200, "")
	url := srv.URL
	srv.Close()
	v := &config.LoginValidate{Kind: "models-endpoint", URL: url, Optional: true}
	if notes, err := Validate(context.Background(), provider(v), "k", Options{}); err != nil || len(notes) != 1 {
		t.Fatalf("optional transport failure: %v %q", err, notes)
	}
	v.Optional = false
	if _, err := Validate(context.Background(), provider(v), "k", Options{}); err == nil {
		t.Fatal("required probe must fail on a transport error")
	}
	// Not optional: a 403 never passes, even with trustForbidden.
	srv, _, _ = serve(t, 403, "")
	v = &config.LoginValidate{Kind: "models-endpoint", URL: srv.URL, TrustForbidden: true}
	if _, err := Validate(context.Background(), provider(v), "k", opts(srv, nil)); err == nil {
		t.Fatal("required probe must reject a 403")
	}
}

func TestValidateHeaderHooks(t *testing.T) {
	srv, got, _ := serve(t, 200, "")
	cline := &config.LoginValidate{Kind: "models-endpoint", URL: srv.URL, HeadersHook: "cline-pass-client",
		Headers: map[string]string{"X-Title": "Cline", "X-PLATFORM": "generated"}}
	if _, err := Validate(context.Background(), provider(cline), "k", opts(srv, nil)); err != nil {
		t.Fatal(err)
	}
	if got.header.Get("X-Title") != "Cline" || got.header.Get("X-Platform") != "linux" || got.header.Get("Authorization") != "Bearer k" {
		t.Fatalf("headers = %v", got.header)
	}

	cw := &config.LoginValidate{Kind: "models-endpoint", URL: srv.URL, HeadersHook: "coreweave-project"}
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"COREWEAVE_PROJECT": " team/proj "}, "team/proj"},
		{map[string]string{"WANDB_INFERENCE_PROJECT": "a/b", "WANDB_PROJECT": "x"}, "a/b"},
		{map[string]string{"WANDB_ENTITY": "ent", "WANDB_PROJECT": "proj"}, "ent/proj"},
		{map[string]string{"WANDB_PROJECT": "own/proj", "WANDB_ENTITY": "ent"}, "own/proj"},
	} {
		if _, err := Validate(context.Background(), provider(cw), "k", opts(srv, tc.env)); err != nil {
			t.Fatal(err)
		}
		if got.header.Get("OpenAI-Project") != tc.want {
			t.Fatalf("env %v: OpenAI-Project = %q, want %q", tc.env, got.header.Get("OpenAI-Project"), tc.want)
		}
	}
	got.header = nil
	_, err := Validate(context.Background(), provider(cw), "k", opts(srv, map[string]string{"WANDB_PROJECT": "noentity"}))
	if err == nil || !strings.Contains(err.Error(), "COREWEAVE_PROJECT") || got.header != nil {
		t.Fatalf("err = %v, request sent = %t", err, got.header != nil)
	}
}

func TestValidateErrorBodyIsOneBoundedLine(t *testing.T) {
	srv, _, _ := serve(t, 500, "bad\x1b[31m\nred\r\n"+strings.Repeat("x", 2000))
	v := &config.LoginValidate{Kind: "models-endpoint", URL: srv.URL}
	_, err := Validate(context.Background(), provider(v), "sk-1", opts(srv, nil))
	if err == nil {
		t.Fatal("a 500 must fail validation")
	}
	msg := err.Error()
	if strings.ContainsAny(msg, "\x1b\r\n") || len(msg) > 700 || !strings.Contains(msg, "bad [31m red x") {
		t.Fatalf("err = %q", msg)
	}
}

func TestValidateUnknownKindOrHook(t *testing.T) {
	if _, err := Validate(context.Background(), provider(&config.LoginValidate{Kind: "rpc"}), "k", Options{}); err == nil {
		t.Fatal("unknown kind accepted")
	}
	v := &config.LoginValidate{Kind: "models-endpoint", URL: "http://x.invalid", HeadersHook: "mystery"}
	if _, err := Validate(context.Background(), provider(v), "k", Options{}); err == nil {
		t.Fatal("unknown hook accepted")
	}
}

func TestValidateErrorRedactsKey(t *testing.T) {
	const key = "sk-very-secret-123"
	srv, _, _ := serve(t, 401, `{"error":"bad key `+key+`"}`)
	v := &config.LoginValidate{Kind: "models-endpoint", URL: srv.URL}
	_, err := Validate(context.Background(), provider(v), key, opts(srv, nil))
	if err == nil || strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("err = %v", err)
	}
	// A transport error carrying the key in its URL is redacted as well.
	v = &config.LoginValidate{Kind: "models-endpoint", URL: "http://127.0.0.1:1/" + key}
	_, err = Validate(context.Background(), provider(v), key, Options{})
	if err == nil || strings.Contains(err.Error(), key) {
		t.Fatalf("transport err = %v", err)
	}
}

func TestValidateErrorRedactsKeyStraddlingTruncation(t *testing.T) {
	const key = "sk-straddle-secret-0123456789"
	srv, _, _ := serve(t, 401, strings.Repeat("x", 480)+key+strings.Repeat("y", 100))
	v := &config.LoginValidate{Kind: "models-endpoint", URL: srv.URL}
	_, err := Validate(context.Background(), provider(v), key, opts(srv, nil))
	if err == nil {
		t.Fatal("a 401 must fail validation")
	}
	for n := 8; n <= len(key); n++ {
		if strings.Contains(err.Error(), key[:n]) {
			t.Fatalf("err leaks key prefix %q: %v", key[:n], err)
		}
	}
}

func TestValidateCancelled(t *testing.T) {
	srv, _, _ := serve(t, 200, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	v := &config.LoginValidate{Kind: "models-endpoint", URL: srv.URL, Optional: true}
	if _, err := Validate(ctx, provider(v), "k", opts(srv, nil)); err == nil {
		t.Fatal("a cancelled login must fail even for an optional probe")
	}
}

func TestNormalize(t *testing.T) {
	strip := config.LoginProvider{Name: "Prov", Normalize: "strip-bearer"}
	for in, want := range map[string]string{
		"  sk-1\n":           "sk-1",
		"Bearer sk-1":        "sk-1",
		"bearer   sk-1 ":     "sk-1",
		"BEARERsk-1":         "BEARERsk-1", // \b needs a word boundary after "bearer"
		"bearer-token-value": "-token-value",
	} {
		got, fallback, err := Normalize(strip, in)
		if err != nil || got != want || fallback {
			t.Fatalf("Normalize(%q) = %q, %t, %v; want %q", in, got, fallback, err, want)
		}
	}
	if _, _, err := Normalize(strip, "Bearer  "); err == nil || !strings.Contains(err.Error(), "empty after stripping Bearer prefix") {
		t.Fatalf("bearer only: %v", err)
	}
	plain := config.LoginProvider{Name: "Prov"}
	if got, _, _ := Normalize(plain, "Bearer sk-1"); got != "Bearer sk-1" {
		t.Fatalf("no normalize configured: %q", got)
	}
	if _, _, err := Normalize(plain, "  \n"); err == nil || err.Error() != "API key is required" {
		t.Fatalf("empty: %v", err)
	}
	local := "local-key"
	withFallback := config.LoginProvider{Name: "Prov", EmptyFallback: &local}
	if got, fallback, err := Normalize(withFallback, " "); err != nil || got != "local-key" || !fallback {
		t.Fatalf("fallback = %q %t %v", got, fallback, err)
	}
}

// TestEveryCatalogHookSupported fails on any validate kind, headers hook or
// normalize value this build lacks. It runs on a committed fixture that holds
// one login per supported shape, and on the generated bin/models.json when
// that file exists (it is gitignored).
func TestEveryCatalogHookSupported(t *testing.T) {
	check := func(t *testing.T, path string) {
		cat, err := config.LoadModelCatalog(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(cat.Logins) == 0 {
			t.Fatalf("%s has no logins; regenerate it with scripts/gen-models-catalog.ts", path)
		}
		for _, p := range cat.Logins {
			if p.Normalize != "" && p.Normalize != "strip-bearer" {
				t.Errorf("%s: normalize %q is not supported", p.ID, p.Normalize)
			}
			if p.Validate != nil {
				if err := Supported(*p.Validate); err != nil {
					t.Errorf("%s: %v", p.ID, err)
				}
			}
		}
	}
	t.Run("fixture", func(t *testing.T) {
		path := filepath.Join("testdata", "logins.json")
		check(t, path)
		cat, _ := config.LoadModelCatalog(path)
		kinds := map[string]bool{}
		hooks := map[string]bool{}
		for _, p := range cat.Logins {
			if p.Validate != nil {
				kinds[p.Validate.Kind] = true
				hooks[p.Validate.HeadersHook] = true
			}
		}
		for _, want := range []string{"chat-completions", "anthropic-messages", "models-endpoint", "systemone"} {
			if !kinds[want] {
				t.Errorf("fixture has no %s login", want)
			}
		}
		for _, want := range []string{"cline-pass-client", "coreweave-project"} {
			if !hooks[want] {
				t.Errorf("fixture has no %s hook", want)
			}
		}
	})
	t.Run("generated", func(t *testing.T) {
		path := filepath.Join("..", "..", "bin", "models.json")
		if _, err := os.Stat(path); err != nil {
			t.Skipf("%s not generated: %v", path, err)
		}
		check(t, path)
	})
	t.Run("rejects an unsupported shape", func(t *testing.T) {
		if Supported(config.LoginValidate{Kind: "device-code"}) == nil || Supported(config.LoginValidate{Kind: "models-endpoint", HeadersHook: "mystery"}) == nil {
			t.Fatal("Supported accepted an unknown kind or hook")
		}
	})
}

func TestValidateDoesNotForwardKeyAcrossHosts(t *testing.T) {
	var leaked string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("x-api-key")
	}))
	t.Cleanup(other.Close)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/v1/messages", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(first.Close)
	v := &config.LoginValidate{Kind: "anthropic-messages", BaseURL: first.URL, Model: "m"}
	_, err := Validate(context.Background(), provider(v), "sk-secret", opts(first, nil))
	if err == nil {
		t.Fatal("a cross-host redirect must fail validation")
	}
	if leaked != "" {
		t.Fatalf("x-api-key forwarded to another host: %q", leaked)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestValidateDoesNotForwardKeyToHTTP(t *testing.T) {
	var leaked string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: r}
		if r.URL.Scheme == "https" {
			resp.StatusCode = http.StatusTemporaryRedirect
			resp.Header.Set("Location", "http://api.example.test/v1/messages")
			return resp, nil
		}
		leaked = r.Header.Get("x-api-key")
		return resp, nil
	})}
	v := &config.LoginValidate{Kind: "anthropic-messages", BaseURL: "https://api.example.test", Model: "m"}
	o := opts(nil, nil)
	o.Client = client
	if _, err := Validate(context.Background(), provider(v), "sk-secret", o); err == nil {
		t.Fatal("an https to http redirect must fail validation")
	}
	if leaked != "" {
		t.Fatalf("x-api-key sent over http: %q", leaked)
	}
}
