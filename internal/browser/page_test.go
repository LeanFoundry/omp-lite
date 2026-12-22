package browser

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func attachFakePage(t *testing.T, f *fakeCDP) (*Client, *Page) {
	t.Helper()
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	page, err := client.Attach(context.Background(), "target-1")
	if err != nil {
		t.Fatal(err)
	}
	return client, page
}

func TestNavigateWaitsForLoad(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.navigate" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"frameId": "frame-1", "loaderId": "loader-1"}})
		_ = ws.Write(map[string]any{"method": "Page.loadEventFired", "sessionId": cmd.SessionID, "params": map[string]any{"timestamp": 1}})
		return true
	})
	_, page := attachFakePage(t, f)
	nav, err := page.Navigate(context.Background(), "https://example.com/", NavigateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if nav.FrameID != "frame-1" || nav.LoaderID != "loader-1" || nav.Waited != "load" {
		t.Fatalf("navigation = %+v", nav)
	}
	navCmd, ok := f.command("Page.navigate")
	if !ok {
		t.Fatal("Page.navigate not sent")
	}
	if navCmd.SessionID != page.SessionID() {
		t.Fatalf("Page.navigate session = %q, want %q", navCmd.SessionID, page.SessionID())
	}
	if _, ok := f.command("Page.enable"); !ok {
		t.Fatal("Page.enable not sent")
	}
}

func TestNavigateDomContentLoaded(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.navigate" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"frameId": "f"}})
		_ = ws.Write(map[string]any{"method": "Page.domContentEventFired", "sessionId": cmd.SessionID, "params": map[string]any{}})
		return true
	})
	_, page := attachFakePage(t, f)
	if _, err := page.Navigate(context.Background(), "https://example.com/", NavigateOptions{WaitUntil: "domcontentloaded"}); err != nil {
		t.Fatal(err)
	}
}

func TestNavigateReportsErrorText(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.navigate" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"errorText": "net::ERR_NAME_NOT_RESOLVED"}})
		return true
	})
	_, page := attachFakePage(t, f)
	_, err := page.Navigate(context.Background(), "https://missing.example/", NavigateOptions{WaitUntil: "none"})
	var navErr *NavigationError
	if !errors.As(err, &navErr) || !errors.Is(err, ErrNavigation) {
		t.Fatalf("error = %v", err)
	}
	if !strings.Contains(err.Error(), "ERR_NAME_NOT_RESOLVED") {
		t.Fatalf("error = %v", err)
	}
}

func TestNavigateSameDocumentDoesNotWait(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.navigate" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"frameId": "main"}})
		return true
	})
	_, page := attachFakePage(t, f)
	nav, err := page.Navigate(context.Background(), "https://example.com/docs#install", NavigateOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("Navigate = %v, want success without a load event", err)
	}
	if nav.FrameID != "main" || nav.LoaderID != "" {
		t.Fatalf("navigation = %+v", nav)
	}
}

func TestNavigateRejectsJavascriptURL(t *testing.T) {
	page := &Page{}
	_, err := page.Navigate(context.Background(), "javascript:alert(1)", NavigateOptions{})
	if err == nil || !strings.Contains(err.Error(), "javascript") {
		t.Fatalf("error = %v", err)
	}
}

func TestNavigateTimeout(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.navigate" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"frameId": "f", "loaderId": "l"}})
		return true
	})
	_, page := attachFakePage(t, f)
	_, err := page.Navigate(context.Background(), "https://slow.example/", NavigateOptions{Timeout: 100 * time.Millisecond})
	if !errors.Is(err, ErrTimeout) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want timeout", err)
	}
}

func TestNavigateDetachedTarget(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.navigate" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"frameId": "f", "loaderId": "l"}})
		_ = ws.Write(map[string]any{"method": "Target.detachedFromTarget", "sessionId": cmd.SessionID, "params": map[string]any{"sessionId": cmd.SessionID}})
		return true
	})
	_, page := attachFakePage(t, f)
	_, err := page.Navigate(context.Background(), "https://example.com/", NavigateOptions{})
	if !errors.Is(err, ErrDetached) {
		t.Fatalf("error = %v, want ErrDetached", err)
	}
}

func TestNavigateIgnoresSubframeAndOtherSessionDetach(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.navigate" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"frameId": "main", "loaderId": "loader-1"}})
		_ = ws.Write(map[string]any{"method": "Page.frameDetached", "sessionId": cmd.SessionID, "params": map[string]any{"frameId": "ad-iframe", "reason": "remove"}})
		_ = ws.Write(map[string]any{"method": "Target.detachedFromTarget", "sessionId": cmd.SessionID, "params": map[string]any{"sessionId": "worker-session"}})
		_ = ws.Write(map[string]any{"method": "Target.detachedFromTarget", "params": map[string]any{"sessionId": "other-session"}})
		_ = ws.Write(map[string]any{"method": "Page.loadEventFired", "sessionId": cmd.SessionID, "params": map[string]any{"timestamp": 1}})
		return true
	})
	_, page := attachFakePage(t, f)
	if _, err := page.Navigate(context.Background(), "https://example.com/", NavigateOptions{}); err != nil {
		t.Fatalf("Navigate = %v, want success", err)
	}
}

func TestNavigateSurvivesUnrelatedEventFlood(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.navigate" {
			return false
		}
		// The flood arrives while Page.navigate is still in flight, before the
		// waiter starts draining the subscription.
		for i := 0; i < 400; i++ {
			_ = ws.Write(map[string]any{"method": "Runtime.consoleAPICalled", "sessionId": cmd.SessionID, "params": map[string]any{"type": "log"}})
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"frameId": "main", "loaderId": "loader-1"}})
		_ = ws.Write(map[string]any{"method": "Page.loadEventFired", "sessionId": cmd.SessionID, "params": map[string]any{"timestamp": 1}})
		return true
	})
	_, page := attachFakePage(t, f)
	if _, err := page.Navigate(context.Background(), "https://example.com/", NavigateOptions{Timeout: 2 * time.Second}); err != nil {
		t.Fatalf("Navigate = %v, want success", err)
	}
}

func TestNavigateNetworkIdleCapReportsLoad(t *testing.T) {
	old := networkIdleCap
	networkIdleCap = 30 * time.Millisecond
	defer func() { networkIdleCap = old }()
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.navigate" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"frameId": "main", "loaderId": "loader-1"}})
		_ = ws.Write(map[string]any{"method": "Page.loadEventFired", "sessionId": cmd.SessionID, "params": map[string]any{"timestamp": 1}})
		return true
	})
	_, page := attachFakePage(t, f)
	nav, err := page.Navigate(context.Background(), "https://example.com/", NavigateOptions{WaitUntil: "networkidle"})
	if err != nil {
		t.Fatal(err)
	}
	if nav.Waited != "load" {
		t.Fatalf("Waited = %q, want load when the network never went quiet", nav.Waited)
	}
}

func TestNavigateMainFrameDetached(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.navigate" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"frameId": "main", "loaderId": "loader-1"}})
		_ = ws.Write(map[string]any{"method": "Page.frameDetached", "sessionId": cmd.SessionID, "params": map[string]any{"frameId": "main", "reason": "remove"}})
		return true
	})
	_, page := attachFakePage(t, f)
	_, err := page.Navigate(context.Background(), "https://example.com/", NavigateOptions{})
	if !errors.Is(err, ErrDetached) {
		t.Fatalf("error = %v, want ErrDetached", err)
	}
}

func TestEvaluateValueAndParams(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Runtime.evaluate" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{
			"result": map[string]any{"type": "string", "value": "hello"},
		}})
		return true
	})
	_, page := attachFakePage(t, f)
	result, err := page.Evaluate(context.Background(), "1+1", EvalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.String() != "hello" || result.Type != "string" {
		t.Fatalf("result = %+v", result)
	}
	cmd, ok := f.command("Runtime.evaluate")
	if !ok {
		t.Fatal("Runtime.evaluate not sent")
	}
	var params map[string]any
	if err := json.Unmarshal(cmd.Params, &params); err != nil {
		t.Fatal(err)
	}
	if params["awaitPromise"] != true || params["returnByValue"] != true {
		t.Fatalf("params = %+v", params)
	}
}

func TestEvaluateException(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Runtime.evaluate" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{
			"result": map[string]any{"type": "object", "subtype": "error"},
			"exceptionDetails": map[string]any{
				"text":         "Uncaught",
				"lineNumber":   3,
				"columnNumber": 7,
				"url":          "https://example.com/app.js",
				"exception":    map[string]any{"description": "TypeError: x is undefined"},
			},
		}})
		return true
	})
	_, page := attachFakePage(t, f)
	_, err := page.Evaluate(context.Background(), "boom()", EvalOptions{})
	var evalErr *EvaluateError
	if !errors.As(err, &evalErr) {
		t.Fatalf("error = %v", err)
	}
	if !strings.Contains(err.Error(), "TypeError: x is undefined") || evalErr.Line != 3 {
		t.Fatalf("error = %v (%+v)", err, evalErr)
	}
}

func TestEvaluateDetached(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Runtime.evaluate" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "error": map[string]any{
			"code": -32000, "message": "Cannot find context with specified id",
		}})
		return true
	})
	_, page := attachFakePage(t, f)
	if _, err := page.Evaluate(context.Background(), "1", EvalOptions{}); !errors.Is(err, ErrDetached) {
		t.Fatalf("error = %v, want ErrDetached", err)
	}
}

func TestAttachRequiresSessionID(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Target.attachToTarget" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{}})
		return true
	})
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.Attach(context.Background(), "target-1"); err == nil {
		t.Fatal("expected missing sessionId error")
	}
}

func TestAttachMapsSessionToTarget(t *testing.T) {
	f := newFakeCDP(t)
	client, page := attachFakePage(t, f)
	if got := client.TargetIDForSession(page.SessionID()); got != "target-1" {
		t.Fatalf("target for session = %q", got)
	}
	if err := page.Detach(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := client.TargetIDForSession(page.SessionID()); got != "" {
		t.Fatalf("session map not cleared: %q", got)
	}
}

func TestEnableDomains(t *testing.T) {
	f := newFakeCDP(t)
	_, page := attachFakePage(t, f)
	page.SetCollector(&Collector{})
	if err := page.Enable(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"Page.enable", "Runtime.enable", "Network.enable", "Log.enable"} {
		if _, ok := f.command(method); !ok {
			t.Fatalf("%s not sent", method)
		}
	}
}

func TestExtractBoundedDOM(t *testing.T) {
	f := newFakeCDP(t)
	long := strings.Repeat("x", 5000)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Runtime.evaluate" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{
			"result": map[string]any{"type": "object", "value": map[string]any{
				"url":           "https://example.com/",
				"title":         "Example",
				"text":          "",
				"totalElements": 250,
				"elements": []map[string]any{
					{"tag": "div", "text": long, "attributes": map[string]string{"class": "one"}},
					{"tag": "span", "text": "second", "attributes": map[string]string{"id": "two"}},
				},
			}},
		}})
		return true
	})
	_, page := attachFakePage(t, f)
	result, err := page.Extract(context.Background(), ExtractOptions{Selector: "div", MaxBytes: 1024, MaxNodes: 200})
	if err != nil {
		t.Fatal(err)
	}
	if result.URL != "https://example.com/" || result.Title != "Example" || result.TotalElements != 250 {
		t.Fatalf("result = %+v", result)
	}
	if !result.Truncated {
		t.Fatal("expected truncation flag for 250 total elements")
	}
	if len(result.Elements) == 0 {
		t.Fatal("expected at least one bounded element")
	}
	total := len(result.URL) + len(result.Title)
	for _, element := range result.Elements {
		total += len(element.Tag) + len(element.Text)
		for name, value := range element.Attributes {
			total += len(name) + len(value)
		}
	}
	if total > 1024 {
		t.Fatalf("bounded result is %d bytes", total)
	}
}

func TestExtractBodyTextBounded(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Runtime.evaluate" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{
			"result": map[string]any{"type": "object", "value": map[string]any{
				"url": "https://example.com/", "title": "T",
				"text": strings.Repeat("a", 5000), "elements": []any{}, "totalElements": 0,
			}},
		}})
		return true
	})
	_, page := attachFakePage(t, f)
	result, err := page.Extract(context.Background(), ExtractOptions{MaxBytes: 32})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Truncated || len(result.Text) > 32 {
		t.Fatalf("text len = %d truncated = %v", len(result.Text), result.Truncated)
	}
}

func TestExtractBodyTextClippedInPage(t *testing.T) {
	f := newFakeCDP(t)
	var mu sync.Mutex
	var expression string
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Runtime.evaluate" {
			return false
		}
		var params struct {
			Expression string `json:"expression"`
		}
		_ = json.Unmarshal(cmd.Params, &params)
		mu.Lock()
		expression = params.Expression
		mu.Unlock()
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{
			"result": map[string]any{"type": "object", "value": map[string]any{
				"url": "https://example.com/", "title": "T", "text": "", "elements": []any{}, "totalElements": 0,
			}},
		}})
		return true
	})
	_, page := attachFakePage(t, f)
	if _, err := page.Extract(context.Background(), ExtractOptions{MaxBytes: 1000}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(expression, `clip(document.body ? document.body.innerText : "", 1001)`) {
		t.Fatalf("body text is not clipped in the page: %s", expression)
	}
}

func TestExtractElementsBudgetedInPage(t *testing.T) {
	f := newFakeCDP(t)
	var mu sync.Mutex
	var expression string
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Runtime.evaluate" {
			return false
		}
		var params struct {
			Expression string `json:"expression"`
		}
		_ = json.Unmarshal(cmd.Params, &params)
		mu.Lock()
		expression = params.Expression
		mu.Unlock()
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{
			"result": map[string]any{"type": "object", "value": map[string]any{
				"url": "https://example.com/", "title": "T", "text": "", "elements": []any{}, "totalElements": 0,
			}},
		}})
		return true
	})
	_, page := attachFakePage(t, f)
	if _, err := page.Extract(context.Background(), ExtractOptions{Selector: "div", MaxBytes: 1000}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(expression, "let budget = 1001;") || !strings.Contains(expression, "budget > 0") {
		t.Fatalf("element extraction has no byte budget in the page: %s", expression)
	}
}
