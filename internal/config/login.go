package config

import "time"

// LoginProvider is one entry of the catalog's "logins" list: a provider omp's
// /login accepts a pasted API key for, in /login order, with the probe omp
// runs on the key. scripts/gen-models-catalog.ts writes it from omp's compiled
// auth rules.
type LoginProvider struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// ConnectedName is what omp's surfaces call the provider once a key is
	// stored ("Gemini API key"); empty means Name.
	ConnectedName string `json:"connectedName"`
	// StoreAs is the provider id the key is stored under when it differs from ID.
	StoreAs string `json:"storeAs"`
	// Hidden providers are reachable by id but left out of the picker.
	Hidden bool `json:"hidden"`
	// ListedFrom is the unix ms before which the picker leaves the provider out.
	ListedFrom int64 `json:"listedFrom"`
	// DisabledReason, once DisabledFrom has passed (or when DisabledFrom is 0),
	// turns the provider off.
	DisabledReason string `json:"disabled"`
	DisabledFrom   int64  `json:"disabledFrom"`
	AuthURL        string `json:"authUrl"`
	Instructions   string `json:"instructions"`
	Prompt         string `json:"prompt"`
	Placeholder    string `json:"placeholder"`
	// EmptyFallback is stored for an empty paste; nil means an empty paste is an error.
	EmptyFallback *string        `json:"emptyFallback"`
	Normalize     string         `json:"normalize"`
	Validate      *LoginValidate `json:"validate"`
}

// LoginValidate is the key-validation probe of a LoginProvider. Kind is
// chat-completions, anthropic-messages, models-endpoint or systemone; the
// other fields apply to some kinds only (see internal/login).
type LoginValidate struct {
	Kind                string `json:"kind"`
	Label               string `json:"label"`
	BaseURL             string `json:"baseUrl"`
	Model               string `json:"model"`
	TolerateModelDenied bool   `json:"tolerateModelDenied"`
	MaxTokensField      string `json:"maxTokensField"`
	MaxTokens           int    `json:"maxTokens"`
	Optional            bool   `json:"optional"`
	TrustForbidden      bool   `json:"trustForbidden"`
	URL                 string `json:"url"`
	BaseURLEnv          string `json:"baseUrlEnv"`
	BaseURLAppend       string `json:"baseUrlAppend"`
	BaseURLPath         string `json:"baseUrlPath"`
	HeadersHook         string `json:"headersHook"`
	// AnthropicVersion and Headers are resolved by the generator.
	AnthropicVersion string            `json:"anthropicVersion"`
	Headers          map[string]string `json:"headers"`
}

// Listed reports whether the picker offers the provider at now.
func (p LoginProvider) Listed(now time.Time) bool {
	return p.ListedFrom == 0 || p.ListedFrom <= now.UnixMilli()
}

// DisabledAt reports whether the provider is turned off at now.
func (p LoginProvider) DisabledAt(now time.Time) bool {
	return p.DisabledReason != "" && (p.DisabledFrom == 0 || p.DisabledFrom <= now.UnixMilli())
}

// LoginProviders returns the catalog's API-key login list in /login order, or
// nil without a catalog.
func (c *Config) LoginProviders() []LoginProvider {
	if c.modelCatalog == nil {
		return nil
	}
	return c.modelCatalog.Logins
}
