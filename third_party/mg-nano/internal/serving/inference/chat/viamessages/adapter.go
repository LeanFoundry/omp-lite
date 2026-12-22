// Package viamessages serves POST /v1/chat/completions on deployments whose
// provider speaks the Anthropic Messages API (anthropic, and Claude models
// on azure_ai): the Chat Completions body is translated into a Messages
// request, and the Messages response or event stream is translated back
// into Chat Completions.
package viamessages

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
	"github.com/LeanFoundry/mg-nano/internal/serving/inference/messages/native"
	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
)

// Size limits applied when the Adapter fields are zero.
const (
	DefaultMaxEventBytes = 4 << 20
	DefaultMaxJSONBytes  = 32 << 20
	DefaultMaxErrorBytes = 1 << 20
)

const (
	// defaultBaseURL is the Anthropic API base used when a deployment has none.
	defaultBaseURL = "https://api.anthropic.com"

	defaultAnthropicVersion = "2023-06-01"
	// oauthPrefix marks an Anthropic OAuth access token, which is sent as a
	// Bearer token together with oauthBeta.
	oauthPrefix = "sk-ant-oat"
	oauthBeta   = "oauth-2025-04-20"
)

// Adapter sends Chat Completions attempts to an Anthropic Messages
// provider. The zero value is ready to use.
type Adapter struct {
	// Env looks up the settings of the anthropic-beta mapping
	// (SERVING_ANTHROPIC_BETA_HEADERS_URL and _FILE). nil means os.LookupEnv.
	Env func(name string) (string, bool)
	// MaxEventBytes limits one provider SSE event.
	MaxEventBytes int
	// MaxJSONBytes limits a non-streaming provider body.
	MaxJSONBytes int
	// MaxErrorBytes limits a provider error body.
	MaxErrorBytes int
}

var _ adapter.Adapter = (*Adapter)(nil)

// CheckDeployment returns an error when this adapter cannot serve dep: a
// provider that is not Anthropic, a malformed connection parameter, or an
// azure_ai deployment without a base URL.
func CheckDeployment(dep *settings.Deployment) error {
	if dep == nil {
		return errors.New("no deployment")
	}
	if dep.Provider != providerName && dep.Provider != "azure_ai" {
		return fmt.Errorf("Chat Completions translation for provider %q is not implemented", dep.Provider)
	}
	t, err := openaicompat.ResolveTarget(dep)
	if err != nil {
		return err
	}
	if dep.Provider == "azure_ai" && t.BaseURL == "" {
		return errors.New("azure_ai needs a base_url")
	}
	return nil
}

// endpoint is the Messages URL of the deployment: the Azure AI endpoint for
// azure_ai, else the base URL (default https://api.anthropic.com) with
// /v1/messages appended unless it already ends in /messages, as a proxy
// path such as /v1/anthropic/messages does.
func endpoint(t openaicompat.Target) string {
	if t.Provider == "azure_ai" {
		return openaicompat.AzureMessagesEndpoint(t.BaseURL)
	}
	base := t.BaseURL
	if base == "" {
		base = defaultBaseURL
	}
	// A trailing slash would give //v1/messages, which proxies answer with a redirect.
	base = strings.TrimRight(base, "/")
	if !strings.HasSuffix(base, "/messages") {
		base += "/v1/messages"
	}
	return base
}

// headers builds the provider request headers: the deployment's
// extra_headers, the client's anthropic-version, authentication, and the
// anthropic-beta values (the client's and the body's, for anthropic filtered
// through the beta mapping).
func (a *Adapter) headers(t openaicompat.Target, client http.Header, bodyBetas []string) http.Header {
	h := make(http.Header)
	names := make([]string, 0, len(t.ExtraHeaders))
	for name := range t.ExtraHeaders {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		h.Set(name, t.ExtraHeaders[name])
	}
	if vs := client.Values("anthropic-version"); len(vs) > 0 {
		h.Set("anthropic-version", vs[len(vs)-1])
	}
	betas := map[string]bool{}
	if vs := client.Values("anthropic-beta"); len(vs) > 0 {
		for _, b := range strings.Split(vs[len(vs)-1], ",") {
			if b = strings.TrimSpace(b); b != "" {
				betas[b] = true
			}
		}
	}
	for _, b := range bodyBetas {
		betas[b] = true
	}

	if t.Provider == "azure_ai" {
		openaicompat.SetProviderAuth(h, t, true)
		if h.Get("anthropic-version") == "" {
			h.Set("anthropic-version", defaultAnthropicVersion)
		}
		h.Set("Content-Type", "application/json")
		if list := sortedKeys(betas); len(list) > 0 {
			h.Set("anthropic-beta", strings.Join(list, ","))
		}
		openaicompat.ForwardSessionHeaders(h, client)
		return h
	}

	if strings.HasPrefix(t.APIKey, oauthPrefix) {
		h.Del("X-Api-Key")
		h.Set("Authorization", "Bearer "+t.APIKey)
		h.Set("anthropic-dangerous-direct-browser-access", "true")
		betas[oauthBeta] = true
	} else if t.APIKey != "" && h.Get("Authorization") == "" && h.Get("X-Api-Key") == "" {
		h.Set("X-Api-Key", t.APIKey)
	}
	if h.Get("anthropic-version") == "" {
		h.Set("anthropic-version", defaultAnthropicVersion)
	}
	h.Set("Content-Type", "application/json")
	if list := native.FilterBetas(a.Env, betas); len(list) > 0 {
		h.Set("anthropic-beta", strings.Join(list, ","))
	} else {
		h.Del("anthropic-beta")
	}
	openaicompat.ForwardSessionHeaders(h, client)
	return h
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Start translates and sends the request. A failure before the provider
// accepted it is a *adapter.ProviderError.
func (a *Adapter) Start(ctx context.Context, client *http.Client, at *adapter.Attempt) (adapter.Response, error) {
	if at == nil || at.Request == nil {
		return nil, errors.New("attempt without request")
	}
	dep, req := at.Deployment, at.Request
	if err := CheckDeployment(dep); err != nil {
		return nil, err
	}
	target, err := openaicompat.ResolveTarget(dep)
	if err != nil {
		return nil, err
	}
	clientBody, err := openaicompat.ParseObject(req.Body)
	if err != nil {
		return nil, invalid("the request body is not a JSON object: %v", err)
	}
	kwargs, err := openaicompat.MergeDeployment(clientBody, dep.Params)
	if err != nil {
		return nil, err
	}
	kwargs = withoutConnectionParams(kwargs)
	built, err := BuildRequest(kwargs, Options{Model: target.Model, Stream: req.Stream,
		MaxOutputTokens: dep.Info.MaxOutputTokens, ExtraBody: target.ExtraBody, DropParams: target.DropParams})
	if err != nil {
		return nil, err
	}
	body := built.Body
	if target.Provider == "azure_ai" {
		body = openaicompat.StripAzureCacheScope(body)
	}
	header := a.headers(target, req.Header, built.Betas)
	openaicompat.ProjectSessionHeaders(header, adapter.APIMessages, req.SessionID)

	resp, err := openaicompat.Post(ctx, client, endpoint(target), header, body)
	if err != nil {
		var se *openaicompat.SendError
		maybeSent := false
		if errors.As(err, &se) {
			maybeSent = se.MaybeSent
			err = se.Err
		}
		return nil, openaicompat.TransportError(ctx, err, maybeSent, at.Timeout)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer resp.Body.Close()
		text, _, _ := openaicompat.ReadLimited(resp.Body, limit(a.MaxErrorBytes, DefaultMaxErrorBytes))
		return nil, openaicompat.StatusError(target.Provider, resp.StatusCode, text, resp.Header)
	}
	r := &response{header: resp.Header, body: resp.Body, id: "chatcmpl-" + newUUID(), created: time.Now().Unix()}
	if !req.Stream {
		defer resp.Body.Close()
		data, truncated, err := openaicompat.ReadLimited(resp.Body, limit(a.MaxJSONBytes, DefaultMaxJSONBytes))
		if err != nil {
			return nil, openaicompat.TransportError(ctx, err, true, at.Timeout)
		}
		if truncated {
			// The provider did the work: MaybeSent stops the retry.
			return nil, openaicompat.TransportError(ctx, errors.New("anthropic response exceeds the size limit"), true, at.Timeout)
		}
		tr, err := TranslateJSON(data, req.Model, r.id, r.created, built.JSONMode)
		if err != nil {
			if _, ok := adapter.AsProviderError(err); ok {
				return nil, err
			}
			return nil, openaicompat.TransportError(ctx, err, true, at.Timeout)
		}
		r.translated = tr
		return r, nil
	}
	r.st = NewStream(ctx, resp.Body, limit(a.MaxEventBytes, DefaultMaxEventBytes), r.id, r.created, req.Model, built.JSONMode, built.IncludeUsage)
	return r, nil
}

// withoutConnectionParams removes the deployment keys that configure the
// connection from the merged request kwargs.
func withoutConnectionParams(kwargs openaicompat.Object) openaicompat.Object {
	out := make(openaicompat.Object, 0, len(kwargs))
	for _, f := range kwargs {
		if !openaicompat.ConnectionParams[f.Key] {
			out = append(out, f)
		}
	}
	return out
}

func limit(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// newUUID returns a random version 4 UUID for the response id.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

type response struct {
	header     http.Header
	body       io.ReadCloser
	id         string
	created    int64
	translated *Translated
	st         *Stream
}

// Header returns the provider's response headers; the server echoes them as
// x-mg-upstream-* and sets the content type.
func (r *response) Header() http.Header { return r.header.Clone() }

func (r *response) Next() (stream.Event, error) {
	if r.st == nil {
		return stream.Event{}, errors.New("Next called on a non-streaming response")
	}
	return r.st.Next()
}

func (r *response) JSON() ([]byte, error) {
	if r.translated == nil {
		return nil, errors.New("JSON called on a streaming response")
	}
	return r.translated.Body, nil
}

func (r *response) Usage() stream.Usage {
	if r.translated != nil {
		return r.translated.Usage
	}
	if r.st != nil {
		return r.st.Usage()
	}
	return stream.Usage{}
}

// ProviderRequestID is Anthropic's request-id header.
func (r *response) ProviderRequestID() string { return r.header.Get("request-id") }

func (r *response) Close() error {
	if r.body != nil {
		return r.body.Close()
	}
	return nil
}
