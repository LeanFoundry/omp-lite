package websearch

import (
	"encoding/json"
	"fmt"
	"strings"
)

// NoResultsText is the result body when a route returned an empty list.
const NoResultsText = "No results."

// Source is one parsed search result.
type Source struct {
	Title string
	URL   string
	Date  string
	Text  string
}

// ParseSources parses one gateway response. A missing results array is an
// error; an empty results array is a valid empty list. Entries without a
// string URL are dropped, the title falls back to the URL, and the result
// count is capped at MaxLimit.
func ParseSources(model string, body []byte) ([]Source, error) {
	var envelope struct {
		Results json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("%s returned invalid JSON: %w", model, err)
	}
	if len(envelope.Results) == 0 || string(envelope.Results) == "null" {
		return nil, fmt.Errorf("%s returned no results array", model)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(envelope.Results, &items); err != nil {
		return nil, fmt.Errorf("%s returned no results array", model)
	}
	sources := make([]Source, 0, len(items))
	for _, item := range items {
		if len(sources) >= MaxLimit {
			break
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(item, &fields); err != nil {
			continue
		}
		rawURL, ok := stringField(fields, "url")
		if !ok || rawURL == "" {
			continue
		}
		title, _ := stringField(fields, "title")
		if title == "" {
			title = rawURL
		}
		source := Source{Title: title, URL: rawURL}
		if model == ModelPerplexity {
			source.Text, _ = stringField(fields, "snippet")
			source.Date, _ = stringField(fields, "date")
		} else {
			source.Text = excerptsField(fields)
			source.Date, _ = stringField(fields, "publish_date")
		}
		sources = append(sources, source)
	}
	return sources, nil
}

func stringField(fields map[string]json.RawMessage, name string) (string, bool) {
	raw, ok := fields[name]
	if !ok {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func excerptsField(fields map[string]json.RawMessage) string {
	raw, ok := fields["excerpts"]
	if !ok {
		return ""
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return ""
	}
	parts := make([]string, 0, len(items))
	for _, item := range items {
		var text string
		if err := json.Unmarshal(item, &text); err == nil && text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n…\n")
}

// FormatSources renders the numbered result blocks the tool returns.
func FormatSources(sources []Source) string {
	if len(sources) == 0 {
		return NoResultsText
	}
	var b strings.Builder
	for i, source := range sources {
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "%d. %s — %s", i+1, source.Title, source.URL)
		if source.Date != "" {
			b.WriteString("\n   Date: ")
			b.WriteString(source.Date)
		}
		if source.Text != "" {
			b.WriteString("\n   ")
			b.WriteString(strings.ReplaceAll(source.Text, "\n", "\n   "))
		}
	}
	return b.String()
}
