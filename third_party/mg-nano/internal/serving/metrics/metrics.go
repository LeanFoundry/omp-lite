// Package metrics holds the request-level Prometheus families of serving
// (all named modelgateway_serving_*) and the typed recorders callers use.
// Every label is bounded: model groups and deployments are
// limited to the names of the published settings version (SetCatalog), and
// the closed label sets (route, status class, error code, provider, outcome,
// token class, cooldown reason) fold unknown values into a fixed
// bucket, so a client cannot create series.
package metrics

import (
	"io"
	"math"
	"net/http"
	"time"
)

// unknownLabel is the label value of a name that is not in the catalog.
const unknownLabel = "unknown"

// noneLabel is the label value of an empty optional label (no error, no team).
const noneLabel = "none"

// otherLabel is the label value of a closed set's catch-all.
const otherLabel = "other"

// teamMaxLen is the longest team id kept as a label value.
const teamMaxLen = 64

var (
	durationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, inf}
	overheadBuckets = []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, inf}
	ttfbBuckets     = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, inf}
)

var inf = math.Inf(1)

var (
	// routes are the accounting call types plus "models".
	routes = set(
		"chat", "responses", "messages", "embeddings", "image_generation", "image_edit",
		"rerank", "audio_speech", "audio_transcription", "search", "models",
	)

	statusClasses = set("2xx", "3xx", "4xx", "5xx")

	// errorCodes are the machine codes of the external contract.
	errorCodes = set(
		"invalid_api_key", "key_blocked", "key_expired", "ip_not_allowed",
		"route_not_allowed", "model_not_allowed", "model_not_found",
		"budget_exceeded", "rate_limit_exceeded", "max_parallel_exceeded",
		"guardrail_blocked", "invalid_request", "unsupported_parameter",
		"unsupported_content", "no_healthy_deployment", "upstream_error",
		"upstream_timeout", "upstream_connection", "previous_response_not_found",
		"invalid_file", "unsupported_media_type", "service_unavailable", "internal_error",
	)

	providers = set("anthropic", "openai", "custom_openai", "azure", "azure_ai", "deepseek", "hosted_vllm", "openrouter",
		"perplexity", "parallel", "tavily", "exa", "brave", "serper", "searxng")
)

func set(v ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(v))
	for _, s := range v {
		m[s] = struct{}{}
	}
	return m
}

// UpstreamOutcome is the result of one upstream attempt.
type UpstreamOutcome string

// Upstream outcomes.
const (
	UpstreamSuccess     UpstreamOutcome = "success"
	UpstreamError       UpstreamOutcome = "error"
	UpstreamTimeout     UpstreamOutcome = "timeout"
	UpstreamRateLimited UpstreamOutcome = "rate_limited"
)

// CooldownReason says why a deployment was cooled down.
type CooldownReason string

// Cooldown reasons; any other value is exposed as "other".
const (
	CooldownRateLimited   CooldownReason = "rate_limited"
	CooldownTimeout       CooldownReason = "timeout"
	CooldownUpstreamError CooldownReason = "upstream_error"
	CooldownAuth          CooldownReason = "auth_error"
	CooldownNotFound      CooldownReason = "not_found"
	CooldownConnection    CooldownReason = "connection"
)

var cooldownReasons = set(
	string(CooldownRateLimited), string(CooldownTimeout), string(CooldownUpstreamError),
	string(CooldownAuth), string(CooldownNotFound), string(CooldownConnection),
)

// Catalog lists the names that may appear as label values. It comes from the
// published settings version.
type Catalog struct {
	Groups      []string
	Deployments []string
}

// TokenCounts are the disjoint token classes of one call.
type TokenCounts struct {
	Input, Output, Reasoning, CacheRead, CacheWrite5m, CacheWrite1h int64
}

// New creates a registry with the serving families. Names are all
// "unknown" until SetCatalog is called.
func New() *Registry {
	r := &Registry{maxSeries: defaultMaxSeries}
	r.init()
	return r
}

func (r *Registry) init() {
	const p = "modelgateway_serving_"
	r.requests = r.register(p+"requests_total", "Requests answered, by route, model group, status class and error code.", counterKind, []string{"route", "model_group", "status_class", "error_code"}, nil)
	r.requestDuration = r.register(p+"request_duration_seconds", "Time from request arrival to the end of the response.", histogramKind, []string{"route", "model_group"}, durationBuckets)
	r.overhead = r.register(p+"overhead_seconds", "Gateway time per request excluding upstream time.", histogramKind, []string{"route"}, overheadBuckets)
	r.upstreamRequests = r.register(p+"upstream_requests_total", "Upstream attempts, by deployment, provider and outcome.", counterKind, []string{"deployment", "provider", "outcome"}, nil)
	r.upstreamDuration = r.register(p+"upstream_duration_seconds", "Duration of one upstream attempt.", histogramKind, []string{"deployment", "provider"}, durationBuckets)
	r.timeToFirstToken = r.register(p+"time_to_first_token_seconds", "Time from the upstream call to its first streamed token.", histogramKind, []string{"deployment"}, ttfbBuckets)
	r.tokens = r.register(p+"tokens_total", "Tokens by model group and class.", counterKind, []string{"model_group", "class"}, nil)
	r.cost = r.register(p+"cost_total", "Cost in USD by model group and team.", counterKind, []string{"model_group", "team"}, nil)
	r.upstreamCost = r.register(p+"upstream_cost_total", "Provider cost in USD, including the provider fee (cost_total without the margin) by model group and team.", counterKind, []string{"model_group", "team"}, nil)
	r.inFlight = r.register(p+"in_flight_requests", "HTTP requests currently being served.", gaugeKind, nil, nil)
	r.deploymentState = r.register(p+"deployment_state", "Deployment state: 0 healthy, 1 cooling down.", gaugeKind, []string{"deployment"}, nil)
	r.cooldowns = r.register(p+"cooldowns_total", "Cooldown events by deployment and reason.", counterKind, []string{"deployment", "reason"}, nil)

	r.set(r.inFlight, nil, 0)
}

// Default is the process registry behind the package-level recorders.
var Default = New()

// pick returns v when it is in the closed set, otherwise fallback.
func pick(m map[string]struct{}, v, fallback string) string {
	if _, ok := m[v]; ok {
		return v
	}
	return fallback
}

// known returns name when it is in the catalog set, otherwise "unknown".
func known(m map[string]struct{}, name string) string {
	if _, ok := m[name]; ok {
		return name
	}
	return unknownLabel
}

// SetCatalog replaces the names allowed as label values. Deployments new to
// the catalog start at state 0; the state series of removed deployments is
// dropped.
func (r *Registry) SetCatalog(c Catalog) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.groups = set(c.Groups...)
	r.deployments = set(c.Deployments...)
	for _, ch := range append([]*child(nil), r.deploymentState.order...) {
		if _, ok := r.deployments[ch.key]; !ok {
			r.remove(r.deploymentState, []string{ch.key})
		}
	}
	for _, id := range c.Deployments {
		if _, ok := r.deploymentState.children[id]; !ok {
			r.set(r.deploymentState, []string{id}, 0)
		}
	}
}

// StatusClass returns the status class label of an HTTP status.
func StatusClass(status int) string {
	switch {
	case status >= 200 && status < 300:
		return "2xx"
	case status >= 300 && status < 400:
		return "3xx"
	case status >= 400 && status < 500:
		return "4xx"
	case status >= 500 && status < 600:
		return "5xx"
	}
	return otherLabel
}

// Request records one answered request. route is chat, responses, messages
// or models; errorCode is the machine code, empty for a success.
func (r *Registry) Request(route, group, statusClass, errorCode string, d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	route = pick(routes, route, otherLabel)
	group = known(r.groups, group)
	code := noneLabel
	if errorCode != "" {
		code = pick(errorCodes, errorCode, otherLabel)
	}
	r.inc(r.requests, []string{route, group, pick(statusClasses, statusClass, otherLabel), code}, 1)
	r.observe(r.requestDuration, []string{route, group}, d.Seconds())
}

// Overhead records the gateway time of one request, excluding upstream time.
func (r *Registry) Overhead(route string, d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.observe(r.overhead, []string{pick(routes, route, otherLabel)}, d.Seconds())
}

// Upstream records one upstream attempt.
func (r *Registry) Upstream(deployment, provider string, outcome UpstreamOutcome, d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	dep := known(r.deployments, deployment)
	prov := pick(providers, provider, unknownLabel)
	oc := pick(upstreamOutcomes, string(outcome), string(UpstreamError))
	r.inc(r.upstreamRequests, []string{dep, prov, oc}, 1)
	r.observe(r.upstreamDuration, []string{dep, prov}, d.Seconds())
}

var upstreamOutcomes = set(string(UpstreamSuccess), string(UpstreamError), string(UpstreamTimeout), string(UpstreamRateLimited))

// TTFB records the time to the first streamed token of an upstream call.
func (r *Registry) TTFB(deployment string, d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.observe(r.timeToFirstToken, []string{known(r.deployments, deployment)}, d.Seconds())
}

// Tokens records the token classes of one call; classes that are zero or
// negative are skipped.
func (r *Registry) Tokens(group string, t TokenCounts) {
	r.mu.Lock()
	defer r.mu.Unlock()
	g := known(r.groups, group)
	for _, c := range [...]struct {
		class string
		n     int64
	}{
		{"input", t.Input}, {"output", t.Output}, {"reasoning", t.Reasoning},
		{"cache_read", t.CacheRead}, {"cache_write_5m", t.CacheWrite5m}, {"cache_write_1h", t.CacheWrite1h},
	} {
		if c.n > 0 {
			r.inc(r.tokens, []string{g, c.class}, float64(c.n))
		}
	}
}

// Cost records the cost in USD of one call; an empty team is "none".
func (r *Registry) Cost(group, team string, usd float64) {
	if usd <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if team == "" {
		team = noneLabel
	}
	r.inc(r.cost, []string{known(r.groups, group), clipLabel(team, teamMaxLen)}, usd)
}

// UpstreamCost records the provider cost in USD of one call, the cost
// without the margin; an empty team is "none".
func (r *Registry) UpstreamCost(group, team string, usd float64) {
	if usd <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if team == "" {
		team = noneLabel
	}
	r.inc(r.upstreamCost, []string{known(r.groups, group), clipLabel(team, teamMaxLen)}, usd)
}

// InFlight changes the in-flight request gauge by delta.
func (r *Registry) InFlight(delta int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.addGauge(r.inFlight, nil, float64(delta))
}

// DeploymentState sets the state of a catalog deployment: 0 healthy, 1
// cooling down. Deployments outside the catalog are ignored.
func (r *Registry) DeploymentState(deployment string, coolingDown bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.deployments[deployment]; !ok {
		return
	}
	v := 0.0
	if coolingDown {
		v = 1
	}
	r.set(r.deploymentState, []string{deployment}, v)
}

// Cooldown counts one cooldown event. It does not change the state gauge.
func (r *Registry) Cooldown(deployment string, reason CooldownReason) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inc(r.cooldowns, []string{known(r.deployments, deployment), pick(cooldownReasons, string(reason), otherLabel)}, 1)
}

// SetCatalog sets the catalog of the process registry.
func SetCatalog(c Catalog) { Default.SetCatalog(c) }

// Request records one answered request in the process registry.
func Request(route, group, statusClass, errorCode string, d time.Duration) {
	Default.Request(route, group, statusClass, errorCode, d)
}

// Overhead records gateway overhead in the process registry.
func Overhead(route string, d time.Duration) { Default.Overhead(route, d) }

// Upstream records one upstream attempt in the process registry.
func Upstream(deployment, provider string, outcome UpstreamOutcome, d time.Duration) {
	Default.Upstream(deployment, provider, outcome, d)
}

// TTFB records the time to first token in the process registry.
func TTFB(deployment string, d time.Duration) { Default.TTFB(deployment, d) }

// Tokens records token classes in the process registry.
func Tokens(group string, t TokenCounts) { Default.Tokens(group, t) }

// Cost records cost in the process registry.
func Cost(group, team string, usd float64) { Default.Cost(group, team, usd) }

// UpstreamCost records provider cost in the process registry.
func UpstreamCost(group, team string, usd float64) { Default.UpstreamCost(group, team, usd) }

// InFlight changes the in-flight gauge of the process registry.
func InFlight(delta int) { Default.InFlight(delta) }

// DeploymentState sets a deployment state in the process registry.
func DeploymentState(deployment string, coolingDown bool) {
	Default.DeploymentState(deployment, coolingDown)
}

// Cooldown counts a cooldown event in the process registry.
func Cooldown(deployment string, reason CooldownReason) { Default.Cooldown(deployment, reason) }

// Handler serves the process registry as /metrics.
func Handler() http.Handler { return Default.Handler() }

// WriteText writes the process registry in the Prometheus text format.
func WriteText(w io.Writer) error { return Default.WriteText(w) }
