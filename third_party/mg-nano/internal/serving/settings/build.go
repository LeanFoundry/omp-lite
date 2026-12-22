package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/shared/pricing"
	"github.com/LeanFoundry/mg-nano/internal/shared/settingsenv"
)

// Environment variables Build reads from the process environment.
const (
	envMasterKey      = "MODELGATEWAY_MASTER_KEY"
	defaultReqTimeout = 110 * time.Second
)

// defaultTrustedProxies is the built-in gateway.trusted_proxies: loopback, plus 172.16.0.0/12, Docker's default address
// pool and a common pod CIDR, so an edge on a split stack usually reaches serving (EDGE_SERVING_URL) from inside it. A
// network outside it (nerdctl/CNI, a 10.x pod CIDR) needs SERVING_TRUSTED_PROXIES or the console key. Trusting the peer
// is what lets its CF-Connecting-IP and X-Forwarded-For count as the client address. Anything that can send from inside
// the range can claim any client address, so keep serving's listener reachable only from the edge, or set the key to
// the edge's own address.
func defaultTrustedProxies() []string { return []string{"127.0.0.1", "::1", "172.16.0.0/12"} }

// Providers are the provider ids serving implements. A deployment with
// another provider is Invalid.
var Providers = []string{"anthropic", "openai", "custom_openai", "azure", "azure_ai", "deepseek", "hosted_vllm", "openrouter"}

// Snapshot is what a version is built from: the settings sections and the
// deployment rows.
type Snapshot struct {
	// Sections holds the router, gateway and environment sections,
	// each a JSON object. Other names are ignored.
	Sections    map[string][]byte
	Deployments []DeploymentRow
}

// DeploymentRow is one deployment of a snapshot.
type DeploymentRow struct {
	ID, Group string
	// ParamsJSON is the connection object, InfoJSON the optional info object
	// and PriceJSON the optional price document.
	ParamsJSON, InfoJSON, PriceJSON []byte
	PriceRef                        string
}

// Inputs are what Build turns into a version.
type Inputs struct {
	Snapshot *Snapshot
	// Env reads the process environment; nil means os.LookupEnv.
	Env func(name string) (string, bool)
	// Log receives the warnings of the build, once per version; nil means
	// slog.Default.
	Log *slog.Logger
}

// Build turns a snapshot into one version. Each setting comes from the
// store (the snapshot's rows and sections), else
// from the environment (shared/settingsenv), else from its built-in default.
//
// An error means the whole candidate is unusable and the previous version
// stays published: a malformed section, an invalid router,
// or gateway value. A problem confined to one
// deployment (an unknown provider, a
// bad price document) does not fail the build; it marks
// that deployment Invalid and requests routed to it fail.
//
// Generation and LoadedAt are left for the publisher.
func Build(in Inputs) (*Version, error) {
	snap := in.Snapshot
	if snap == nil {
		return nil, errors.New("settings: no snapshot")
	}
	env := in.Env
	if env == nil {
		env = os.LookupEnv
	}
	v := &Version{}
	v.MasterKey, _ = env(envMasterKey)
	warn := func(msg string) { v.Warnings = append(v.Warnings, msg) }

	store, err := storeSections(snap, warn)
	if err != nil {
		return nil, err
	}
	if v.environ, err = buildEnvironment(store["environment"]); err != nil {
		return nil, err
	}
	if v.Gateway, err = buildGateway(store["gateway"], env, warn); err != nil {
		return nil, err
	}
	if v.Router, err = buildRouter(store["router"], warn); err != nil {
		return nil, err
	}

	log := in.Log
	if log == nil {
		log = slog.Default()
	}
	b := &deploymentBuilder{warn: warn, log: log}
	v.Deployments = b.deployments(snap.Deployments)
	v.index()

	if len(v.Warnings) > 0 {
		for _, w := range v.Warnings {
			log.Warn("settings: " + w)
		}
	}
	return v, nil
}

// storeSections decodes the snapshot's sections: router, gateway and
// environment, each a JSON object. Other names are ignored.
func storeSections(snap *Snapshot, warn func(string)) (map[string]map[string]any, error) {
	out := map[string]map[string]any{}
	for name, value := range snap.Sections {
		switch name {
		case "router", "gateway", "environment":
		default:
			continue
		}
		raw := bytes.TrimSpace(value)
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("snapshot section %s is not a JSON object: %w", name, err)
		}
		out[name] = m
	}
	return out, nil
}

// buildEnvironment decodes the store's environment section.
func buildEnvironment(store map[string]any) (map[string]string, error) {
	return stringMap(store, "environment")
}

// buildGateway takes each top-level key of the gateway section from the
// store, else from the environment (settingsenv), else from the built-in
// default, and validates the result.
func buildGateway(store map[string]any, env func(string) (string, bool), warn func(string)) (GatewaySettings, error) {
	gw := GatewaySettings{
		RequestTimeout:        defaultReqTimeout,
		DropUnsupportedParams: true, TrustedProxies: defaultTrustedProxies(),
	}
	if err := decodeSection(&gw, mergeSections(settingsenv.Section("gateway", env), store), "gateway", warn); err != nil {
		return gw, err
	}
	switch {
	case gw.RequestTimeout <= 0:
		return gw, errors.New("gateway.request_timeout must be positive")
	}
	for _, p := range gw.TrustedProxies {
		if _, err := netip.ParsePrefix(p); err == nil {
			continue
		}
		if _, err := netip.ParseAddr(p); err != nil {
			return gw, fmt.Errorf("gateway.trusted_proxies: %q is not an address or CIDR range", p)
		}
	}
	return gw, nil
}

func buildRouter(store map[string]any, warn func(string)) (RouterSettings, error) {
	rs := DefaultRouterSettings()
	// router.health_checks belongs to config's health checker.
	delete(store, "health_checks")
	if err := decodeSection(&rs, store, "router", warn); err != nil {
		return rs, err
	}
	if rs.Strategy != "simple-shuffle" {
		return rs, fmt.Errorf("router.strategy %q is not supported; the only strategy is simple-shuffle", rs.Strategy)
	}
	switch {
	case rs.Retries < 0, rs.AllowedFails < 0, rs.MinimumRequests < 0, rs.SingleDeploymentTraffic < 0, rs.DefaultMaxParallel < 0:
		return rs, errors.New("router: retries, allowed_fails, minimum_requests, single_deployment_traffic and default_max_parallel must not be negative")
	case rs.Cooldown < 0, rs.Timeout < 0, rs.StreamTimeout < 0:
		return rs, errors.New("router: cooldown, timeout and stream_timeout must not be negative")
	case rs.FailureThreshold < 0 || rs.FailureThreshold > 1:
		return rs, errors.New("router.failure_threshold must be between 0 and 1")
	case rs.Retry.Initial <= 0 || rs.Retry.Max < rs.Retry.Initial:
		return rs, errors.New("router.retry: initial must be positive and max at least initial")
	case rs.Retry.Jitter < 0 || rs.Retry.Jitter > 1:
		return rs, errors.New("router.retry.jitter must be between 0 and 1")
	}
	for alias, group := range rs.Aliases {
		if alias == "" || group == "" {
			return rs, errors.New("router.aliases: alias and model group must not be empty")
		}
	}
	for group, list := range rs.Fallbacks {
		if group == "" || slices.Contains(list, "") {
			return rs, errors.New("router.fallbacks: model groups must not be empty")
		}
	}
	return rs, nil
}

// deploymentSpec is the connection object of a deployment, a row's
// params_json.
type deploymentSpec struct {
	Provider string         `json:"provider"`
	Model    string         `json:"model"`
	BaseURL  string         `json:"base_url"`
	APIKey   string         `json:"api_key"`
	Params   map[string]any `json:"params"`
	Limits   limitSpec      `json:"limits"`
}

type limitSpec struct {
	RPM *int64 `json:"rpm"`
	TPM *int64 `json:"tpm"`
}

type deploymentBuilder struct {
	warn func(string)
	log  *slog.Logger
}

// deployments builds the deployments of the snapshot's rows, in their order.
func (b *deploymentBuilder) deployments(rows []DeploymentRow) []*Deployment {
	out := make([]*Deployment, 0, len(rows))
	for _, row := range rows {
		out = append(out, b.fromRow(row))
	}
	out = dedupe(out)
	return out
}

// dedupe keeps the first deployment of each id and marks it Invalid when the
// id appeared again: which of them was meant is not for serving to guess.
func dedupe(list []*Deployment) []*Deployment {
	seen := map[string]*Deployment{}
	out := list[:0]
	for _, d := range list {
		if first, dup := seen[d.ID]; dup {
			first.Invalid = "deployment id appears more than once"
			continue
		}
		seen[d.ID] = d
		out = append(out, d)
	}
	return out
}

// fromRow builds the deployment of one snapshot row.
func (b *deploymentBuilder) fromRow(row DeploymentRow) *Deployment {
	d := &Deployment{ID: row.ID, Group: row.Group, Params: map[string]any{}}
	var obj map[string]any
	if err := json.Unmarshal(row.ParamsJSON, &obj); err != nil || obj == nil {
		d.Invalid = "params_json is not a JSON object"
		return d
	}
	for _, k := range []string{"id", "group", "info", "pricing"} {
		if _, ok := obj[k]; ok {
			b.warn(fmt.Sprintf("deployments[%s].%s is not a known key of params_json; ignored", d.ID, k))
			delete(obj, k)
		}
	}
	var info map[string]any
	if raw := bytes.TrimSpace(row.InfoJSON); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		if err := json.Unmarshal(raw, &info); err != nil || info == nil {
			d.Invalid = "info_json is not a JSON object"
			return d
		}
	}
	b.fill(d, obj, info)
	d.PriceRef = row.PriceRef
	if raw := bytes.TrimSpace(row.PriceJSON); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) && d.Invalid == "" {
		doc, err := pricing.Parse(raw)
		if err != nil {
			d.setInvalid(err.Error())
		} else {
			d.Price = doc
		}
	}
	return d
}

func (d *Deployment) setInvalid(reason string) {
	if d.Invalid == "" {
		d.Invalid = reason
	}
}

// fill decodes the connection object and the info object into d and checks
// them.
func (b *deploymentBuilder) fill(d *Deployment, obj, info map[string]any) {
	var spec deploymentSpec
	name := "deployments[" + d.ID + "]"
	if err := decodeSection(&spec, obj, name, b.warn); err != nil {
		d.setInvalid(err.Error())
		return
	}
	d.Provider, d.Model, d.BaseURL, d.APIKey = spec.Provider, spec.Model, spec.BaseURL, spec.APIKey
	if spec.Params != nil {
		d.Params = spec.Params
	}
	d.Limits = Limits{RPM: spec.Limits.RPM, TPM: spec.Limits.TPM}
	if info != nil {
		// info.health_check belongs to config's health checker; the retired capability keys are no longer read.
		delete(info, "health_check")
		for _, k := range RetiredInfoKeys {
			delete(info, k)
		}
		if err := decodeSection(&d.Info, info, name+".info", b.warn); err != nil {
			d.setInvalid(err.Error())
		}
	}

	switch {
	case d.Group == "":
		d.setInvalid("group is not set")
	case !slices.Contains(Providers, d.Provider):
		d.setInvalid(fmt.Sprintf("provider %q is not one of %s", d.Provider, strings.Join(Providers, ", ")))
	case d.Model == "":
		d.setInvalid("model is not set")
	case d.Limits.RPM != nil && *d.Limits.RPM <= 0, d.Limits.TPM != nil && *d.Limits.TPM <= 0:
		d.setInvalid("limits.rpm and limits.tpm must be positive")
	}
}
