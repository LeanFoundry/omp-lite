package config

import (
	"reflect"
	"testing"
	"time"
)

const loginCatalog = `{"version":1,"generatedAt":"2026-12-07T00:00:00Z","source":"test","providers":{},"references":{},"aliases":{},"suffixes":[],
"logins":[
{"id":"zai","name":"Z.AI","authUrl":"https://z.ai/keys","instructions":"Copy your key","prompt":"Paste your Z.AI API key","placeholder":"sk-...","normalize":"strip-bearer",
 "validate":{"kind":"chat-completions","label":"Z.AI","baseUrl":"https://api.z.ai/v4","model":"glm","maxTokensField":"max_completion_tokens","maxTokens":8,"tolerateModelDenied":true,"optional":true,"trustForbidden":true}},
{"id":"ollama","name":"Ollama","prompt":"Key?","emptyFallback":"","hidden":true,"storeAs":"ollama-local"},
{"id":"cline-pass","name":"ClinePass","prompt":"Key?","listedFrom":1798502400000,"disabled":"shut down","disabledFrom":1798502400000,
 "validate":{"kind":"models-endpoint","url":"https://x.test/me","headersHook":"cline-pass-client","headers":{"X-Title":"Cline"}}}
]}`

func TestLoadModelCatalogLogins(t *testing.T) {
	dir := t.TempDir()
	cat, err := LoadModelCatalog(write(t, dir, "models.json", loginCatalog))
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Logins) != 3 {
		t.Fatalf("logins = %d", len(cat.Logins))
	}
	zai := cat.Logins[0]
	want := LoginProvider{
		ID: "zai", Name: "Z.AI", AuthURL: "https://z.ai/keys", Instructions: "Copy your key",
		Prompt: "Paste your Z.AI API key", Placeholder: "sk-...", Normalize: "strip-bearer",
		Validate: &LoginValidate{
			Kind: "chat-completions", Label: "Z.AI", BaseURL: "https://api.z.ai/v4", Model: "glm",
			MaxTokensField: "max_completion_tokens", MaxTokens: 8, TolerateModelDenied: true, Optional: true, TrustForbidden: true,
		},
	}
	if !reflect.DeepEqual(zai, want) {
		t.Fatalf("zai = %+v\nwant %+v", zai, want)
	}
	ollama := cat.Logins[1]
	if !ollama.Hidden || ollama.StoreAs != "ollama-local" || ollama.EmptyFallback == nil || *ollama.EmptyFallback != "" || ollama.Validate != nil {
		t.Fatalf("ollama = %+v", ollama)
	}
	if zai.EmptyFallback != nil {
		t.Fatal("absent emptyFallback must stay nil")
	}
	cline := cat.Logins[2]
	if cline.Validate == nil || cline.Validate.Headers["X-Title"] != "Cline" || cline.Validate.HeadersHook != "cline-pass-client" {
		t.Fatalf("cline = %+v", cline)
	}
	before := time.UnixMilli(1798502400000 - 1)
	after := time.UnixMilli(1798502400000)
	if cline.Listed(before) || !cline.Listed(after) || cline.DisabledAt(before) || !cline.DisabledAt(after) || zai.DisabledAt(after) || !zai.Listed(before) {
		t.Fatal("listed/disabled instants")
	}

	cfg, err := Load(write(t, dir, "models.yml", "providers: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.LoginProviders(); got != nil {
		t.Fatalf("no catalog: %+v", got)
	}
	cfg.SetCatalog(cat)
	if got := cfg.LoginProviders(); len(got) != 3 || got[0].ID != "zai" {
		t.Fatalf("LoginProviders = %+v", got)
	}

	// A catalog written before the generator emitted logins still loads.
	old, err := LoadModelCatalog(write(t, dir, "old.json", testCatalog))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(old)
	if got := cfg.LoginProviders(); len(got) != 0 {
		t.Fatalf("old catalog logins = %+v", got)
	}
}

func TestCredentialAvailabilityCatalogOnlyProvider(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "models.yml", "providers: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	cat, err := LoadModelCatalog(write(t, dir, "models.json", testCatalog))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(cat)
	if got := cfg.CredentialAvailability("fireworks", map[string]string{"FIREWORKS_API_KEY": "k"}); !got.Available || got.Source != "env" {
		t.Fatalf("env: %+v", got)
	}
	if got := cfg.CredentialAvailability("fireworks", map[string]string{}); got.Available || got.Source != "missing" {
		t.Fatalf("missing: %+v", got)
	}
	if got := cfg.CredentialAvailability("nowhere", map[string]string{"NOWHERE_API_KEY": "k"}); got.Available {
		t.Fatalf("unknown provider: %+v", got)
	}
}
