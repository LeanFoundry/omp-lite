package server

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"

	"github.com/LeanFoundry/mg-nano/internal/serving/accounting"
	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
)

// charsPerToken converts request body bytes to an input token estimate.
const charsPerToken = 4

// UsageEstimator is an optional method of an API that knows better than the
// body size what a request will use: the images it asks for, the characters
// to speak, the query it sends. EstimateUsage returns the usage to hold for
// candidate deployment d (Known is implied). Without it the hold is the
// default of holdUsage.
type UsageEstimator interface {
	EstimateUsage(c *Call, d *settings.Deployment) stream.Usage
}

// holdUsage is the usage the hold of candidate dep is priced on. The default
// is the body size over charsPerToken as input plus the requested or declared
// output tokens.
func (c *Call) holdUsage(dep *settings.Deployment, requested int64) stream.Usage {
	if e, ok := c.API.(UsageEstimator); ok {
		u := e.EstimateUsage(c, dep)
		u.Known = true
		return u
	}
	size := len(c.Body)
	output := requested
	if output == 0 {
		output = dep.Info.MaxOutputTokens
	}
	return stream.Usage{Known: true, Input: int64(size / charsPerToken), Output: output}
}

// estimateHold is the cost the request is held against its budgets at
// admission (authz.Auth.Limit): the input estimated from the body size plus
// the output the request may produce, priced for the most expensive
// deployment the request may be routed to. The output is the request's
// max_tokens, max_completion_tokens or max_output_tokens, else the
// deployment's declared max_output_tokens. It is an estimate: the real cost
// replaces it when the request ends. The hold is priced in what the customer
// is charged, margin included, because budgets count that cost.
//
// unpriced names the first deployment that has no price document. A request
// that runs under a budget (budgeted) is refused when any deployment it may
// be routed to is unpriced and not budget_exempt, because its cost could
// not be charged.
func (c *Call) estimateHold(budgeted bool) (hold float64, unpriced string) {
	requested := requestedOutputTokens(c.Obj)
	for _, dep := range c.candidates {
		if dep.Price == nil {
			if unpriced == "" && budgeted && !dep.Info.BudgetExempt {
				unpriced = dep.ID
			}
			continue
		}
		p := accounting.Price(dep.Price, dep.PriceRef, c.holdUsage(dep, requested), c.Start, c.priceRequest(), dep.MarginPercent, dep.FeePercent)
		if p.Cost > hold && !math.IsInf(p.Cost, 0) && !math.IsNaN(p.Cost) {
			hold = p.Cost
		}
	}
	return hold, unpriced
}

// requestedOutputTokens reads the output token limit a request sets.
func requestedOutputTokens(obj map[string]any) int64 {
	for _, k := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		if n := numberInt(obj[k]); n > 0 {
			return n
		}
	}
	return 0
}

// numberInt reads a decoded JSON number (json.Number from ParseBody, or a Go
// number) as int64, else 0. Fractions are truncated. A value beyond the int64
// range saturates, so a huge output limit still prices as a huge hold; NaN
// reads as 0.
func numberInt(v any) int64 {
	switch n := v.(type) {
	case float64:
		return floatInt(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i
		}
		f, err := n.Float64()
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return 0
		}
		return floatInt(f)
	case int:
		return int64(n)
	case int64:
		return n
	}
	return 0
}

// floatInt truncates f to int64, saturating outside the int64 range.
func floatInt(f float64) int64 {
	switch {
	case math.IsNaN(f):
		return 0
	case f >= math.MaxInt64:
		return math.MaxInt64
	case f <= math.MinInt64:
		return math.MinInt64
	}
	return int64(f)
}
