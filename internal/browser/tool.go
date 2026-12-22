package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/tools"
)

// browserToolSchema is the public argument contract of the browser tool.
const browserToolSchema = `{
  "type": "object",
  "properties": {
    "op": {
      "type": "string",
      "enum": ["navigate", "evaluate", "click", "type", "read", "screenshot", "console", "network", "close", "dialog"],
      "description": "Operation to run in the managed Chrome tab."
    },
    "url": {"type": "string", "description": "URL for navigate (http, https, file, data or about)."},
    "expression": {"type": "string", "description": "JavaScript expression for evaluate; awaited and returned by value."},
    "selector": {"type": "string", "description": "CSS selector for click, type, read or an element screenshot."},
    "text": {"type": "string", "description": "Text inserted by type, or the answer to a prompt dialog."},
    "accept": {"type": "boolean", "description": "For dialog: accept (true) or dismiss (false) the open confirm or prompt. alert and beforeunload are accepted automatically."},
    "keys": {"type": "string", "description": "Key chord for type submission, for example Enter or Control+A."},
    "button": {"type": "string", "enum": ["left", "right", "middle"], "description": "Mouse button for click."},
    "clickCount": {"type": "integer", "minimum": 1, "maximum": 3, "description": "Click count for click."},
    "clear": {"type": "boolean", "description": "Clear the field before typing, or remove the console/network entries this read returns (remaining counts the rest)."},
    "submit": {"type": "boolean", "description": "Press Enter after typing."},
    "waitUntil": {"type": "string", "enum": ["load", "domcontentloaded", "networkidle", "none"], "description": "Navigation lifecycle event to await."},
    "timeoutMs": {"type": "integer", "minimum": 1, "maximum": 300000, "description": "Operation timeout in milliseconds (default 30000)."},
    "fullPage": {"type": "boolean", "description": "Capture the full page instead of the viewport."},
    "format": {"type": "string", "enum": ["png", "jpeg"], "description": "Screenshot format."},
    "quality": {"type": "integer", "minimum": 1, "maximum": 100, "description": "JPEG quality."},
    "maxBytes": {"type": "integer", "minimum": 1, "description": "Output cap for read, console, network or screenshot."},
    "clearEvents": {"type": "boolean", "description": "Clear console and network buffers when navigating."},
    "targetId": {"type": "string", "description": "Explicit CDP target id to adopt instead of the managed tab."}
  },
  "required": ["op"],
  "additionalProperties": false
}`

type browserArgs struct {
	Op          string `json:"op"`
	URL         string `json:"url"`
	Expression  string `json:"expression"`
	Selector    string `json:"selector"`
	Text        string `json:"text"`
	Keys        string `json:"keys"`
	Button      string `json:"button"`
	ClickCount  int    `json:"clickCount"`
	Clear       bool   `json:"clear"`
	Submit      bool   `json:"submit"`
	WaitUntil   string `json:"waitUntil"`
	TimeoutMs   int    `json:"timeoutMs"`
	FullPage    bool   `json:"fullPage"`
	Format      string `json:"format"`
	Quality     int    `json:"quality"`
	MaxBytes    int    `json:"maxBytes"`
	ClearEvents bool   `json:"clearEvents"`
	TargetID    string `json:"targetId"`
	Accept      *bool  `json:"accept"`
}

func (a browserArgs) timeout() time.Duration {
	if a.TimeoutMs <= 0 {
		return 30 * time.Second
	}
	return time.Duration(a.TimeoutMs) * time.Millisecond
}

// BrowserTool is the native browser tool handler. One instance owns a CDP
// connection, the managed tab it adopts and any temporary tabs it creates.
type BrowserTool struct {
	mu        sync.Mutex
	settings  *Settings
	client    *Client
	collector *Collector
	page      *Page
	tabs      *Tabs
	selection *Selection
	shotDir   string // fallback screenshot directory, removed on Close
	enableErr string // why the page's event domains failed to enable, if they did
}

// NewBrowserTool returns a handler that connects lazily on first use.
func NewBrowserTool() *BrowserTool {
	return &BrowserTool{tabs: NewTabs()}
}

// Tool implements tools.Handler. Navigation, evaluation and input mutate a
// real browser, so the tier is write.
func (b *BrowserTool) Tool() agent.Tool {
	return agent.Tool{
		Name:        "browser",
		Label:       "Browser",
		Description: "Drive the shared Chrome tab through CDP: navigate, evaluate JavaScript, click, type, read DOM text, capture screenshots and inspect console/network failures. Reuses the managed tab and never closes unrelated tabs.",
		Schema:      browserToolSchema,
		Approval:    "write",
	}
}

// lock takes b.mu, or gives up with ctx's error once ctx ends so a queued
// caller does not outlive its own deadline behind a long operation.
func (b *BrowserTool) lock(ctx context.Context) error {
	acquired := make(chan struct{})
	go func() {
		b.mu.Lock()
		close(acquired)
	}()
	select {
	case <-acquired:
		return nil
	case <-ctx.Done():
		go func() {
			<-acquired
			b.mu.Unlock()
		}()
		return ctx.Err()
	}
}

// Execute implements tools.Handler.
func (b *BrowserTool) Execute(ctx context.Context, raw json.RawMessage, tc *tools.Context) (agent.ToolResult, error) {
	var args browserArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return toolFailure(fmt.Errorf("browser: invalid arguments: %w", err)), nil
	}
	if strings.TrimSpace(args.Op) == "" {
		return toolFailure(errors.New("browser: op is required")), nil
	}
	timeout := args.timeout()
	if timeout > 300*time.Second {
		timeout = 300 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := b.lock(ctx); err != nil {
		return toolFailure(fmt.Errorf("browser: waiting for the previous operation: %w", err)), nil
	}
	defer b.mu.Unlock()

	switch args.Op {
	case "console", "network":
		if err := b.ensureClient(ctx); err != nil {
			return toolFailure(err), nil
		}
		return b.readEvents(args), nil
	case "close":
		return b.closeTabs(ctx), nil
	}

	switch args.Op {
	case "navigate", "evaluate", "click", "type", "read", "screenshot", "dialog":
	default:
		return toolFailure(fmt.Errorf("browser: unknown op %q", args.Op)), nil
	}
	if err := validateOpArgs(args); err != nil {
		return toolFailure(err), nil
	}
	if err := b.ensureClient(ctx); err != nil {
		return toolFailure(err), nil
	}
	if err := b.ensurePage(ctx, args, args.Op == "navigate"); err != nil {
		return toolFailure(err), nil
	}
	if args.Op == "dialog" {
		return b.answerDialog(ctx, args, timeout), nil
	}
	return b.runUnlessDialog(ctx, args, func(ctx context.Context) (agent.ToolResult, error) {
		return b.pageOp(ctx, args, tc, timeout)
	})
}

// pageOp runs an op that needs the page's script to run.
func (b *BrowserTool) pageOp(ctx context.Context, args browserArgs, tc *tools.Context, timeout time.Duration) (agent.ToolResult, error) {
	switch args.Op {
	case "navigate":
		return b.navigate(ctx, args, timeout)
	case "evaluate":
		return b.evaluate(ctx, args, timeout)
	case "click":
		return b.click(ctx, args, timeout)
	case "type":
		return b.typed(ctx, args, timeout)
	case "read":
		return b.readPage(ctx, args, timeout)
	case "screenshot":
		return b.screenshot(ctx, args, tc, timeout)
	}
	return toolFailure(fmt.Errorf("browser: unknown op %q", args.Op)), nil
}

// CallCDP sends one command through the existing browser connection, creating
// the connection lazily but never starting Chrome. It is the script tool's
// browser bridge; the script engine applies its own mutation approval before
// calling here.
func (b *BrowserTool) CallCDP(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	if err := b.lock(ctx); err != nil {
		return nil, err
	}
	defer b.mu.Unlock()
	if err := b.ensureClient(ctx); err != nil {
		return nil, err
	}
	return b.client.Call(ctx, method, params)
}

// Close releases the CDP connection and closes every temporary tab this tool
// created. The adopted managed tab and Chrome itself are left running.
func (b *BrowserTool) Close(ctx context.Context) error {
	if err := b.lock(ctx); err != nil {
		return err
	}
	defer b.mu.Unlock()
	var joined error
	if b.page != nil {
		if err := b.page.Detach(ctx); err != nil {
			joined = errors.Join(joined, err)
		}
		b.page = nil
	}
	if b.client != nil && b.tabs != nil {
		if _, err := b.tabs.CloseOwned(ctx, b.client); err != nil {
			joined = errors.Join(joined, err)
		}
	}
	if b.shotDir != "" {
		if err := os.RemoveAll(b.shotDir); err != nil {
			joined = errors.Join(joined, err)
		}
		b.shotDir = ""
	}
	if b.collector != nil {
		b.collector.Close()
		b.collector = nil
	}
	if b.client != nil {
		if err := b.client.Close(); err != nil {
			joined = errors.Join(joined, err)
		}
		b.client = nil
	}
	return joined
}

func validateOpArgs(args browserArgs) error {
	switch args.Op {
	case "navigate":
		if strings.TrimSpace(args.URL) == "" {
			return errors.New("browser: navigate needs url")
		}
	case "evaluate":
		if strings.TrimSpace(args.Expression) == "" {
			return errors.New("browser: evaluate needs expression")
		}
	case "click", "type":
		if strings.TrimSpace(args.Selector) == "" {
			return fmt.Errorf("browser: %s needs selector", args.Op)
		}
	case "dialog":
		if args.Accept == nil {
			return errors.New("browser: dialog needs accept")
		}
	}
	if args.URL != "" {
		if err := validateNavigationURL(args.URL); err != nil {
			return err
		}
	}
	return nil
}

func (b *BrowserTool) ensureClient(ctx context.Context) error {
	if b.client != nil {
		select {
		case <-b.client.Done():
			b.client = nil
			b.collector = nil
			b.page = nil
		default:
			return nil
		}
	}
	settings, err := Load(LoadOptions{})
	if err != nil {
		return err
	}
	client, _, err := Connect(ctx, ConnectOptions{
		Endpoint:            settings.Endpoint,
		BrowserWebSocketURL: settings.BrowserWebSocketURL,
	})
	if err != nil && settings.BrowserWebSocketURL != "" {
		// A recorded browser WebSocket can be stale after a Chrome restart.
		client, _, err = Connect(ctx, ConnectOptions{Endpoint: settings.Endpoint})
	}
	if err != nil {
		return fmt.Errorf("browser: cannot reach Chrome at %s: %w", settings.Endpoint, err)
	}
	b.settings = settings
	b.client = client
	b.collector = NewCollector(client, CollectorOptions{})
	if b.tabs == nil {
		b.tabs = NewTabs()
	}
	return nil
}

func (b *BrowserTool) ensurePage(ctx context.Context, args browserArgs, allowCreate bool) error {
	// Chrome detached the session since the last op: the tab is closed or gone.
	if b.page != nil && b.client.TargetIDForSession(b.page.SessionID()) == "" {
		b.page = nil
		b.selection = nil
	}
	if b.page != nil && (args.TargetID == "" || args.TargetID == b.page.TargetID()) {
		return nil
	}
	var selection *Selection
	var err error
	if args.TargetID != "" {
		selection, err = b.client.requireTarget(ctx, args.TargetID)
	} else {
		selection, err = b.client.AcquireTarget(ctx, SelectOptions{
			ManagedTargetID: b.settings.TargetID,
			PageURL:         args.URL,
			TabName:         b.settings.TabName,
			AllowCreate:     allowCreate,
			// A new tab starts blank: navigate loads the URL itself, and a load
			// already in flight would satisfy its wait with a stale event.
			CreateURL: "about:blank",
		})
	}
	if err != nil {
		return err
	}
	if b.page != nil {
		// An explicit other target replaces the attached tab.
		_ = b.page.Detach(ctx)
		b.page = nil
		b.selection = nil
	}
	page, err := b.client.Attach(ctx, selection.Target.ID)
	if err != nil {
		if selection.Created {
			// The new tab is not recorded yet, so CloseOwned would miss it and
			// close earlier owned tabs instead.
			_ = b.client.CloseTarget(ctx, selection.Target.ID)
		}
		return err
	}
	if selection.Created {
		b.tabs.Record(selection.Target.ID)
	}
	page.SetCollector(b.collector)
	b.enableErr = ""
	if err := page.Enable(ctx, true); err != nil {
		// Event domains are best-effort; page commands still work, and
		// console/network results report the failure.
		b.enableErr = err.Error()
	}
	b.page = page
	b.selection = selection
	return nil
}

// runUnlessDialog runs op, refusing it while a confirm or prompt is open and
// ending it as soon as one opens: Chrome answers no page command until then.
func (b *BrowserTool) runUnlessDialog(ctx context.Context, args browserArgs, op func(context.Context) (agent.ToolResult, error)) (agent.ToolResult, error) {
	sessionID := b.page.SessionID()
	if dialog := b.client.pendingDialog(sessionID); dialog != nil {
		return toolFailure(fmt.Errorf("browser: %s is open and blocks the page; %s", dialog, answerDialogHint)), nil
	}
	sub := b.client.SubscribeMatch(1, func(ev Event) bool {
		return ev.Method == "Page.javascriptDialogOpening" && b.client.pendingDialog(sessionID) != nil
	})
	defer sub.Close()
	opCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-sub.Events():
			cancel()
		case <-opCtx.Done():
		}
	}()

	result, err := op(opCtx)
	dialog := b.client.pendingDialog(sessionID)
	if err != nil || dialog == nil || !result.IsError {
		return result, err
	}
	note := fmt.Sprintf("%s opened while %s ran and blocks the page; %s", dialog, args.Op, answerDialogHint)
	// A click or key press that opened the dialog has done its work.
	if opCtx.Err() != nil && (args.Op == "click" || args.Op == "type" && (args.Submit || args.Keys != "")) {
		return toolJSON(map[string]any{"targetId": b.page.TargetID(), "dialog": note}, defaultToolOutputBytes), nil
	}
	return toolFailure(errors.New("browser: " + note)), nil
}

func (b *BrowserTool) answerDialog(ctx context.Context, args browserArgs, timeout time.Duration) agent.ToolResult {
	answered := b.client.pendingDialog(b.page.SessionID())
	params := map[string]any{"accept": *args.Accept}
	if args.Text != "" {
		params["promptText"] = args.Text
	}
	if _, err := b.page.call(ctx, timeout, "Page.handleJavaScriptDialog", params); err != nil {
		return b.opFailure(err)
	}
	b.client.dialogAnswered(b.page.SessionID(), answered)
	return toolJSON(map[string]any{"targetId": b.page.TargetID(), "accepted": *args.Accept}, defaultToolOutputBytes)
}

// opFailure reports an op error. A detached page means the tab was closed or
// crashed while the connection stays up, so the page is dropped and the next
// op acquires a target again.
func (b *BrowserTool) opFailure(err error) agent.ToolResult {
	if errors.Is(err, ErrDetached) && b.page != nil {
		// A navigation can fail an op while the session lives on; release it
		// so the next attach does not leave a second session on the tab.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = b.page.Detach(ctx)
		cancel()
		b.page = nil
		b.selection = nil
	}
	return toolFailure(err)
}

func (b *BrowserTool) navigate(ctx context.Context, args browserArgs, timeout time.Duration) (agent.ToolResult, error) {
	if strings.TrimSpace(args.URL) == "" {
		return toolFailure(errors.New("browser: navigate needs url")), nil
	}
	nav, err := b.page.Navigate(ctx, args.URL, NavigateOptions{
		WaitUntil:   args.WaitUntil,
		Timeout:     timeout,
		ClearEvents: args.ClearEvents,
	})
	if err != nil {
		return b.opFailure(err), nil
	}
	return toolJSON(map[string]any{
		"targetId": b.page.TargetID(),
		"created":  b.selection != nil && b.selection.Created,
		"url":      nav.URL,
		"frameId":  nav.FrameID,
		"waited":   nav.Waited,
	}, defaultToolOutputBytes), nil
}

func (b *BrowserTool) evaluate(ctx context.Context, args browserArgs, timeout time.Duration) (agent.ToolResult, error) {
	if strings.TrimSpace(args.Expression) == "" {
		return toolFailure(errors.New("browser: evaluate needs expression")), nil
	}
	result, err := b.page.Evaluate(ctx, args.Expression, EvalOptions{Timeout: timeout})
	if err != nil {
		return b.opFailure(err), nil
	}
	maxBytes := args.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultToolOutputBytes
	}
	value := result.String()
	value, truncated := truncateUTF8(value, maxBytes)
	return toolJSON(map[string]any{
		"targetId":  b.page.TargetID(),
		"type":      result.Type,
		"value":     value,
		"truncated": truncated,
	}, outputCap(maxBytes)), nil
}

func (b *BrowserTool) click(ctx context.Context, args browserArgs, timeout time.Duration) (agent.ToolResult, error) {
	if strings.TrimSpace(args.Selector) == "" {
		return toolFailure(errors.New("browser: click needs selector")), nil
	}
	point, err := b.page.Click(ctx, ClickOptions{
		Selector:   args.Selector,
		Button:     args.Button,
		ClickCount: args.ClickCount,
		Timeout:    timeout,
	})
	if err != nil {
		return b.opFailure(err), nil
	}
	return toolJSON(map[string]any{
		"targetId": b.page.TargetID(),
		"clicked":  args.Selector,
		"x":        point.X,
		"y":        point.Y,
	}, defaultToolOutputBytes), nil
}

func (b *BrowserTool) typed(ctx context.Context, args browserArgs, timeout time.Duration) (agent.ToolResult, error) {
	if strings.TrimSpace(args.Selector) == "" {
		return toolFailure(errors.New("browser: type needs selector")), nil
	}
	if err := b.page.Type(ctx, TypeOptions{
		Selector: args.Selector,
		Text:     args.Text,
		Clear:    args.Clear,
		Submit:   args.Submit && args.Keys == "",
		Timeout:  timeout,
	}); err != nil {
		return b.opFailure(err), nil
	}
	// Keys is the submission chord when set, so it replaces the plain Enter.
	if args.Keys != "" {
		if err := b.page.Press(ctx, KeyOptions{Selector: args.Selector, Keys: args.Keys, Timeout: timeout}); err != nil {
			return b.opFailure(err), nil
		}
	}
	return toolJSON(map[string]any{
		"targetId": b.page.TargetID(),
		"typed":    len(args.Text),
		"selector": args.Selector,
	}, defaultToolOutputBytes), nil
}

func (b *BrowserTool) readPage(ctx context.Context, args browserArgs, timeout time.Duration) (agent.ToolResult, error) {
	maxBytes := args.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultDomMaxBytes
	}
	result, err := b.page.Extract(ctx, ExtractOptions{
		Selector: args.Selector,
		MaxBytes: maxBytes,
		Timeout:  timeout,
	})
	if err != nil {
		return b.opFailure(err), nil
	}
	return toolJSON(map[string]any{
		"targetId":  b.page.TargetID(),
		"url":       result.URL,
		"title":     result.Title,
		"text":      result.Text,
		"elements":  result.Elements,
		"total":     result.TotalElements,
		"truncated": result.Truncated,
	}, outputCap(maxBytes)), nil
}

func (b *BrowserTool) screenshot(ctx context.Context, args browserArgs, tc *tools.Context, timeout time.Duration) (agent.ToolResult, error) {
	maxBytes := args.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultScreenshotMaxBytes
	}
	shot, err := b.page.CaptureScreenshot(ctx, ScreenshotOptions{
		Format:   args.Format,
		Quality:  args.Quality,
		FullPage: args.FullPage,
		Selector: args.Selector,
		MaxBytes: maxBytes,
		Timeout:  timeout,
	})
	if err != nil {
		return b.opFailure(err), nil
	}
	extension := "png"
	if shot.MediaType == "image/jpeg" {
		extension = "jpg"
	}
	name := fmt.Sprintf("browser-screenshot-%d.%s", time.Now().UnixNano(), extension)
	path, err := b.saveScreenshotArtifact(tc, name, extension, shot.Data)
	if err != nil {
		return b.opFailure(err), nil
	}
	return toolJSON(map[string]any{
		"targetId":  b.page.TargetID(),
		"path":      path,
		"mediaType": shot.MediaType,
		"bytes":     len(shot.Data),
	}, defaultToolOutputBytes), nil
}

// saveScreenshotArtifact stores the capture in the session artifact store. With
// no store it uses a private temp directory that Close removes.
func (b *BrowserTool) saveScreenshotArtifact(tc *tools.Context, name, extension string, data []byte) (string, error) {
	if tc != nil && tc.Artifacts != nil {
		path, err := tc.Artifacts.Write(name, string(data))
		if err != nil {
			return "", fmt.Errorf("browser: save screenshot artifact: %w", err)
		}
		return tc.Artifacts.Abs(path), nil
	}
	if b.shotDir == "" {
		dir, err := os.MkdirTemp("", "omp-browser-")
		if err != nil {
			return "", fmt.Errorf("browser: save screenshot: %w", err)
		}
		b.shotDir = dir
	}
	file, err := os.CreateTemp(b.shotDir, "shot-*."+extension)
	if err != nil {
		return "", fmt.Errorf("browser: save screenshot: %w", err)
	}
	path := file.Name()
	if _, err := file.Write(data); err != nil {
		file.Close()
		os.Remove(path)
		return "", fmt.Errorf("browser: save screenshot: %w", err)
	}
	if err := file.Close(); err != nil {
		os.Remove(path)
		return "", fmt.Errorf("browser: save screenshot: %w", err)
	}
	return path, nil
}

func (b *BrowserTool) readEvents(args browserArgs) agent.ToolResult {
	targetID := args.TargetID
	if targetID == "" && b.page != nil {
		targetID = b.page.TargetID()
	}
	maxBytes := defaultToolOutputBytes
	if args.MaxBytes > 0 {
		maxBytes = args.MaxBytes
	}
	result := map[string]any{"targetId": targetID}
	if b.enableErr != "" {
		result["enableError"] = b.enableErr
	}
	// Reading with clear removes only what the reply can show: room is what
	// maxBytes leaves for the entries beside the other fields.
	room := 0
	if args.Clear {
		result["count"], result["remaining"] = defaultConsoleLimit, defaultNetworkLimit // widest values
		envelope, _ := json.Marshal(result)
		room = maxBytes - len(envelope) - len(`,"entries":`)
		delete(result, "remaining")
	}
	remaining := 0
	if strings.EqualFold(args.Op, "console") {
		var entries []ConsoleEntry
		if args.Clear {
			entries = b.collector.TakeConsole(targetID, room)
			remaining = len(b.collector.Console(targetID))
		} else {
			entries = b.collector.Console(targetID)
		}
		result["entries"], result["count"] = entries, len(entries)
	} else {
		var entries []NetworkEntry
		if args.Clear {
			entries = b.collector.TakeNetwork(targetID, room)
			remaining = len(b.collector.Network(targetID))
		} else {
			entries = b.collector.Network(targetID)
		}
		result["entries"], result["count"] = entries, len(entries)
	}
	if args.Clear && remaining > 0 {
		result["remaining"] = remaining
		if result["count"] == 0 {
			// The note may exceed a tiny maxBytes: cut, it would tell nothing.
			result["note"] = "the next entry does not fit; raise maxBytes to read it"
			maxBytes = max(maxBytes, defaultToolOutputBytes)
		}
	}
	return toolJSON(result, maxBytes)
}

func (b *BrowserTool) closeTabs(ctx context.Context) agent.ToolResult {
	var closed []string
	var err error
	if b.page != nil {
		_ = b.page.Detach(ctx)
		b.page = nil
		b.selection = nil
	}
	if b.tabs != nil {
		// Owned tabs outlive a lost connection: reconnect to close them.
		if len(b.tabs.List()) > 0 {
			err = b.ensureClient(ctx)
		}
		if err == nil && b.client != nil {
			closed, err = b.tabs.CloseOwned(ctx, b.client)
		}
	}
	result := map[string]any{
		"closed":          closed,
		"leftManagedOpen": true,
	}
	if err != nil {
		result["error"] = err.Error()
	}
	return toolJSON(result, defaultToolOutputBytes)
}

const defaultToolOutputBytes = 64 << 10

// outputCap is the toolJSON cap for an op whose content is already bounded to
// maxBytes: room for JSON escaping and the other fields on top of it.
func outputCap(maxBytes int) int {
	return 2*maxBytes + defaultToolOutputBytes
}

func toolJSON(value any, maxBytes int) agent.ToolResult {
	raw, err := json.Marshal(value)
	if err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("browser: encode result: %v", err), IsError: true}
	}
	if maxBytes > 0 && len(raw) > maxBytes {
		preview, _ := truncateUTF8(string(raw), maxBytes)
		raw, _ = json.Marshal(map[string]any{"truncated": true, "preview": preview})
	}
	return agent.ToolResult{Content: string(raw)}
}

func toolFailure(err error) agent.ToolResult {
	message := "browser: operation failed"
	if err != nil {
		message = err.Error()
		if !strings.HasPrefix(message, "browser:") {
			message = "browser: " + message
		}
	}
	message, _ = truncateUTF8(message, 16<<10)
	return agent.ToolResult{Content: message, IsError: true}
}
