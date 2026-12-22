package authz

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/sessionid"
)

// MasterKeyID is the call log api_key of a request made with the master key.
const MasterKeyID = "master"

// HashKey returns the SHA-256 hex digest of a key: the token config stores
// and AuthService.LookupKey takes.
func HashKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ExtractCredential finds the client credential: the Authorization Bearer
// token, else x-api-key, else api-key. present is false when no credential
// header carries a value; a header that is present but empty after the
// scheme gives present true and an empty key.
func ExtractCredential(h http.Header) (key string, present bool) {
	if v := h.Get("Authorization"); v != "" {
		if len(v) >= 7 && strings.EqualFold(v[:7], "bearer ") {
			return strings.TrimSpace(v[7:]), true
		}
	}
	for _, name := range []string{"x-api-key", "api-key"} {
		if v := h.Get(name); v != "" {
			return strings.TrimSpace(v), true
		}
	}
	if h.Get("Authorization") != "" {
		return "", true
	}
	return "", false
}

// lastHeader returns the last value of a header.
func lastHeader(h http.Header, name string) (string, bool) {
	vs := h.Values(name)
	if len(vs) == 0 {
		return "", false
	}
	return vs[len(vs)-1], true
}

// ClientIP is the single address compared with allowed_ips and reported as
// the client address. Forwarded headers count only when the peer is inside
// trusted; an empty list trusts no peer.
//
// Behind a trusted peer the address is, in order:
//  1. cf-connecting-ip, when it is one IP address;
//  2. the first address in the x-forwarded-for chain, read from the right,
//     that is not itself a trusted proxy; when every hop is a trusted proxy,
//     the leftmost one;
//  3. the peer address, also when the header does not parse as a list of IP
//     addresses.
func ClientIP(req Request, trusted []netip.Prefix) string {
	if !peerTrusted(req.PeerIP, trusted) {
		return req.PeerIP
	}
	if v, ok := lastHeader(req.Headers, "cf-connecting-ip"); ok {
		if addr, err := netip.ParseAddr(strings.TrimSpace(v)); err == nil {
			return addr.Unmap().String()
		}
	}
	if vs := req.Headers.Values("x-forwarded-for"); len(vs) > 0 {
		hops := strings.Split(strings.Join(vs, ","), ",")
		for i := len(hops) - 1; i >= 0; i-- {
			addr, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
			if err != nil {
				return req.PeerIP
			}
			addr = addr.Unmap()
			if i == 0 || !peerTrusted(addr.String(), trusted) {
				return addr.String()
			}
		}
	}
	return req.PeerIP
}

func peerTrusted(peer string, trusted []netip.Prefix) bool {
	addr, err := netip.ParseAddr(peer)
	if err != nil {
		return false
	}
	for _, p := range trusted {
		if p.Contains(addr.Unmap()) {
			return true
		}
	}
	return false
}

// ParseTrustedProxies parses a comma-separated list of CIDR prefixes or
// single addresses (gateway.trusted_proxies). The result is never nil.
func ParseTrustedProxies(s string) ([]netip.Prefix, error) {
	out := []netip.Prefix{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		p, err := parseAddrOrPrefix(part)
		if err != nil {
			return nil, fmt.Errorf("authz: invalid trusted proxy entry %q", part)
		}
		out = append(out, p)
	}
	return out, nil
}

func parseAddrOrPrefix(s string) (netip.Prefix, error) {
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// EndUserID returns the end user of a request: the x-mg-end-user header,
// else the body fields user, metadata.user_id and safety_identifier, in that
// order. Only strings and whole numbers count. A metadata.user_id that is a
// client identity (Claude Code's JSON or legacy user_..._session_ string) is
// not an end user; the call log keeps it in attrs.client_user_id.
func EndUserID(req Request) string {
	if v, ok := lastHeader(req.Headers, "x-mg-end-user"); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if id := scalarString(req.Body["user"]); id != "" {
		return id
	}
	if md, ok := req.Body["metadata"].(map[string]any); ok {
		if id := scalarString(md["user_id"]); id != "" && !sessionid.IsClaudeUserID(id) {
			return id
		}
	}
	return scalarString(req.Body["safety_identifier"])
}

func scalarString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	}
	return ""
}
