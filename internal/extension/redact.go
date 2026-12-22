package extension

import (
	"sort"
	"strings"
	"sync"
)

const minRedactLen = 8

// Redactor replaces registered secret values in extension logs and errors.
// Values shorter than minRedactLen bytes are ignored: redacting them would
// corrupt ordinary words (a dummy local-provider key such as "ollama") without
// protecting a real credential.
type Redactor struct {
	// Scrub, if set, is applied to the text after the registered values are
	// replaced, so the host's own secret set is redacted too. Set it before
	// the redactor is used.
	Scrub func(string) string

	mu     sync.Mutex
	values []string
}

// Add registers a value to redact. Empty and very short values are skipped.
func (r *Redactor) Add(value string) {
	value = strings.TrimSpace(value)
	if len(value) < minRedactLen {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, known := range r.values {
		if known == value {
			return
		}
	}
	r.values = append(r.values, value)
	sort.Slice(r.values, func(i, j int) bool { return len(r.values[i]) > len(r.values[j]) })
}

// Redact returns text with every registered value replaced by [redacted].
func (r *Redactor) Redact(text string) string {
	if text == "" {
		return text
	}
	r.mu.Lock()
	values := append([]string(nil), r.values...)
	r.mu.Unlock()
	for _, value := range values {
		text = strings.ReplaceAll(text, value, "[redacted]")
	}
	if r.Scrub != nil {
		text = r.Scrub(text)
	}
	return text
}

// RedactError keeps the error type while removing credential values.
func (r *Redactor) RedactError(err error) error {
	if err == nil {
		return nil
	}
	return &redactedError{err: err, message: r.Redact(err.Error())}
}

type redactedError struct {
	err     error
	message string
}

func (e *redactedError) Error() string { return e.message }
func (e *redactedError) Unwrap() error { return e.err }
