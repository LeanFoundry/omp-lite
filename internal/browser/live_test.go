package browser

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestLiveTargetIsolation is the real-Chrome gate for CDP-07. It uses the
// configured endpoint, creates exactly one dedicated tab, and closes only that
// tab. It skips when Chrome is unreachable rather than launching a browser or
// touching the persistent profile.
func TestLiveTargetIsolation(t *testing.T) {
	if testing.Short() {
		t.Skip("live Chrome gate skipped in -short mode")
	}
	if os.Getenv("OMP_LITE_LIVE_CDP") == "0" {
		t.Skip("live Chrome gate disabled by OMP_LITE_LIVE_CDP=0")
	}
	settings, err := Load(LoadOptions{})
	if err != nil {
		t.Fatalf("load Chrome settings: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	discovery, err := DiscoverWithClient(ctx, settings.Endpoint, nil)
	if err != nil {
		t.Skipf("Chrome CDP is not reachable at %s: %v", settings.Endpoint, err)
	}
	before := pageURLs(discovery.Targets)

	client, discovery, err := Connect(ctx, ConnectOptions{
		Endpoint:            settings.Endpoint,
		BrowserWebSocketURL: settings.BrowserWebSocketURL,
	})
	if err != nil {
		// The recorded browser WebSocket can be stale after a Chrome restart.
		client, discovery, err = Connect(ctx, ConnectOptions{Endpoint: settings.Endpoint})
		if err != nil {
			t.Fatalf("connect to Chrome: %v", err)
		}
	}
	defer client.Close()
	html := `<title>omp-lite-test</title><h1>omp-lite-test</h1><p id="body">live smoke</p>`
	pageURL := "data:text/html;base64," + base64.StdEncoding.EncodeToString([]byte(html))
	created, err := client.CreateTarget(ctx, pageURL)
	if err != nil {
		t.Fatalf("create dedicated tab: %v", err)
	}
	tabs := NewTabs()
	tabs.Record(created.ID)
	closed := false
	defer func() {
		if !closed {
			_, _ = tabs.CloseOwned(context.Background(), client)
		}
	}()

	page, err := client.Attach(ctx, created.ID)
	if err != nil {
		t.Fatalf("attach dedicated tab: %v", err)
	}
	if err := page.Enable(ctx, true); err != nil {
		t.Logf("enable domains: %v", err)
	}
	nav, err := page.Navigate(ctx, pageURL, NavigateOptions{WaitUntil: "load", Timeout: 15 * time.Second})
	if err != nil {
		t.Fatalf("navigate dedicated tab: %v", err)
	}
	if nav.URL != pageURL {
		t.Fatalf("navigated URL = %q", nav.URL)
	}

	dom, err := page.Extract(ctx, ExtractOptions{Selector: "h1", MaxBytes: 64 << 10, MaxNodes: 10})
	if err != nil {
		t.Fatalf("extract DOM: %v", err)
	}
	if dom.Title != "omp-lite-test" {
		t.Fatalf("page title = %q", dom.Title)
	}
	if len(dom.Elements) != 1 || !strings.Contains(dom.Elements[0].Text, "omp-lite-test") {
		t.Fatalf("DOM elements = %+v", dom.Elements)
	}

	shot, err := page.CaptureScreenshot(ctx, ScreenshotOptions{Format: "png", MaxBytes: 2 << 20})
	if err != nil {
		t.Fatalf("capture screenshot: %v", err)
	}
	if len(shot.Data) < 8 || !bytes.HasPrefix(shot.Data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		t.Fatalf("screenshot is not PNG: %d bytes", len(shot.Data))
	}
	shotPath := filepath.Join(t.TempDir(), "omp-lite-test.png")
	if err := os.WriteFile(shotPath, shot.Data, 0o644); err != nil {
		t.Fatalf("write screenshot: %v", err)
	}
	t.Logf("screenshot artifact: %s (%d bytes)", shotPath, len(shot.Data))

	if err := page.Detach(ctx); err != nil {
		t.Fatalf("detach page: %v", err)
	}
	closedIDs, err := tabs.CloseOwned(ctx, client)
	if err != nil {
		t.Fatalf("close dedicated tab: %v", err)
	}
	closed = true
	if len(closedIDs) != 1 || closedIDs[0] != created.ID {
		t.Fatalf("closed targets = %v, created = %s", closedIDs, created.ID)
	}

	var afterDiscovery *Discovery
	deadline := time.Now().Add(2 * time.Second)
	for {
		afterDiscovery, err = DiscoverWithClient(ctx, settings.Endpoint, nil)
		if err != nil {
			t.Fatalf("re-discover after cleanup: %v", err)
		}
		after := pageURLs(afterDiscovery.Targets)
		if _, stillOpen := after[created.ID]; !stillOpen && len(after) == len(before) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("closed tab still listed after cleanup: %v", after)
		}
		time.Sleep(50 * time.Millisecond)
	}
	after := pageURLs(afterDiscovery.Targets)
	for id, url := range before {
		if after[id] != url {
			t.Fatalf("unrelated tab %s changed from %q to %q", id, url, after[id])
		}
	}
	if len(after) != len(before) {
		t.Fatalf("target count changed: before=%d after=%d (%v)", len(before), len(after), after)
	}
	for id := range after {
		if _, existed := before[id]; !existed {
			t.Fatalf("temporary tab %s still open", id)
		}
	}
	if afterDiscovery.Version.Browser == "" {
		t.Fatal("Chrome stopped answering /json/version")
	}
}

func pageURLs(targets []TargetInfo) map[string]string {
	urls := make(map[string]string)
	for _, target := range targets {
		if target.Type == "page" || target.Type == "" {
			urls[target.ID] = target.URL
		}
	}
	return urls
}
