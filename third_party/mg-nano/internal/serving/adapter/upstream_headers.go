package adapter

import (
	"net/http"
	"net/textproto"
	"strings"
)

// UpstreamHeaderPrefix prefixes every provider response header the gateway
// echoes to the client.
const UpstreamHeaderPrefix = "x-mg-upstream-"

// notEchoed are provider headers that describe the provider connection or the
// provider body's encoding, or set client state; echoing them would corrupt
// the client response.
var notEchoed = map[string]bool{
	"connection": true, "keep-alive": true, "proxy-authenticate": true,
	"proxy-authorization": true, "te": true, "trailer": true,
	"transfer-encoding": true, "upgrade": true, "content-length": true,
	"content-encoding": true, "set-cookie": true,
}

// UpstreamHeaders returns the client response headers that echo the provider
// response headers h: each header "<Name>" becomes "x-mg-upstream-<name>"
// (lower case) with all its values. Connection, framing and cookie headers
// are not echoed. It returns an empty header when h is nil.
func UpstreamHeaders(h http.Header) http.Header {
	out := make(http.Header, len(h))
	for name, values := range h {
		lower := strings.ToLower(name)
		if notEchoed[lower] {
			continue
		}
		out[textproto.CanonicalMIMEHeaderKey(UpstreamHeaderPrefix+lower)] = append([]string(nil), values...)
	}
	return out
}
