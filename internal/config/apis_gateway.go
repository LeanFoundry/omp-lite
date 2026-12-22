//go:build !nogateway

package config

// SupportedAPIs are the wire dialects internal/provider serves through its
// embedded model gateway. Any other models.yml api value loads but is marked
// unsupported so doctor can list it instead of failing the whole config.
var SupportedAPIs = map[string]bool{
	"openai-completions":     true,
	"anthropic-messages":     true,
	"openai-responses":       true,
	"azure-openai-responses": true,
}
