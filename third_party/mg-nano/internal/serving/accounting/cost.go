package accounting

import (
	"math"
	"slices"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
	"github.com/LeanFoundry/mg-nano/internal/shared/pricing"
)

// Priced is the cost of one call.
type Priced struct {
	// Cost is what the customer is charged: ListCost + Margin, the sum of
	// Breakdown.
	Cost float64
	// ListCost is the provider cost: the provider's base cost plus Fee,
	// before the margin.
	ListCost float64
	// Fee is the provider fee amount, base cost * FeePercent / 100. It is the
	// Breakdown component FeeKey when it is above 0.
	Fee float64
	// FeePercent is the provider fee applied to a priced call, 0 when the
	// deployment has no provider fee or nothing was priced.
	FeePercent float64
	// Margin is the margin amount, ListCost * MarginPercent / 100. It is the
	// Breakdown component MarginKey when it is above 0.
	Margin float64
	// MarginPercent is the markup applied to a priced call, 0 when the
	// deployment has no margin or nothing was priced.
	MarginPercent float64
	// Breakdown maps a token class to its cost, for every class with usage
	// and a rate, plus FeeKey when the call carries a provider fee and
	// MarginKey when it carries a margin. A call priced by its reported cost
	// has ReportedKey instead of the token classes. Nil when nothing was
	// priced.
	Breakdown map[string]float64
	// Tier is the name of the matched rate set, "" for the base set.
	Tier string
	// PriceRef is the id of the price document used, "" when there is none or
	// the call was priced by its reported cost.
	PriceRef string
	// Reported is true when the base cost is the cost the provider reported
	// (stream.Usage.CostReported) and not the price document's.
	Reported bool
	// Unpriced lists the classes that had usage but no rate; their cost is
	// not in Cost.
	Unpriced []string
	// None is true when the deployment has no price document: cost 0, no
	// tier, no price reference.
	None bool
	// Err is set when the document has no rate set for the call. The call
	// costs 0.
	Err error
}

// MarginKey is the cost_breakdown component that holds the margin amount. The
// provider cost of a call is its cost minus this component.
const MarginKey = "margin"

// ReportedKey is the cost_breakdown component that holds the cost the provider
// reported, the base cost of a call priced by it.
const ReportedKey = "reported_cost"

// FeeKey is the cost_breakdown component that holds the provider fee amount.
const FeeKey = "provider_fee"

// Request is what a price condition tests of the request itself: the image
// size and quality fields as the client sent them, "" when absent. Pricing
// applies the defaults of a request without them, so nothing is defaulted here.
type Request struct {
	Size    string
	Quality string
}

// pricingContext is what selects the rate set of a call besides the tokens:
// the service tier, the request's size and quality, and the start time. It
// is the one place that builds the context, so every new request fact a
// price condition tests joins it here.
func pricingContext(u stream.Usage, req Request, start time.Time) pricing.Context {
	return pricing.Context{ServiceTier: u.ServiceTier, Size: req.Size, Quality: req.Quality, Start: start}
}

// Price prices the usage of one call with a deployment's price document.
// The classes come straight from stream.Usage, which keeps them disjoint;
// the service tier, the prompt size and the request's image size and
// quality select the rate set; Units are priced
// per unit by their rate key. Tokens and units that both have a rate add up.
// When a call carries tokens and images and the document rates only one of the
// two, the other is recorded but not listed as unpriced (incidentalFree). A deployment
// without a document and a call without observed usage both cost 0: unknown
// usage is never priced as if it were zero.
//
// A call whose usage carries the provider's reported cost (u.CostReported) is
// priced by it, with or without a price document: the reported cost is the
// base cost and the only Breakdown component besides the fee and the margin.
//
// feePercent is the deployment's provider fee: the provider cost (ListCost) is
// the base cost plus base * feePercent / 100, the fee being one Breakdown
// component. marginPercent is the deployment's markup: the call is charged
// ListCost plus ListCost * marginPercent / 100 (Cost), the margin being one
// more Breakdown component. A percent that is not above 0 or not finite adds
// nothing.
func Price(doc *pricing.Document, ref string, u stream.Usage, start time.Time, req Request, marginPercent, feePercent float64) Priced {
	if u.CostReported && u.ReportedCost >= 0 && !math.IsInf(u.ReportedCost, 0) && !math.IsNaN(u.ReportedCost) {
		p := Priced{Reported: true, Breakdown: map[string]float64{ReportedKey: u.ReportedCost}}
		p.addFeeAndMargin(u.ReportedCost, u.ReportedCost-u.ReportedUpstream, marginPercent, feePercent)
		return p
	}
	if doc == nil {
		return Priced{None: true}
	}
	if !u.Known {
		return Priced{PriceRef: ref}
	}
	b, err := pricing.Cost(doc, pricing.Usage{
		Input: u.Input, Output: u.Output, Reasoning: u.Reasoning,
		CacheRead: u.CacheRead, CacheWrite5m: u.CacheWrite5m, CacheWrite1h: u.CacheWrite1h,
		Units: u.Units,
	}, pricingContext(u, req, start))
	if err != nil {
		return Priced{PriceRef: ref, Err: err}
	}
	p := Priced{Cost: b.Total, ListCost: b.Total, Breakdown: b.Components, Tier: b.Tier, PriceRef: ref, Unpriced: incidentalFree(doc, u, b.Unpriced)}
	p.addFeeAndMargin(b.Total, b.Total, marginPercent, feePercent)
	return p
}

// addFeeAndMargin sets ListCost and Cost from the base cost, adding the
// provider fee (feeBase * feePercent / 100: a BYOK call's upstream cost is
// not in feeBase) and then the margin to Breakdown, so Cost stays the sum of
// Breakdown, which already holds the base cost's components.
func (p *Priced) addFeeAndMargin(base, feeBase, marginPercent, feePercent float64) {
	p.Cost, p.ListCost = base, base
	if validPercent(feePercent) {
		p.FeePercent = feePercent
		if f := feeBase * feePercent / 100; f > 0 {
			p.Fee, p.Breakdown[FeeKey] = f, f
			p.Cost += f
			p.ListCost = p.Cost
		}
	}
	if validPercent(marginPercent) {
		p.MarginPercent = marginPercent
		if m := p.ListCost * marginPercent / 100; m > 0 {
			p.Margin, p.Breakdown[MarginKey] = m, m
			p.Cost += m
		}
	}
}

// validPercent reports whether a markup or fee percent adds anything.
func validPercent(p float64) bool { return p > 0 && !math.IsInf(p, 0) && !math.IsNaN(p) }

// tokenClasses are the rate keys of the token classes.
var tokenClasses = []string{pricing.Input, pricing.Output, pricing.Reasoning, pricing.CacheRead, pricing.CacheWrite5m, pricing.CacheWrite1h}

// incidentalFree removes from unpriced the class family that only accompanies
// the priced one. A gpt-image answer reports its tokens and also the number of
// images. Each class is priced by its own rate and the costs add up. When the
// document rates only one family (tokens, or images), the other family is
// recorded in the usage but is neither priced nor listed as unpriced. A
// document that rates both prices both; one that rates neither lists both.
func incidentalFree(doc *pricing.Document, u stream.Usage, unpriced []string) []string {
	if len(unpriced) == 0 || u.Units[pricing.Image] == 0 || u.Input+u.Output+u.Reasoning+u.CacheRead+u.CacheWrite5m+u.CacheWrite1h == 0 {
		return unpriced
	}
	image, tokens := false, false
	for _, rs := range doc.RateSets {
		for class := range rs.Rates {
			if class == pricing.Image {
				image = true
			} else if slices.Contains(tokenClasses, class) {
				tokens = true
			}
		}
	}
	switch {
	case tokens && !image:
		return slices.DeleteFunc(unpriced, func(c string) bool { return c == pricing.Image })
	case image && !tokens:
		return slices.DeleteFunc(unpriced, func(c string) bool { return slices.Contains(tokenClasses, c) })
	}
	return unpriced
}
