package provider

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// BilledError marks work that the provider has already charged for (image
// generation is the canonical case). Once the upstream accepted and billed the
// request, replaying it can bill twice, so the retry policy never does.
//
// Classify preserves the inner failure's kind and status but forces Retryable
// to false. Errors may instead implement `Billed() bool` directly.
type BilledError struct {
	Err error
}

// Error implements error.
func (e *BilledError) Error() string {
	if e == nil || e.Err == nil {
		return "provider: billed request"
	}
	return e.Err.Error()
}

// Unwrap exposes the underlying failure to Classify and callers.
func (e *BilledError) Unwrap() error { return e.Err }

// Billed reports that the request must never be replayed.
func (e *BilledError) Billed() bool { return true }

// Classify maps any error onto the provider retry taxonomy. It never returns
// nil. Context cancellation is an aborted, non-retryable failure; a context
// deadline is a retryable timeout, because the request never completed.
func Classify(err error) *Error {
	if err == nil {
		return &Error{Kind: "unknown", Message: "nil error", Retryable: false}
	}

	billed := isBilled(err)

	var direct *Error
	if errors.As(err, &direct) && direct != nil {
		out := *direct
		if out.Kind == "" {
			out.Kind = kindForStatus(out.StatusCode)
			// A bare status has no explicit retry verdict; derive it.
			if out.StatusCode > 0 {
				out.Retryable = isRetryableStatus(out.StatusCode)
			}
		}
		if out.Message == "" {
			out.Message = out.Kind + " error"
		}
		switch out.Kind {
		case "image", "billed":
			// An image request may have been billed even when the failure
			// looks transient. Never replay it.
			out.Retryable = false
		}
		if billed {
			out.Retryable = false
		}
		return &out
	}
	if errors.Is(err, context.Canceled) {
		return &Error{Kind: "aborted", Message: "request aborted", Retryable: false}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &Error{Kind: "timeout", Message: "request deadline exceeded", Retryable: true}
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return &Error{Kind: "timeout", Message: err.Error(), Retryable: !billed}
		}
		return &Error{Kind: "network", Message: err.Error(), Retryable: !billed}
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		kind := "network"
		if urlErr.Timeout() {
			kind = "timeout"
		}
		return &Error{Kind: kind, Message: urlErr.Error(), Retryable: !billed}
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return &Error{Kind: "network", Message: "stream ended unexpectedly", Retryable: !billed}
	}

	// Wrapped transport failures do not always satisfy net.Error (for example a
	// plain errors.New from a test double or an older proxy). Match the
	// canonical transport phrasings rather than treating them as permanent.
	message := strings.ToLower(err.Error())
	timeoutPhrases := []string{"i/o timeout", "timed out", "tls handshake timeout", "deadline exceeded"}
	for _, phrase := range timeoutPhrases {
		if strings.Contains(message, phrase) {
			return &Error{Kind: "timeout", Message: err.Error(), Retryable: !billed}
		}
	}
	networkPhrases := []string{
		"connection refused", "connection reset", "connection aborted",
		"broken pipe", "no such host", "network is unreachable",
		"temporary failure in name resolution", "unexpected eof",
		"stream ended unexpectedly", "stream closed",
	}
	for _, phrase := range networkPhrases {
		if strings.Contains(message, phrase) {
			return &Error{Kind: "network", Message: err.Error(), Retryable: !billed}
		}
	}

	return &Error{Kind: "unknown", Message: err.Error(), Retryable: false}
}

// Retryable reports whether another attempt has a realistic chance of
// succeeding. Billed image work is never retried, whatever its status.
func Retryable(err error) bool {
	return Classify(err).Retryable
}

func isBilled(err error) bool {
	var billed *BilledError
	if errors.As(err, &billed) {
		return true
	}
	var marker interface{ Billed() bool }
	if errors.As(err, &marker) {
		return marker.Billed()
	}
	return false
}

// retryableStatus is the canonical transient HTTP set: 408, 429 and every 5xx.
// Every other 4xx is a request the provider rejected permanently.
func isRetryableStatus(status int) bool {
	return status == 408 || status == 429 || status >= 500
}

// kindForStatus maps an HTTP status onto the contract's Kind vocabulary.
func kindForStatus(status int) string {
	switch {
	case status == 0:
		return "unknown"
	case status == 401 || status == 403:
		return "auth"
	case status == 408:
		return "timeout"
	case status == 429:
		return "rate_limit"
	case status >= 500:
		return "server"
	case status >= 400:
		return "validation"
	default:
		return "unknown"
	}
}

// promptRefusal is the provider's refusal of the prompt's content; the same
// prompt is refused again, whatever status the refusal came with.
var promptRefusal = regexp.MustCompile(`(?i)\byour prompt was flagged as potentially violating our usage policy\b`)

// httpError builds a redacted, classified HTTP failure from a non-2xx body.
func httpError(status int, detail, apiKey string) *Error {
	detail = strings.TrimSpace(detail)
	if detail == "" {
		detail = "empty response body"
	}
	// Redact first so a key straddling the cut is not left as a prefix, then
	// bound a gateway body that echoes an entire HTML page.
	detail = redactSecrets(detail, apiKey)
	if len(detail) > 4096 {
		detail = cutUTF8(detail, 4096) + "..."
	}
	return &Error{
		StatusCode: status,
		Kind:       kindForStatus(status),
		Message:    detail,
		Retryable:  isRetryableStatus(status) && !promptRefusal.MatchString(detail),
	}
}

// retryAfter reads the provider's requested delay from retry-after-ms and
// Retry-After (seconds or an HTTP date), taking the longer, as omp does.
func retryAfter(h http.Header) time.Duration {
	var delay time.Duration
	if ms, err := strconv.ParseFloat(strings.TrimSpace(h.Get("Retry-After-Ms")), 64); err == nil && ms > 0 {
		delay = time.Duration(ms * float64(time.Millisecond))
	}
	value := strings.TrimSpace(h.Get("Retry-After"))
	if secs, err := strconv.ParseFloat(value, 64); err == nil {
		if secs > 0 {
			delay = max(delay, time.Duration(secs*float64(time.Second)))
		}
	} else if at, err := http.ParseTime(value); err == nil {
		delay = max(delay, time.Until(at))
	}
	return delay
}

// noReplay reports the provider's x-should-retry: false.
func noReplay(h http.Header) bool {
	return strings.EqualFold(strings.TrimSpace(h.Get("X-Should-Retry")), "false")
}

// permanentTransportFailure reports failures a retry cannot fix: certificate
// verification, an unsupported URL scheme, and a proxy that demands credentials.
func permanentTransportFailure(err error) bool {
	var unknownAuthority x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var hostname x509.HostnameError
	if errors.As(err, &unknownAuthority) || errors.As(err, &invalid) || errors.As(err, &hostname) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "unsupported protocol scheme") ||
		strings.Contains(message, "proxy authentication required")
}

// transportError classifies a dial/read failure from net/http.
func transportError(err error, apiKey string) *Error {
	if err == nil {
		return &Error{Kind: "unknown", Message: "transport error", Retryable: false}
	}
	var netErr net.Error
	kind := "network"
	retryable := true
	if errors.As(err, &netErr) && netErr.Timeout() {
		kind = "timeout"
	}
	if permanentTransportFailure(err) {
		retryable = false
	}
	return &Error{
		Kind:      kind,
		Message:   redactSecrets(err.Error(), apiKey),
		Retryable: retryable,
	}
}
