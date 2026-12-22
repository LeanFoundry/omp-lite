// Package transport builds the one shared HTTP client that modelgateway uses
// for every provider call.
//
// The client has these properties:
//
//   - HTTP/1.1 only.
//   - At most SERVING_UPSTREAM_MAX_CONNS_PER_HOST connections per host (default
//     500), idle connections kept for SERVING_UPSTREAM_IDLE_TIMEOUT (default
//     120 s).
//   - Redirects followed, at most 20, but only within the origin of the
//     original request so credentials never leave it.
//   - Proxies taken from the environment (HTTP_PROXY, HTTPS_PROXY, ALL_PROXY,
//     NO_PROXY, either case) unless SERVING_UPSTREAM_PROXY_FROM_ENV is false.
//   - TLS verification controlled by SERVING_UPSTREAM_TLS_VERIFY and
//     SSL_CERT_FILE.
//   - A default User-Agent of SERVING_UPSTREAM_USER_AGENT, else
//     "modelgateway/<version>".
//
// Timeouts are not set here. The request handler sets them per attempt (time
// to response headers and the longest gap between reads).
package transport

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Defaults of the SERVING_UPSTREAM_* settings.
const (
	// DefaultMaxConns is the total idle connection limit
	// (SERVING_UPSTREAM_MAX_CONNS).
	DefaultMaxConns = 1000
	// DefaultMaxConnsPerHost is the per-host connection limit
	// (SERVING_UPSTREAM_MAX_CONNS_PER_HOST).
	DefaultMaxConnsPerHost = 500
	// DefaultIdleTimeout is how long an idle connection is kept
	// (SERVING_UPSTREAM_IDLE_TIMEOUT).
	DefaultIdleTimeout = 120 * time.Second
	// DefaultConnectTimeout bounds one TCP connect and TLS handshake. The
	// request context still cancels a slower connect.
	DefaultConnectTimeout = 110 * time.Second
	// MaxRedirects is the number of redirects followed before the request
	// fails. The provider adapters do not follow redirects at all; this limit
	// and the same-origin rule only bound other users of the shared client.
	MaxRedirects = 20
)

// DefaultUserAgent is the User-Agent sent when SERVING_UPSTREAM_USER_AGENT is
// unset.
func DefaultUserAgent(version string) string {
	if version == "" {
		version = "dev"
	}
	return "modelgateway/" + version
}

// Config holds what New needs. The zero value reads the real environment.
type Config struct {
	// Environ returns the environment as "NAME=value" strings. Nil means
	// os.Environ. Tests pass a fixed list.
	Environ func() []string
	// Version is the modelgateway version for the default User-Agent.
	Version string
}

// Settings is the transport configuration after reading the environment.
// It is exported so callers can log it at startup; it holds no secrets
// except possibly credentials inside proxy URLs, so do not log Proxies.
type Settings struct {
	// UserAgent is the default User-Agent header.
	UserAgent string
	// MaxConns is the total idle connection limit; 0 means none.
	MaxConns int
	// MaxConnsPerHost is the per-host connection limit; 0 means none.
	MaxConnsPerHost int
	// IdleTimeout is the idle-connection lifetime.
	IdleTimeout time.Duration
	// ProxyFromEnv is false when SERVING_UPSTREAM_PROXY_FROM_ENV is false.
	ProxyFromEnv bool
	// Proxies maps a URL scheme ("http", "https", "all", "no") to the value
	// of the matching *_proxy variable.
	Proxies map[string]string
	// InsecureSkipVerify is true when SERVING_UPSTREAM_TLS_VERIFY is false.
	InsecureSkipVerify bool
	// CAFile is the CA bundle path, or "" for the system roots.
	CAFile string
}

// env is a lookup over a fixed environment list.
type env struct {
	names  []string
	values map[string]string
}

func newEnv(list []string) env {
	e := env{values: make(map[string]string, len(list))}
	for _, kv := range list {
		name, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, seen := e.values[name]; !seen {
			e.names = append(e.names, name)
		}
		e.values[name] = value
	}
	return e
}

func (e env) lookup(name string) (string, bool) {
	v, ok := e.values[name]
	return v, ok
}

// intEnv reads a non-negative integer variable, def when it is unset or empty.
func intEnv(e env, name string, def int) (int, error) {
	s, ok := e.lookup(name)
	if !ok || strings.TrimSpace(s) == "" {
		return def, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 0 {
		return 0, fmt.Errorf("transport: %s must be a non-negative integer", name)
	}
	return n, nil
}

// durationEnv reads a Go duration ("90s") or a whole number of seconds.
func durationEnv(e env, name string, def time.Duration) (time.Duration, error) {
	s, ok := e.lookup(name)
	s = strings.TrimSpace(s)
	if !ok || s == "" {
		return def, nil
	}
	if n, err := strconv.Atoi(s); err == nil && n >= 0 {
		return time.Duration(n) * time.Second, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("transport: %s must be a duration or a number of seconds", name)
	}
	return d, nil
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

// Load reads the environment into Settings.
func Load(cfg Config) (Settings, error) {
	environ := cfg.Environ
	if environ == nil {
		environ = os.Environ
	}
	e := newEnv(environ())
	var s Settings
	var err error

	// An empty SERVING_UPSTREAM_USER_AGENT is an explicit override.
	if ua, ok := e.lookup("SERVING_UPSTREAM_USER_AGENT"); ok {
		s.UserAgent = ua
	} else {
		s.UserAgent = DefaultUserAgent(cfg.Version)
	}

	if s.MaxConns, err = intEnv(e, "SERVING_UPSTREAM_MAX_CONNS", DefaultMaxConns); err != nil {
		return s, err
	}
	if s.MaxConnsPerHost, err = intEnv(e, "SERVING_UPSTREAM_MAX_CONNS_PER_HOST", DefaultMaxConnsPerHost); err != nil {
		return s, err
	}
	if s.IdleTimeout, err = durationEnv(e, "SERVING_UPSTREAM_IDLE_TIMEOUT", DefaultIdleTimeout); err != nil {
		return s, err
	}

	s.ProxyFromEnv = true
	if v := strings.TrimSpace(e.values["SERVING_UPSTREAM_PROXY_FROM_ENV"]); v != "" {
		if s.ProxyFromEnv, err = strconv.ParseBool(v); err != nil {
			return s, errors.New("transport: SERVING_UPSTREAM_PROXY_FROM_ENV must be true or false")
		}
	}
	if s.ProxyFromEnv {
		s.Proxies = getProxies(e)
	}

	// SERVING_UPSTREAM_TLS_VERIFY is "true", "false" or the path of a CA
	// bundle that replaces the system roots. Without it SSL_CERT_FILE names
	// the bundle.
	if verify := strings.TrimSpace(e.values["SERVING_UPSTREAM_TLS_VERIFY"]); verify != "" {
		if fileExists(verify) {
			s.CAFile = verify
		} else {
			b, err := strconv.ParseBool(verify)
			if err != nil {
				return s, errors.New("transport: SERVING_UPSTREAM_TLS_VERIFY must be true, false or the path of a CA bundle")
			}
			s.InsecureSkipVerify = !b
		}
	}
	if s.CAFile == "" && !s.InsecureSkipVerify {
		if f := e.values["SSL_CERT_FILE"]; fileExists(f) {
			s.CAFile = f
		}
	}
	return s, nil
}

// getProxies reads the proxy variables: every variable whose name ends in
// "_proxy" (any case) with a non-empty value sets proxies[prefix]; then the
// lowercase spellings win, and an empty lowercase value removes the entry.
func getProxies(e env) map[string]string {
	proxies := map[string]string{}
	for _, name := range e.names {
		value := e.values[name]
		if len(name) > 5 && strings.EqualFold(name[len(name)-6:], "_proxy") && value != "" {
			proxies[strings.ToLower(name[:len(name)-6])] = value
		}
	}
	for _, name := range e.names {
		value := e.values[name]
		if strings.HasSuffix(name, "_proxy") {
			key := strings.ToLower(name[:len(name)-6])
			if value != "" {
				proxies[key] = value
			} else {
				delete(proxies, key)
			}
		}
	}
	return proxies
}

// proxyBypass reports whether host is excluded by the no_proxy list: the
// list is split on commas; "*" bypasses everything; a name matches when the
// host equals it or ends with "." + name, case-insensitively, after a
// leading dot is stripped from the name. The host is compared with and
// without its port.
func proxyBypass(host string, proxies map[string]string) bool {
	noProxy, ok := proxies["no"]
	if !ok {
		return false
	}
	if noProxy == "*" {
		return true
	}
	host = strings.ToLower(host)
	hostOnly := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		hostOnly = h
	}
	for _, name := range strings.Split(noProxy, ",") {
		name = strings.ToLower(strings.TrimLeft(strings.TrimSpace(name), "."))
		if name == "" {
			continue
		}
		if hostOnly == name || host == name {
			return true
		}
		if strings.HasSuffix(hostOnly, "."+name) || strings.HasSuffix(host, "."+name) {
			return true
		}
	}
	return false
}

// ProxyFunc returns the proxy chooser for http.Transport.Proxy: bypass by
// no_proxy, else proxies[scheme] or proxies["all"], with "http://" added when
// the value has no scheme.
//
// Unlike http.ProxyFromEnvironment it does proxy loopback addresses and it
// does read ALL_PROXY.
func (s Settings) ProxyFunc() func(*http.Request) (*url.URL, error) {
	if !s.ProxyFromEnv || len(s.Proxies) == 0 {
		return nil
	}
	proxies := s.Proxies
	return func(r *http.Request) (*url.URL, error) {
		if proxyBypass(r.URL.Hostname(), proxies) {
			return nil, nil
		}
		p := proxies[r.URL.Scheme]
		if p == "" {
			p = proxies["all"]
		}
		if p == "" {
			return nil, nil
		}
		if !strings.Contains(p, "://") {
			p = "http://" + p
		}
		u, err := url.Parse(p)
		if err != nil {
			// The value may contain credentials; do not echo it.
			return nil, errors.New("transport: invalid proxy URL in environment")
		}
		return u, nil
	}
}

// TLSConfig returns the TLS settings for provider connections.
func (s Settings) TLSConfig() (*tls.Config, error) {
	c := &tls.Config{MinVersion: tls.VersionTLS12}
	if s.InsecureSkipVerify {
		c.InsecureSkipVerify = true
		return c, nil
	}
	if s.CAFile != "" {
		// Only this file is loaded; it replaces the system roots.
		pem, err := os.ReadFile(s.CAFile)
		if err != nil {
			return nil, fmt.Errorf("transport: read CA bundle: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("transport: CA bundle holds no PEM certificates")
		}
		c.RootCAs = pool
	}
	return c, nil
}

// New returns the shared provider client. It never sets Client.Timeout;
// callers bound each attempt with its context and the per-phase timeouts.
func New(cfg Config) (*http.Client, Settings, error) {
	s, err := Load(cfg)
	if err != nil {
		return nil, s, err
	}
	tlsConfig, err := s.TLSConfig()
	if err != nil {
		return nil, s, err
	}
	dialer := &net.Dialer{Timeout: DefaultConnectTimeout, KeepAlive: 30 * time.Second}
	limit := max(s.MaxConnsPerHost, 0)
	t := &http.Transport{
		Proxy:       s.ProxyFunc(),
		DialContext: dialer.DialContext,
		// HTTP/1.1 only: a non-nil empty TLSNextProto map turns off HTTP/2.
		ForceAttemptHTTP2:   false,
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
		TLSClientConfig:     tlsConfig,
		TLSHandshakeTimeout: DefaultConnectTimeout,
		MaxConnsPerHost:     limit,
		MaxIdleConnsPerHost: limit,
		MaxIdleConns:        max(s.MaxConns, 0),
		IdleConnTimeout:     s.IdleTimeout,
		// The handler sets the time-to-headers limit per attempt.
		ResponseHeaderTimeout: 0,
		ExpectContinueTimeout: 0,
	}
	if limit == 0 {
		// http.Transport's default of 2 idle connections per host would
		// churn connections; 0 means unlimited here.
		t.MaxIdleConnsPerHost = DefaultMaxConnsPerHost
	}
	client := &http.Client{
		Transport:     &roundTripper{next: t, userAgent: s.UserAgent},
		CheckRedirect: checkRedirect,
	}
	return client, s, nil
}

// checkRedirect follows at most MaxRedirects redirects and only within the
// origin (scheme, host and port) of the first request. A provider request
// carries credentials in headers Go does not treat as sensitive (x-api-key,
// api-key, x-goog-api-key, ...) and a 307/308 replays the body, so a
// redirect elsewhere would hand both to another server. The error text omits
// the target URL, which can carry a key.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > MaxRedirects {
		return fmt.Errorf("transport: stopped after %d redirects", MaxRedirects)
	}
	if first := via[0].URL; req.URL.Scheme != first.Scheme || !strings.EqualFold(req.URL.Host, first.Host) {
		return errors.New("transport: refused redirect to a different origin")
	}
	return nil
}

// roundTripper adds the default User-Agent and retries once when the
// connection could not be opened.
type roundTripper struct {
	next      http.RoundTripper
	userAgent string
}

// RoundTrip implements http.RoundTripper.
func (rt *roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	// A request header wins over the client default.
	if req.Header.Get("User-Agent") == "" {
		req = req.Clone(req.Context())
		req.Header.Set("User-Agent", rt.userAgent)
	}
	resp, err := rt.next.RoundTrip(req)
	if err == nil || !isDialError(err) || req.Context().Err() != nil {
		return resp, err
	}
	// A dial error means nothing was sent, so one retry cannot duplicate
	// work. The body must be rewound first.
	if req.Body != nil && req.Body != http.NoBody {
		if req.GetBody == nil {
			return resp, err
		}
		body, bodyErr := req.GetBody()
		if bodyErr != nil {
			return resp, err
		}
		req = req.Clone(req.Context())
		req.Body = body
	}
	return rt.next.RoundTrip(req)
}

// isDialError reports whether err came from opening the TCP connection
// (including through a proxy), before any request bytes were written.
func isDialError(err error) bool {
	var op *net.OpError
	if !errors.As(err, &op) {
		return false
	}
	if op.Op == "proxyconnect" {
		// net/http wraps a failure to reach the proxy in a proxyconnect
		// OpError around the dial error. A CONNECT the proxy answered
		// with a non-200 status carries no dial error and is not retried.
		var inner *net.OpError
		return errors.As(op.Err, &inner) && inner.Op == "dial"
	}
	return op.Op == "dial"
}
