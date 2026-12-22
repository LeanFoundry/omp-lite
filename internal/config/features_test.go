package config

import (
	"strings"
	"testing"
)

func TestWebImagesStatusLineConfig(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "config.yml", `
web_search:
  enabled: true
  models: [parallel, perplexity]
  provider: globex
  baseUrl: https://search.example
images:
  acme:
    model: image/custom
    credentialProvider: globex
  initech:
    baseUrl: https://images.example/v1
statusLine:
  preset: compact
  leftSegments: [model, context_pct]
  rightSegments: [cost]
  separator: ascii
  segmentOptions:
    model:
      display: name
      maxLength: 12
      showThinkingLevel: false
    path:
      abbreviate: false
    git:
      showUntracked: false
  compactThinkingLevel: true
  command: "echo status"
`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.Web.Configured || !cfg.Web.Enabled || cfg.Web.Provider != "globex" || cfg.Web.BaseURL != "https://search.example" {
		t.Fatalf("web = %+v", cfg.Web)
	}
	if len(cfg.Web.Models) != 2 || cfg.Web.Models[0] != "parallel" {
		t.Fatalf("web models = %v", cfg.Web.Models)
	}
	if cfg.Images.Backends["acme"].Model != "image/custom" || cfg.Images.Backends["acme"].CredentialProvider != "globex" {
		t.Fatalf("acme images = %+v", cfg.Images.Backends["acme"])
	}
	if cfg.Images.Backends["initech"].BaseURL != "https://images.example/v1" {
		t.Fatalf("initech images = %+v", cfg.Images.Backends["initech"])
	}
	line := cfg.StatusLine
	if !line.Configured || line.Preset != "compact" || line.Separator != "ascii" || line.Command != "echo status" {
		t.Fatalf("statusLine = %+v", line)
	}
	if len(line.LeftSegments) != 2 || line.LeftSegments[1] != "context_pct" {
		t.Fatalf("left segments = %v", line.LeftSegments)
	}
	if line.SegmentOptions.Model.MaxLength != 12 || line.SegmentOptions.Model.Display != "name" {
		t.Fatalf("model options = %+v", line.SegmentOptions.Model)
	}
	if line.SegmentOptions.Model.ShowThinkingLevel == nil || *line.SegmentOptions.Model.ShowThinkingLevel {
		t.Fatal("showThinkingLevel false must survive parsing")
	}
	if line.SegmentOptions.Git.ShowUntracked == nil || *line.SegmentOptions.Git.ShowUntracked {
		t.Fatal("git.showUntracked false must survive parsing")
	}
}

func TestConfigRejectsInvalidFeatureKeys(t *testing.T) {
	cases := map[string]string{
		"images unknown key": "images:\n  acme:\n    model: x\n    colour: red\n",
		"status preset":      "statusLine:\n  preset: fancy\n",
		"status segment":     "statusLine:\n  leftSegments: [bogus]\n",
		"web route":          "web_search:\n  models: [bing]\n",
		"web base url":       "web_search:\n  baseUrl: not-a-url\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(write(t, t.TempDir(), "config.yml", body))
			if err == nil {
				t.Fatalf("%s must fail", name)
			}
			if !strings.Contains(err.Error(), "config:") {
				t.Fatalf("error lacks path context: %v", err)
			}
		})
	}
}

func TestUnknownImagesKeyIsRecordedNotFatal(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "config.yml", "images:\n  autoResize: true\n  questionTimeoutMs: 5\n"))
	if err != nil {
		t.Fatalf("omp's own images.* keys must not abort the load: %v", err)
	}
	unknown := strings.Join(cfg.UnknownKeys(), "\n")
	for _, key := range []string{"images.autoResize", "images.questionTimeoutMs"} {
		if !strings.Contains(unknown, key) {
			t.Errorf("%s not recorded: %v", key, cfg.UnknownKeys())
		}
	}
}

func TestImageProviderAlias(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "config.yml", "images:\n  acme:\n    provider: globex\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Images.Backends["acme"].CredentialProvider != "globex" {
		t.Fatalf("credential provider = %q", cfg.Images.Backends["acme"].CredentialProvider)
	}
}

func TestApprovalDefaultsAndPolicies(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "config.yml", `
tools:
  approvalMode: always-ask
  approval:
    bash: allow
    write: prompt
`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := cfg.ApprovalMode(); got != "always-ask" {
		t.Fatalf("approval mode = %q", got)
	}
	if got := cfg.Approvals(); got["bash"] != "allow" || got["write"] != "prompt" {
		t.Fatalf("approvals = %#v", got)
	}
}

func TestApprovalModeDefaultsToYolo(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(write(t, dir, "config.yml", "modelRoles:\n  default: acme/x\n"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := cfg.ApprovalMode(); got != DefaultApprovalMode {
		t.Fatalf("default approval mode = %q", got)
	}
	cfg, err = Load(write(t, dir, "invalid.yml", "tools:\n  approvalMode: sometimes\n"))
	if err != nil {
		t.Fatalf("load invalid: %v", err)
	}
	if got := cfg.ApprovalMode(); got != "yolo" {
		t.Fatalf("invalid approval mode = %q, want yolo", got)
	}
}

func TestApprovalPolicyTypoIsReported(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "config.yml", "tools:\n  approval:\n    bash: denny\n    write: DENY\n"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	unknown := strings.Join(cfg.UnknownKeys(), "\n")
	if !strings.Contains(unknown, `tools.approval.bash (unsupported "denny"`) {
		t.Fatalf("typo not reported: %q", unknown)
	}
	if strings.Contains(unknown, "tools.approval.write") {
		t.Fatalf("a valid value was reported: %q", unknown)
	}
}

func TestBaseURLPaddingIsTrimmed(t *testing.T) {
	cfg, err := Load(write(t, t.TempDir(), "config.yml", "web_search:\n  baseUrl: \" https://search.example/ \"\nimages:\n  acme:\n    baseUrl: \" https://img.example/ \"\n"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Web.BaseURL != "https://search.example" {
		t.Fatalf("web_search baseUrl = %q", cfg.Web.BaseURL)
	}
	if cfg.Images.Backends["acme"].BaseURL != "https://img.example" {
		t.Fatalf("images.acme baseUrl = %q", cfg.Images.Backends["acme"].BaseURL)
	}
}

// A gateway block takes its address and key from the provider of the same name
// unless it sets its own, and its name must fit in a tool name.
func TestImageBackendDefaults(t *testing.T) {
	cfg := &Config{
		Providers: map[string]ProviderConfig{"acme": {BaseURL: "https://acme.example/v1"}},
		Images: ImagesConfig{Backends: map[string]ImageBackendConfig{
			"acme":  {Model: "image/a"},
			"other": {Model: "image/b", BaseURL: "https://img.example/v1", CredentialProvider: "acme"},
		}},
	}
	if got, want := cfg.ImageBackend("acme"), (ImageBackendConfig{Model: "image/a", BaseURL: "https://acme.example/v1", CredentialProvider: "acme"}); got != want {
		t.Errorf("acme = %+v, want %+v", got, want)
	}
	if got := cfg.ImageBackend("other"); got != cfg.Images.Backends["other"] {
		t.Errorf("other = %+v", got)
	}
	if _, err := Load(write(t, t.TempDir(), "config.yml", "images:\n  \"my gateway\":\n    model: x\n")); err == nil || !strings.Contains(err.Error(), "images.my gateway") {
		t.Errorf("bad name: err = %v", err)
	}
}
