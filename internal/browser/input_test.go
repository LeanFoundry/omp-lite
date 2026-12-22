package browser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func evalParams(t *testing.T, cmd fakeCommand) string {
	t.Helper()
	var params struct {
		Expression string `json:"expression"`
	}
	if err := json.Unmarshal(cmd.Params, &params); err != nil {
		t.Fatal(err)
	}
	return params.Expression
}

func writeEvalValue(ws *fakeWS, cmd fakeCommand, value any) {
	_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{
		"result": map[string]any{"type": "object", "value": value},
	}})
}

func inputTestHandler(t *testing.T, point map[string]any) func(*fakeWS, fakeCommand) bool {
	return func(ws *fakeWS, cmd fakeCommand) bool {
		switch cmd.Method {
		case "Runtime.evaluate":
			expression := evalParams(t, cmd)
			switch {
			case strings.Contains(expression, "scrollIntoView"):
				writeEvalValue(ws, cmd, point)
			case strings.Contains(expression, "el.focus()"):
				writeEvalValue(ws, cmd, true)
			case strings.Contains(expression, "el.value"):
				writeEvalValue(ws, cmd, true)
			default:
				writeEvalValue(ws, cmd, true)
			}
			return true
		case "Input.dispatchMouseEvent", "Input.dispatchKeyEvent", "Input.insertText":
			_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{}})
			return true
		}
		return false
	}
}

func paramsMap(t *testing.T, cmd fakeCommand) map[string]any {
	t.Helper()
	var params map[string]any
	if err := json.Unmarshal(cmd.Params, &params); err != nil {
		t.Fatal(err)
	}
	return params
}

func TestClickDispatchesPointerSequence(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(inputTestHandler(t, map[string]any{
		"found": true, "visible": true, "x": 100.5, "y": 200.25, "width": 20, "height": 10,
	}))
	_, page := attachFakePage(t, f)
	point, err := page.Click(context.Background(), ClickOptions{Selector: "#go", Button: "right", ClickCount: 2})
	if err != nil {
		t.Fatal(err)
	}
	if point.X != 100.5 || point.Y != 200.25 {
		t.Fatalf("point = %+v", point)
	}
	var mouse []map[string]any
	for _, cmd := range f.commands() {
		if cmd.Method == "Input.dispatchMouseEvent" {
			mouse = append(mouse, paramsMap(t, cmd))
		}
	}
	if len(mouse) != 3 {
		t.Fatalf("mouse events = %d", len(mouse))
	}
	if mouse[0]["type"] != "mouseMoved" {
		t.Fatalf("first = %+v", mouse[0])
	}
	if mouse[1]["type"] != "mousePressed" || mouse[1]["button"] != "right" || mouse[1]["buttons"] != float64(2) {
		t.Fatalf("press = %+v", mouse[1])
	}
	if mouse[2]["type"] != "mouseReleased" || mouse[2]["buttons"] != float64(0) || mouse[2]["clickCount"] != float64(2) {
		t.Fatalf("release = %+v", mouse[2])
	}
}

func TestClickReportsMissingAndHiddenElements(t *testing.T) {
	for name, point := range map[string]map[string]any{
		"missing": {"found": false, "visible": false},
		"hidden":  {"found": true, "visible": false, "width": 0, "height": 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeCDP(t)
			f.setHandler(inputTestHandler(t, point))
			_, page := attachFakePage(t, f)
			_, err := page.Click(context.Background(), ClickOptions{Selector: "#gone"})
			if name == "missing" && !errors.Is(err, ErrElementNotFound) {
				t.Fatalf("error = %v", err)
			}
			if name == "hidden" && !errors.Is(err, ErrElementNotVisible) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestTypeFocusesClearsAndInserts(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(inputTestHandler(t, map[string]any{
		"found": true, "visible": true, "x": 10, "y": 20, "width": 10, "height": 10,
	}))
	_, page := attachFakePage(t, f)
	if err := page.Type(context.Background(), TypeOptions{Selector: "#name", Text: "hello", Clear: true}); err != nil {
		t.Fatal(err)
	}
	insert, ok := f.command("Input.insertText")
	if !ok {
		t.Fatal("Input.insertText not sent")
	}
	if paramsMap(t, insert)["text"] != "hello" {
		t.Fatalf("insert params = %s", insert.Params)
	}
	var sawClear, sawFocus bool
	for _, cmd := range f.commands() {
		if cmd.Method != "Runtime.evaluate" {
			continue
		}
		expression := evalParams(t, cmd)
		if strings.Contains(expression, "el.value") {
			sawClear = true
		}
		if strings.Contains(expression, "el.focus()") {
			sawFocus = true
		}
	}
	if !sawClear || !sawFocus {
		t.Fatalf("clear=%v focus=%v", sawClear, sawFocus)
	}
}

func TestPressControlA(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(inputTestHandler(t, map[string]any{"found": true, "visible": true}))
	_, page := attachFakePage(t, f)
	if err := page.Press(context.Background(), KeyOptions{Keys: "Control+A"}); err != nil {
		t.Fatal(err)
	}
	var keys []map[string]any
	for _, cmd := range f.commands() {
		if cmd.Method == "Input.dispatchKeyEvent" {
			keys = append(keys, paramsMap(t, cmd))
		}
	}
	if len(keys) != 2 {
		t.Fatalf("key events = %d", len(keys))
	}
	if keys[0]["type"] != "rawKeyDown" || keys[0]["key"] != "A" || keys[0]["modifiers"] != float64(2) {
		t.Fatalf("key down = %+v", keys[0])
	}
	if _, hasText := keys[0]["text"]; hasText {
		t.Fatalf("shortcut should not carry text: %+v", keys[0])
	}
	if keys[1]["type"] != "keyUp" || keys[1]["modifiers"] != float64(2) {
		t.Fatalf("key up = %+v", keys[1])
	}
}

func TestPressEnter(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(inputTestHandler(t, map[string]any{"found": true, "visible": true}))
	_, page := attachFakePage(t, f)
	if err := page.Press(context.Background(), KeyOptions{Selector: "#form", Keys: "Enter"}); err != nil {
		t.Fatal(err)
	}
	cmd, ok := f.command("Input.dispatchKeyEvent")
	if !ok {
		t.Fatal("key event not sent")
	}
	params := paramsMap(t, cmd)
	if params["key"] != "Enter" || params["text"] != "\r" || params["code"] != "Enter" {
		t.Fatalf("enter params = %+v", params)
	}
}

func TestPressRejectsUnknownKey(t *testing.T) {
	_, page := attachFakePage(t, newFakeCDP(t))
	if err := page.Press(context.Background(), KeyOptions{Keys: "NotAKey"}); err == nil {
		t.Fatal("expected unknown key error")
	}
}

func TestScrollUsesElementCenter(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(inputTestHandler(t, map[string]any{
		"found": true, "visible": true, "x": 50, "y": 60, "width": 5, "height": 5,
	}))
	_, page := attachFakePage(t, f)
	if err := page.Scroll(context.Background(), ScrollOptions{Selector: "#list", DeltaX: 3, DeltaY: 120}); err != nil {
		t.Fatal(err)
	}
	cmd, ok := f.command("Input.dispatchMouseEvent")
	if !ok {
		t.Fatal("wheel event not sent")
	}
	params := paramsMap(t, cmd)
	if params["type"] != "mouseWheel" || params["deltaY"] != float64(120) || params["x"] != float64(50) {
		t.Fatalf("wheel params = %+v", params)
	}
}

func TestCaptureViewportScreenshot(t *testing.T) {
	f := newFakeCDP(t)
	payload := []byte("fake-png-bytes")
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.captureScreenshot" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{
			"data": base64.StdEncoding.EncodeToString(payload),
		}})
		return true
	})
	_, page := attachFakePage(t, f)
	shot, err := page.CaptureScreenshot(context.Background(), ScreenshotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if string(shot.Data) != string(payload) || shot.MediaType != "image/png" {
		t.Fatalf("shot = %+v", shot)
	}
	cmd, _ := f.command("Page.captureScreenshot")
	params := paramsMap(t, cmd)
	if params["format"] != "png" || params["fromSurface"] != true {
		t.Fatalf("capture params = %+v", params)
	}
	if _, ok := params["clip"]; ok {
		t.Fatalf("viewport capture should not clip: %+v", params)
	}
}

func TestCaptureElementScreenshotWithDeviceMetrics(t *testing.T) {
	f := newFakeCDP(t)
	payload := []byte("jpeg")
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		switch cmd.Method {
		case "Runtime.evaluate":
			writeEvalValue(ws, cmd, map[string]any{
				"found": true, "visible": true, "x": 5, "y": 10, "width": 30, "height": 40,
			})
			return true
		case "Emulation.setDeviceMetricsOverride", "Emulation.clearDeviceMetricsOverride":
			_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{}})
			return true
		case "Page.captureScreenshot":
			_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{
				"data": base64.StdEncoding.EncodeToString(payload),
			}})
			return true
		}
		return false
	})
	_, page := attachFakePage(t, f)
	shot, err := page.CaptureScreenshot(context.Background(), ScreenshotOptions{
		Format:        "jpeg",
		Quality:       80,
		Selector:      "#hero",
		DeviceMetrics: &DeviceMetrics{Width: 375, Height: 812, DeviceScaleFactor: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	if shot.MediaType != "image/jpeg" {
		t.Fatalf("media type = %q", shot.MediaType)
	}
	capture, _ := f.command("Page.captureScreenshot")
	params := paramsMap(t, capture)
	clip, ok := params["clip"].(map[string]any)
	if !ok {
		t.Fatalf("clip missing: %+v", params)
	}
	if clip["x"] != float64(5) || clip["width"] != float64(30) {
		t.Fatalf("clip = %+v", clip)
	}
	if params["quality"] != float64(80) {
		t.Fatalf("quality = %+v", params)
	}
	if _, ok := f.command("Emulation.setDeviceMetricsOverride"); !ok {
		t.Fatal("device metrics override not sent")
	}
	if _, ok := f.command("Emulation.clearDeviceMetricsOverride"); !ok {
		t.Fatal("device metrics override not cleared")
	}
}

func TestCaptureFullPageScreenshot(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.captureScreenshot" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{
			"data": base64.StdEncoding.EncodeToString([]byte("page")),
		}})
		return true
	})
	_, page := attachFakePage(t, f)
	if _, err := page.CaptureScreenshot(context.Background(), ScreenshotOptions{FullPage: true}); err != nil {
		t.Fatal(err)
	}
	cmd, _ := f.command("Page.captureScreenshot")
	params := paramsMap(t, cmd)
	clip := params["clip"].(map[string]any)
	if clip["width"] != float64(800) || clip["height"] != float64(600) {
		t.Fatalf("clip = %+v", clip)
	}
	if params["captureBeyondViewport"] != true {
		t.Fatalf("params = %+v", params)
	}
}

func TestCaptureScreenshotSizeCap(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.captureScreenshot" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{
			"data": base64.StdEncoding.EncodeToString(make([]byte, 100)),
		}})
		return true
	})
	_, page := attachFakePage(t, f)
	_, err := page.CaptureScreenshot(context.Background(), ScreenshotOptions{MaxBytes: 10})
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("error = %v", err)
	}
}

func TestCaptureElementScreenshotMissing(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Runtime.evaluate" {
			return false
		}
		writeEvalValue(ws, cmd, map[string]any{"found": false})
		return true
	})
	_, page := attachFakePage(t, f)
	_, err := page.CaptureScreenshot(context.Background(), ScreenshotOptions{Selector: "#nope"})
	if !errors.Is(err, ErrElementNotFound) {
		t.Fatalf("error = %v", err)
	}
}

func TestParseKeyStrokeLiteralPlus(t *testing.T) {
	stroke, err := parseKeyStroke("Control++")
	if err != nil {
		t.Fatal(err)
	}
	if stroke.key != "+" || stroke.modifiers != modCtrl {
		t.Fatalf("Control++ = %+v", stroke)
	}
	stroke, err = parseKeyStroke("+")
	if err != nil {
		t.Fatal(err)
	}
	if stroke.key != "+" || stroke.modifiers != 0 || stroke.text != "+" {
		t.Fatalf("+ = %+v", stroke)
	}
	stroke, err = parseKeyStroke("Control+Shift++")
	if err != nil {
		t.Fatal(err)
	}
	if stroke.key != "+" || stroke.modifiers != modCtrl|modShift {
		t.Fatalf("Control+Shift++ = %+v", stroke)
	}
	if _, err := parseKeyStroke("Control+"); err == nil {
		t.Fatal("a trailing single plus must stay an error")
	}
}

func TestParseKeyStrokePunctuationCodes(t *testing.T) {
	cases := map[string]struct {
		code string
		vk   int
	}{",": {"Comma", 188}, "/": {"Slash", 191}, "=": {"Equal", 187}, "[": {"BracketLeft", 219}, "\\": {"Backslash", 220}, "a": {"KeyA", 65}, "5": {"Digit5", 53}}
	for chord, want := range cases {
		stroke, err := parseKeyStroke(chord)
		if err != nil {
			t.Fatal(err)
		}
		if stroke.code != want.code || stroke.codePoint != want.vk {
			t.Errorf("%q = code %q vk %d, want %q %d", chord, stroke.code, stroke.codePoint, want.code, want.vk)
		}
	}
}

// A page with scroll-behavior:smooth would still be scrolling when the box is
// measured, and a center outside the viewport hits nothing or another element.
func TestClickScrollsAtOnceAndRefusesAPointOutsideTheViewport(t *testing.T) {
	f := newFakeCDP(t)
	f.setHandler(inputTestHandler(t, map[string]any{"found": true, "visible": true, "x": 10, "y": 4000, "outside": true}))
	_, page := attachFakePage(t, f)
	_, err := page.Click(context.Background(), ClickOptions{Selector: "#go"})
	if !errors.Is(err, ErrElementNotVisible) || !strings.Contains(err.Error(), "outside the viewport") {
		t.Fatalf("Click = %v, want an outside-the-viewport error", err)
	}
	if _, sent := f.command("Input.dispatchMouseEvent"); sent {
		t.Fatal("a mouse event was sent for a point outside the viewport")
	}
	cmd, _ := f.command("Runtime.evaluate")
	for _, want := range []string{`behavior: "instant"`, "window.innerWidth", "window.innerHeight"} {
		if expression := evalParams(t, cmd); !strings.Contains(expression, want) {
			t.Fatalf("expression lacks %q:\n%s", want, expression)
		}
	}
}

// A shifted US-layout symbol is its base key with Shift; its character code is
// the code of a navigation key ('#' 35 is End).
func TestParseKeyStrokeShiftedSymbols(t *testing.T) {
	cases := map[string]struct {
		key, code string
		vk        int
		modifiers int
	}{
		"#":         {"#", "Digit3", 51, modShift},
		"%":         {"%", "Digit5", 53, modShift},
		"(":         {"(", "Digit9", 57, modShift},
		"Shift+4":   {"$", "Digit4", 52, modShift},
		"Shift+/":   {"?", "Slash", 191, modShift},
		"?":         {"?", "Slash", 191, modShift},
		"Control+_": {"_", "Minus", 189, modCtrl | modShift},
		"\"":        {"\"", "Quote", 222, modShift},
		"Shift+=":   {"+", "Equal", 187, modShift},
		"5":         {"5", "Digit5", 53, 0},
	}
	for chord, want := range cases {
		stroke, err := parseKeyStroke(chord)
		if err != nil {
			t.Fatal(err)
		}
		if stroke.key != want.key || stroke.code != want.code || stroke.codePoint != want.vk || stroke.modifiers != want.modifiers {
			t.Errorf("%q = %q %q vk %d modifiers %d, want %+v", chord, stroke.key, stroke.code, stroke.codePoint, stroke.modifiers, want)
		}
	}
}
