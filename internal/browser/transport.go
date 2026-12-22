package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultCallTimeout bounds one CDP command when the caller supplies no
// deadline.
const DefaultCallTimeout = 30 * time.Second

// maxEventQueue and maxEventQueueBytes bound CDP events buffered for local
// sinks by count and by payload size. When a slow sink cannot keep up events
// are dropped and counted, never queued without bound.
const (
	maxEventQueue      = 4096
	maxEventQueueBytes = 64 << 20
)

var (
	// ErrClosed reports a CDP connection that was closed locally or remotely.
	ErrClosed = errors.New("browser: CDP connection closed")
	// ErrProtocol reports a frame that is not a valid CDP envelope.
	ErrProtocol = errors.New("browser: malformed CDP message")
	// ErrResponseTooLarge reports a CDP response over the message cap. Only
	// that call fails; the connection stays open.
	ErrResponseTooLarge = errors.New("browser: CDP response too large")
	// ErrTimeout reports a CDP call that exhausted its deadline.
	ErrTimeout = errors.New("browser: CDP call timed out")
	// ErrNoBrowserWebSocket reports discovery without a browser debugger URL.
	ErrNoBrowserWebSocket = errors.New("browser: no browser webSocketDebuggerUrl")
)

// errMessageTooLarge is returned by wsConn.ReadMessage, with the message's
// leading bytes, for a message it discarded for exceeding the size cap.
var errMessageTooLarge = errors.New("websocket: message too large")

// responseIDPattern finds the id of a CDP response in a message prefix.
var responseIDPattern = regexp.MustCompile(`^\s*\{\s*"id"\s*:\s*(\d+)`)

// CDPError is a protocol-level error returned by Chrome for one command.
type CDPError struct {
	Code    int
	Message string
	Method  string
}

func (e *CDPError) Error() string {
	if e.Method == "" {
		return fmt.Sprintf("browser: CDP error %d: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("browser: %s: CDP error %d: %s", e.Method, e.Code, e.Message)
}

// Event is one CDP event pushed by the browser or a page session.
type Event struct {
	Method    string
	SessionID string
	Params    json.RawMessage
	Time      time.Time
}

// Discovery is the result of /json/version and /json/list.
type Discovery struct {
	Endpoint string
	Version  Version
	Targets  []TargetInfo
}

// Version is the /json/version payload.
type Version struct {
	Browser              string `json:"Browser"`
	ProtocolVersion      string `json:"Protocol-Version"`
	UserAgent            string `json:"User-Agent"`
	V8Version            string `json:"V8-Version"`
	WebKitVersion        string `json:"WebKit-Version"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// TargetInfo is one CDP discovery target.
type TargetInfo struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	Description          string `json:"description,omitempty"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl,omitempty"`
}

// DiscoverWithClient queries /json/version and /json/list on an HTTP CDP
// endpoint; a nil client uses a 5-second timeout.
func DiscoverWithClient(ctx context.Context, endpoint string, client *http.Client) (*Discovery, error) {
	normalized, err := normalizeEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	version, err := fetchVersion(ctx, client, normalized)
	if err != nil {
		return nil, err
	}
	targets, err := fetchTargets(ctx, client, normalized)
	if err != nil {
		return nil, err
	}
	return &Discovery{Endpoint: normalized, Version: *version, Targets: targets}, nil
}

// ConnectOptions selects the discovery endpoint and optional browser
// WebSocket override.
type ConnectOptions struct {
	Endpoint            string
	BrowserWebSocketURL string
	HTTPClient          *http.Client
	Timeout             time.Duration
}

// Connect discovers the browser, then attaches the browser-level WebSocket.
func Connect(ctx context.Context, opts ConnectOptions) (*Client, *Discovery, error) {
	discovery, err := DiscoverWithClient(ctx, opts.Endpoint, opts.HTTPClient)
	if err != nil {
		return nil, nil, err
	}
	wsURL := opts.BrowserWebSocketURL
	if wsURL == "" {
		wsURL = discovery.Version.WebSocketDebuggerURL
	}
	if wsURL == "" {
		return nil, discovery, ErrNoBrowserWebSocket
	}
	client, err := Dial(ctx, wsURL)
	if err != nil {
		return nil, discovery, err
	}
	client.endpoint = discovery.Endpoint
	if opts.Timeout > 0 {
		client.timeout = opts.Timeout
	}
	return client, discovery, nil
}

type pendingCall struct {
	ch     chan callResult
	method string
}

type callResult struct {
	result json.RawMessage
	err    error
}

// Client is one browser-level CDP WebSocket. Commands are correlated by id;
// events are delivered to registered sinks through a bounded queue.
type Client struct {
	endpoint string
	conn     wsConn
	timeout  time.Duration

	mu       sync.Mutex
	nextID   int
	pending  map[int]*pendingCall
	closed   bool
	closeErr error

	writeMu sync.Mutex
	done    chan struct{}
	once    sync.Once

	eventsIn    chan Event
	queuedBytes atomic.Int64
	dropped     atomic.Int64

	sinksMu  sync.RWMutex
	sinks    map[int]func(Event)
	nextSink int

	sessionsMu     sync.RWMutex
	sessionTargets map[string]string
	dialogs        map[string]*Dialog // page sessions; nil when none is open
}

// Dial attaches to an existing browser or page WebSocket URL.
func Dial(ctx context.Context, wsURL string) (*Client, error) {
	conn, err := dialWS(ctx, wsURL)
	if err != nil {
		return nil, fmt.Errorf("browser: attach CDP websocket: %w", err)
	}
	c := &Client{
		conn:           conn,
		timeout:        DefaultCallTimeout,
		pending:        make(map[int]*pendingCall),
		done:           make(chan struct{}),
		eventsIn:       make(chan Event, maxEventQueue),
		sinks:          make(map[int]func(Event)),
		sessionTargets: make(map[string]string),
		dialogs:        make(map[string]*Dialog),
	}
	go c.dispatchLoop()
	go c.readLoop()
	return c, nil
}

func (c *Client) Endpoint() string { return c.endpoint }

// SetCallTimeout changes the default per-command deadline.
func (c *Client) SetCallTimeout(timeout time.Duration) {
	if timeout > 0 {
		c.mu.Lock()
		c.timeout = timeout
		c.mu.Unlock()
	}
}

// Done closes when the connection fails or is closed.
func (c *Client) Done() <-chan struct{} { return c.done }

// DroppedEvents counts events discarded because the sink queue was full.
func (c *Client) DroppedEvents() int64 { return c.dropped.Load() }

// Close closes the WebSocket. Pending calls return ErrClosed.
func (c *Client) Close() error {
	c.conn.Close()
	c.fail(ErrClosed)
	return nil
}

func (c *Client) fail(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.closeErr = err
		pending := c.pending
		c.pending = make(map[int]*pendingCall)
		c.mu.Unlock()
		for _, call := range pending {
			select {
			case call.ch <- callResult{err: err}:
			default:
			}
		}
		close(c.done)
		_ = c.conn.Close()
	})
}

func (c *Client) readLoop() {
	for {
		payload, err := c.conn.ReadMessage()
		if errors.Is(err, errMessageTooLarge) {
			c.failOversized(payload)
			continue
		}
		if err != nil {
			c.fail(fmt.Errorf("%w: %v", ErrClosed, err))
			return
		}
		var envelope struct {
			ID        int             `json:"id"`
			Method    string          `json:"method"`
			SessionID string          `json:"sessionId"`
			Params    json.RawMessage `json:"params"`
			Result    json.RawMessage `json:"result"`
			Error     *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(payload, &envelope); err != nil {
			c.fail(fmt.Errorf("%w: %v", ErrProtocol, err))
			return
		}
		if envelope.ID != 0 {
			c.mu.Lock()
			call := c.pending[envelope.ID]
			delete(c.pending, envelope.ID)
			c.mu.Unlock()
			if call == nil {
				continue
			}
			result := callResult{result: cloneRaw(envelope.Result)}
			if envelope.Error != nil {
				result.err = &CDPError{Code: envelope.Error.Code, Message: envelope.Error.Message, Method: call.method}
			}
			select {
			case call.ch <- result:
			default:
			}
			continue
		}
		if envelope.Method == "" {
			c.fail(fmt.Errorf("%w: frame without id or method", ErrProtocol))
			return
		}
		c.enqueue(Event{
			Method:    envelope.Method,
			SessionID: envelope.SessionID,
			Params:    cloneRaw(envelope.Params),
			Time:      time.Now(),
		})
	}
}

// failOversized fails the one call whose response was discarded for its size.
// A message without a recognisable id (an event) is counted as dropped.
func (c *Client) failOversized(prefix []byte) {
	match := responseIDPattern.FindSubmatch(prefix)
	if match == nil {
		c.dropped.Add(1)
		return
	}
	id, err := strconv.Atoi(string(match[1]))
	if err != nil {
		c.dropped.Add(1)
		return
	}
	c.mu.Lock()
	call := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if call == nil {
		return
	}
	select {
	case call.ch <- callResult{err: fmt.Errorf("%w: %s", ErrResponseTooLarge, call.method)}:
	default:
	}
}

func cloneRaw(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	out := make([]byte, len(raw))
	copy(out, raw)
	return out
}

func (c *Client) enqueue(ev Event) {
	size := int64(len(ev.Params))
	if c.queuedBytes.Add(size) > maxEventQueueBytes {
		c.queuedBytes.Add(-size)
		c.dropped.Add(1)
		return
	}
	select {
	case c.eventsIn <- ev:
	default:
		c.queuedBytes.Add(-size)
		c.dropped.Add(1)
	}
}

func (c *Client) dispatchLoop() {
	for {
		select {
		case ev := <-c.eventsIn:
			c.queuedBytes.Add(-int64(len(ev.Params)))
			c.dispatch(ev)
		case <-c.done:
			// eventsIn is never closed because readLoop may still enqueue.
			for {
				select {
				case ev := <-c.eventsIn:
					c.queuedBytes.Add(-int64(len(ev.Params)))
					c.dispatch(ev)
				default:
					return
				}
			}
		}
	}
}

func (c *Client) dispatch(ev Event) {
	c.trackDialog(ev) // before the sinks, so a waiter woken by ev sees it
	c.sinksMu.RLock()
	sinks := make([]func(Event), 0, len(c.sinks))
	for _, sink := range c.sinks {
		sinks = append(sinks, sink)
	}
	c.sinksMu.RUnlock()
	for _, sink := range sinks {
		sink(ev)
	}
	// A session Chrome detaches on its own is gone; sinks have already seen
	// the events that still named it.
	switch ev.Method {
	case "Target.detachedFromTarget":
		var params struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(ev.Params, &params) == nil && params.SessionID != "" {
			c.clearSessionTarget(params.SessionID)
		}
	case "Inspector.detached":
		if ev.SessionID != "" {
			c.clearSessionTarget(ev.SessionID)
		}
	}
}

// AddSink registers an event callback and returns its id.
func (c *Client) AddSink(sink func(Event)) int {
	c.sinksMu.Lock()
	id := c.nextSink
	c.nextSink++
	c.sinks[id] = sink
	c.sinksMu.Unlock()
	return id
}

// RemoveSink unregisters a callback.
func (c *Client) RemoveSink(id int) {
	c.sinksMu.Lock()
	delete(c.sinks, id)
	c.sinksMu.Unlock()
}

// Subscription is a filtered event stream for one waiter.
type Subscription struct {
	ch     chan Event
	client *Client
	id     int
	once   sync.Once
}

// Subscribe returns a bounded event subscription. Events are dropped when the
// subscription buffer is full.
func (c *Client) Subscribe(buffer int) *Subscription {
	return c.SubscribeMatch(buffer, nil)
}

// SubscribeMatch is Subscribe with a predicate evaluated before buffering, so
// a noisy domain cannot evict the events a waiter needs.
func (c *Client) SubscribeMatch(buffer int, match func(Event) bool) *Subscription {
	if buffer <= 0 {
		buffer = 64
	}
	sub := &Subscription{ch: make(chan Event, buffer), client: c}
	sub.id = c.AddSink(func(ev Event) {
		if match != nil && !match(ev) {
			return
		}
		select {
		case sub.ch <- ev:
		default:
		}
	})
	return sub
}

// Events receives matched CDP events.
func (s *Subscription) Events() <-chan Event { return s.ch }

// Close unregisters the subscription.
func (s *Subscription) Close() {
	s.once.Do(func() { s.client.RemoveSink(s.id) })
}

func (c *Client) sessionTarget(sessionID string) string {
	c.sessionsMu.RLock()
	defer c.sessionsMu.RUnlock()
	return c.sessionTargets[sessionID]
}

func (c *Client) setSessionTarget(sessionID, targetID string) {
	if sessionID == "" {
		return
	}
	c.sessionsMu.Lock()
	c.sessionTargets[sessionID] = targetID
	c.sessionsMu.Unlock()
}

func (c *Client) clearSessionTarget(sessionID string) {
	c.sessionsMu.Lock()
	delete(c.sessionTargets, sessionID)
	delete(c.dialogs, sessionID)
	c.sessionsMu.Unlock()
}

// TargetIDForSession maps a flattened CDP session id to its target id.
func (c *Client) TargetIDForSession(sessionID string) string {
	return c.sessionTarget(sessionID)
}

// Call sends one command and returns its raw result.
func (c *Client) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return c.CallTimeout(ctx, 0, method, params)
}

// CallSession sends one command in a flattened page session.
func (c *Client) CallSession(ctx context.Context, sessionID, method string, params any) (json.RawMessage, error) {
	return c.call(ctx, sessionID, method, params, 0)
}

// CallTimeout sends one command with an explicit deadline.
func (c *Client) CallTimeout(ctx context.Context, timeout time.Duration, method string, params any) (json.RawMessage, error) {
	return c.call(ctx, "", method, params, timeout)
}

// CallInto sends one command and decodes its result into out.
func (c *Client) CallInto(ctx context.Context, method string, params, out any) error {
	raw, err := c.Call(ctx, method, params)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if len(raw) == 0 {
		return fmt.Errorf("browser: %s returned no result", method)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("browser: decode %s result: %w", method, err)
	}
	return nil
}

// CallSessionInto sends one flattened page command and decodes its result.
func (c *Client) CallSessionInto(ctx context.Context, sessionID, method string, params, out any) error {
	raw, err := c.CallSession(ctx, sessionID, method, params)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if len(raw) == 0 {
		return fmt.Errorf("browser: %s returned no result", method)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("browser: decode %s result: %w", method, err)
	}
	return nil
}

func (c *Client) call(ctx context.Context, sessionID, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	c.mu.Lock()
	if c.closed {
		err := c.closeErr
		c.mu.Unlock()
		if err == nil {
			err = ErrClosed
		}
		return nil, err
	}
	c.nextID++
	id := c.nextID
	if timeout <= 0 {
		timeout = c.timeout
	}
	c.mu.Unlock()

	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	if params == nil {
		params = map[string]any{}
	}
	envelope := struct {
		ID        int    `json:"id"`
		Method    string `json:"method"`
		Params    any    `json:"params"`
		SessionID string `json:"sessionId,omitempty"`
	}{ID: id, Method: method, Params: params, SessionID: sessionID}
	payload, err := json.Marshal(envelope)
	if err != nil {
		return nil, fmt.Errorf("browser: encode %s: %w", method, err)
	}

	call := &pendingCall{ch: make(chan callResult, 1), method: method}
	c.mu.Lock()
	if c.closed {
		err := c.closeErr
		c.mu.Unlock()
		if err == nil {
			err = ErrClosed
		}
		return nil, err
	}
	c.pending[id] = call
	c.mu.Unlock()

	c.writeMu.Lock()
	err = c.conn.WriteText(payload)
	c.writeMu.Unlock()
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		c.fail(fmt.Errorf("%w: write %s: %v", ErrClosed, method, err))
		return nil, fmt.Errorf("browser: write %s: %w", method, err)
	}

	select {
	case res := <-call.ch:
		return res.result, res.err
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("browser: %s: %w after %s", method, ErrTimeout, timeout)
		}
		return nil, fmt.Errorf("browser: %s: %w", method, ctx.Err())
	case <-c.done:
		c.mu.Lock()
		err := c.closeErr
		c.mu.Unlock()
		if err == nil {
			err = ErrClosed
		}
		return nil, fmt.Errorf("browser: %s: %w", method, err)
	}
}

// ListTargets returns the live page targets through Target.getTargets.
func (c *Client) ListTargets(ctx context.Context) ([]TargetInfo, error) {
	var result struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
			Title    string `json:"title"`
			URL      string `json:"url"`
			Attached bool   `json:"attached"`
		} `json:"targetInfos"`
	}
	if err := c.CallInto(ctx, "Target.getTargets", map[string]any{}, &result); err != nil {
		return nil, err
	}
	targets := make([]TargetInfo, 0, len(result.TargetInfos))
	for _, target := range result.TargetInfos {
		targets = append(targets, TargetInfo{
			ID: target.TargetID, Type: target.Type, Title: target.Title, URL: target.URL,
		})
	}
	return targets, nil
}

// CreateTarget opens a background tab. The caller owns it until it is closed
// or recorded as the managed tab.
func (c *Client) CreateTarget(ctx context.Context, url string) (TargetInfo, error) {
	if url == "" {
		url = "about:blank"
	}
	var result struct {
		TargetID string `json:"targetId"`
	}
	params := map[string]any{"url": url, "background": true}
	if err := c.CallInto(ctx, "Target.createTarget", params, &result); err != nil {
		return TargetInfo{}, err
	}
	if result.TargetID == "" {
		return TargetInfo{}, fmt.Errorf("browser: Target.createTarget returned no targetId")
	}
	return TargetInfo{ID: result.TargetID, Type: "page", URL: url}, nil
}

// CloseTarget closes one tab by target id.
func (c *Client) CloseTarget(ctx context.Context, targetID string) error {
	if targetID == "" {
		return fmt.Errorf("browser: close target: empty target id")
	}
	params := map[string]any{"targetId": targetID}
	var result struct {
		Success bool `json:"success"`
	}
	if err := c.CallInto(ctx, "Target.closeTarget", params, &result); err != nil {
		return err
	}
	if !result.Success {
		return fmt.Errorf("browser: close target %s: Chrome reported failure", targetID)
	}
	return nil
}
