package config

import (
	"context"
	"reflect"
	"testing"
)

const envKeysCatalog = `{"version":1,"generatedAt":"2026-12-07T00:00:00Z","source":"test",
"providers":{"commandcode":[{"id":"zed","api":"openai-completions"}],"google":[{"id":"g","api":"openai-completions"}]},
"references":{},"aliases":{},"suffixes":[],
"envKeys":{"commandcode":["COMMAND_CODE_API_KEY","COMMANDCODE_API_KEY"],"google":["GEMINI_API_KEY"]}}`

func envKeysConfig(t *testing.T) *Config {
	t.Helper()
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "models.yml", "providers: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	cat, err := LoadModelCatalog(write(t, dir, "models.json", envKeysCatalog))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(cat)
	return cfg
}

func TestLoadModelCatalogEnvKeys(t *testing.T) {
	cfg := envKeysConfig(t)
	want := map[string][]string{"commandcode": {"COMMAND_CODE_API_KEY", "COMMANDCODE_API_KEY"}, "google": {"GEMINI_API_KEY"}}
	if got := cfg.ModelCatalog().EnvKeys; !reflect.DeepEqual(got, want) {
		t.Fatalf("EnvKeys = %v, want %v", got, want)
	}
	older, err := LoadModelCatalog(write(t, t.TempDir(), "models.json", pickerCatalog))
	if err != nil || len(older.EnvKeys) != 0 {
		t.Fatalf("a catalog without envKeys: %v, %v", older, err)
	}
}

func TestAPIKeyForUsesOmpEnvNamesInOrder(t *testing.T) {
	cfg := envKeysConfig(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		env    map[string]string
		wantKV string // key, or "" for none
		detail string
	}{
		{"omp's first name wins over its second", map[string]string{"COMMAND_CODE_API_KEY": "first", "COMMANDCODE_API_KEY": "second"}, "first", "environment variable COMMAND_CODE_API_KEY"},
		{"the second name is read", map[string]string{"COMMANDCODE_API_KEY": "second"}, "second", "environment variable COMMANDCODE_API_KEY"},
		{"a blank first name falls through", map[string]string{"COMMAND_CODE_API_KEY": "  ", "COMMANDCODE_API_KEY": "second"}, "second", "environment variable COMMANDCODE_API_KEY"},
		{"nothing set", map[string]string{}, "", ""},
	} {
		key, status, err := cfg.APIKeyFor(ctx, "commandcode", tc.env, nil)
		if tc.wantKV == "" {
			if err == nil {
				t.Errorf("%s: want an error, got key %q", tc.name, key)
			}
		} else if err != nil || key != tc.wantKV || status.Detail != tc.detail || status.Source != "env" {
			t.Errorf("%s: key=%q status=%+v err=%v", tc.name, key, status, err)
		}
		avail := cfg.CredentialAvailability("commandcode", tc.env)
		if avail.Available != (tc.wantKV != "") || (tc.wantKV != "" && avail.Detail != "env "+tc.detail[len("environment variable "):]) {
			t.Errorf("%s: CredentialAvailability = %+v", tc.name, avail)
		}
	}
}

func TestAPIKeyForKeepsConventionalEnvNameAfterOmpNames(t *testing.T) {
	cfg := envKeysConfig(t)
	ctx := context.Background()
	// google's omp name is GEMINI_API_KEY; omp-lite also kept GOOGLE_API_KEY, now read last.
	key, _, err := cfg.APIKeyFor(ctx, "google", map[string]string{"GOOGLE_API_KEY": "conv", "GEMINI_API_KEY": "gem"}, nil)
	if err != nil || key != "gem" {
		t.Fatalf("both set: key=%q err=%v", key, err)
	}
	key, _, err = cfg.APIKeyFor(ctx, "google", map[string]string{"GOOGLE_API_KEY": "conv"}, nil)
	if err != nil || key != "conv" {
		t.Fatalf("conventional only: key=%q err=%v", key, err)
	}
	if got := cfg.CredentialAvailability("google", map[string]string{"GEMINI_API_KEY": "gem"}); !got.Available || got.Detail != "env GEMINI_API_KEY" {
		t.Fatalf("availability = %+v", got)
	}
}

func TestKeyAvailableIgnoresOmpEnvNameOfCustomCodeProvider(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "models.yml", "providers: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	cat, err := LoadModelCatalog(write(t, dir, "models.json", `{"version":1,"providers":{"gitlab-duo":[{"id":"g","api":"anthropic-messages"}]},
"references":{},"aliases":{},"suffixes":[],"customProviders":["gitlab-duo"],"envKeys":{"gitlab-duo":["GITLAB_TOKEN"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetCatalog(cat)
	env := map[string]string{"GITLAB_TOKEN": "glpat-x"}
	if got := cfg.CredentialAvailability("gitlab-duo", env); !got.Available {
		t.Fatalf("GITLAB_TOKEN is omp's name for gitlab-duo, so the credential is found: %+v", got)
	}
	if cfg.KeyAvailable("gitlab-duo", env, nil) {
		t.Fatal("gitlab-duo needs omp's own token exchange, so a GITLAB_TOKEN does not make it available")
	}
}
