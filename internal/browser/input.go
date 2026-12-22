package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// ElementPoint is a resolved element center in viewport CSS pixels.
type ElementPoint struct {
	Found   bool    `json:"found"`
	Visible bool    `json:"visible"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	Width   float64 `json:"width"`
	Height  float64 `json:"height"`
	Outside bool    `json:"outside"` // the center is outside the viewport
}

// ElementPoint finds selector, scrolls it into view and returns its center.
func (p *Page) ElementPoint(ctx context.Context, selector string, timeout time.Duration) (*ElementPoint, error) {
	if strings.TrimSpace(selector) == "" {
		return nil, fmt.Errorf("browser: empty element selector")
	}
	encoded, err := json.Marshal(selector)
	if err != nil {
		return nil, err
	}
	expression := fmt.Sprintf(`(() => {
		const el = document.querySelector(%s);
		if (!el) return {found: false, visible: false};
		// instant: a page's scroll-behavior:smooth would still be scrolling below.
		el.scrollIntoView({block: "center", inline: "center", behavior: "instant"});
		const rect = el.getBoundingClientRect();
		const style = getComputedStyle(el);
		const visible = rect.width > 0 && rect.height > 0 && style.visibility !== "hidden" && style.display !== "none";
		const x = rect.left + rect.width / 2;
		const y = rect.top + rect.height / 2;
		return {
			found: true,
			visible,
			outside: x < 0 || y < 0 || x >= window.innerWidth || y >= window.innerHeight,
			x,
			y,
			width: rect.width,
			height: rect.height
		};
	})()`, string(encoded))
	result, err := p.Evaluate(ctx, expression, EvalOptions{Timeout: timeout})
	if err != nil {
		return nil, err
	}
	var point ElementPoint
	if result.Value == nil {
		return nil, fmt.Errorf("browser: element %q: no layout result", selector)
	}
	if err := json.Unmarshal(result.Value, &point); err != nil {
		return nil, fmt.Errorf("browser: element %q: %w", selector, err)
	}
	if !point.Found {
		return nil, fmt.Errorf("%w: %s", ErrElementNotFound, selector)
	}
	if !point.Visible {
		return nil, fmt.Errorf("%w: %s", ErrElementNotVisible, selector)
	}
	return &point, nil
}

// Focus scrolls selector into view and focuses it.
func (p *Page) Focus(ctx context.Context, selector string, timeout time.Duration) error {
	point, err := p.ElementPoint(ctx, selector, timeout)
	if err != nil {
		return err
	}
	_ = point
	encoded, _ := json.Marshal(selector)
	expression := fmt.Sprintf(`(() => {
		const el = document.querySelector(%s);
		if (!el) return false;
		el.focus();
		return true;
	})()`, string(encoded))
	result, err := p.Evaluate(ctx, expression, EvalOptions{Timeout: timeout})
	if err != nil {
		return err
	}
	if result.String() != "true" {
		return fmt.Errorf("%w: %s", ErrElementNotFound, selector)
	}
	return nil
}

// ClickOptions describes one pointer click.
type ClickOptions struct {
	Selector   string
	Button     string // left (default), right, middle
	ClickCount int
	Timeout    time.Duration
}

// Click dispatches a real mouse press and release at the element center.
func (p *Page) Click(ctx context.Context, opts ClickOptions) (*ElementPoint, error) {
	point, err := p.ElementPoint(ctx, opts.Selector, opts.Timeout)
	if err != nil {
		return nil, err
	}
	if point.Outside {
		return nil, fmt.Errorf("%w: %s: its center is outside the viewport", ErrElementNotVisible, opts.Selector)
	}
	button := strings.ToLower(strings.TrimSpace(opts.Button))
	if button == "" {
		button = "left"
	}
	var buttons int
	switch button {
	case "left":
		buttons = 1
	case "right":
		buttons = 2
	case "middle":
		buttons = 4
	default:
		return nil, fmt.Errorf("browser: unsupported mouse button %q", opts.Button)
	}
	clickCount := opts.ClickCount
	if clickCount <= 0 {
		clickCount = 1
	}
	base := map[string]any{"x": point.X, "y": point.Y, "button": button, "clickCount": clickCount}
	if err := p.dispatchInput(ctx, opts.Timeout, "", map[string]any{
		"type": "mouseMoved", "x": point.X, "y": point.Y, "button": "none", "buttons": 0,
	}); err != nil {
		return nil, err
	}
	pressed := cloneParams(base)
	pressed["type"] = "mousePressed"
	pressed["buttons"] = buttons
	if err := p.dispatchInput(ctx, opts.Timeout, "", pressed); err != nil {
		return nil, err
	}
	released := cloneParams(base)
	released["type"] = "mouseReleased"
	released["buttons"] = 0
	if err := p.dispatchInput(ctx, opts.Timeout, "", released); err != nil {
		return nil, err
	}
	return point, nil
}

func cloneParams(params map[string]any) map[string]any {
	out := make(map[string]any, len(params)+1)
	for key, value := range params {
		out[key] = value
	}
	return out
}

func (p *Page) dispatchInput(ctx context.Context, timeout time.Duration, method string, params map[string]any) error {
	if method == "" {
		method = "Input.dispatchMouseEvent"
	}
	_, err := p.call(ctx, timeout, method, params)
	return err
}

// TypeOptions describes text entry into a focused element.
type TypeOptions struct {
	Selector string
	Text     string
	Clear    bool
	Submit   bool
	Timeout  time.Duration
}

// Type focuses selector, optionally clears it, and inserts text.
func (p *Page) Type(ctx context.Context, opts TypeOptions) error {
	if err := p.Focus(ctx, opts.Selector, opts.Timeout); err != nil {
		return err
	}
	if opts.Clear {
		encoded, _ := json.Marshal(opts.Selector)
		expression := fmt.Sprintf(`(() => {
			const el = document.querySelector(%s);
			if (!el) return false;
			if ("value" in el) {
				el.value = "";
			} else if (el.isContentEditable) {
				el.textContent = "";
			} else {
				return false;
			}
			el.dispatchEvent(new Event("input", {bubbles: true}));
			return true;
		})()`, string(encoded))
		result, err := p.Evaluate(ctx, expression, EvalOptions{Timeout: opts.Timeout})
		if err != nil {
			return err
		}
		if result.String() != "true" {
			return fmt.Errorf("browser: element %q does not accept text", opts.Selector)
		}
	}
	if opts.Text != "" {
		if _, err := p.call(ctx, opts.Timeout, "Input.insertText", map[string]any{"text": opts.Text}); err != nil {
			return err
		}
	}
	if opts.Submit {
		return p.Press(ctx, KeyOptions{Selector: opts.Selector, Keys: "Enter", Timeout: opts.Timeout})
	}
	return nil
}

// KeyOptions describes a key chord such as Enter or Control+A.
type KeyOptions struct {
	Selector string
	Keys     string
	Timeout  time.Duration
}

// Press focuses selector when given and dispatches the key chord.
func (p *Page) Press(ctx context.Context, opts KeyOptions) error {
	if opts.Selector != "" {
		if err := p.Focus(ctx, opts.Selector, opts.Timeout); err != nil {
			return err
		}
	}
	stroke, err := parseKeyStroke(opts.Keys)
	if err != nil {
		return err
	}
	down := map[string]any{
		"type":                  "keyDown",
		"key":                   stroke.key,
		"code":                  stroke.code,
		"windowsVirtualKeyCode": stroke.codePoint,
		"nativeVirtualKeyCode":  stroke.codePoint,
		"modifiers":             stroke.modifiers,
	}
	if stroke.text != "" && stroke.modifiers&(modAlt|modCtrl|modMeta) == 0 {
		down["text"] = stroke.text
		down["unmodifiedText"] = stroke.text
	}
	if stroke.raw {
		down["type"] = "rawKeyDown"
	}
	if _, err := p.call(ctx, opts.Timeout, "Input.dispatchKeyEvent", down); err != nil {
		return err
	}
	up := map[string]any{
		"type":                  "keyUp",
		"key":                   stroke.key,
		"code":                  stroke.code,
		"windowsVirtualKeyCode": stroke.codePoint,
		"nativeVirtualKeyCode":  stroke.codePoint,
		"modifiers":             stroke.modifiers,
	}
	_, err = p.call(ctx, opts.Timeout, "Input.dispatchKeyEvent", up)
	return err
}

const (
	modAlt   = 1
	modCtrl  = 2
	modMeta  = 4
	modShift = 8
)

type keyStroke struct {
	key       string
	code      string
	codePoint int
	text      string
	modifiers int
	raw       bool
}

func parseKeyStroke(chord string) (keyStroke, error) {
	chord = strings.TrimSpace(chord)
	var parts []string
	if chord == "+" {
		parts = []string{"+"}
	} else if strings.HasSuffix(chord, "++") {
		// A trailing "++" is the modifiers followed by the literal plus key.
		parts = append(strings.Split(strings.TrimSuffix(chord, "++"), "+"), "+")
	} else {
		parts = strings.Split(chord, "+")
	}
	if len(parts) == 0 || strings.TrimSpace(parts[len(parts)-1]) == "" {
		return keyStroke{}, fmt.Errorf("browser: empty key chord")
	}
	modifiers := 0
	for _, part := range parts[:len(parts)-1] {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "alt", "option":
			modifiers |= modAlt
		case "ctrl", "control":
			modifiers |= modCtrl
		case "meta", "cmd", "command", "win", "super":
			modifiers |= modMeta
		case "shift":
			modifiers |= modShift
		default:
			return keyStroke{}, fmt.Errorf("browser: unknown key modifier %q", part)
		}
	}
	name := strings.TrimSpace(parts[len(parts)-1])
	if def, ok := namedKeys[strings.ToLower(name)]; ok {
		def.modifiers = modifiers
		return def, nil
	}
	if utf8.RuneCountInString(name) == 1 {
		r, _ := utf8.DecodeRuneInString(name)
		key := name
		// "+" keeps its own entry in punctuationKeys and takes no implied Shift.
		if i := strings.IndexRune(shiftedSymbols, r); i >= 0 && r != '+' {
			r = rune(unshiftedKeys[i])
			modifiers |= modShift
		} else if modifiers&modShift != 0 {
			key = strings.ToUpper(name)
			if i := strings.IndexRune(unshiftedKeys, r); i >= 0 {
				key = shiftedSymbols[i : i+1]
			}
		}
		stroke := keyStroke{key: key, code: runeCode(r), codePoint: runeCodePoint(r), text: key, modifiers: modifiers}
		if modifiers&(modAlt|modCtrl|modMeta) != 0 {
			stroke.text = ""
			stroke.raw = true
		}
		return stroke, nil
	}
	return keyStroke{}, fmt.Errorf("browser: unknown key %q", name)
}

// The US-layout keys and, in the same order, what Shift makes them type.
const (
	unshiftedKeys  = "`1234567890-=[]\\;',./"
	shiftedSymbols = "~!@#$%^&*()_+{}|:\"<>?"
)

// punctuationKeys maps US-layout punctuation to its KeyboardEvent code and
// Windows OEM virtual key code. "+" is the shifted Equal key.
var punctuationKeys = map[rune]struct {
	code string
	vk   int
}{
	',': {"Comma", 188}, '.': {"Period", 190}, '-': {"Minus", 189}, '=': {"Equal", 187},
	'+': {"Equal", 187}, '/': {"Slash", 191}, ';': {"Semicolon", 186}, '\'': {"Quote", 222},
	'[': {"BracketLeft", 219}, ']': {"BracketRight", 221}, '\\': {"Backslash", 220}, '`': {"Backquote", 192},
}

func runeCode(r rune) string {
	switch {
	case r >= 'a' && r <= 'z':
		return "Key" + strings.ToUpper(string(r))
	case r >= 'A' && r <= 'Z':
		return "Key" + string(r)
	case r >= '0' && r <= '9':
		return "Digit" + string(r)
	}
	return punctuationKeys[r].code
}

func runeCodePoint(r rune) int {
	switch {
	case r >= 'a' && r <= 'z':
		return int(r - 'a' + 'A')
	case r >= 'A' && r <= 'Z':
		return int(r)
	}
	if key, ok := punctuationKeys[r]; ok {
		return key.vk
	}
	return int(r)
}

var namedKeys = map[string]keyStroke{
	"enter":      {key: "Enter", code: "Enter", codePoint: 13, text: "\r"},
	"tab":        {key: "Tab", code: "Tab", codePoint: 9, text: "\t"},
	"backspace":  {key: "Backspace", code: "Backspace", codePoint: 8, raw: true},
	"delete":     {key: "Delete", code: "Delete", codePoint: 46, raw: true},
	"escape":     {key: "Escape", code: "Escape", codePoint: 27, raw: true},
	"space":      {key: " ", code: "Space", codePoint: 32, text: " "},
	"arrowleft":  {key: "ArrowLeft", code: "ArrowLeft", codePoint: 37, raw: true},
	"arrowup":    {key: "ArrowUp", code: "ArrowUp", codePoint: 38, raw: true},
	"arrowright": {key: "ArrowRight", code: "ArrowRight", codePoint: 39, raw: true},
	"arrowdown":  {key: "ArrowDown", code: "ArrowDown", codePoint: 40, raw: true},
	"home":       {key: "Home", code: "Home", codePoint: 36, raw: true},
	"end":        {key: "End", code: "End", codePoint: 35, raw: true},
	"pageup":     {key: "PageUp", code: "PageUp", codePoint: 33, raw: true},
	"pagedown":   {key: "PageDown", code: "PageDown", codePoint: 34, raw: true},
	"insert":     {key: "Insert", code: "Insert", codePoint: 45, raw: true},
	"f1":         {key: "F1", code: "F1", codePoint: 112, raw: true},
	"f2":         {key: "F2", code: "F2", codePoint: 113, raw: true},
	"f3":         {key: "F3", code: "F3", codePoint: 114, raw: true},
	"f4":         {key: "F4", code: "F4", codePoint: 115, raw: true},
	"f5":         {key: "F5", code: "F5", codePoint: 116, raw: true},
	"f6":         {key: "F6", code: "F6", codePoint: 117, raw: true},
	"f7":         {key: "F7", code: "F7", codePoint: 118, raw: true},
	"f8":         {key: "F8", code: "F8", codePoint: 119, raw: true},
	"f9":         {key: "F9", code: "F9", codePoint: 120, raw: true},
	"f10":        {key: "F10", code: "F10", codePoint: 121, raw: true},
	"f11":        {key: "F11", code: "F11", codePoint: 122, raw: true},
	"f12":        {key: "F12", code: "F12", codePoint: 123, raw: true},
}

// ScrollOptions describes a wheel scroll at a point or element.
type ScrollOptions struct {
	Selector string
	DeltaX   float64
	DeltaY   float64
	X        float64
	Y        float64
	Timeout  time.Duration
}

// Scroll dispatches a wheel event. With a selector the wheel lands on the
// element center; otherwise it uses X/Y.
func (p *Page) Scroll(ctx context.Context, opts ScrollOptions) error {
	x, y := opts.X, opts.Y
	if opts.Selector != "" {
		point, err := p.ElementPoint(ctx, opts.Selector, opts.Timeout)
		if err != nil {
			return err
		}
		x, y = point.X, point.Y
	}
	params := map[string]any{
		"type":   "mouseWheel",
		"x":      x,
		"y":      y,
		"deltaX": opts.DeltaX,
		"deltaY": opts.DeltaY,
	}
	_, err := p.call(ctx, opts.Timeout, "Input.dispatchMouseEvent", params)
	return err
}
