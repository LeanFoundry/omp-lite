// Package login ports the API-key half of omp's /login: normalizing a pasted
// key and probing it against the provider (omp packages/ai/src/registry/engine/
// api-key.ts and api-key-validation.ts). Every error it returns has the key
// replaced by "[redacted]"; nothing is logged.
package login

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"

	"omp-lite/internal/config"
)

const (
	validationTimeout = 15 * time.Second
	// maxErrorBody bounds how much of a failing probe's body is read.
	maxErrorBody = 64 << 10
	// maxRosterBody bounds the model listing a models-endpoint probe reads.
	maxRosterBody = 16 << 20
	// errorSnippetRunes bounds how much of that body reaches the error text.
	errorSnippetRunes = 500
	// legacyAnthropicVersion is what the generator resolves for every host but
	// api.anthropic.com; it covers a catalog that predates the field.
	legacyAnthropicVersion = "2023-06-01"
)

var (
	// authFailure is omp's AUTH_FAILURE_PATTERN (packages/ai/src/error/flags.ts).
	authFailure  = regexp.MustCompile(`(?i)\b(?:401|403|unauthorized|forbidden|authentication|auth[_ ]?unavailable|no auth available|(?:invalid|no)[_ ]?api[_ ]?key)\b`)
	bearerPrefix = regexp.MustCompile(`(?i)^bearer\b\s*`)
)

// Options carries the pieces a test replaces; the zero value uses the process.
type Options struct {
	Client *http.Client
	// Getenv reads baseUrlEnv and the CoreWeave project variables.
	Getenv func(string) string
	// Platform is the X-PLATFORM header of the cline-pass-client hook, in
	// node's process.platform spelling; empty derives it from runtime.GOOS.
	Platform string
}

type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }

// Supported reports whether this build can run the probe, so a catalog rule
// the Go code lacks is caught by a test instead of failing a login.
func Supported(v config.LoginValidate) error {
	switch v.Kind {
	case "", "none", "chat-completions", "anthropic-messages", "models-endpoint", "systemone":
	default:
		return fmt.Errorf("unsupported validate kind %q", v.Kind)
	}
	switch v.HeadersHook {
	case "", "cline-pass-client", "coreweave-project":
	default:
		return fmt.Errorf("unsupported headers hook %q", v.HeadersHook)
	}
	return nil
}

// Normalize trims a pasted answer and applies the provider's normalization. An
// empty answer yields the provider's emptyFallback with fallback true (the
// caller skips validation), or an error when there is none.
func Normalize(p config.LoginProvider, answer string) (key string, fallback bool, err error) {
	key = strings.TrimSpace(answer)
	if p.Normalize == "strip-bearer" && key != "" {
		key = bearerPrefix.ReplaceAllString(key, "")
		if key == "" {
			return "", false, fmt.Errorf("%s API key is empty after stripping Bearer prefix", p.Name)
		}
	}
	if key == "" {
		if p.EmptyFallback != nil {
			return *p.EmptyFallback, true, nil
		}
		return "", false, errors.New("API key is required")
	}
	return key, false, nil
}

// Validate probes key against the provider. It returns the progress notes for
// the user (the skip note of an optional probe) and an error when the key is
// rejected. A provider without a probe sends nothing.
func Validate(ctx context.Context, p config.LoginProvider, key string, o Options) ([]string, error) {
	v := p.Validate
	if v == nil || v.Kind == "" || v.Kind == "none" {
		return nil, nil
	}
	if err := Supported(*v); err != nil {
		return nil, fmt.Errorf("%s: %w", p.ID, err)
	}
	err := probe(ctx, p, *v, key, o)
	if err == nil {
		return nil, nil
	}
	if ctx.Err() != nil {
		return nil, errors.New("Login cancelled")
	}
	var he *httpError
	status := 0
	if errors.As(err, &he) {
		status = he.status
	}
	// An optional probe only rejects on a real auth failure (401/403, or only
	// 401 with trustForbidden); any other failure trusts the supplied key.
	trustsForbidden := v.TrustForbidden && status == 403
	isAuth := status == 401 || status == 403 || authFailure.MatchString(err.Error())
	if !v.Optional || (isAuth && !trustsForbidden) {
		return nil, redact(err, key)
	}
	return []string{fmt.Sprintf("Skipping %s validation endpoint; continuing with provided API key.", p.Name)}, nil
}

func redact(err error, key string) error {
	msg := err.Error()
	if key != "" {
		msg = strings.ReplaceAll(msg, key, "[redacted]")
	}
	return errors.New(msg)
}

func probe(ctx context.Context, p config.LoginProvider, v config.LoginValidate, key string, o Options) error {
	getenv := o.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	label := v.Label
	if label == "" {
		label = p.Name
	}

	var (
		method, url string
		body        []byte
		header      = http.Header{}
	)
	switch v.Kind {
	case "chat-completions":
		field := v.MaxTokensField
		if field == "" {
			field = "max_tokens"
		}
		maxTokens := v.MaxTokens
		if maxTokens == 0 {
			maxTokens = 1
		}
		method, url = http.MethodPost, strings.TrimRight(strings.TrimSpace(v.BaseURL), "/")+"/chat/completions"
		body = []byte(fmt.Sprintf(`{"model":%s,"messages":[{"role":"user","content":"ping"}],%s:%d,"temperature":0}`,
			jsonString(v.Model), jsonString(field), maxTokens))
		header.Set("Content-Type", "application/json")
		header.Set("Authorization", "Bearer "+key)
	case "anthropic-messages":
		base := strings.TrimRight(strings.TrimSpace(v.BaseURL), "/")
		base = strings.TrimSuffix(base, "/v1")
		version := v.AnthropicVersion
		if version == "" {
			version = legacyAnthropicVersion
		}
		method, url = http.MethodPost, base+"/v1/messages"
		body = []byte(fmt.Sprintf(`{"model":%s,"messages":[{"role":"user","content":"ping"}],"max_tokens":1}`, jsonString(v.Model)))
		header.Set("Content-Type", "application/json")
		header.Set("anthropic-version", version)
		header.Set("x-api-key", key)
	case "systemone":
		method, url = http.MethodPost, v.URL
		body = []byte(fmt.Sprintf(`{"model":%s,"state":"API key validation.","questions":{"valid":{"type":"noul","instructions":"Is this a connectivity test?"}}}`,
			jsonString(v.Model)))
		header.Set("Content-Type", "application/json")
		header.Set("Authorization", "Bearer "+key)
	case "models-endpoint":
		method, url = http.MethodGet, v.URL
		if v.BaseURLEnv != "" {
			if base := strings.TrimRight(strings.TrimSpace(getenv(v.BaseURLEnv)), "/"); base != "" {
				if v.BaseURLAppend != "" && !strings.HasSuffix(base, v.BaseURLAppend) {
					base += v.BaseURLAppend
				}
				path := v.BaseURLPath
				if path == "" {
					path = "/models"
				}
				url = base + path
			}
		}
		extra, err := hookHeaders(v, o, getenv)
		if err != nil {
			return err
		}
		for k, val := range extra {
			header.Set(k, val)
		}
		header.Set("Authorization", "Bearer "+key)
	}

	ctx, cancel := context.WithTimeout(ctx, validationTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header = header
	client := o.Client
	if client == nil {
		client = http.DefaultClient
	}
	// Never forward the key's custom headers (x-api-key and the like) to
	// another host or over another scheme: stop at such a redirect and report
	// its status.
	guarded := *client
	next := client.CheckRedirect
	guarded.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if r.URL.Host != via[0].URL.Host || r.URL.Scheme != via[0].URL.Scheme {
			return http.ErrUseLastResponse
		}
		if next != nil {
			return next(r, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	resp, err := guarded.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if v.Kind != "models-endpoint" || v.Model == "" {
			return nil
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRosterBody))
		if err != nil {
			return err
		}
		if !listsModel(raw, v.Model) {
			return &httpError{status: http.StatusForbidden, msg: fmt.Sprintf("%s API key validation failed: models endpoint does not list required model %q; the key is not entitled to this login", label, v.Model)}
		}
		return nil
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	details := strings.TrimSpace(string(raw))
	if key != "" {
		// Redact before errorSnippet truncates, or a key straddling the cut leaks its prefix.
		details = strings.ReplaceAll(details, key, "[redacted]")
	}
	if v.TolerateModelDenied && resp.StatusCode == http.StatusUnauthorized && envelopeCode(details) == "invalid_model" {
		return nil
	}
	msg := fmt.Sprintf("%s API key validation failed (%d)", label, resp.StatusCode)
	if snippet := errorSnippet(details); snippet != "" {
		msg += ": " + snippet
	}
	return &httpError{status: resp.StatusCode, msg: msg}
}

// listsModel reports whether an OpenAI-style model listing holds id. A body
// that does not parse cannot prove it.
func listsModel(body []byte, id string) bool {
	var listing struct {
		Data []any `json:"data"`
	}
	if json.Unmarshal(body, &listing) != nil {
		return false
	}
	for _, row := range listing.Data {
		if m, ok := row.(map[string]any); ok && m["id"] == id {
			return true
		}
	}
	return false
}

// errorSnippet is a provider body as one printable line of at most
// errorSnippetRunes runes.
func errorSnippet(body string) string {
	body = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, body)
	runes := []rune(strings.Join(strings.Fields(body), " "))
	if len(runes) > errorSnippetRunes {
		return string(runes[:errorSnippetRunes]) + "…"
	}
	return string(runes)
}

// envelopeCode is the error code of an OpenAI-style error body: error.code,
// else error.type.
func envelopeCode(body string) string {
	var env struct {
		Error struct {
			Code any `json:"code"`
			Type any `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &env) != nil {
		return ""
	}
	if s, ok := env.Error.Code.(string); ok {
		return s
	}
	s, _ := env.Error.Type.(string)
	return s
}

func jsonString(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimRight(buf.String(), "\n")
}

// hookHeaders runs a models-endpoint probe's headers hook.
func hookHeaders(v config.LoginValidate, o Options, getenv func(string) string) (map[string]string, error) {
	switch v.HeadersHook {
	case "cline-pass-client":
		headers := make(map[string]string, len(v.Headers)+1)
		for k, val := range v.Headers {
			headers[k] = val
		}
		headers["X-PLATFORM"] = platform(o)
		return headers, nil
	case "coreweave-project":
		project := coreWeaveProject(getenv)
		if project == "" {
			return nil, errors.New("CoreWeave Serverless Inference requires OpenAI-Project. Set COREWEAVE_PROJECT=<team>/<project> before running /login coreweave. To persist it, add export COREWEAVE_PROJECT=<team>/<project> to your shell startup file (for example ~/.zshrc, ~/.bashrc, or your shell's profile/rc file).")
		}
		return map[string]string{"OpenAI-Project": project}, nil
	}
	return nil, nil
}

// coreWeaveProject ports resolveCoreWeaveProject (omp packages/catalog/src/wire/coreweave.ts).
func coreWeaveProject(getenv func(string) string) string {
	get := func(k string) string { return strings.TrimSpace(getenv(k)) }
	if p := get("COREWEAVE_PROJECT"); p != "" {
		return p
	}
	if p := get("WANDB_INFERENCE_PROJECT"); p != "" {
		return p
	}
	project := get("WANDB_PROJECT")
	if project == "" || strings.Contains(project, "/") {
		return project
	}
	if entity := get("WANDB_ENTITY"); entity != "" {
		return entity + "/" + project
	}
	return ""
}

func platform(o Options) string {
	if o.Platform != "" {
		return o.Platform
	}
	if runtime.GOOS == "windows" {
		return "win32"
	}
	return runtime.GOOS
}
