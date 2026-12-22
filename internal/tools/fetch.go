package tools

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"omp-lite/internal/agent"
)

const (
	fetchMaxBytes       = 2 << 20
	fetchMaxOutput      = 256 << 10
	fetchDefaultTimeout = 20 * time.Second
	fetchMaxTimeout     = 2 * time.Minute
	fetchMaxRedirects   = 5
	fetchUserAgent      = "omp-lite/0.1"
)

type fetchHandler struct {
	client    *http.Client
	allowHTTP bool
	maxBytes  int64
}

type fetchArgs struct {
	URL      string  `json:"url"`
	Timeout  float64 `json:"timeout"`
	MaxBytes int64   `json:"max_bytes"`
}

const fetchSchema = `{
  "type": "object",
  "properties": {
    "url": {"type": "string"},
    "timeout": {"type": "number", "minimum": 0.1, "maximum": 120},
    "max_bytes": {"type": "integer", "minimum": 1}
  },
  "required": ["url"],
  "additionalProperties": false
}`

func (h *fetchHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:        "fetch",
		Label:       "Fetch",
		Description: "Fetch an HTTPS URL and extract readable HTML text, links, tables, and metadata under byte and time limits. Private and loopback addresses are refused.",
		Schema:      fetchSchema,
		Approval:    "read",
	}
}

// newFetchHandler builds the production handler. A nil client installs the
// hardened default: HTTPS only, private-address refusal at dial time, bounded
// redirects, and a 20-second default timeout.
func newFetchHandler(client *http.Client) *fetchHandler {
	handler := &fetchHandler{maxBytes: fetchMaxBytes}
	if client != nil {
		handler.client = client
		return handler
	}
	handler.client = &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout: 10 * time.Second,
				Control: func(network, address string, _ syscall.RawConn) error {
					host, _, err := net.SplitHostPort(address)
					if err != nil {
						return err
					}
					addr, err := netip.ParseAddr(host)
					if err != nil {
						return fmt.Errorf("fetch: refusing unresolved address %q", host)
					}
					if ipBlocked(addr) {
						return fmt.Errorf("fetch: refusing private or loopback address %s", addr)
					}
					return nil
				},
			}).DialContext,
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= fetchMaxRedirects {
				return fmt.Errorf("fetch: stopped after %d redirects", fetchMaxRedirects)
			}
			if req.URL.Scheme != "https" {
				return fmt.Errorf("fetch: redirect to non-HTTPS URL %s refused", req.URL)
			}
			if req.URL.User != nil {
				return fmt.Errorf("fetch: redirect carrying URL credentials refused")
			}
			return nil
		},
	}
	return handler
}

func (h *fetchHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args fetchArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("fetch: invalid arguments: %v", err), IsError: true}, nil
	}
	target, err := url.Parse(strings.TrimSpace(args.URL))
	if err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("fetch: invalid URL: %v", err), IsError: true}, nil
	}
	if target.Scheme != "https" && target.Scheme != "http" {
		return agent.ToolResult{Content: fmt.Sprintf("fetch: unsupported scheme %q", target.Scheme), IsError: true}, nil
	}
	if target.Scheme != "https" && !h.allowHTTP {
		return agent.ToolResult{Content: "fetch: only HTTPS URLs are allowed", IsError: true}, nil
	}
	if target.Host == "" {
		return agent.ToolResult{Content: "fetch: URL has no host", IsError: true}, nil
	}
	if target.User != nil {
		return agent.ToolResult{Content: "fetch: URL credentials are never forwarded; remove the userinfo from the URL", IsError: true}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout(args.Timeout))
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("fetch: %v", err), IsError: true}, nil
	}
	request.Header.Set("User-Agent", fetchUserAgent)
	request.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain,application/json;q=0.9,*/*;q=0.1")

	response, err := h.client.Do(request)
	if err != nil {
		return agent.ToolResult{Content: fetchError("fetch", err), IsError: true}, nil
	}
	defer response.Body.Close()
	finalURL := response.Request.URL.String()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return agent.ToolResult{Content: fmt.Sprintf("fetch: HTTP %d for %s", response.StatusCode, finalURL), IsError: true}, nil
	}
	contentType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	limit := h.maxBytes
	if args.MaxBytes > 0 && args.MaxBytes < limit {
		limit = args.MaxBytes
	}
	if limit > fetchMaxBytes {
		limit = fetchMaxBytes
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if readErr != nil {
		return agent.ToolResult{Content: fetchError("fetch", readErr), IsError: true}, nil
	}
	truncated := int64(len(body)) > limit
	if truncated {
		body = body[:runeBoundary(body, int(limit))]
	}
	var output string
	switch {
	case contentType == "text/html" || contentType == "application/xhtml+xml" || (contentType == "" && looksLikeHTML(body)):
		page, extractErr := ExtractHTML(strings.NewReader(string(body)), response.Request.URL, limit)
		if extractErr != nil {
			return agent.ToolResult{Content: fmt.Sprintf("fetch: %s: %v", finalURL, extractErr), IsError: true}, nil
		}
		page.Truncated = page.Truncated || truncated
		output = FormatExtracted(finalURL, page)
	case strings.HasPrefix(contentType, "text/"), contentType == "application/json", contentType == "application/xml", contentType == "":
		output = string(body)
	default:
		return agent.ToolResult{Content: fmt.Sprintf("fetch: unsupported content-type %q from %s", contentType, finalURL), IsError: true}, nil
	}
	if truncated {
		output += fmt.Sprintf("\n\n… body truncated at %d bytes", limit)
	}
	return agent.ToolResult{Content: capOutput(tc, "fetch.txt", output, fetchMaxOutput)}, nil
}

// fetchTimeout is the per-call budget: the default, or the caller's seconds
// capped at fetchMaxTimeout. The request context is the only timer, so the
// client carries no timeout of its own.
func fetchTimeout(seconds float64) time.Duration {
	if seconds <= 0 {
		return fetchDefaultTimeout
	}
	return min(time.Duration(seconds*float64(time.Second)), fetchMaxTimeout)
}

func fetchError(prefix string, err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return prefix + ": timed out"
	}
	if errors.Is(err, context.Canceled) {
		return prefix + ": canceled"
	}
	return prefix + ": " + err.Error()
}

func looksLikeHTML(data []byte) bool {
	head := strings.ToLower(string(data))
	return strings.Contains(head, "<html") || strings.Contains(head, "<!doctype html")
}

// ipBlocked reports loopback, private, link-local, multicast, unspecified, and
// carrier-grade NAT ranges, including IPv4 addresses embedded in IPv4-mapped,
// NAT64 (64:ff9b::/96) and 6to4 (2002::/16) IPv6 addresses.
func ipBlocked(addr netip.Addr) bool {
	addr = addr.Unmap()
	if addr.Is6() {
		b := addr.As16()
		switch {
		case b[0] == 0x00 && b[1] == 0x64 && b[2] == 0xff && b[3] == 0x9b && [8]byte(b[4:12]) == [8]byte{}:
			return ipBlocked(netip.AddrFrom4([4]byte(b[12:16])))
		case b[0] == 0x20 && b[1] == 0x02:
			return ipBlocked(netip.AddrFrom4([4]byte(b[2:6])))
		}
	}
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	if addr.Is4() {
		octets := addr.As4()
		// 0.0.0.0/8, 100.64.0.0/10 (CGNAT), 192.0.0.0/24, 198.18.0.0/15, 240.0.0.0/4.
		switch {
		case octets[0] == 0:
			return true
		case octets[0] == 100 && octets[1] >= 64 && octets[1] <= 127:
			return true
		case octets[0] == 192 && octets[1] == 0 && octets[2] == 0:
			return true
		case octets[0] == 198 && (octets[1] == 18 || octets[1] == 19):
			return true
		case octets[0] >= 240:
			return true
		}
	}
	return false
}
