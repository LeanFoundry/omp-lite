package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"omp-lite/internal/config"
	"omp-lite/internal/modeldiscovery"
)

// discoveryWait is how long a blocking provider refresh may hold startup
// when the requested model is not yet known.
const discoveryWait = 15 * time.Second

// startDiscovery applies live model discovery for the providers that have a
// credential. Cached rosters apply at once. If the requested model (the
// --model value, else the default role's first entry) does not resolve and
// names a discovery provider, that provider is fetched before startup
// continues, for up to discoveryWait. Otherwise one background fetch only
// refreshes the cache for the next run. A key command runs only for the
// blocking fetch. The caches live under the HOME-based agent dir, like the
// catalog and agent.db: OMP_AGENT_DIR does not move them. It returns a func
// that stops the background fetch.
func (a *app) startDiscovery(ctx context.Context) (stop func()) {
	env := envMap()
	var stored map[string]bool
	if a.store != nil {
		var err error
		if stored, err = a.store.AvailableProviders(ctx); err != nil {
			fmt.Fprintf(a.err, "omp-lite: model discovery: stored credentials unavailable: %v\n", err)
		}
	}
	var keyed []string
	for _, p := range modeldiscovery.Providers {
		if a.cfg.KeyAvailable(p.ID, env, stored) {
			keyed = append(keyed, p.ID)
		}
	}
	if len(keyed) == 0 {
		return func() {}
	}
	opts := modeldiscovery.Options{Providers: keyed, AgentDir: config.AgentDir(a.home)}
	opts.Strategy = modeldiscovery.Offline
	modeldiscovery.Refresh(ctx, a.cfg, opts)

	key := func(allowCommand bool) func(context.Context, string) (string, bool) {
		return func(ctx context.Context, provider string) (string, bool) {
			if !allowCommand && a.cfg.CredentialAvailability(provider, env).Source == "command" {
				return "", false
			}
			key, err := a.keyFor(ctx, provider)
			return key, err == nil && key != ""
		}
	}
	opts.Strategy = modeldiscovery.OnlineIfUncached
	if provider := a.requestedProvider(); provider != "" {
		if _, err := a.cfg.Resolve(a.requestedModel()); err != nil && containsString(keyed, provider) {
			wctx, cancel := context.WithTimeout(ctx, discoveryWait)
			defer cancel()
			opts.Providers, opts.Key = []string{provider}, key(true)
			modeldiscovery.Refresh(wctx, a.cfg, opts)
			return func() {}
		}
	}
	bctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	opts.Key, opts.NoApply = key(false), true
	go func() {
		defer close(done)
		modeldiscovery.Refresh(bctx, a.cfg, opts)
	}()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
		}
	}
}

// requestedModel is the model startup will resolve: the --model value, else
// the default role's first entry when that is a provider/model selector.
func (a *app) requestedModel() string {
	if a.override != "" {
		return a.override
	}
	first, _, _ := strings.Cut(a.cfg.ModelRoles["default"], ",")
	first = strings.TrimSpace(first)
	if strings.HasPrefix(first, "@") || !strings.Contains(first, "/") {
		return ""
	}
	return first
}

func (a *app) requestedProvider() string {
	provider, _, _ := strings.Cut(a.requestedModel(), "/")
	return provider
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
