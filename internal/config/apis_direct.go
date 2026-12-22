//go:build nogateway

package config

// SupportedAPIs are the wire dialects internal/provider serves. A nogateway
// build sends Chat Completions only, straight to the provider; any other
// models.yml api value loads but is marked unsupported.
var SupportedAPIs = map[string]bool{"openai-completions": true}
