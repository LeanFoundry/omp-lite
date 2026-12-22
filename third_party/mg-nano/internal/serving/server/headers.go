package server

import (
	"net/http"
	"strconv"
	"time"
)

// setHeaders adds the x-mg-* response headers that describe the request so
// far. It runs once, just before the status line is written, for every
// answer: a provider response, a rejection or a stream's first event. Empty
// values are left out. The names are lower case on the wire.
func (c *Call) setHeaders(h http.Header) {
	set := func(name, value string) {
		if value != "" {
			h[name] = []string{value}
		}
	}
	set("x-mg-request-id", c.ID)
	set("x-mg-version", c.H.Version)
	if c.authed {
		p := c.Principal
		set("x-mg-model-group", c.modelGroup())
		set("x-mg-key-name", p.KeyName)
		if p.TPMLimit != nil {
			set("x-mg-key-tpm-limit", strconv.FormatInt(*p.TPMLimit, 10))
		}
		if p.RPMLimit != nil {
			set("x-mg-key-rpm-limit", strconv.FormatInt(*p.RPMLimit, 10))
		}
		if p.MaxBudget != nil {
			set("x-mg-key-max-budget", formatFloat(*p.MaxBudget))
		}
		set("x-mg-key-spend", formatFloat(p.Spend))
	}
	if c.Dep != nil {
		set("x-mg-deployment-id", c.Dep.ID)
		set("x-mg-upstream-base", c.Dep.BaseURL)
	}
	if c.Attempts > 0 {
		set("x-mg-retries", strconv.Itoa(c.retries()))
		set("x-mg-fallbacks", strconv.Itoa(c.fallbacks()))
		set("x-mg-timeout", c.timeoutText)
	}
	if c.priced {
		set("x-mg-cost", formatFloat(c.cost))
		set("x-mg-cost-list", formatFloat(c.listCost))
		if c.marginPercent > 0 {
			set("x-mg-cost-margin", formatFloat(c.margin))
			set("x-mg-cost-margin-percent", formatFloat(c.marginPercent))
		}
	}
	set("x-mg-duration-ms", strconv.FormatInt(time.Since(c.Start).Milliseconds(), 10))
	set("x-mg-overhead-ms", formatMS(c.overheadBefore()))
}

// modelGroup is the group that served the request, or the requested group
// when nothing served it.
func (c *Call) modelGroup() string {
	if c.Dep != nil && c.Dep.Group != "" {
		return c.Dep.Group
	}
	return c.Group
}

// retries is the number of attempts beyond the first one of each group tried.
func (c *Call) retries() int { return max(c.Attempts-c.groupsTried, 0) }

// fallbacks is the number of groups tried after the requested one.
func (c *Call) fallbacks() int { return max(c.groupsTried-1, 0) }

// formatFloat prints v rounded to 10 significant digits, without an exponent,
// so the float noise of a sum (0.026153449999999998) does not show.
func formatFloat(v float64) string {
	r, _ := strconv.ParseFloat(strconv.FormatFloat(v, 'g', 10, 64), 64)
	return strconv.FormatFloat(r, 'f', -1, 64)
}

// formatMS prints a duration as milliseconds with up to three decimals.
func formatMS(d time.Duration) string {
	return strconv.FormatFloat(float64(d)/float64(time.Millisecond), 'f', 3, 64)
}
