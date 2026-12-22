package browser

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestClipScaleFitsChromeCaptureLimit(t *testing.T) {
	cases := []struct {
		width, height, dpr, want float64
	}{
		{992, 8192, 2, 1},
		{992, 11485, 2, 16384.0 / (11485 * 2)},
		{20000, 100, 1, 16384.0 / 20000},
		{800, 600, 0, 1},
	}
	for _, c := range cases {
		if got := clipScale(c.width, c.height, c.dpr); got != c.want {
			t.Errorf("clipScale(%v, %v, %v) = %v, want %v", c.width, c.height, c.dpr, got, c.want)
		}
	}
}

func TestFullPageCaptureMapsDetachedMetricsError(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.getLayoutMetrics" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "error": map[string]any{"code": -32000, "message": "Session closed. Most likely the page has been closed."}})
		return true
	})
	_, page := attachFakePage(t, f)
	_, err := page.CaptureScreenshot(context.Background(), ScreenshotOptions{FullPage: true})
	if !errors.Is(err, ErrDetached) {
		t.Fatalf("error = %v, want ErrDetached", err)
	}
}

func TestFullPageCaptureReturnsDevicePixelRatioError(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		switch cmd.Method {
		case "Page.getLayoutMetrics":
			_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"cssContentSize": map[string]any{"width": 800, "height": 600}}})
		case "Runtime.evaluate":
			_ = ws.Write(map[string]any{"id": cmd.ID, "error": map[string]any{"code": -32000, "message": "evaluate refused"}})
		default:
			return false
		}
		return true
	})
	_, page := attachFakePage(t, f)
	_, err := page.CaptureScreenshot(context.Background(), ScreenshotOptions{FullPage: true})
	if err == nil || !strings.Contains(err.Error(), "evaluate refused") {
		t.Fatalf("error = %v, want the devicePixelRatio evaluate error", err)
	}
	if _, ok := f.command("Page.captureScreenshot"); ok {
		t.Fatal("captured a screenshot with an unknown devicePixelRatio")
	}
}
