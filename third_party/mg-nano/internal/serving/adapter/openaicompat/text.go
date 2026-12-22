package openaicompat

import (
	"bytes"
	"encoding/json"
)

// CompactJSON returns the JSON value raw as compact text: whitespace removed,
// member order and string contents unchanged. It fails when raw is not valid
// JSON. Adapters use it where a provider takes JSON as a string, such as tool
// call arguments.
func CompactJSON(raw []byte) (string, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, bytes.TrimSpace(raw)); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// Str renders the JSON value raw as text: a string without its quotes, any
// other value as compact JSON.
func Str(raw []byte) (string, error) {
	if s, ok := String(raw); ok {
		return s, nil
	}
	return CompactJSON(raw)
}

// Truncate returns the first n code points of s.
func Truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}
