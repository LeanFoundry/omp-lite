package tools

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func registerFetch(t *testing.T, h *fetchHandler) *Registry {
	t.Helper()
	r := NewRegistry()
	if err := r.Register(h); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestFetchHTMLExtraction(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(`<!doctype html><html><head>
			<title>Example Page</title>
			<meta name="description" content="A test page">
			</head><body>
			<h1>Heading</h1>
			<p>First paragraph with <a href="/docs">docs</a>.</p>
			<script>ignoreMe()</script>
			<table><tr><th>k</th><th>v</th></tr><tr><td>a</td><td>1</td></tr></table>
			</body></html>`))
	}))
	defer server.Close()
	r := registerFetch(t, &fetchHandler{client: server.Client(), allowHTTP: true, maxBytes: fetchMaxBytes})
	result := callTool(t, r, "fetch", map[string]any{"url": server.URL + "/page"}, testContext(t))
	if result.IsError {
		t.Fatal(result.Content)
	}
	for _, want := range []string{
		"# Example Page", "Description: A test page", "First paragraph", "Heading",
		"docs <" + server.URL + "/docs>", "| k | v |", "| a | 1 |",
	} {
		if !strings.Contains(result.Content, want) {
			t.Errorf("missing %q in output:\n%s", want, result.Content)
		}
	}
	if strings.Contains(result.Content, "ignoreMe") {
		t.Error("script content was extracted")
	}
}

func TestFetchPlainTextAndRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/redirect" {
			http.Redirect(w, req, "/plain", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("plain body\n"))
	}))
	defer server.Close()
	r := registerFetch(t, &fetchHandler{client: server.Client(), allowHTTP: true, maxBytes: fetchMaxBytes})
	result := callTool(t, r, "fetch", map[string]any{"url": server.URL + "/redirect"}, testContext(t))
	if result.IsError || !strings.Contains(result.Content, "plain body") {
		t.Fatalf("plain redirect = %+v", result)
	}
}

func TestFetchRejectsNonHTTPSAndCredentials(t *testing.T) {
	h := newFetchHandler(nil)
	r := registerFetch(t, h)
	result := callTool(t, r, "fetch", map[string]any{"url": "http://example.test/"}, testContext(t))
	if !result.IsError || !strings.Contains(result.Content, "only HTTPS") {
		t.Fatalf("http = %+v", result)
	}
	result = callTool(t, r, "fetch", map[string]any{"url": "https://user:pass@example.test/"}, testContext(t))
	if !result.IsError || !strings.Contains(result.Content, "credentials") {
		t.Fatalf("credentials = %+v", result)
	}
}

func TestFetchPrivateAddressRefused(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("should not reach"))
	}))
	defer server.Close()
	h := newFetchHandler(nil)
	h.allowHTTP = true // let the scheme check pass so the dial guard is exercised
	r := registerFetch(t, h)
	result := callTool(t, r, "fetch", map[string]any{"url": server.URL}, testContext(t))
	if !result.IsError || !strings.Contains(result.Content, "private or loopback") {
		t.Fatalf("private address = %+v", result)
	}
	if strings.Contains(result.Content, "should not reach") {
		t.Fatal("private address body was returned")
	}
}

func TestIPBlockedEmbeddedIPv4(t *testing.T) {
	for addr, want := range map[string]bool{
		"64:ff9b::a9fe:a9fe":   true,  // NAT64 -> 169.254.169.254
		"64:ff9b::7f00:1":      true,  // NAT64 -> 127.0.0.1
		"2002:c0a8:101::1":     true,  // 6to4 -> 192.168.1.1
		"::ffff:100.64.0.1":    true,  // IPv4-mapped CGNAT
		"64:ff9b::808:808":     false, // NAT64 -> 8.8.8.8
		"2606:4700:4700::1111": false,
	} {
		if got := ipBlocked(netip.MustParseAddr(addr)); got != want {
			t.Errorf("ipBlocked(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestFetchContentTypeAndByteLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/pdf" {
			w.Header().Set("Content-Type", "application/pdf")
			w.Write([]byte("%PDF-1.7"))
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte(strings.Repeat("x", 5000)))
	}))
	defer server.Close()
	r := registerFetch(t, &fetchHandler{client: server.Client(), allowHTTP: true, maxBytes: 1000})
	result := callTool(t, r, "fetch", map[string]any{"url": server.URL + "/pdf"}, testContext(t))
	if !result.IsError || !strings.Contains(result.Content, "unsupported content-type") {
		t.Fatalf("pdf = %+v", result)
	}
	result = callTool(t, r, "fetch", map[string]any{"url": server.URL + "/big", "max_bytes": 100}, testContext(t))
	if result.IsError || !strings.Contains(result.Content, "truncated at 100 bytes") {
		t.Fatalf("byte limit = %+v", result)
	}
}

func TestFetchByteLimitKeepsRunesWhole(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte(strings.Repeat("\u00e9", 100)))
	}))
	defer server.Close()
	r := registerFetch(t, &fetchHandler{client: server.Client(), allowHTTP: true, maxBytes: fetchMaxBytes})
	result := callTool(t, r, "fetch", map[string]any{"url": server.URL, "max_bytes": 101}, testContext(t))
	if result.IsError || !utf8.ValidString(result.Content) {
		t.Fatalf("byte limit cut a rune: %+v", result)
	}
}

func TestExtractHTMLFixture(t *testing.T) {
	html := `<html><head><title>T</title></head><body>
		<ul><li>one</li><li>two</li></ul>
		<pre>code  line</pre>
		<a href="https://example.test/x">link text</a>
		</body></html>`
	page, err := ExtractHTMLText(strings.NewReader(html), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if page.Title != "T" {
		t.Errorf("title = %q", page.Title)
	}
	if !strings.Contains(page.Text, "- one") || !strings.Contains(page.Text, "```\ncode  line\n```") {
		t.Errorf("text = %q", page.Text)
	}
	if len(page.Links) != 1 || page.Links[0].Href != "https://example.test/x" {
		t.Errorf("links = %+v", page.Links)
	}
}

func TestFetchSchemaRejectsBadURL(t *testing.T) {
	r := registerFetch(t, newFetchHandler(nil))
	raw, _ := json.Marshal(map[string]any{"url": "ftp://example.test/x"})
	result, _ := r.Call(t.Context(), "fetch", raw, testContext(t))
	if !result.IsError || !strings.Contains(result.Content, "unsupported scheme") {
		t.Fatalf("ftp = %+v", result)
	}
}

func TestFetchTimeoutIsNotCappedAtDefault(t *testing.T) {
	if got := newFetchHandler(nil).client.Timeout; got != 0 {
		t.Errorf("client timeout = %s; it would cap the per-call timeout", got)
	}
	cases := []struct {
		requested float64
		want      time.Duration
	}{
		{0, fetchDefaultTimeout},
		{60, time.Minute},
		{500, 2 * time.Minute},
	}
	for _, tc := range cases {
		if got := fetchTimeout(tc.requested); got != tc.want {
			t.Errorf("fetchTimeout(%v) = %s, want %s", tc.requested, got, tc.want)
		}
	}
}
