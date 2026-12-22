package browser

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	defaultConsoleLimit = 256
	defaultNetworkLimit = 256
	maxNetworkPending   = 512
	maxConsoleText      = 8 << 10
)

// ConsoleEntry is one console message, log entry or uncaught exception.
type ConsoleEntry struct {
	TargetID  string    `json:"targetId,omitempty"`
	SessionID string    `json:"sessionId,omitempty"`
	Source    string    `json:"source"` // console | log | exception
	Level     string    `json:"level"`
	Text      string    `json:"text"`
	URL       string    `json:"url,omitempty"`
	Line      int       `json:"line,omitempty"`
	Column    int       `json:"column,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// NetworkEntry is one failed request or error response. Request bodies,
// headers and credentials are never recorded.
type NetworkEntry struct {
	TargetID  string    `json:"targetId,omitempty"`
	SessionID string    `json:"sessionId,omitempty"`
	RequestID string    `json:"requestId"`
	URL       string    `json:"url"`
	Method    string    `json:"method,omitempty"`
	Type      string    `json:"type,omitempty"`
	Status    int       `json:"status,omitempty"`
	ErrorText string    `json:"errorText,omitempty"`
	Failed    bool      `json:"failed"`
	Timestamp time.Time `json:"timestamp"`
}

// CollectorOptions bounds the ring buffers.
type CollectorOptions struct {
	ConsoleLimit int
	NetworkLimit int
	// KeepQuery keeps URL query strings in recorded network entries. Default
	// false so tokens in URLs are not logged.
	KeepQuery bool
}

// Collector captures console and failed-network events in bounded rings.
type Collector struct {
	client *Client
	sinkID int
	opts   CollectorOptions

	mu      sync.Mutex
	console *eventRing[ConsoleEntry]
	network *eventRing[NetworkEntry]
	pending map[string]networkMeta
	order   []string
}

type networkMeta struct {
	requestID string
	targetID  string
	sessionID string
	url       string
	method    string
	kind      string
}

// eventRing is a fixed-capacity ring with oldest-first snapshots.
type eventRing[T any] struct {
	items []T
	start int
	size  int
}

func newEventRing[T any](limit int) *eventRing[T] {
	if limit <= 0 {
		limit = defaultConsoleLimit
	}
	return &eventRing[T]{items: make([]T, limit)}
}

func (r *eventRing[T]) push(value T) {
	if len(r.items) == 0 {
		return
	}
	if r.size < len(r.items) {
		r.items[(r.start+r.size)%len(r.items)] = value
		r.size++
		return
	}
	r.items[r.start] = value
	r.start = (r.start + 1) % len(r.items)
}

func (r *eventRing[T]) snapshot() []T {
	out := make([]T, 0, r.size)
	for i := range r.size {
		out = append(out, r.items[(r.start+i)%len(r.items)])
	}
	return out
}

// take removes the entries match accepts and returns them, keeping the rest.
func (r *eventRing[T]) take(match func(T) bool) []T {
	all := r.snapshot()
	r.clear()
	taken := make([]T, 0, len(all))
	for _, value := range all {
		if match(value) {
			taken = append(taken, value)
		} else {
			r.push(value)
		}
	}
	return taken
}

func (r *eventRing[T]) clear() {
	r.start = 0
	r.size = 0
}

// NewCollector subscribes to a client's event stream.
func NewCollector(client *Client, opts CollectorOptions) *Collector {
	if opts.ConsoleLimit <= 0 {
		opts.ConsoleLimit = defaultConsoleLimit
	}
	if opts.NetworkLimit <= 0 {
		opts.NetworkLimit = defaultNetworkLimit
	}
	collector := &Collector{
		client:  client,
		opts:    opts,
		console: newEventRing[ConsoleEntry](opts.ConsoleLimit),
		network: newEventRing[NetworkEntry](opts.NetworkLimit),
		pending: make(map[string]networkMeta),
	}
	if client != nil {
		collector.sinkID = client.AddSink(collector.Handle)
	}
	return collector
}

// Close removes the collector from the client.
func (c *Collector) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	client := c.client
	c.client = nil
	c.mu.Unlock()
	if client != nil {
		client.RemoveSink(c.sinkID)
	}
}

// Clear drops buffered console and network entries.
func (c *Collector) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.console.clear()
	c.network.clear()
	c.mu.Unlock()
}

// Console returns buffered console entries, optionally filtered by target.
func (c *Collector) Console(targetID string) []ConsoleEntry {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	entries := c.console.snapshot()
	c.mu.Unlock()
	if targetID == "" {
		return entries
	}
	filtered := entries[:0]
	for _, entry := range entries {
		if entry.TargetID == targetID {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

// Network returns buffered failed network entries, optionally filtered by
// target.
func (c *Collector) Network(targetID string) []NetworkEntry {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	entries := c.network.snapshot()
	c.mu.Unlock()
	if targetID == "" {
		return entries
	}
	filtered := entries[:0]
	for _, entry := range entries {
		if entry.TargetID == targetID {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

// TakeConsole returns and removes the console entries of targetID (all
// targets when empty) under one lock, so no entry is cleared unseen. It takes
// the oldest ones whose JSON array fits in maxBytes and keeps the rest.
func (c *Collector) TakeConsole(targetID string, maxBytes int) []ConsoleEntry {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.console.take(fitting(targetID, maxBytes, func(entry ConsoleEntry) string { return entry.TargetID }))
}

// TakeNetwork is TakeConsole for failed network entries.
func (c *Collector) TakeNetwork(targetID string, maxBytes int) []NetworkEntry {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.network.take(fitting(targetID, maxBytes, func(entry NetworkEntry) string { return entry.TargetID }))
}

// fitting accepts targetID's entries in order until their JSON array would
// exceed maxBytes, and none after that.
func fitting[T any](targetID string, maxBytes int, targetOf func(T) string) func(T) bool {
	size, full := 1, false // "["
	return func(entry T) bool {
		if full || targetID != "" && targetOf(entry) != targetID {
			return false
		}
		raw, err := json.Marshal(entry)
		size += len(raw) + 1 // and "," or "]"
		full = err != nil || size > maxBytes
		return !full
	}
}

// Handle consumes one CDP event.
func (c *Collector) Handle(ev Event) {
	if c == nil || len(ev.Params) == 0 {
		return
	}
	targetID := ""
	c.mu.Lock()
	client := c.client
	c.mu.Unlock()
	if client != nil {
		targetID = client.TargetIDForSession(ev.SessionID)
	}
	switch ev.Method {
	case "Runtime.consoleAPICalled":
		c.handleConsole(ev, targetID)
	case "Runtime.exceptionThrown":
		c.handleException(ev, targetID)
	case "Log.entryAdded":
		c.handleLog(ev, targetID)
	case "Network.requestWillBeSent":
		c.handleRequest(ev, targetID)
	case "Network.responseReceived":
		c.handleResponse(ev, targetID)
	case "Network.loadingFailed":
		c.handleFailed(ev, targetID)
	case "Network.loadingFinished":
		c.handleFinished(ev)
	}
}

func (c *Collector) handleConsole(ev Event, targetID string) {
	var params struct {
		Type      string            `json:"type"`
		Args      []json.RawMessage `json:"args"`
		Timestamp float64           `json:"timestamp"`
	}
	if json.Unmarshal(ev.Params, &params) != nil {
		return
	}
	parts := make([]string, 0, len(params.Args))
	for _, arg := range params.Args {
		parts = append(parts, consoleArgument(arg))
	}
	entry := ConsoleEntry{
		TargetID:  targetID,
		SessionID: ev.SessionID,
		Source:    "console",
		Level:     params.Type,
		Text:      truncateText(strings.Join(parts, " "), maxConsoleText),
		Timestamp: cdpTimestamp(params.Timestamp, ev.Time),
	}
	c.pushConsole(entry)
}

func consoleArgument(raw json.RawMessage) string {
	var arg struct {
		Type                string          `json:"type"`
		Value               json.RawMessage `json:"value"`
		Description         string          `json:"description"`
		UnserializableValue string          `json:"unserializableValue"`
	}
	if json.Unmarshal(raw, &arg) != nil {
		return truncateText(string(raw), 2048)
	}
	if arg.UnserializableValue != "" {
		return arg.UnserializableValue
	}
	if arg.Value != nil {
		var text string
		if json.Unmarshal(arg.Value, &text) == nil {
			return text
		}
		return string(arg.Value)
	}
	if arg.Description != "" {
		return arg.Description
	}
	return arg.Type
}

func (c *Collector) handleException(ev Event, targetID string) {
	var params struct {
		Timestamp        float64 `json:"timestamp"`
		ExceptionDetails struct {
			Text      string `json:"text"`
			URL       string `json:"url"`
			Line      int    `json:"lineNumber"`
			Column    int    `json:"columnNumber"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if json.Unmarshal(ev.Params, &params) != nil {
		return
	}
	text := params.ExceptionDetails.Text
	if params.ExceptionDetails.Exception != nil && params.ExceptionDetails.Exception.Description != "" {
		text = params.ExceptionDetails.Exception.Description
	}
	c.pushConsole(ConsoleEntry{
		TargetID:  targetID,
		SessionID: ev.SessionID,
		Source:    "exception",
		Level:     "error",
		Text:      truncateText(text, maxConsoleText),
		URL:       redactURL(params.ExceptionDetails.URL, false),
		Line:      params.ExceptionDetails.Line,
		Column:    params.ExceptionDetails.Column,
		Timestamp: cdpTimestamp(params.Timestamp, ev.Time),
	})
}

func (c *Collector) handleLog(ev Event, targetID string) {
	var params struct {
		Entry struct {
			Source    string  `json:"source"`
			Level     string  `json:"level"`
			Text      string  `json:"text"`
			URL       string  `json:"url"`
			Line      int     `json:"lineNumber"`
			Timestamp float64 `json:"timestamp"`
		} `json:"entry"`
	}
	if json.Unmarshal(ev.Params, &params) != nil {
		return
	}
	c.pushConsole(ConsoleEntry{
		TargetID:  targetID,
		SessionID: ev.SessionID,
		Source:    "log",
		Level:     params.Entry.Level,
		Text:      truncateText(params.Entry.Text, maxConsoleText),
		URL:       redactURL(params.Entry.URL, false),
		Line:      params.Entry.Line,
		Timestamp: cdpTimestamp(params.Entry.Timestamp, ev.Time),
	})
}

func (c *Collector) handleRequest(ev Event, targetID string) {
	var params struct {
		RequestID string `json:"requestId"`
		Type      string `json:"type"`
		Request   struct {
			URL    string `json:"url"`
			Method string `json:"method"`
		} `json:"request"`
	}
	if json.Unmarshal(ev.Params, &params) != nil || params.RequestID == "" {
		return
	}
	meta := networkMeta{
		requestID: params.RequestID,
		targetID:  targetID,
		sessionID: ev.SessionID,
		url:       redactURL(params.Request.URL, c.opts.KeepQuery),
		method:    params.Request.Method,
		kind:      params.Type,
	}
	key := pendingKey(ev.SessionID, params.RequestID)
	c.mu.Lock()
	if _, exists := c.pending[key]; !exists {
		c.order = append(c.order, key)
		if len(c.order) > maxNetworkPending {
			oldest := c.order[0]
			c.order = c.order[1:]
			delete(c.pending, oldest)
		}
	}
	c.pending[key] = meta
	c.mu.Unlock()
}

func (c *Collector) handleResponse(ev Event, targetID string) {
	var params struct {
		RequestID string `json:"requestId"`
		Type      string `json:"type"`
		Response  struct {
			URL        string `json:"url"`
			Status     int    `json:"status"`
			StatusText string `json:"statusText"`
		} `json:"response"`
	}
	if json.Unmarshal(ev.Params, &params) != nil {
		return
	}
	if params.Response.Status < 400 {
		return
	}
	meta := c.takePending(ev.SessionID, params.RequestID)
	if meta.targetID == "" {
		meta.targetID = targetID
	}
	if meta.url == "" {
		meta.url = redactURL(params.Response.URL, c.opts.KeepQuery)
	}
	errorText := fmt.Sprintf("HTTP %d", params.Response.Status)
	if params.Response.StatusText != "" {
		errorText += " " + params.Response.StatusText
	}
	c.pushNetwork(NetworkEntry{
		TargetID:  meta.targetID,
		SessionID: ev.SessionID,
		RequestID: params.RequestID,
		URL:       meta.url,
		Method:    meta.method,
		Type:      firstNonEmpty(meta.kind, params.Type),
		Status:    params.Response.Status,
		ErrorText: errorText,
		Failed:    true,
		Timestamp: ev.Time,
	})
}

func (c *Collector) handleFailed(ev Event, targetID string) {
	var params struct {
		RequestID     string `json:"requestId"`
		Type          string `json:"type"`
		ErrorText     string `json:"errorText"`
		Canceled      bool   `json:"canceled"`
		BlockedReason string `json:"blockedReason"`
	}
	if json.Unmarshal(ev.Params, &params) != nil {
		return
	}
	meta := c.takePending(ev.SessionID, params.RequestID)
	// A cancelled request (navigation, abort) is not a failure worth a ring slot.
	if params.Canceled {
		return
	}
	if meta.targetID == "" {
		meta.targetID = targetID
	}
	errorText := params.ErrorText
	if errorText == "" && params.BlockedReason != "" {
		errorText = "blocked: " + params.BlockedReason
	}
	c.pushNetwork(NetworkEntry{
		TargetID:  meta.targetID,
		SessionID: ev.SessionID,
		RequestID: params.RequestID,
		URL:       meta.url,
		Method:    meta.method,
		Type:      firstNonEmpty(meta.kind, params.Type),
		ErrorText: truncateText(errorText, 2048),
		Failed:    true,
		Timestamp: ev.Time,
	})
}

func (c *Collector) handleFinished(ev Event) {
	var params struct {
		RequestID string `json:"requestId"`
	}
	if json.Unmarshal(ev.Params, &params) != nil {
		return
	}
	c.takePending(ev.SessionID, params.RequestID)
}

// pendingKey scopes a request id to its session: ids are not guaranteed unique
// across sessions.
func pendingKey(sessionID, requestID string) string {
	return sessionID + "\x00" + requestID
}

func (c *Collector) takePending(sessionID, requestID string) networkMeta {
	key := pendingKey(sessionID, requestID)
	c.mu.Lock()
	meta, ok := c.pending[key]
	if ok {
		delete(c.pending, key)
		for i, id := range c.order {
			if id == key {
				c.order = append(c.order[:i], c.order[i+1:]...)
				break
			}
		}
	}
	c.mu.Unlock()
	return meta
}

func (c *Collector) pushConsole(entry ConsoleEntry) {
	c.mu.Lock()
	c.console.push(entry)
	c.mu.Unlock()
}

func (c *Collector) pushNetwork(entry NetworkEntry) {
	c.mu.Lock()
	c.network.push(entry)
	c.mu.Unlock()
}

func cdpTimestamp(value float64, fallback time.Time) time.Time {
	if value <= 0 {
		if fallback.IsZero() {
			return time.Now()
		}
		return fallback
	}
	var nanos int64
	if value > 1e12 {
		nanos = int64(value) * int64(time.Millisecond)
	} else {
		nanos = int64(value * float64(time.Second))
	}
	return time.Unix(0, nanos)
}

func redactURL(raw string, keepQuery bool) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		if keepQuery {
			return truncateText(raw, 4096)
		}
		if cut := strings.IndexAny(raw, "?#"); cut >= 0 {
			return truncateText(raw[:cut], 4096)
		}
		return truncateText(raw, 4096)
	}
	u.User = nil
	if !keepQuery {
		u.RawQuery = ""
		u.Fragment = ""
	}
	return truncateText(u.String(), 4096)
}

func truncateText(text string, max int) string {
	cut, _ := truncateUTF8(text, max)
	return cut
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
