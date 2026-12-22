// Package modeldiscovery lists a provider's live models, as omp's model
// manager does for the providers below, and caches the result. It reads omp's
// own cache (<agent dir>/models.db) read-only and writes only its own
// (<agent dir>/lite/models-cache.db).
package modeldiscovery

import "strings"

// Provider is a provider whose live model list omp-lite fetches. The base URLs
// and mappings are omp's (packages/catalog/src/provider-models/openai-compat.ts).
type Provider struct {
	ID string
	// BaseURL is the default endpoint; models.yml providers.<id>.baseUrl
	// overrides it. Discovery reads <BaseURL>/models.
	BaseURL string
	// Authoritative marks a roster that replaces the bundled catalog instead
	// of adding to it (omp's dynamicModelsAuthoritative).
	Authoritative bool
	// RequiresKey providers are not fetched without an API key.
	RequiresKey bool
}

// Providers is the fixed table, in the order results are reported.
var Providers = []Provider{
	{ID: "commandcode", BaseURL: "https://api.commandcode.ai/provider", Authoritative: true},
	{ID: "groq", BaseURL: "https://api.groq.com/openai/v1", RequiresKey: true},
	{ID: "cerebras", BaseURL: "https://api.cerebras.ai/v1", RequiresKey: true},
	{ID: "huggingface", BaseURL: "https://router.huggingface.co/v1", RequiresKey: true},
	{ID: "nvidia", BaseURL: "https://integrate.api.nvidia.com/v1", RequiresKey: true},
	{ID: "deepseek", BaseURL: "https://api.deepseek.com", RequiresKey: true},
	{ID: "together", BaseURL: "https://api.together.xyz/v1", RequiresKey: true},
	{ID: "qwen-portal", BaseURL: "https://portal.qwen.ai/v1", RequiresKey: true},
	{ID: "qianfan", BaseURL: "https://qianfan.baidubce.com/v2", RequiresKey: true},
	{ID: "venice", BaseURL: "https://api.venice.ai/api/v1", RequiresKey: true},
}

// Lookup returns the table entry for id.
func Lookup(id string) (Provider, bool) {
	for _, p := range Providers {
		if p.ID == id {
			return p, true
		}
	}
	return Provider{}, false
}

// commandCodeURLs is omp's commandCodeModelManagerOptions: the provider base
// path without a trailing "/v1", and the discovery URL under it.
func commandCodeURLs(base string) (basePath, discoveryURL string) {
	basePath = strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(base), "/"), "/v1")
	return basePath, basePath + "/v1"
}
