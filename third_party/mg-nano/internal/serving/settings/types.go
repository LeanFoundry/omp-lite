package settings

import (
	"encoding/json"
	"reflect"
	"slices"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/shared/pricing"
)

// Deployment is one upstream the router can pick for a model group.
//
// Where a field came from: a store row (the params_json of DeploymentRow is the
// connection object; the id, group, info and price are fields of the row).
type Deployment struct {
	// ID is the deployment id the router, cooldowns and logs use.
	ID string
	// Group is the model group clients request.
	Group string
	// Provider is one of the provider ids in Providers: anthropic, openai,
	// custom_openai, azure, azure_ai, deepseek, hosted_vllm and openrouter.
	Provider string
	// Model is the upstream model id, without any provider prefix.
	Model string
	// BaseURL is the upstream base URL, "" for the provider default.
	BaseURL string
	// APIKey is the upstream credential, "" when unset. Never log it.
	APIKey string
	// Params are provider connection options and request defaults: api_version,
	// azure_ad_token, extra_headers, extra_body, timeout, stream_timeout,
	// drop_unsupported_params, modify_params, cooldown (seconds or a duration
	// string) and any other provider request default such as max_tokens.
	// Never log it: it can contain secrets.
	Params map[string]any
	// Limits are the deployment's own rate limits.
	Limits Limits
	// Info is the declared capability set of the model.
	Info Info
	// Price is the parsed price document, nil when the deployment has none.
	// PriceRef is the id of the prices row it came from.
	Price    *pricing.Document
	PriceRef string
	// FeePercent is the provider fee in percent that config resolved for this
	// deployment (provider_fee_percent): the provider cost of a call is its
	// base cost plus this share of it. 0 means no fee; it is never negative
	// or non-finite.
	FeePercent float64
	// MarginPercent is the markup in percent that config resolved for this
	// deployment: its customers are charged the provider cost plus this
	// share of it. 0 means no margin; it is never negative or non-finite.
	MarginPercent float64
	// Invalid explains why serving cannot use this deployment. Requests
	// routed to an invalid deployment fail and are never sent upstream.
	Invalid string
}

// Limits are requests and tokens per minute; nil means unlimited.
type Limits struct {
	RPM *int64
	TPM *int64
}

// Values of Info.Mode. The empty mode is chat.
const (
	ModeChat      = "chat"
	ModeResponses = "responses"
)

// Modes is the value of info.mode: one mode, or a list of modes the
// deployment serves. JSON accepts a string or a non-empty list of strings.
type Modes []string

// UnmarshalJSON reads a string or a list of strings; the empty string is no
// mode. Any other value is an error, which makes the deployment invalid.
func (m *Modes) UnmarshalJSON(data []byte) error {
	var one string
	if err := json.Unmarshal(data, &one); err == nil {
		if one == "" {
			*m = nil
		} else {
			*m = Modes{one}
		}
		return nil
	}
	var list []string
	if err := json.Unmarshal(data, &list); err != nil || len(list) == 0 {
		return &json.UnmarshalTypeError{Value: "mode", Type: reflect.TypeFor[Modes](), Offset: int64(len(data))}
	}
	*m = list
	return nil
}

// Has reports whether the deployment serves mode. A deployment without a mode
// serves chat.
func (m Modes) Has(mode string) bool {
	if len(m) == 0 {
		return mode == "" || mode == ModeChat
	}
	return slices.Contains(m, mode)
}

// TextModes are the modes of the text generation APIs (Chat Completions,
// Responses and Messages): the default, chat and responses. Callers must not
// modify it.
var TextModes = []string{"", ModeChat, ModeResponses}

// Info is the capability and routing information of a deployment (the
// "info" object). A nil capability pointer means the capability is unknown:
// neither the deployment nor the price feed (filled in by config) declares it.
type Info struct {
	// Mode is what the deployment serves: one or more of the Mode constants,
	// chat when empty. An inbound API serves only the modes it lists
	// (server.API.Modes).
	Mode            Modes `json:"mode,omitempty"`
	ContextWindow   int64 `json:"context_window,omitempty"`
	MaxOutputTokens int64 `json:"max_output_tokens,omitempty"`

	Vision          *bool `json:"vision,omitempty"`
	PDFInput        *bool `json:"pdf_input,omitempty"`
	AudioInput      *bool `json:"audio_input,omitempty"`
	VideoInput      *bool `json:"video_input,omitempty"`
	Reasoning       *bool `json:"reasoning,omitempty"`
	FunctionCalling *bool `json:"function_calling,omitempty"`
	ResponseSchema  *bool `json:"response_schema,omitempty"`

	// BudgetExempt lets a request under a budget use a deployment without
	// a price document.
	BudgetExempt bool `json:"budget_exempt,omitempty"`
	// Hidden keeps the group out of model listings.
	Hidden bool `json:"hidden,omitempty"`
	// Disabled takes the deployment out of routing and of model listings
	// while its configuration stays: no request is sent to it, and a group
	// whose deployments are all disabled answers like a group with none
	// healthy.
	Disabled bool `json:"disabled,omitempty"`
	// Order ranks deployments of a group; nil means unordered.
	Order *float64 `json:"order,omitempty"`
	// TeamID restricts the deployment to one team, which then requests it by
	// TeamPublicName.
	TeamID         string `json:"team_id,omitempty"`
	TeamPublicName string `json:"team_public_name,omitempty"`
	// AccessGroups name the access groups that list this deployment's group.
	AccessGroups []string `json:"access_groups,omitempty"`
	// HealthCheckModel is the model a connection check sends instead of Model.
	HealthCheckModel string `json:"health_check_model,omitempty"`
	// MaxAudioSeconds is the longest audio, in seconds, one transcription
	// call may be charged for. The budget hold of a transcription is this
	// many seconds at the deployment's audio_input rate, because the length
	// of an upload is unknown at admission. 0 holds nothing.
	MaxAudioSeconds float64 `json:"max_audio_seconds,omitempty"`
}

// GatewaySettings is the "gateway" section. Unset values take the defaults
// noted here; Build applies them, so a Version always holds final values.
type GatewaySettings struct {
	// DropUnsupportedParams drops request parameters the provider does not
	// support instead of failing (default true); ModifyParams lets
	// translations add placeholder content a provider insists on.
	DropUnsupportedParams bool `json:"drop_unsupported_params"`
	ModifyParams          bool `json:"modify_params"`
	// RequestTimeout bounds one upstream attempt (default 110s).
	RequestTimeout time.Duration `json:"request_timeout"`
	// TrustedProxies are the addresses and CIDR ranges of the proxies whose
	// forwarding headers are believed. When the store does not set it,
	// SERVING_TRUSTED_PROXIES applies (a comma list; set but empty trusts no
	// peer), else 127.0.0.1, ::1 and 172.16.0.0/12.
	TrustedProxies []string `json:"trusted_proxies"`
}

// RouterSettings is the "router" section.
type RouterSettings struct {
	// Strategy is "simple-shuffle", the only strategy.
	Strategy string `json:"strategy"`
	// Retries is how many times a failed request is retried (default 3).
	Retries int `json:"retries"`
	// AllowedFails is the failures per minute a deployment tolerates before
	// it cools down (default 3).
	AllowedFails int `json:"allowed_fails"`
	// Cooldown is how long a deployment sits out (default 60s).
	Cooldown         time.Duration `json:"cooldown"`
	DisableCooldowns bool          `json:"disable_cooldowns"`
	// FailureThreshold is the failed share of calls in the current minute
	// that cools a deployment down (default 0.5), once MinimumRequests calls
	// were made (default 5). SingleDeploymentTraffic is the calls per minute
	// above which a group's only deployment can cool down (default 1000).
	FailureThreshold        float64 `json:"failure_threshold"`
	MinimumRequests         int     `json:"minimum_requests"`
	SingleDeploymentTraffic int     `json:"single_deployment_traffic"`
	// Retry shapes the wait between retries.
	Retry RetrySettings `json:"retry"`
	// Timeout and StreamTimeout override gateway.request_timeout for
	// non-streaming and streaming attempts; zero means unset.
	Timeout       time.Duration `json:"timeout"`
	StreamTimeout time.Duration `json:"stream_timeout"`
	// DefaultMaxParallel limits concurrent requests per deployment; 0 is unlimited.
	DefaultMaxParallel int `json:"default_max_parallel"`
	// Aliases maps an alias to a model group.
	Aliases map[string]string `json:"aliases"`
	// Fallbacks maps a model group to the groups tried, in order, after the
	// retries of the group are used up.
	Fallbacks map[string][]string `json:"fallbacks"`
}

// RetrySettings are the retry backoff: the first wait (default 500ms), the
// longest wait (default 8s) and the jitter share (default 0.75).
type RetrySettings struct {
	Initial time.Duration `json:"initial"`
	Max     time.Duration `json:"max"`
	Jitter  float64       `json:"jitter"`
}

// DefaultRouterSettings returns the router settings of a config that sets
// none.
func DefaultRouterSettings() RouterSettings {
	return RouterSettings{
		Strategy:                "simple-shuffle",
		Retries:                 3,
		AllowedFails:            3,
		Cooldown:                60 * time.Second,
		FailureThreshold:        0.5,
		MinimumRequests:         5,
		SingleDeploymentTraffic: 1000,
		Retry:                   RetrySettings{Initial: 500 * time.Millisecond, Max: 8 * time.Second, Jitter: 0.75},
	}
}

// RetiredInfoKeys are capability keys Info no longer has. Deployments stored
// before they were retired may still carry them; the builder drops them
// without a warning.
var RetiredInfoKeys = []string{"parallel_function_calling", "tool_choice", "none_reasoning_effort", "native_streaming", "prompt_caching"}
