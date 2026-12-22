package config

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
)

// Thinking levels the native transports understand. "off" disables thinking;
// "auto" and "inherit" are accepted as selectors but are resolved by the
// caller (the session) rather than pinned here.
var thinkingLevels = map[string]bool{
	"off": true, "minimal": true, "low": true, "medium": true,
	"high": true, "xhigh": true, "max": true, "auto": true, "inherit": true,
}

// oauthResponsesProviders sign in with OAuth or custom providers, which the
// gateway cannot do; their Responses models stay unsupported.
var oauthResponsesProviders = map[string]bool{"github-copilot": true, "xai-oauth": true, "gitlab-duo": true}

// supportedAPIList names SupportedAPIs in order, for error messages.
func supportedAPIList() string {
	apis := make([]string, 0, len(SupportedAPIs))
	for api := range SupportedAPIs {
		apis = append(apis, api)
	}
	sort.Strings(apis)
	return strings.Join(apis, ", ")
}

// apiSupported reports whether provider's models of api have a transport.
func apiSupported(provider, api string) bool {
	if oauthResponsesProviders[provider] && strings.HasSuffix(api, "-responses") {
		return false
	}
	return SupportedAPIs[api]
}

// Config is one immutable per-session configuration snapshot. Load returns it;
// callers must not mutate it afterwards except through SetCatalog, which the
// coordinator calls once with the models.json catalog before resolving models.
type Config struct {
	Paths           []string
	ModelRoles      map[string]string
	EnabledModels   []string
	DefaultThinking string
	MaxToolRounds   int // model→tool round trips allowed per prompt; 0 = no limit
	Retry           RetryConfig
	Task            TaskConfig
	Bash            BashConfig
	Web             WebConfig
	UI              UIConfig
	TUI             TUIConfig
	Memory          MemoryConfig
	Secrets         SecretsConfig
	Script          ScriptConfig
	StatusLine      StatusLineConfig
	Providers       map[string]ProviderConfig
	Images          ImagesConfig
	Rerank          GatewayModel
	Embeddings      GatewayModel
	// Extensions holds the `extensions:` paths from the shared omp config.
	// They are omp extension roots; native-compatible equivalents live under
	// the lite overlay and are discovered separately.
	Extensions []string

	// roleNulls records modelRoles entries explicitly set to null. A null
	// role is cleared, not replaced by a default.
	roleNulls map[string]bool
	// unknown holds non-fatal unknown key paths (file:path) for doctor.
	unknown []string
	// projectLayer is true while Load applies a layer found in the project's
	// .omp directory. Keys that run commands or aim credentials are ignored
	// there, so a cloned repository cannot use them.
	projectLayer bool
	// unsupported holds configured models whose api the native provider
	// package cannot speak.
	unsupported []UnsupportedModel
	// catalog holds the models.json providers' models by provider.
	catalog map[string][]ModelConfig
	// modelCatalog is the catalog given to SetCatalog, or nil.
	modelCatalog *ModelCatalog
	// keyAvailable is the hook given to SetKeyAvailable, or nil.
	keyAvailable func() func(provider string) bool
	// approval maps tool name to its configured policy.
	approval map[string]string
	// approvalMode is tools.approvalMode.
	approvalMode string
	gateway      string
	searchRoutes []string
}

// RetryConfig mirrors retry.* in config.yml.
type RetryConfig struct {
	ModelFallback  bool
	MaxRetries     int
	FallbackChains map[string][]string
}

// TaskConfig mirrors task.*.
type TaskConfig struct {
	EnableLSP bool
	// MaxRuntimeMs caps each subagent's wall-clock time; <= 0 is unlimited,
	// omp's default.
	MaxRuntimeMs int
	// SoftRequestBudget is the subagent request count that triggers a
	// wrap-up notice (stop at 1.5x); 0 disables it. omp's default is 200.
	SoftRequestBudget int
	// SoftRequestBudgetNotice sends the wrap-up notice at the budget.
	SoftRequestBudgetNotice bool
	AgentModelOverrides     map[string]string
	// AgentModelNulls records agentModelOverrides entries cleared with null.
	AgentModelNulls map[string]bool
}

// BashConfig mirrors the native subset of bash.*.
type BashConfig struct {
	Enabled        bool
	TimeoutSeconds int
	MaxOutputBytes int
	Interceptor    BashInterceptorConfig
}

// BashInterceptorConfig mirrors omp's bashInterceptor.*: bash commands that a
// dedicated tool should handle are refused with a pointer to that tool.
// Patterns from config.yml run before the built-in rules.
type BashInterceptorConfig struct {
	Enabled  bool
	Patterns []BashInterceptRule
}

// BashInterceptRule refuses a command segment matching Pattern (Go regexp
// syntax; Flags may hold i, m and s) when Tool is available.
type BashInterceptRule struct {
	Pattern string
	Flags   string
	Tool    string
	Message string
}

// WebConfig mirrors web_search.*.
//
// Configured is true when config.yml carried a web_search section, which
// makes Models/Provider/BaseURL authoritative over web-search.json.
type WebConfig struct {
	Enabled    bool
	Configured bool
	Models     []string
	Provider   string
	BaseURL    string
}

// UIConfig mirrors theme.*.
type UIConfig struct{ Theme string }

// TUIConfig mirrors tui.*.
type TUIConfig struct {
	Theme    string
	Markdown bool
	Plain    bool
}

// MemoryConfig mirrors memory.*. Backend is sqlite (default), local (a
// SQLite alias until note indexing is implemented), or off. Mnemopi and
// Hindsight are host-only; the host reports the refusal and falls back to
// SQLite instead of failing startup.
type MemoryConfig struct {
	Backend      string
	DBPath       string
	AutoRecall   bool
	AutoRetain   bool
	RecallBudget int
	Embeddings   string
}

// SecretsConfig mirrors secrets.*. Enabled is on (default), auto or off; omp's
// own default is auto.
type SecretsConfig struct {
	Enabled string
}

// ScriptConfig mirrors script.*. Lua is embedded; JS and TS are host-runtime
// capabilities only and are never installed by omp-lite.
type ScriptConfig struct {
	Lua            bool
	HostRuntimes   string
	TimeoutMS      int
	MaxOutputBytes int
}

// ImageBackendConfig is one images.<backend> section. ImageBackend fills the
// empty fields.
type ImageBackendConfig struct {
	Model              string
	BaseURL            string
	CredentialProvider string
}

// ImagesConfig mirrors images.*.
type ImagesConfig struct {
	DescribeForTextModels bool
	Backends              map[string]ImageBackendConfig // by the name the user gave
}

// GatewayModel is the rerank or embeddings section: one model of one gateway.
type GatewayModel struct {
	Provider string
	Model    string
	BaseURL  string // empty: the provider's baseUrl in models.yml
}

// Ready reports whether the section names what a call needs.
func (g GatewayModel) Ready() bool { return g.Provider != "" && g.Model != "" }

// StatusLineModelOptions mirrors statusLine.segmentOptions.model.
type StatusLineModelOptions struct {
	ShowThinkingLevel *bool
	ShowProvider      *bool
	Display           string
	MaxLength         int
}

// StatusLinePathOptions mirrors statusLine.segmentOptions.path.
type StatusLinePathOptions struct {
	Abbreviate      *bool
	MaxLength       int
	StripWorkPrefix *bool
}

// StatusLineGitOptions mirrors statusLine.segmentOptions.git.
type StatusLineGitOptions struct {
	ShowBranch    *bool
	ShowStaged    *bool
	ShowUnstaged  *bool
	ShowUntracked *bool
}

// StatusLineTimeOptions mirrors statusLine.segmentOptions.time.
type StatusLineTimeOptions struct {
	Format      string
	ShowSeconds *bool
}

// StatusLineOptions mirrors statusLine.segmentOptions.
type StatusLineOptions struct {
	Model StatusLineModelOptions
	Path  StatusLinePathOptions
	Git   StatusLineGitOptions
	Time  StatusLineTimeOptions
}

// StatusLineConfig mirrors statusLine.*. Command is the legacy
// statusline.command hook, rendered by the interactive shell every refresh.
type StatusLineConfig struct {
	Configured           bool
	Preset               string
	LeftSegments         []string
	RightSegments        []string
	Separator            string
	SegmentOptions       StatusLineOptions
	ShowHookStatus       bool
	SessionAccent        bool
	Transparent          bool
	CompactThinkingLevel bool
	ContextLine          string
	Command              string
}

// CostConfig is a model's per-million-token price.
type CostConfig struct {
	Input      float64 `json:"input" yaml:"input"`
	Output     float64 `json:"output" yaml:"output"`
	CacheRead  float64 `json:"cacheRead" yaml:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite" yaml:"cacheWrite"`
}

// Pricing is a catalog price's details beyond the flat per-token rate, kept
// for `omp-lite models --json`: why a zero price is zero, and the long-context
// and time-based tiers as the catalog wrote them.
type Pricing struct {
	Status      string // free | included | variable | unknown; empty = unknown
	LongContext json.RawMessage
	TimeBased   json.RawMessage
}

// ProviderConfig is one models.yml provider section.
type ProviderConfig struct {
	BaseURL        string
	API            string // openai-completions | anthropic-messages | ...
	Auth           string
	APIKey         string // literal or "!command"; never log
	Models         []ModelConfig
	ModelOverrides map[string]ModelOverride

	wildcards []string // the ModelOverrides keys holding a "*", in file order
}

// ModelConfig is one configured model.
type ModelConfig struct {
	ID            string
	Name          string
	API           string
	Reasoning     bool
	Thinking      *ThinkingConfig
	Input         []string
	ContextWindow int
	MaxTokens     int
	Cost          CostConfig
	Pricing       Pricing

	baseURL string // per-model baseUrl from models.yml or the catalog; not exported
}

// ThinkingConfig is a model's reasoning ladder.
type ThinkingConfig struct {
	Mode    string   `json:"mode" yaml:"mode"`
	Efforts []string `json:"efforts" yaml:"efforts"`
	Default string   `json:"defaultLevel" yaml:"defaultLevel"`
	// RequiresEffort marks a model whose thinking cannot be turned off.
	RequiresEffort bool `json:"requiresEffort,omitempty" yaml:"requiresEffort"`
}

// ModelOverride patches a model definition (configured or catalog).
type ModelOverride struct {
	API           *string
	Input         *[]string
	ContextWindow *int
	MaxTokens     *int
	Reasoning     *bool
	Thinking      *ThinkingConfig
	Cost          *CostConfig
}

// ResolvedModel is the immutable per-request view.
type ResolvedModel struct {
	Key           string // "provider/model:effort"
	Provider      string
	Model         string
	Name          string // configured display name; empty = selector id
	Thinking      string
	Reasoning     bool // the model declares reasoning support
	API           string
	BaseURL       string
	APIKey        string // configured raw value; resolve with APIKeyFor
	Input         []string
	ContextWindow int
	MaxTokens     int
	Cost          CostConfig
	Pricing       Pricing
}

// UnsupportedModel names a configured model whose api has no native transport.
type UnsupportedModel struct {
	Provider string
	Model    string
	API      string
	Reason   string
}

// SkippedModel records a fallback-chain entry that could not resolve.
type SkippedModel struct {
	Key    string
	Reason string
}

// CredentialStatus describes where a provider credential comes from without
// exposing its value.
type CredentialStatus struct {
	Provider  string
	Source    string // env | command | config | stored | none | missing
	Available bool
	Detail    string // never contains the secret
	// YieldsToStored marks an apiKey naming an unset variable, which a stored
	// credential beats.
	YieldsToStored bool
}

// CredentialResolver returns a stored credential for a provider. source is
// "stored" or a more specific label such as "oauth"; ok=false means absent.
type CredentialResolver func(ctx context.Context, provider string) (key string, ok bool, err error)
