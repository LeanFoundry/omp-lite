//go:build !nogateway

package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"

	mgnano "github.com/LeanFoundry/mg-nano"

	"omp-lite/internal/config"
)

// gatewayBase is the Chat Completions base every model request is sent to;
// the gateway's in-process transport answers any host.
const gatewayBase = "http://embedded/v1"

// gw is the process's embedded model gateway, created on first use. models
// holds the deployments it serves, by gateway model name.
var gw struct {
	once   sync.Once
	g      *mgnano.Gateway
	err    error
	mu     sync.Mutex
	models map[string]mgnano.Model
}

func gateway() (*mgnano.Gateway, error) {
	gw.once.Do(func() {
		home, err := os.UserHomeDir()
		if err != nil {
			gw.err = err
			return
		}
		gw.g, gw.err = mgnano.New(mgnano.Config{
			Log: mgnano.Log{Output: "file", File: filepath.Join(home, ".omp", "logs", "gateway.log")},
			// omp-lite retries and falls back itself; the gateway must not
			// retry again or park a failing model. Reasoning models and
			// long prefills can stay silent for minutes, so the per-phase
			// timeouts are a day (the gateway default is 110 s); the turn
			// context still cancels a request.
			Router: map[string]any{"retries": 0, "disable_cooldowns": true, "timeout": "24h", "stream_timeout": "24h"},
			// Responses providers send reasoning text only when asked for a
			// summary; without it a Responses model shows no thinking.
			Env: map[string]string{"SERVING_REASONING_AUTO_SUMMARY": "true"},
		})
	})
	return gw.g, gw.err
}

// route sends Chat Completions through the in-process gateway, which holds
// the model's key and base URL.
func route(m config.ResolvedModel, apiKey string) (chatRoute, error) {
	g, err := gateway()
	if err != nil {
		return chatRoute{}, &Error{Kind: "validation", Message: "model gateway: " + err.Error()}
	}
	name, err := register(g, m, apiKey)
	if err != nil {
		return chatRoute{}, err
	}
	return chatRoute{url: gatewayBase + "/chat/completions", model: name, client: &http.Client{Transport: g.Transport()}}, nil
}

// CloseGateway writes the gateway's pending call logs; call it at process
// exit. A later request fails.
func CloseGateway(ctx context.Context) error {
	gw.once.Do(func() { gw.err = os.ErrClosed })
	if gw.g == nil {
		return nil
	}
	return gw.g.Close(ctx)
}

// register makes the gateway serve m with apiKey and returns the model name
// to request. The model list is republished only when the deployment changed.
func register(g *mgnano.Gateway, m config.ResolvedModel, apiKey string) (string, error) {
	if strings.TrimSpace(m.BaseURL) == "" && !vendorDefault[m.API+" "+m.Provider] {
		// The gateway would fall back to a vendor host and send this
		// provider's key there.
		return "", &Error{Kind: "validation", Message: "provider " + m.Provider + " has no baseUrl"}
	}
	want := gatewayModel(m, apiKey)
	// A deployment never changes once requested: a rotated key or another
	// base is a new name, so a request admitted later cannot pick up a key
	// that another request replaced.
	sum := sha256.Sum256([]byte(want.APIKey + "\x00" + want.BaseURL))
	want.Name += "#" + hex.EncodeToString(sum[:6])
	gw.mu.Lock()
	defer gw.mu.Unlock()
	if cur, ok := gw.models[want.Name]; ok && reflect.DeepEqual(cur, want) {
		return want.Name, nil
	}
	next := make(map[string]mgnano.Model, len(gw.models)+1)
	for name, model := range gw.models {
		next[name] = model
	}
	next[want.Name] = want
	list := make([]mgnano.Model, 0, len(next))
	for _, model := range next {
		list = append(list, model)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	if err := g.SetModels(list); err != nil {
		return "", &Error{Kind: "validation", Message: redactSecrets("gateway model "+want.Name+": "+err.Error(), apiKey)}
	}
	gw.models = next
	return want.Name, nil
}

// vendorDefault lists the API and provider pairs whose empty baseUrl means
// the vendor's own host, which the gateway fills in.
var vendorDefault = map[string]bool{
	"anthropic-messages anthropic":  true,
	"openai-completions openai":     true,
	"openai-responses openai":       true,
	"openai-completions openrouter": true,
}

// gatewayModel maps a resolved model to its gateway deployment.
func gatewayModel(m config.ResolvedModel, apiKey string) mgnano.Model {
	out := mgnano.Model{Name: m.Provider + "/" + m.Model, Model: m.Model, APIKey: strings.TrimSpace(apiKey), BaseURL: m.BaseURL}
	switch m.API {
	case "anthropic-messages":
		out.Provider = "anthropic"
		// The gateway appends /v1/messages unless the base ends with it.
		if out.BaseURL != "" {
			out.BaseURL = apiEndpoint(out.BaseURL, "/messages")
		}
	case "openai-responses":
		out.Provider, out.Mode = "openai", "responses"
		out.BaseURL = openAIBase(out.BaseURL)
	case "azure-openai-responses":
		out.Provider, out.Mode = "azure", "responses"
	default: // openai-completions
		switch m.Provider {
		case "openai", "deepseek", "openrouter":
			out.Provider = m.Provider
		default:
			out.Provider = "custom_openai"
		}
		out.BaseURL = openAIBase(out.BaseURL)
	}
	return out
}

// openAIBase adds /v1 to a base without a version segment, as omp-lite's
// own endpoint joining did; the gateway appends the route verbatim.
func openAIBase(base string) string {
	if strings.TrimSpace(base) == "" {
		return ""
	}
	return apiEndpoint(base, "")
}
