// Package usage reads a provider's account quota for the status line. It
// ports omp's usage providers, of which only Command Code is supported.
package usage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// ErrUnauthorized means the provider rejected the key with a 401. Every other
// failure reads as "no report" and the caller keeps what it already shows.
var ErrUnauthorized = errors.New("usage: unauthorized")

// RequestTimeout bounds one whole Fetch.
const RequestTimeout = 10 * time.Second

// Report is one provider's quota windows.
type Report struct {
	Provider string
	PlanType string
	Limits   []Limit
}

// Limit is one quota window. ID is "5h" or "7d". HasFraction is false when
// the provider sent no positive cap, so UsedFraction carries no value.
type Limit struct {
	ID           string
	WindowID     string
	UsedFraction float64
	HasFraction  bool
	ResetsAt     time.Time // zero when unknown
}

type fetcher func(ctx context.Context, client *http.Client, baseURL, apiKey string) (*Report, error)

var fetchers = map[string]fetcher{
	"commandcode": fetchCommandCode,
}

// Supports reports whether Fetch can read the provider's quota.
func Supports(provider string) bool {
	_, ok := fetchers[provider]
	return ok
}

// Fetch reads the provider's quota with the API key. baseURL is the provider's
// configured inference base; blank means the provider's default host.
func Fetch(ctx context.Context, client *http.Client, provider, baseURL, apiKey string) (*Report, error) {
	f, ok := fetchers[provider]
	if !ok {
		return nil, fmt.Errorf("usage: provider %q has no usage source", provider)
	}
	return f(ctx, client, baseURL, apiKey)
}
