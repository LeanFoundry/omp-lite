package browser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// DefaultScreenshotMaxBytes caps one encoded screenshot.
const DefaultScreenshotMaxBytes = 8 << 20

// DeviceMetrics overrides the page viewport for a screenshot.
type DeviceMetrics struct {
	Width             int     `json:"width"`
	Height            int     `json:"height"`
	DeviceScaleFactor float64 `json:"deviceScaleFactor"`
	Mobile            bool    `json:"mobile"`
}

// ScreenshotOptions selects the capture surface.
type ScreenshotOptions struct {
	Format        string // png (default) or jpeg
	Quality       int    // jpeg only, 0-100
	FullPage      bool
	Selector      string
	DeviceMetrics *DeviceMetrics
	MaxBytes      int
	Timeout       time.Duration
}

// Screenshot is one decoded capture.
type Screenshot struct {
	Data      []byte
	MediaType string
}

// startScreencast makes Chromium draw a hidden or background tab. Without a
// drawing surface Page.captureScreenshot waits for a fresh frame and can block
// until the operation times out.
func (p *Page) startScreencast(ctx context.Context, timeout time.Duration) func() {
	if timeout <= 0 || timeout > 5*time.Second {
		timeout = 5 * time.Second
	}
	_, _ = p.call(ctx, timeout, "Page.enable", map[string]any{})
	params := map[string]any{
		"format": "jpeg", "quality": 1, "maxWidth": 1, "maxHeight": 1,
	}
	if _, err := p.call(ctx, timeout, "Page.startScreencast", params); err != nil {
		return func() {}
	}
	return func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = p.call(stopCtx, 5*time.Second, "Page.stopScreencast", map[string]any{})
	}
}

// maxCaptureSide is Chrome's largest capture side in device pixels. A
// background tab fails a larger clip with "Unable to capture screenshot".
const maxCaptureSide = 16384

// clipScale shrinks a clip so its longest side fits maxCaptureSide device
// pixels; clips that already fit keep scale 1.
func clipScale(width, height, dpr float64) float64 {
	if dpr <= 0 {
		dpr = 1
	}
	side := max(width, height) * dpr
	if side <= maxCaptureSide {
		return 1
	}
	return maxCaptureSide / side
}

// CaptureScreenshot captures the viewport, the full page or one element.
// Output is size-capped before decoding so a hostile page cannot allocate
// without bound.
func (p *Page) CaptureScreenshot(ctx context.Context, opts ScreenshotOptions) (*Screenshot, error) {
	format := strings.ToLower(strings.TrimSpace(opts.Format))
	switch format {
	case "":
		format = "png"
	case "png":
	case "jpeg", "jpg":
		format = "jpeg"
	default:
		return nil, fmt.Errorf("browser: unsupported screenshot format %q", opts.Format)
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultScreenshotMaxBytes
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultCallTimeout
	}
	stopScreencast := p.startScreencast(ctx, timeout)
	defer stopScreencast()

	if metrics := opts.DeviceMetrics; metrics != nil {
		if metrics.Width <= 0 || metrics.Height <= 0 {
			return nil, fmt.Errorf("browser: device metrics need positive width and height")
		}
		scale := metrics.DeviceScaleFactor
		if scale <= 0 {
			scale = 1
		}
		params := map[string]any{
			"width":             metrics.Width,
			"height":            metrics.Height,
			"deviceScaleFactor": scale,
			"mobile":            metrics.Mobile,
		}
		if _, err := p.call(ctx, timeout, "Emulation.setDeviceMetricsOverride", params); err != nil {
			return nil, err
		}
		defer func() {
			clearCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = p.call(clearCtx, 5*time.Second, "Emulation.clearDeviceMetricsOverride", map[string]any{})
		}()
	}

	var clip map[string]any
	switch {
	case opts.Selector != "":
		encoded, _ := json.Marshal(opts.Selector)
		expression := fmt.Sprintf(`(() => {
			const el = document.querySelector(%s);
			if (!el) return {found: false};
			const rect = el.getBoundingClientRect();
			if (rect.width <= 0 || rect.height <= 0) return {found: true, visible: false};
			return {
				found: true,
				visible: true,
				x: rect.left + window.scrollX,
				y: rect.top + window.scrollY,
				width: rect.width,
				height: rect.height,
				dpr: window.devicePixelRatio
			};
		})()`, string(encoded))
		value, err := p.Evaluate(ctx, expression, EvalOptions{Timeout: timeout})
		if err != nil {
			return nil, err
		}
		var rect struct {
			Found   bool    `json:"found"`
			Visible bool    `json:"visible"`
			X       float64 `json:"x"`
			Y       float64 `json:"y"`
			Width   float64 `json:"width"`
			Height  float64 `json:"height"`
			DPR     float64 `json:"dpr"`
		}
		if value.Value != nil {
			if err := json.Unmarshal(value.Value, &rect); err != nil {
				return nil, fmt.Errorf("browser: element %q: %w", opts.Selector, err)
			}
		}
		if !rect.Found {
			return nil, fmt.Errorf("%w: %s", ErrElementNotFound, opts.Selector)
		}
		if !rect.Visible {
			return nil, fmt.Errorf("%w: %s", ErrElementNotVisible, opts.Selector)
		}
		clip = map[string]any{"x": rect.X, "y": rect.Y, "width": rect.Width, "height": rect.Height, "scale": clipScale(rect.Width, rect.Height, rect.DPR)}
	case opts.FullPage:
		var metrics struct {
			CSSContentSize struct {
				Width  float64 `json:"width"`
				Height float64 `json:"height"`
			} `json:"cssContentSize"`
			ContentSize struct {
				Width  float64 `json:"width"`
				Height float64 `json:"height"`
			} `json:"contentSize"`
		}
		rawMetrics, err := p.call(ctx, timeout, "Page.getLayoutMetrics", map[string]any{})
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(rawMetrics, &metrics); err != nil {
			return nil, fmt.Errorf("browser: decode Page.getLayoutMetrics: %w", err)
		}
		width, height := metrics.CSSContentSize.Width, metrics.CSSContentSize.Height
		if width <= 0 || height <= 0 {
			width, height = metrics.ContentSize.Width, metrics.ContentSize.Height
		}
		if width <= 0 || height <= 0 {
			return nil, fmt.Errorf("browser: full-page capture: page has no content size")
		}
		dpr := 1.0
		value, err := p.Evaluate(ctx, "window.devicePixelRatio", EvalOptions{Timeout: timeout})
		if err != nil {
			return nil, err
		}
		if value.Value != nil {
			_ = json.Unmarshal(value.Value, &dpr)
		}
		clip = map[string]any{"x": 0, "y": 0, "width": width, "height": height, "scale": clipScale(width, height, dpr)}
	}

	params := map[string]any{
		"format":      format,
		"fromSurface": true,
	}
	if format == "jpeg" && opts.Quality > 0 {
		params["quality"] = opts.Quality
	}
	if clip != nil {
		params["clip"] = clip
		params["captureBeyondViewport"] = true
	}
	raw, err := p.call(ctx, timeout, "Page.captureScreenshot", params)
	if err != nil {
		return nil, err
	}
	var result struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("browser: decode Page.captureScreenshot: %w", err)
	}
	if result.Data == "" {
		return nil, fmt.Errorf("browser: Page.captureScreenshot returned no data")
	}
	// Base64 expands by 4/3. Reject before allocating the decoded buffer.
	maxEncoded := int64(maxBytes)/3*4 + 8
	if int64(len(result.Data)) > maxEncoded {
		return nil, fmt.Errorf("browser: screenshot exceeds %d bytes", maxBytes)
	}
	data, err := base64.StdEncoding.DecodeString(result.Data)
	if err != nil {
		return nil, fmt.Errorf("browser: decode screenshot: %w", err)
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("browser: screenshot exceeds %d bytes", maxBytes)
	}
	mediaType := "image/png"
	if format == "jpeg" {
		mediaType = "image/jpeg"
	}
	return &Screenshot{Data: data, MediaType: mediaType}, nil
}
