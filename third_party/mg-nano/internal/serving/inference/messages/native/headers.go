package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
)

const (
	defaultAnthropicVersion = "2023-06-01"
	// oauthPrefix marks an Anthropic OAuth access token, which is sent as a
	// Bearer token together with the oauthBeta feature.
	oauthPrefix = "sk-ant-oat"
	oauthBeta   = "oauth-2025-04-20"

	// Environment variables that replace the built-in beta mapping.
	// SERVING_ANTHROPIC_BETA_HEADERS_FILE wins over
	// SERVING_ANTHROPIC_BETA_HEADERS_URL.
	betaFileEnv = "SERVING_ANTHROPIC_BETA_HEADERS_FILE"
	betaURLEnv  = "SERVING_ANTHROPIC_BETA_HEADERS_URL"

	// betaFetchTimeout bounds the one fetch of the mapping document from
	// SERVING_ANTHROPIC_BETA_HEADERS_URL.
	betaFetchTimeout = 5 * time.Second
	// maxBetaDocBytes bounds the mapping document.
	maxBetaDocBytes = 1 << 20
)

// builtinBetaMap is the mapping used when neither source variable is set or
// the configured source cannot be read. A beta value is forwarded to the
// provider only when it is a key here with a non-empty mapping, under the
// mapped name.
var builtinBetaMap = map[string]string{
	"advisor-tool-2026-03-01":                "advisor-tool-2026-03-01",
	"advanced-tool-use-2025-11-20":           "advanced-tool-use-2025-11-20",
	"bash_20241022":                          "",
	"bash_20250124":                          "",
	"code-execution-2025-08-25":              "code-execution-2025-08-25",
	"compact-2026-01-12":                     "compact-2026-01-12",
	"computer-use-2025-01-24":                "computer-use-2025-01-24",
	"computer-use-2025-11-24":                "computer-use-2025-11-24",
	"context-1m-2025-08-07":                  "context-1m-2025-08-07",
	"context-management-2025-06-27":          "context-management-2025-06-27",
	"effort-2025-11-24":                      "effort-2025-11-24",
	"fast-mode-2026-02-01":                   "fast-mode-2026-02-01",
	"files-api-2025-04-14":                   "files-api-2025-04-14",
	"structured-output-2024-03-01":           "",
	"fine-grained-tool-streaming-2025-05-14": "fine-grained-tool-streaming-2025-05-14",
	"interleaved-thinking-2025-05-14":        "interleaved-thinking-2025-05-14",
	"mcp-client-2025-11-20":                  "mcp-client-2025-11-20",
	"mcp-client-2025-04-04":                  "mcp-client-2025-04-04",
	"mcp-servers-2025-12-04":                 "",
	"oauth-2025-04-20":                       "oauth-2025-04-20",
	"output-128k-2025-02-19":                 "output-128k-2025-02-19",
	"prompt-caching-scope-2026-01-05":        "prompt-caching-scope-2026-01-05",
	"skills-2025-10-02":                      "skills-2025-10-02",
	"structured-outputs-2025-11-13":          "structured-outputs-2025-11-13",
	"text_editor_20241022":                   "",
	"text_editor_20250124":                   "",
	"token-efficient-tools-2025-02-19":       "token-efficient-tools-2025-02-19",
	"web-fetch-2025-09-10":                   "web-fetch-2025-09-10",
	"web-search-2025-03-05":                  "web-search-2025-03-05",
}

// betaSource is the mapping loaded for one pair of source variables. It is
// loaded on first use and kept for the life of the process.
type betaSource struct {
	once sync.Once
	m    map[string]string
}

// betaSources caches one betaSource per (file, URL) pair.
var betaSources sync.Map

// betaMap returns the beta mapping selected by the SERVING_ANTHROPIC_BETA_HEADERS_*
// variables. The source document is a JSON object whose "anthropic" member maps
// each beta value to the name sent to the provider, or to null or "" to drop it:
//
//	{"anthropic": {"context-1m-2025-08-07": "context-1m-2025-08-07", "bash_20250124": null}}
//
// An unreadable or invalid source is logged once and the built-in mapping is
// used instead.
func betaMap(lookup func(string) (string, bool)) map[string]string {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	file, _ := lookup(betaFileEnv)
	url, _ := lookup(betaURLEnv)
	file, url = strings.TrimSpace(file), strings.TrimSpace(url)
	if file == "" && url == "" {
		return builtinBetaMap
	}
	v, _ := betaSources.LoadOrStore(file+"\n"+url, &betaSource{})
	src := v.(*betaSource)
	src.once.Do(func() {
		var doc []byte
		var err error
		origin := betaFileEnv
		if file != "" {
			doc, err = os.ReadFile(file)
		} else {
			origin = betaURLEnv
			doc, err = fetchBetaDoc(url)
		}
		if err == nil {
			src.m, err = parseBetaDoc(doc)
		}
		if err != nil {
			slog.Warn("anthropic beta header mapping unusable, using the built-in mapping", "source", origin, "err", err)
			src.m = builtinBetaMap
		}
	})
	return src.m
}

func fetchBetaDoc(url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), betaFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("beta header mapping source answered status %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBetaDocBytes))
}

// parseBetaDoc reads the "anthropic" section of a mapping document.
func parseBetaDoc(doc []byte) (map[string]string, error) {
	var parsed struct {
		Anthropic map[string]*string `json:"anthropic"`
	}
	if err := json.Unmarshal(doc, &parsed); err != nil {
		return nil, err
	}
	if parsed.Anthropic == nil {
		return nil, errNoAnthropicSection
	}
	m := make(map[string]string, len(parsed.Anthropic))
	for k, v := range parsed.Anthropic {
		if v == nil {
			m[k] = ""
		} else {
			m[k] = *v
		}
	}
	return m, nil
}

var errNoAnthropicSection = errors.New(`beta header mapping has no "anthropic" object`)

// buildHeaders builds the provider request headers for provider anthropic:
//
//  1. the deployment's extra_headers, then the client's anthropic-version and
//     anthropic-beta;
//  2. authentication: an Anthropic OAuth token becomes a Bearer token with
//     its beta feature; otherwise the API key is sent as x-api-key unless the
//     deployment headers already carry credentials;
//  3. the anthropic-version and content-type defaults;
//  4. the beta features the body needs, merged with the client's, then
//     filtered through the beta mapping.
//
// Header names are case-insensitive here.
func (a *Adapter) buildHeaders(t openaicompat.Target, client http.Header, b *built) http.Header {
	h := make(http.Header)
	names := make([]string, 0, len(t.ExtraHeaders))
	for name := range t.ExtraHeaders {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		h.Set(name, t.ExtraHeaders[name])
	}
	for _, name := range []string{"anthropic-version", "anthropic-beta"} {
		// The last value of a repeated header wins.
		if vs := client.Values(name); len(vs) > 0 {
			h.Set(name, vs[len(vs)-1])
		}
	}

	if t.Provider == "azure_ai" {
		openaicompat.SetProviderAuth(h, t, true)
		if h.Get("anthropic-version") == "" {
			h.Set("anthropic-version", defaultAnthropicVersion)
		}
		h.Set("Content-Type", "application/json")
		openaicompat.ForwardSessionHeaders(h, client)
		return h
	}

	if auth := h.Get("Authorization"); strings.HasPrefix(auth, "Bearer "+oauthPrefix) {
		// A deployment header carries the OAuth token already.
		h.Del("X-Api-Key")
		h.Set("anthropic-beta", mergeBeta(h.Get("anthropic-beta"), oauthBeta))
		h.Set("anthropic-dangerous-direct-browser-access", "true")
	} else if strings.HasPrefix(t.APIKey, oauthPrefix) {
		h.Del("X-Api-Key")
		h.Set("Authorization", "Bearer "+t.APIKey)
		h.Set("anthropic-beta", mergeBeta(h.Get("anthropic-beta"), oauthBeta))
		h.Set("anthropic-dangerous-direct-browser-access", "true")
	}
	if len(h.Values("X-Api-Key")) == 0 && len(h.Values("Authorization")) == 0 && t.APIKey != "" {
		h.Set("X-Api-Key", t.APIKey)
	}
	if len(h.Values("anthropic-version")) == 0 {
		h.Set("anthropic-version", defaultAnthropicVersion)
	}
	if len(h.Values("Content-Type")) == 0 {
		h.Set("Content-Type", "application/json")
	}

	betas := map[string]bool{}
	if existing := h.Get("anthropic-beta"); existing != "" {
		for _, v := range strings.Split(existing, ",") {
			betas[strings.TrimSpace(v)] = true
		}
	}
	for _, v := range contextManagementBetas(b.contextManagement) {
		betas[v] = true
	}
	if !isNull(b.outputFormat) {
		betas["structured-outputs-2025-11-13"] = true
	}
	var speed string
	if json.Unmarshal(b.speed, &speed) == nil && speed == "fast" {
		betas["fast-mode-2026-02-01"] = true
	}
	if hasAdvisorTool(b.tools) {
		betas["advisor-tool-2026-03-01"] = true
	}
	if usesToolSearch(b.tools) {
		betas["advanced-tool-use-2025-11-20"] = true
	}
	if filtered := FilterBetas(a.Env, betas); len(filtered) > 0 {
		h.Set("anthropic-beta", strings.Join(filtered, ","))
	} else {
		h.Del("anthropic-beta")
	}

	// A valid caller session header reaches the provider unchanged and
	// replaces a deployment header of the same name.
	openaicompat.ForwardSessionHeaders(h, client)
	return h
}

// mergeBeta adds one beta value to a comma list, sorted and without
// duplicates.
func mergeBeta(existing, add string) string {
	if existing == "" {
		return add
	}
	set := map[string]bool{add: true}
	for _, v := range strings.Split(existing, ",") {
		if v = strings.TrimSpace(v); v != "" {
			set[v] = true
		}
	}
	out := make([]string, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// FilterBetas keeps the mapped names of known, supported beta values,
// sorted and without duplicates. The mapping comes from
// SERVING_ANTHROPIC_BETA_HEADERS_FILE or _URL read through lookup (nil means
// os.LookupEnv), else the built-in mapping. inference/chat/viamessages uses
// it for Chat Completions served by provider anthropic.
func FilterBetas(lookup func(string) (string, bool), betas map[string]bool) []string {
	mapping := betaMap(lookup)
	set := map[string]bool{}
	for v := range betas {
		if v == "" {
			continue
		}
		if mapped := mapping[v]; mapped != "" {
			set[mapped] = true
		}
	}
	out := make([]string, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// usesToolSearch reports whether tools contains a tool search tool.
func usesToolSearch(tools json.RawMessage) bool {
	var list []struct {
		Type any `json:"type"`
	}
	if json.Unmarshal(tools, &list) != nil {
		return false
	}
	for _, t := range list {
		if t.Type == "tool_search_tool_regex_20251119" || t.Type == "tool_search_tool_bm25_20251119" {
			return true
		}
	}
	return false
}
