package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

var (
	// ErrDetached reports a page session whose target went away.
	ErrDetached = errors.New("browser: target detached")
	// ErrElementNotFound reports a selector that matched nothing.
	ErrElementNotFound = errors.New("browser: element not found")
	// ErrElementNotVisible reports a matched element with no layout box.
	ErrElementNotVisible = errors.New("browser: element not visible")
	// ErrNavigation reports a Chrome navigation error.
	ErrNavigation = errors.New("browser: navigation failed")
)

// NavigationError carries Chrome's navigation error text.
type NavigationError struct {
	URL     string
	Message string
}

func (e *NavigationError) Error() string {
	return fmt.Sprintf("browser: navigation to %s failed: %s", e.URL, e.Message)
}

func (e *NavigationError) Unwrap() error { return ErrNavigation }

// EvaluateError is one JavaScript exception raised by Runtime.evaluate.
type EvaluateError struct {
	Text        string
	Description string
	URL         string
	Line        int
	Column      int
}

func (e *EvaluateError) Error() string {
	message := e.Description
	if message == "" {
		message = e.Text
	}
	if message == "" {
		message = "unknown JavaScript exception"
	}
	where := ""
	if e.URL != "" {
		where = fmt.Sprintf(" at %s:%d:%d", e.URL, e.Line, e.Column)
	} else if e.Line > 0 || e.Column > 0 {
		where = fmt.Sprintf(" at %d:%d", e.Line, e.Column)
	}
	return "browser: JavaScript exception: " + message + where
}

// Page is one flattened CDP session bound to a page target.
type Page struct {
	client    *Client
	targetID  string
	sessionID string
	collector *Collector
}

// Attach attaches a flattened page session to targetID.
func (c *Client) Attach(ctx context.Context, targetID string) (*Page, error) {
	if targetID == "" {
		return nil, fmt.Errorf("browser: attach: empty target id")
	}
	var result struct {
		SessionID string `json:"sessionId"`
	}
	params := map[string]any{"targetId": targetID, "flatten": true}
	if err := c.CallInto(ctx, "Target.attachToTarget", params, &result); err != nil {
		if isDetachedText(err.Error()) {
			return nil, fmt.Errorf("%w: %v", ErrDetached, err)
		}
		return nil, err
	}
	if result.SessionID == "" {
		return nil, fmt.Errorf("browser: Target.attachToTarget returned no sessionId")
	}
	c.setSessionTarget(result.SessionID, targetID)
	c.watchDialogs(result.SessionID)
	return &Page{client: c, targetID: targetID, sessionID: result.SessionID}, nil
}

// TargetID is the page target this session drives.
func (p *Page) TargetID() string { return p.targetID }

// SessionID is the flattened CDP session id.
func (p *Page) SessionID() string { return p.sessionID }

// Client returns the owning browser connection.
func (p *Page) Client() *Client { return p.client }

// SetCollector links a console/network collector so navigation can clear it.
func (p *Page) SetCollector(collector *Collector) { p.collector = collector }

// Detach releases the page session but leaves the tab open.
func (p *Page) Detach(ctx context.Context) error {
	params := map[string]any{"sessionId": p.sessionID}
	err := p.client.CallInto(ctx, "Target.detachFromTarget", params, nil)
	p.client.clearSessionTarget(p.sessionID)
	if err != nil && !isDetachedText(err.Error()) && !errors.Is(err, ErrClosed) {
		return err
	}
	return nil
}

// call sends one page command with an optional timeout.
func (p *Page) call(ctx context.Context, timeout time.Duration, method string, params any) (json.RawMessage, error) {
	raw, err := p.client.call(ctx, p.sessionID, method, params, timeout)
	if err != nil && isDetachedText(err.Error()) {
		return nil, fmt.Errorf("%w: %v", ErrDetached, err)
	}
	return raw, err
}

// Enable turns on Page, Runtime, Network and Log events for this session.
func (p *Page) Enable(ctx context.Context, network bool) error {
	methods := []string{"Page.enable", "Runtime.enable"}
	if network {
		methods = append(methods, "Network.enable")
	}
	if p.collector != nil {
		methods = append(methods, "Log.enable")
	}
	var joined error
	for _, method := range methods {
		if _, err := p.call(ctx, 0, method, map[string]any{}); err != nil {
			joined = errors.Join(joined, fmt.Errorf("%s: %w", method, err))
		}
	}
	return joined
}

// Navigation is the Page.navigate outcome.
type Navigation struct {
	URL      string
	FrameID  string
	LoaderID string
	Waited   string
}

// NavigateOptions controls lifecycle waiting and event clearing.
type NavigateOptions struct {
	// WaitUntil is load (default), domcontentloaded, networkidle or none.
	WaitUntil   string
	Timeout     time.Duration
	ClearEvents bool
}

// Navigate opens rawURL and waits for the requested lifecycle event. It never
// accepts javascript: URLs; http, https, file, data and about are allowed.
func (p *Page) Navigate(ctx context.Context, rawURL string, opts NavigateOptions) (*Navigation, error) {
	if err := validateNavigationURL(rawURL); err != nil {
		return nil, err
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultCallTimeout
	}
	navCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	waitUntil, err := normalizeWaitUntil(opts.WaitUntil)
	if err != nil {
		return nil, err
	}
	if _, err := p.call(navCtx, timeout, "Page.enable", map[string]any{}); err != nil {
		return nil, err
	}
	if waitUntil == "networkidle" {
		if _, err := p.call(navCtx, timeout, "Network.enable", map[string]any{}); err != nil {
			return nil, err
		}
	}
	if opts.ClearEvents && p.collector != nil {
		p.collector.Clear()
	}

	sub := p.client.SubscribeMatch(maxEventQueue, func(ev Event) bool {
		return sessionMatches(ev, p.sessionID) && navigationEvent(ev.Method, waitUntil == "networkidle")
	})
	defer sub.Close()

	var result struct {
		FrameID   string `json:"frameId"`
		LoaderID  string `json:"loaderId"`
		ErrorText string `json:"errorText"`
	}
	raw, err := p.call(navCtx, timeout, "Page.navigate", map[string]any{"url": rawURL})
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("browser: decode Page.navigate: %w", err)
	}
	nav := &Navigation{URL: rawURL, FrameID: result.FrameID, LoaderID: result.LoaderID, Waited: waitUntil}
	if result.ErrorText != "" {
		return nav, &NavigationError{URL: rawURL, Message: result.ErrorText}
	}
	// A same-document navigation (fragment change) returns no loaderId and
	// fires no lifecycle event, so there is nothing to wait for.
	if waitUntil == "none" || result.LoaderID == "" {
		return nav, nil
	}

	var want string
	switch waitUntil {
	case "domcontentloaded":
		want = "Page.domContentEventFired"
	default:
		want = "Page.loadEventFired"
	}
	if err := waitForEvent(navCtx, sub, p.sessionID, nav.FrameID, want); err != nil {
		return nav, err
	}
	if waitUntil == "networkidle" {
		idle, err := p.waitNetworkIdle(navCtx, sub, 500*time.Millisecond)
		if err != nil {
			return nav, err
		}
		if !idle {
			// The cap fired before the network went quiet: only the load event was awaited.
			nav.Waited = "load"
		}
	}
	return nav, nil
}

func normalizeWaitUntil(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "load":
		return "load", nil
	case "domcontentloaded", "domcontent":
		return "domcontentloaded", nil
	case "networkidle", "networkidle0", "networkidle2":
		return "networkidle", nil
	case "none", "commit":
		return "none", nil
	}
	return "", fmt.Errorf("browser: unsupported waitUntil %q (want load, domcontentloaded, networkidle or none)", value)
}

func validateNavigationURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("browser: invalid URL: %w", err)
	}
	if u.Scheme == "" {
		return fmt.Errorf("browser: invalid URL %q: missing scheme", rawURL)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "file", "data", "about":
		return nil
	case "javascript":
		return fmt.Errorf("browser: refusing javascript: navigation")
	default:
		return fmt.Errorf("browser: unsupported URL scheme %q", u.Scheme)
	}
}

// navigationEvent reports whether Navigate's waiters need method, so console
// and network traffic cannot fill the subscription and evict the awaited event.
func navigationEvent(method string, network bool) bool {
	switch method {
	case "Page.loadEventFired", "Page.domContentEventFired", "Page.frameDetached",
		"Target.detachedFromTarget", "Inspector.detached":
		return true
	case "Network.requestWillBeSent", "Network.responseReceived",
		"Network.loadingFinished", "Network.loadingFailed", "Network.dataReceived":
		return network
	}
	return false
}

func waitForEvent(ctx context.Context, sub *Subscription, sessionID, mainFrameID, method string) error {
	for {
		select {
		case ev := <-sub.Events():
			if sessionDetached(ev, sessionID) {
				return fmt.Errorf("%w while waiting for %s", ErrDetached, method)
			}
			if ev.Method == "Page.frameDetached" && sessionMatches(ev, sessionID) && mainFrameID != "" {
				var params struct {
					FrameID string `json:"frameId"`
				}
				if json.Unmarshal(ev.Params, &params) == nil && params.FrameID == mainFrameID {
					return fmt.Errorf("%w: frame detached while waiting for %s", ErrDetached, method)
				}
			}
			if ev.Method == method && sessionMatches(ev, sessionID) {
				return nil
			}
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("browser: waiting for %s: %w", method, ErrTimeout)
			}
			return ctx.Err()
		case <-sub.client.Done():
			return ErrClosed
		}
	}
}

// networkIdleCap bounds how long Navigate waits for the network to go quiet.
var networkIdleCap = 5 * time.Second

// waitNetworkIdle reports whether the quiet window elapsed; false means the
// networkIdleCap fired first.
func (p *Page) waitNetworkIdle(ctx context.Context, sub *Subscription, quiet time.Duration) (bool, error) {
	timer := time.NewTimer(quiet)
	defer timer.Stop()
	deadline := time.NewTimer(networkIdleCap)
	defer deadline.Stop()
	for {
		select {
		case ev := <-sub.Events():
			switch ev.Method {
			case "Network.requestWillBeSent", "Network.responseReceived",
				"Network.loadingFinished", "Network.loadingFailed",
				"Network.dataReceived":
				if sessionMatches(ev, p.sessionID) {
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(quiet)
				}
			case "Target.detachedFromTarget", "Inspector.detached":
				if sessionDetached(ev, p.sessionID) {
					return false, fmt.Errorf("%w while waiting for network idle", ErrDetached)
				}
			}
		case <-timer.C:
			return true, nil
		case <-deadline.C:
			return false, nil
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return false, fmt.Errorf("browser: waiting for network idle: %w", ErrTimeout)
			}
			return false, ctx.Err()
		case <-sub.client.Done():
			return false, ErrClosed
		}
	}
}

// sessionDetached reports whether ev says the page's own session went away.
// Target.detachedFromTarget names the detached session in its params; other
// sessions (workers, out-of-process frames) are ignored.
func sessionDetached(ev Event, sessionID string) bool {
	switch ev.Method {
	case "Target.detachedFromTarget":
		var params struct {
			SessionID string `json:"sessionId"`
		}
		return json.Unmarshal(ev.Params, &params) == nil && params.SessionID == sessionID
	case "Inspector.detached":
		return sessionMatches(ev, sessionID)
	}
	return false
}

func sessionMatches(ev Event, sessionID string) bool {
	return ev.SessionID == "" || ev.SessionID == sessionID
}

func isDetachedText(text string) bool {
	lower := strings.ToLower(text)
	for _, needle := range []string{
		"detached",
		"target closed",
		"session closed",
		"session with given id not found",
		"no target with given id",
		"cannot find context",
		"inspected target navigated or closed",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// EvalResult is one Runtime.evaluate value.
type EvalResult struct {
	Value               json.RawMessage `json:"value,omitempty"`
	Type                string          `json:"type,omitempty"`
	Description         string          `json:"description,omitempty"`
	UnserializableValue string          `json:"unserializableValue,omitempty"`
}

// String renders the value for tool output. Objects and arrays keep their JSON
// form; strings lose their JSON quotes.
func (r *EvalResult) String() string {
	if r == nil {
		return ""
	}
	if r.Value != nil {
		var text string
		if err := json.Unmarshal(r.Value, &text); err == nil {
			return text
		}
		return string(r.Value)
	}
	if r.UnserializableValue != "" {
		return r.UnserializableValue
	}
	return r.Description
}

// EvalOptions controls Runtime.evaluate. ReturnByValue and AwaitPromise
// default to true.
type EvalOptions struct {
	AwaitPromise  *bool
	ReturnByValue *bool
	UserGesture   bool
	Timeout       time.Duration
}

// Evaluate runs JavaScript in Chrome and returns its value.
func (p *Page) Evaluate(ctx context.Context, expression string, opts EvalOptions) (*EvalResult, error) {
	awaitPromise := true
	if opts.AwaitPromise != nil {
		awaitPromise = *opts.AwaitPromise
	}
	returnByValue := true
	if opts.ReturnByValue != nil {
		returnByValue = *opts.ReturnByValue
	}
	params := map[string]any{
		"expression":    expression,
		"awaitPromise":  awaitPromise,
		"returnByValue": returnByValue,
		"userGesture":   opts.UserGesture,
	}
	raw, err := p.call(ctx, opts.Timeout, "Runtime.evaluate", params)
	if err != nil {
		return nil, err
	}
	var response struct {
		Result           EvalResult `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Line      int    `json:"lineNumber"`
			Column    int    `json:"columnNumber"`
			URL       string `json:"url"`
			Exception *struct {
				Description string          `json:"description"`
				Value       json.RawMessage `json:"value"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, fmt.Errorf("browser: decode Runtime.evaluate: %w", err)
	}
	if response.ExceptionDetails != nil {
		details := response.ExceptionDetails
		evalErr := &EvaluateError{Text: details.Text, URL: details.URL, Line: details.Line, Column: details.Column}
		if details.Exception != nil {
			evalErr.Description = details.Exception.Description
			if evalErr.Description == "" && details.Exception.Value != nil {
				evalErr.Description = string(details.Exception.Value)
			}
		}
		return nil, evalErr
	}
	return &response.Result, nil
}
