package authz

import (
	"context"
	"crypto/subtle"
	"net/netip"
	"strings"
	"sync/atomic"

	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// Checker decides admission for inference requests. The master key is the
// only credential it accepts.
//
// Admission has two steps: Authenticate checks the credential and returns an
// *Auth or a *Denial, and Auth.Limit returns an *Admission, which the caller
// finishes exactly once when the request ends. There are no budgets or rate
// limits, so Limit and Finish do nothing.
type Checker struct {
	trusted atomic.Pointer[trustedEntry]
}

type trustedEntry struct {
	list   []string
	parsed []netip.Prefix
}

// NewChecker returns a Checker.
func NewChecker() *Checker { return &Checker{} }

// ClientIP is the client address of a request under the gateway's
// trusted_proxies setting: forwarded headers count only when the peer is one
// of them.
func (c *Checker) ClientIP(v *settings.Version, req Request) string {
	return ClientIP(req, c.trustedFor(v))
}

// trustedFor parses gateway.trusted_proxies once per distinct list. An entry
// that does not parse trusts nothing (settings validates the list, so this
// does not happen for a built version).
func (c *Checker) trustedFor(v *settings.Version) []netip.Prefix {
	list := v.Gateway.TrustedProxies
	if e := c.trusted.Load(); e != nil && equalStrings(e.list, list) {
		return e.parsed
	}
	parsed, err := ParseTrustedProxies(strings.Join(list, ","))
	if err != nil {
		parsed = []netip.Prefix{}
	}
	c.trusted.Store(&trustedEntry{list: list, parsed: parsed})
	return parsed
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Auth is a request that passed authentication.
type Auth struct {
	// Principal is who made the request.
	Principal Principal
	// Model is the requested model name, "" when the request names none.
	Model string
	// Group is the model group Model resolves to through the router aliases.
	Group string

	v *settings.Version
}

// Budgeted reports whether the request is held against a budget, so its
// estimated cost matters. It never is.
func (a *Auth) Budgeted() bool { return false }

// VisibleModels lists the model names this caller may request: the
// advertised models.
func (a *Auth) VisibleModels() []string { return publicModels(a.v, "", nil) }

// Authenticate checks req under the settings v. The error is a *Denial for
// a rejected request.
func (c *Checker) Authenticate(_ context.Context, v *settings.Version, req Request) (*Auth, error) {
	cred, present := ExtractCredential(req.Headers)
	if !present || cred == "" {
		return nil, authDenial(CodeInvalidAPIKey, "No API key provided. Send it as a Bearer token or in the x-api-key or api-key header.")
	}
	if v.MasterKey == "" || subtle.ConstantTimeCompare([]byte(cred), []byte(v.MasterKey)) != 1 {
		return nil, withAPIKey(authDenial(CodeInvalidAPIKey, "Invalid API key."), HashKey(cred), nil)
	}
	p := Principal{KeyHash: MasterKeyID, IsMaster: true, IsAdmin: true, EndUserID: EndUserID(req)}
	return &Auth{Principal: p, Model: req.Model, Group: resolveGroup(v, nil, req.Model), v: v}, nil
}

// withAPIKey attaches the call log identity to a denial.
func withAPIKey(d *Denial, hash string, p *Principal) *Denial {
	d.APIKey = hash
	d.Principal = p
	return d
}

// Limit returns the Admission of the request; nothing is reserved.
func (a *Auth) Limit(_ context.Context, _ float64) (*Admission, error) {
	return &Admission{Principal: a.Principal, Model: a.Model, Group: a.Group}, nil
}

// Admission is an admitted request. Call Finish exactly once when the
// request ends.
type Admission struct {
	// Principal is who made the request.
	Principal Principal
	// Model and Group are the requested model name and its model group.
	Model, Group string
}

// Finish ends the request; there is nothing to give back or charge.
func (a *Admission) Finish(context.Context, bool, int64, float64) error { return nil }
