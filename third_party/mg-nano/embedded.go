// Package mgnano runs modelgateway's serving gateway inside a process: it
// takes OpenAI Chat Completions requests and calls the configured providers in
// their own API (Chat Completions, OpenAI Responses or Anthropic Messages).
// Use Transport from Go, or serve Handler (cmd/mg-nano).
package mgnano

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/app"
	"github.com/LeanFoundry/mg-nano/internal/serving/server"
	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

//go:embed UPSTREAM
var upstream string

// version is "embedded-" and the short serving commit of the copy.
func version() string {
	for _, line := range strings.Split(upstream, "\n") {
		if sha, ok := strings.CutPrefix(line, "serving "); ok && len(sha) >= 7 {
			return "embedded-" + sha[:7]
		}
	}
	return "embedded"
}

// settingsMaxAge keeps a version admitting forever: nothing re-confirms it.
const settingsMaxAge = 100 * 365 * 24 * time.Hour

// Gateway is a running gateway. Close it to flush the call logs.
type Gateway struct {
	cfg     Config
	master  string
	env     map[string]string
	log     *slog.Logger
	logFile *os.File
	store   *settings.Store
	app     *app.App
	mux     http.Handler // built by the first Handler call
	muxOnce sync.Once

	mu         sync.Mutex // serializes SetModels
	generation uint64

	transport *keyTransport

	stopRun context.CancelFunc
	runDone chan struct{}
	closed  sync.Once
}

// New builds and starts a gateway.
func New(cfg Config) (*Gateway, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	g := &Gateway{cfg: cfg, store: settings.NewStore(settingsMaxAge)}
	lw, logger, f, err := openLog(cfg.Log)
	if err != nil {
		return nil, fmt.Errorf("log: %w", err)
	}
	g.log, g.logFile = logger, f
	g.master, g.env = randomHex(), map[string]string{}
	for k, v := range cfg.Env {
		g.env[k] = v
	}
	g.env["MODELGATEWAY_MASTER_KEY"] = g.master

	if err := g.publish(cfg.Models); err != nil {
		g.cleanup()
		return nil, err
	}
	calls := cfg.Log.Calls == nil || *cfg.Log.Calls
	g.app, err = app.New(app.Options{
		Store: g.store, Sink: callSink{w: lw, log: logger, on: calls},
		Env: g.lookup, Environ: os.Environ, Version: version(), Log: logger,
	})
	if err != nil {
		g.cleanup()
		return nil, err
	}
	var ctx context.Context
	ctx, g.stopRun = context.WithCancel(context.Background())
	g.runDone = make(chan struct{})
	go func() { defer close(g.runDone); g.app.Writer.Run(ctx) }()

	g.transport = &keyTransport{handler: server.NewAPIHandler(g.app.Server), master: g.master, log: logger}
	return g, nil
}

func (g *Gateway) lookup(name string) (string, bool) {
	v, ok := g.env[name]
	return v, ok
}

// publish builds a settings version of models and makes it current.
func (g *Gateway) publish(models []Model) error {
	if err := validateModels(models); err != nil {
		return err
	}
	snap, err := snapshot(models, g.cfg.Router)
	if err != nil {
		return err
	}
	v, err := settings.Build(settings.Inputs{Snapshot: snap, Env: g.lookup, Log: g.log})
	if err != nil {
		return err
	}
	for _, d := range v.Deployments {
		if d.Invalid != "" {
			return fmt.Errorf("model %s (deployment %s): %s", d.Group, d.ID, d.Invalid)
		}
	}
	g.generation++
	v.Generation, v.LoadedAt = g.generation, time.Now()
	g.store.Publish(v, v.LoadedAt)
	return nil
}

// snapshot turns models and the router section into a settings snapshot.
func snapshot(models []Model, router map[string]any) (*settings.Snapshot, error) {
	snap := &settings.Snapshot{}
	if router != nil {
		raw, err := json.Marshal(router)
		if err != nil {
			return nil, fmt.Errorf("router: %w", err)
		}
		snap.Sections = map[string][]byte{"router": raw}
	}
	seen := map[string]int{}
	for _, m := range models {
		seen[m.Name]++
		id := m.Name
		if n := seen[m.Name]; n > 1 {
			id = fmt.Sprintf("%s#%d", m.Name, n)
		}
		params, err := json.Marshal(map[string]any{
			"provider": m.Provider, "model": m.Model, "base_url": m.BaseURL, "api_key": m.APIKey, "params": m.Params,
		})
		if err != nil {
			return nil, fmt.Errorf("model %s: params: %w", m.Name, err)
		}
		row := settings.DeploymentRow{ID: id, Group: m.Name, ParamsJSON: params}
		info := map[string]any{}
		for k, v := range m.Info {
			info[k] = v
		}
		if m.Mode != "" {
			info["mode"] = m.Mode
		}
		if len(info) > 0 {
			if row.InfoJSON, err = json.Marshal(info); err != nil {
				return nil, fmt.Errorf("model %s: info: %w", m.Name, err)
			}
		}
		if m.Price != nil {
			if row.PriceJSON, err = json.Marshal(m.Price); err != nil {
				return nil, fmt.Errorf("model %s: price: %w", m.Name, err)
			}
			row.PriceRef = "embedded/" + id
		}
		snap.Deployments = append(snap.Deployments, row)
	}
	return snap, nil
}

// SetModels replaces the model list; requests admitted afterwards use it.
// On error the previous list stays.
func (g *Gateway) SetModels(models []Model) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.publish(models)
}

// Transport serves requests in process, without a socket: any URL host
// reaches the gateway, and the caller's credentials are replaced by the
// gateway's own key.
func (g *Gateway) Transport() http.RoundTripper { return g.transport }

// Logger writes to the configured process log.
func (g *Gateway) Logger() *slog.Logger { return g.log }

// Handler serves the gateway's routes. A request authenticates with one of
// Auth.Keys (Authorization Bearer, x-api-key or api-key); without keys every
// request is accepted. Other keys get the gateway's 401 answer.
func (g *Gateway) Handler() http.Handler {
	g.muxOnce.Do(func() { g.mux = g.app.Mux() })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(g.cfg.Auth.Keys) == 0 || g.knownKey(clientKey(r.Header)) {
			r = r.Clone(r.Context())
			setMaster(r.Header, g.master)
		}
		g.mux.ServeHTTP(w, r)
	})
}

func (g *Gateway) knownKey(key string) bool {
	ok := false
	for _, k := range g.cfg.Auth.Keys {
		if k != "" && subtle.ConstantTimeCompare([]byte(k), []byte(key)) == 1 {
			ok = true
		}
	}
	return ok
}

func clientKey(h http.Header) string {
	if k, ok := strings.CutPrefix(h.Get("Authorization"), "Bearer "); ok {
		return strings.TrimSpace(k)
	}
	if k := h.Get("x-api-key"); k != "" {
		return k
	}
	return h.Get("api-key")
}

// Close waits for the running requests and writes the pending call logs.
func (g *Gateway) Close(ctx context.Context) error {
	var err error
	g.closed.Do(func() {
		err = errors.Join(g.transport.close(ctx), g.app.Writer.Drain(ctx))
		g.stopRun()
		<-g.runDone
		g.cleanup()
	})
	return err
}

func (g *Gateway) cleanup() {
	g.closeLog()
}

func (g *Gateway) closeLog() {
	if g.logFile != nil {
		_ = g.logFile.Close()
	}
}

func randomHex() string {
	b := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
