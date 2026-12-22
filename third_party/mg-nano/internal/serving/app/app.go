// Package app builds the serving components from their dependencies. The
// command and the end-to-end tests share it, so tests run the same wiring
// the container runs.
package app

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/accounting"
	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/authz"
	"github.com/LeanFoundry/mg-nano/internal/serving/inference/chat"
	chatnative "github.com/LeanFoundry/mg-nano/internal/serving/inference/chat/native"
	"github.com/LeanFoundry/mg-nano/internal/serving/inference/chat/viamessages"
	chatviaresponses "github.com/LeanFoundry/mg-nano/internal/serving/inference/chat/viaresponses"
	responsesnative "github.com/LeanFoundry/mg-nano/internal/serving/inference/responses/native"
	"github.com/LeanFoundry/mg-nano/internal/serving/limits"
	"github.com/LeanFoundry/mg-nano/internal/serving/router"
	"github.com/LeanFoundry/mg-nano/internal/serving/server"
	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
	"github.com/LeanFoundry/mg-nano/internal/serving/transport"
)

// Options are the shared dependencies.
type Options struct {
	// Store publishes the settings versions the gateway serves.
	Store *settings.Store
	// Sink receives the call logs (reporting's LogService).
	Sink accounting.Sink
	// Env reads the process environment (os.LookupEnv in production).
	Env func(string) (string, bool)
	// Environ lists the environment for the HTTP transport's proxy and TLS
	// variables. Nil means os.Environ.
	Environ func() []string
	// Version is the build version: x-mg-version and the default upstream
	// User-Agent.
	Version string
	Log     *slog.Logger
}

// App is the built gateway. The caller runs Writer (Run, then Drain after
// the HTTP server stopped), and serves Mux.
type App struct {
	Writer *accounting.Writer
	// Server holds the inbound APIs behind Mux and server.NewAPIHandler.
	Server *server.Handler
	// Authz is the admission checker.
	Authz *authz.Checker
	store *settings.Store
}

// Mux returns the gateway's HTTP routes (server.NewMux). It is built on
// call, so a program that serves only server.NewAPIHandler does not link the
// health, metrics and debug routes.
func (a *App) Mux() http.Handler { return server.NewMux(a.store, a.Server) }

// New builds the gateway. Environment variables read here:
//
//   - SERVING_WRITE_TIMEOUT: per-write client deadline (default 30s).
//   - SERVING_MAX_STREAMS, SERVING_BYTE_BUDGET, SERVING_MAX_BODY_BYTES,
//     SERVING_MAX_DECODED_BODY_BYTES, SERVING_REQUEST_DECODE: entry limits
//     (package limits).
//   - SERVING_ACCOUNTING_*, SERVING_LOG_*: call-log delivery (package
//     accounting).
//
// Each package documents the rest of its variables.
func New(o Options) (*App, error) {
	if o.Store == nil || o.Sink == nil {
		return nil, errors.New("app: Store and Sink are required")
	}
	// A variable that the current settings version sets in its environment
	// section wins over the process environment. Consumers that read the
	// environment per request follow version changes; the rest read it once
	// here.
	env := func(name string) (string, bool) {
		if v := o.Store.Current(); v != nil {
			if s, ok := v.Environment(name); ok {
				return s, true
			}
		}
		return o.Env(name)
	}
	getenv := func(name string) string { s, _ := env(name); return s }

	client, _, err := transport.New(transport.Config{Environ: o.Environ, Version: o.Version})
	if err != nil {
		return nil, fmt.Errorf("transport: %w", err)
	}
	rt, err := router.New(router.Options{})
	if err != nil {
		return nil, fmt.Errorf("router: %w", err)
	}

	checker := authz.NewChecker()

	acfg := accounting.NewConfig(getenv)
	acfg.Sink, acfg.Logger = o.Sink, o.Log
	writer, err := accounting.New(acfg)
	if err != nil {
		return nil, fmt.Errorf("accounting: %w", err)
	}

	lim, err := limits.ConfigFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	writeTimeout := 30 * time.Second
	if s := getenv("SERVING_WRITE_TIMEOUT"); s != "" {
		writeTimeout, err = time.ParseDuration(s)
		if err != nil || writeTimeout <= 0 {
			return nil, fmt.Errorf("SERVING_WRITE_TIMEOUT must be a positive duration, got %q", s)
		}
	}

	apis := []server.API{chat.ChatCompletionsAPI{}}
	families := map[server.FamilyKey]server.Family{
		{API: adapter.APIChatCompletions, Family: chat.FamilyAnthropic}: {Adapter: &viamessages.Adapter{Env: env}, Check: viamessages.CheckDeployment},
		{API: adapter.APIChatCompletions, Family: chat.FamilyOpenAI}:    {Adapter: &chatnative.Adapter{}, Check: chatnative.CheckDeployment},
		{API: adapter.APIChatCompletions, Family: chat.FamilyResponses}: {
			Adapter: &chatviaresponses.Adapter{Responses: &responsesnative.Adapter{}, Env: env},
			Check:   chatviaresponses.CheckDeployment,
		},
	}
	srv := &server.Handler{
		Store: o.Store, Authz: checker, Router: rt,
		Client: client, Writer: writer, Limits: lim,
		Permits: limits.NewPermits(lim.MaxStreams), Budget: limits.NewBudget(lim.ByteBudget),
		APIs: apis, Families: families,
		Env: env, Log: o.Log, WriteTimeout: writeTimeout, Version: o.Version,
	}
	// Install the metrics catalog of a version published before the gateway
	// was built; later versions install on first use.
	srv.Observe(o.Store.Current())

	return &App{
		Writer: writer,
		Server: srv,
		Authz:  checker,
		store:  o.Store,
	}, nil
}
