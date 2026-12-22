package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
	"unicode/utf8"
)

// DefaultDomMaxBytes and DefaultDomMaxNodes bound one extraction result.
const (
	DefaultDomMaxBytes = 256 << 10
	DefaultDomMaxNodes = 200
)

// DOMElement is one matched node.
type DOMElement struct {
	Tag        string            `json:"tag"`
	Text       string            `json:"text"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// DOMResult is bounded page text and matching element data.
type DOMResult struct {
	URL           string       `json:"url"`
	Title         string       `json:"title"`
	Text          string       `json:"text,omitempty"`
	Elements      []DOMElement `json:"elements,omitempty"`
	TotalElements int          `json:"totalElements"`
	Truncated     bool         `json:"truncated,omitempty"`
}

// ExtractOptions selects DOM content. An empty selector returns body text.
type ExtractOptions struct {
	Selector string
	MaxBytes int
	MaxNodes int
	Timeout  time.Duration
}

// Extract reads page text and element attributes through Chrome's JavaScript
// engine. Output is capped by element count and total bytes.
func (p *Page) Extract(ctx context.Context, opts ExtractOptions) (*DOMResult, error) {
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultDomMaxBytes
	}
	maxNodes := opts.MaxNodes
	if maxNodes <= 0 {
		maxNodes = DefaultDomMaxNodes
	}
	perText := maxBytes / maxNodes
	if perText < 1024 {
		perText = 1024
	}
	if perText > 16<<10 {
		perText = 16 << 10
	}

	var expression string
	if opts.Selector == "" {
		// Clip in the page so a huge body is not shipped over CDP; one extra
		// unit lets the Go-side bound below still detect truncation.
		expression = fmt.Sprintf(`(() => {
			const clip = (value, limit) => {
				const text = value === undefined || value === null ? "" : String(value);
				return text.length > limit ? text.slice(0, limit) : text;
			};
			return {
				url: location.href,
				title: document.title,
				text: clip(document.body ? document.body.innerText : "", %d),
				elements: [],
				totalElements: 0
			};
		})()`, maxBytes+1)
	} else {
		selector, err := json.Marshal(opts.Selector)
		if err != nil {
			return nil, fmt.Errorf("browser: encode selector: %w", err)
		}
		expression = fmt.Sprintf(`(() => {
			const clip = (value, limit) => {
				const text = value === undefined || value === null ? "" : String(value);
				return text.length > limit ? text.slice(0, limit) : text;
			};
			const nodes = document.querySelectorAll(%s);
			const elements = [];
			const limit = Math.min(nodes.length, %d);
			let budget = %d;
			for (let i = 0; i < limit && budget > 0; i++) {
				const el = nodes[i];
				const attributes = {};
				if (el.attributes) {
					for (const attr of el.attributes) {
						if (budget <= 0) break;
						attributes[attr.name] = clip(attr.value, 2048);
						budget -= attr.name.length + attributes[attr.name].length;
					}
				}
				const raw = el.innerText !== undefined && el.innerText !== null ? el.innerText : el.textContent;
				const text = clip(raw, %d);
				budget -= text.length;
				elements.push({
					tag: (el.tagName || "").toLowerCase(),
					text,
					attributes
				});
			}
			return {url: location.href, title: document.title, text: "", elements, totalElements: nodes.length};
		})()`, string(selector), maxNodes, maxBytes+1, perText)
	}

	value, err := p.Evaluate(ctx, expression, EvalOptions{Timeout: opts.Timeout})
	if err != nil {
		return nil, err
	}
	var result DOMResult
	if value.Value != nil {
		if err := json.Unmarshal(value.Value, &result); err != nil {
			return nil, fmt.Errorf("browser: decode DOM extraction: %w", err)
		}
	}
	if result.TotalElements > len(result.Elements) {
		result.Truncated = true
	}

	// Re-bound the serialized result: page text and attributes can still be
	// large even after per-element clipping.
	remaining := maxBytes - len(result.URL) - len(result.Title)
	if remaining < 0 {
		remaining = 0
	}
	if len(result.Text) > remaining {
		result.Text, _ = truncateUTF8(result.Text, remaining)
		result.Truncated = true
		remaining = 0
	} else {
		remaining -= len(result.Text)
	}
	kept := make([]DOMElement, 0, len(result.Elements))
	for _, element := range result.Elements {
		attrCost := 0
		for name, attr := range element.Attributes {
			attrCost += len(name) + len(attr)
		}
		attributes := element.Attributes
		baseCost := len(element.Tag) + attrCost
		if baseCost > remaining {
			attributes = nil
			baseCost = len(element.Tag)
			result.Truncated = true
		}
		if baseCost > remaining {
			result.Truncated = true
			break
		}
		text, cut := truncateUTF8(element.Text, remaining-baseCost)
		if cut {
			result.Truncated = true
		}
		element.Text = text
		element.Attributes = attributes
		remaining -= baseCost + len(text)
		kept = append(kept, element)
	}
	if len(kept) != len(result.Elements) {
		result.Truncated = true
	}
	result.Elements = kept
	return &result, nil
}

// truncateUTF8 cuts s to at most max bytes without splitting a rune.
func truncateUTF8(s string, max int) (string, bool) {
	if max <= 0 {
		if s == "" {
			return s, false
		}
		return "", true
	}
	if len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}
