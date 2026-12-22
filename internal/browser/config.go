package browser

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// DefaultCDPEndpoint is the loopback endpoint used when no Chrome
// configuration is present: the port Chrome's own documentation uses.
const DefaultCDPEndpoint = "http://127.0.0.1:9222"

// Config is the read-only chrome-config.json payload.
type Config struct {
	ChromeExe string `json:"chromeExe"`
	CDPPort   int    `json:"cdpPort"`
	Profile   string `json:"profile"`
}

// Session is the read-only chrome-session.json payload: the endpoint at
// connection time and the tab the user last designated as managed.
type Session struct {
	Endpoint            string `json:"endpoint"`
	BrowserWebSocketURL string `json:"browserWebSocketUrl"`
	TargetID            string `json:"targetId"`
	TabName             string `json:"tabName"`
	Profile             string `json:"profile"`
	URL                 string `json:"url"`
}

// Settings is the merged, immutable view of chrome-config.json and
// chrome-session.json plus any caller overrides. Loading never writes either
// file and never touches the persistent Chrome profile.
type Settings struct {
	ChromeExe           string
	CDPPort             int
	Profile             string
	Endpoint            string
	BrowserWebSocketURL string
	TargetID            string
	TabName             string
	URL                 string

	ConfigPath    string
	SessionPath   string
	ConfigLoaded  bool
	SessionLoaded bool
}

// LoadOptions selects the configuration files and applies in-memory
// overrides. An empty Home uses the current user's home directory.
type LoadOptions struct {
	Home                string
	ConfigPath          string
	SessionPath         string
	Endpoint            string
	BrowserWebSocketURL string
	TargetID            string
	TabName             string
	URL                 string
}

// DefaultChromeConfigPaths lists the accepted chrome-config.json locations in
// precedence order. They are read-only.
func DefaultChromeConfigPaths(home string) []string {
	return []string{
		filepath.Join(home, ".omp", "agent", "lite", "chrome-config.json"),
	}
}

// DefaultChromeSessionPaths lists the accepted chrome-session.json locations
// in precedence order.
func DefaultChromeSessionPaths(home string) []string {
	return []string{
		filepath.Join(home, ".omp", "agent", "lite", "chrome-session.json"),
	}
}

// Load reads the Chrome configuration and managed-tab session. A missing
// configuration file is not an error: the endpoint falls back to
// DefaultCDPEndpoint. A present but malformed file is an error. The
// returned path strings identify which files were read.
func Load(opts LoadOptions) (*Settings, error) {
	home := opts.Home
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("browser: locate home directory: %w", err)
		}
	}

	configPath, err := resolvePath(opts.ConfigPath, DefaultChromeConfigPaths(home))
	if err != nil {
		return nil, err
	}
	sessionPath, err := resolvePath(opts.SessionPath, DefaultChromeSessionPaths(home))
	if err != nil {
		return nil, err
	}

	settings := &Settings{ConfigPath: configPath, SessionPath: sessionPath}
	config, configFound, err := readConfig(configPath)
	if err != nil {
		return nil, err
	}
	if configFound {
		settings.ConfigLoaded = true
		settings.ChromeExe = config.ChromeExe
		settings.CDPPort = config.CDPPort
		settings.Profile = config.Profile
	}
	session, sessionFound, err := readSession(sessionPath)
	if err != nil {
		return nil, err
	}
	if sessionFound {
		settings.SessionLoaded = true
		settings.BrowserWebSocketURL = session.BrowserWebSocketURL
		settings.TargetID = session.TargetID
		settings.TabName = session.TabName
		settings.URL = session.URL
		if settings.Profile == "" {
			settings.Profile = session.Profile
		}
	}

	if settings.CDPPort < 0 || settings.CDPPort > 65535 {
		return nil, fmt.Errorf("browser: Chrome config %s: invalid cdpPort %d", configPath, settings.CDPPort)
	}
	if settings.CDPPort == 0 {
		settings.CDPPort = 9222
	}
	endpoint := opts.Endpoint
	if endpoint == "" {
		endpoint = os.Getenv("OMP_CDP_ENDPOINT")
	}
	if endpoint == "" {
		endpoint = os.Getenv("PI_CDP_ENDPOINT")
	}
	if endpoint == "" && sessionFound {
		endpoint = session.Endpoint
	}
	if endpoint == "" {
		endpoint = fmt.Sprintf("http://127.0.0.1:%d", settings.CDPPort)
	}
	settings.Endpoint, err = normalizeEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if sessionFound {
		// The recorded browser WebSocket belongs to the recorded endpoint only.
		if recorded, err := normalizeEndpoint(session.Endpoint); err != nil || recorded != settings.Endpoint {
			settings.BrowserWebSocketURL = ""
		}
	}

	applyOverride(&settings.BrowserWebSocketURL, opts.BrowserWebSocketURL)
	applyOverride(&settings.TargetID, opts.TargetID)
	applyOverride(&settings.TabName, opts.TabName)
	applyOverride(&settings.URL, opts.URL)
	return settings, nil
}

func applyOverride(dst *string, value string) {
	if value != "" {
		*dst = value
	}
}

// resolvePath picks the first existing candidate, otherwise the first
// candidate so a later read error names a stable path.
func resolvePath(explicit string, candidates []string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() {
			return candidate, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("browser: inspect %s: %w", candidate, err)
		}
	}
	return candidates[0], nil
}

func readConfig(path string) (Config, bool, error) {
	var config Config
	found, err := readJSON(path, &config)
	if err != nil {
		return Config{}, false, fmt.Errorf("browser: read Chrome config %s: %w", path, err)
	}
	return config, found, nil
}

func readSession(path string) (Session, bool, error) {
	var session Session
	found, err := readJSON(path, &session)
	if err != nil {
		return Session{}, false, fmt.Errorf("browser: read Chrome session %s: %w", path, err)
	}
	return session, found, nil
}

func readJSON(path string, out any) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return true, nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return true, fmt.Errorf("invalid JSON: %w", err)
	}
	return true, nil
}

// normalizeEndpoint validates and canonicalizes an HTTP CDP endpoint.
func normalizeEndpoint(endpoint string) (string, error) {
	raw := strings.TrimSpace(endpoint)
	if raw == "" {
		raw = DefaultCDPEndpoint
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("browser: invalid CDP endpoint %q", redactEndpoint(raw))
	}
	if u.Scheme != "http" {
		return "", fmt.Errorf("browser: CDP endpoint must be http (the WebSocket client has no TLS), got %q", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("browser: CDP endpoint has no host")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	u.User = nil
	return strings.TrimRight(u.String(), "/"), nil
}

// redactEndpoint removes credentials and query data from an endpoint before
// it appears in an error.
func redactEndpoint(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return "<invalid>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}
