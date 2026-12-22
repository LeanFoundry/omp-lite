package router

import (
	"sort"

	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// weight returns the selection weight of a deployment for the strategy: its
// "weight" param, else its rpm limit, else its tpm limit. The strategy uses
// the first of the three that the first healthy deployment sets.
func weight(d *settings.Deployment, kind int) (float64, bool) {
	switch kind {
	case 0:
		raw, ok := d.Params["weight"]
		if !ok || raw == nil {
			return 0, false
		}
		n, _ := number(raw)
		return n, true
	case 1:
		if d.Limits.RPM == nil {
			return 0, false
		}
		return float64(*d.Limits.RPM), true
	}
	if d.Limits.TPM == nil {
		return 0, false
	}
	return float64(*d.Limits.TPM), true
}

// shuffle is the simple-shuffle strategy: when the first healthy deployment
// sets a weight, an rpm limit or a tpm limit (checked in that order), pick at
// random weighted by that value (a deployment without it counts as 0);
// otherwise pick uniformly. When the weights add up to zero or less it picks
// uniformly.
func (r *Router) shuffle(deps []*settings.Deployment) *settings.Deployment {
	if len(deps) == 1 {
		return deps[0]
	}
	for kind := 0; kind < 3; kind++ {
		if _, ok := weight(deps[0], kind); !ok {
			continue
		}
		cum := make([]float64, len(deps))
		total := 0.0
		for i, d := range deps {
			w, _ := weight(d, kind)
			total += w
			cum[i] = total
		}
		if total <= 0 {
			break
		}
		x := r.rand() * total
		i := sort.Search(len(cum), func(i int) bool { return cum[i] > x })
		return deps[min(i, len(deps)-1)]
	}
	return deps[min(int(r.rand()*float64(len(deps))), len(deps)-1)]
}
