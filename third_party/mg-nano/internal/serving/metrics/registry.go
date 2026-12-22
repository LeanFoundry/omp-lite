package metrics

import (
	"compress/gzip"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// kind is the Prometheus metric type of a family.
type kind int

const (
	counterKind kind = iota
	gaugeKind
	histogramKind
)

// defaultMaxSeries is the number of children a family keeps before new label
// sets are folded (see Registry.get).
const defaultMaxSeries = 10000

// overflowLabel is the label value of the folded series.
const overflowLabel = "overflow"

// family is one metric with its children (one child per label value set).
type family struct {
	name    string
	help    string
	kind    kind
	labels  []string
	buckets []float64 // histogram upper bounds, last one is +Inf

	children map[string]*child
	order    []*child // creation order
}

// child holds the state of one label value set.
type child struct {
	key       string
	pairs     []labelValue // labels sorted by name, values escaped
	labelText string       // `{a="x",b="y"}` rendered from pairs, or ""
	value     float64      // counter or gauge value
	counts    []float64    // histogram per-bucket counts (not cumulative)
	sum       float64      // histogram sum
}

// Registry holds the metric families and writes them in the Prometheus text
// format. It is safe for concurrent use.
type Registry struct {
	mu        sync.Mutex
	families  []*family
	maxSeries int // children per family before label sets are folded

	// Known names, set by SetCatalog; any other name is exposed as unknown.
	groups      map[string]struct{}
	deployments map[string]struct{}

	requests         *family
	requestDuration  *family
	overhead         *family
	upstreamRequests *family
	upstreamDuration *family
	timeToFirstToken *family
	tokens           *family
	cost             *family
	upstreamCost     *family
	inFlight         *family
	deploymentState  *family
	cooldowns        *family
}

// register adds a family at the end of the exposition order.
func (r *Registry) register(name, help string, k kind, labels []string, buckets []float64) *family {
	f := &family{
		name:     name,
		help:     help,
		kind:     k,
		labels:   labels,
		buckets:  buckets,
		children: map[string]*child{},
	}
	r.families = append(r.families, f)
	return f
}

// labelValue is one label name with its escaped value.
type labelValue struct {
	name  string
	value string
}

// get returns the child for the given values (in f.labels order), creating
// it when missing. The caller holds r.mu.
//
// A family keeps at most r.maxSeries children. Past that, every new label
// set is counted in one child whose labels are all overflowLabel.
func (r *Registry) get(f *family, values []string) *child {
	key := strings.Join(values, "\xff")
	if c, ok := f.children[key]; ok {
		return c
	}
	if len(f.children) >= r.maxSeries {
		folded := make([]string, len(values))
		for i := range folded {
			folded[i] = overflowLabel
		}
		key = strings.Join(folded, "\xff")
		if c, ok := f.children[key]; ok {
			return c
		}
		values = folded
	}
	return r.add(f, key, values)
}

// add creates the child for the label values under key.
func (r *Registry) add(f *family, key string, values []string) *child {
	c := &child{key: key}
	if len(values) > 0 {
		c.pairs = make([]labelValue, len(values))
		for i, v := range values {
			c.pairs[i] = labelValue{name: f.labels[i], value: escapeLabelValue(v)}
		}
		sort.Slice(c.pairs, func(i, j int) bool { return c.pairs[i].name < c.pairs[j].name })
		c.labelText = renderLabels(c.pairs, labelValue{})
	}
	if f.kind == histogramKind {
		c.counts = make([]float64, len(f.buckets))
	}
	f.children[key] = c
	f.order = append(f.order, c)
	return c
}

// remove deletes the child under the label values, if present.
func (r *Registry) remove(f *family, values []string) {
	key := strings.Join(values, "\xff")
	c, ok := f.children[key]
	if !ok {
		return
	}
	delete(f.children, key)
	for i, o := range f.order {
		if o == c {
			f.order = append(f.order[:i], f.order[i+1:]...)
			break
		}
	}
}

// inc adds amount to a counter child. Negative amounts are ignored.
func (r *Registry) inc(f *family, values []string, amount float64) {
	c := r.get(f, values)
	if amount < 0 {
		return
	}
	c.value += amount
}

// addGauge adds delta (possibly negative) to a gauge child.
func (r *Registry) addGauge(f *family, values []string, delta float64) {
	r.get(f, values).value += delta
}

// set sets a gauge child.
func (r *Registry) set(f *family, values []string, v float64) {
	r.get(f, values).value = v
}

// observe adds one observation to a histogram child: the sum grows by v and
// the first bucket whose bound is >= v counts it.
func (r *Registry) observe(f *family, values []string, v float64) {
	c := r.get(f, values)
	c.sum += v
	for i, bound := range f.buckets {
		if v <= bound {
			c.counts[i]++
			break
		}
	}
}

// WriteText writes every family in the Prometheus text format 0.0.4.
//
// The registry mutex is held only while the mutable sample values are
// copied; the text is formatted afterwards, so a large registry does not
// block observations while it is rendered. Families are rendered and written
// one at a time, so memory beyond the snapshot is bounded by the largest
// family rather than the whole exposition.
func (r *Registry) WriteText(w io.Writer) error {
	views := r.snapshot()
	var b strings.Builder
	for _, v := range views {
		writeFamily(&b, v)
		if _, err := io.WriteString(w, b.String()); err != nil {
			return err
		}
		b.Reset()
	}
	return nil
}

// familyView is a family with a copy of its children's mutable values.
type familyView struct {
	f        *family
	children []childView
}

// childView pairs a child with the values copied from it. The child's label
// fields never change after creation, so they are shared.
type childView struct {
	c      *child
	value  float64
	sum    float64
	counts []float64
}

// snapshot copies the value of every child under r.mu.
func (r *Registry) snapshot() []familyView {
	r.mu.Lock()
	defer r.mu.Unlock()
	views := make([]familyView, 0, len(r.families))
	for _, f := range r.families {
		v := familyView{f: f, children: make([]childView, len(f.order))}
		var counts []float64 // one backing array for all histogram children
		n := len(f.buckets)
		if f.kind == histogramKind {
			counts = make([]float64, len(f.order)*n)
		}
		for i, c := range f.order {
			cv := childView{c: c, value: c.value, sum: c.sum}
			if f.kind == histogramKind {
				cv.counts = counts[i*n : (i+1)*n : (i+1)*n]
				copy(cv.counts, c.counts)
			}
			v.children[i] = cv
		}
		views = append(views, v)
	}
	return views
}

func writeFamily(b *strings.Builder, v familyView) {
	f := v.f
	typ := "gauge"
	switch f.kind {
	case counterKind:
		typ = "counter"
	case histogramKind:
		typ = "histogram"
	}
	b.WriteString("# HELP " + f.name + " " + escapeHelp(f.help) + "\n")
	b.WriteString("# TYPE " + f.name + " " + typ + "\n")
	for _, cv := range v.children {
		c := cv.c
		switch f.kind {
		case counterKind, gaugeKind:
			writeSample(b, f.name, c.labelText, cv.value)
		case histogramKind:
			acc := 0.0
			for i, bound := range f.buckets {
				acc += cv.counts[i]
				writeSample(b, f.name+"_bucket", renderLabels(c.pairs, labelValue{name: "le", value: formatFloat(bound)}), acc)
			}
			writeSample(b, f.name+"_sum", c.labelText, cv.sum)
			writeSample(b, f.name+"_count", c.labelText, acc)
		}
	}
}

// renderLabels writes `{a="x",b="y"}` from sorted, escaped pairs. A
// non-empty extra pair (the histogram "le" label) is inserted at its sorted
// position, so all labels of a sample are sorted by name.
func renderLabels(pairs []labelValue, extra labelValue) string {
	var b strings.Builder
	b.WriteByte('{')
	first := true
	write := func(p labelValue) {
		if !first {
			b.WriteByte(',')
		}
		first = false
		b.WriteString(p.name)
		b.WriteString(`="`)
		b.WriteString(p.value)
		b.WriteByte('"')
	}
	extraDone := extra.name == ""
	for _, p := range pairs {
		if !extraDone && extra.name < p.name {
			write(extra)
			extraDone = true
		}
		write(p)
	}
	if !extraDone {
		write(extra)
	}
	b.WriteByte('}')
	return b.String()
}

func writeSample(b *strings.Builder, name, labelText string, v float64) {
	b.WriteString(name)
	b.WriteString(labelText)
	b.WriteByte(' ')
	b.WriteString(formatFloat(v))
	b.WriteByte('\n')
}

// Handler returns the /metrics HTTP handler: unauthenticated, text format
// 0.0.4, gzip when the client accepts it.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ServeStream(w, req, r.WriteText)
	})
}

// ServeStream streams an exposition body to the client, gzipped when the
// client accepts it, without buffering the whole body in memory. A write
// error after the headers are sent can only abort the response.
func ServeStream(w http.ResponseWriter, req *http.Request, write func(io.Writer) error) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	if gzipAccepted(req.Header.Values("Accept-Encoding")) {
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		_ = write(gz)
		_ = gz.Close()
		return
	}
	_ = write(w)
}

// gzipAccepted reports whether one of the comma-separated Accept-Encoding
// entries, without parameters, is "gzip".
func gzipAccepted(headers []string) bool {
	for _, h := range headers {
		for _, accepted := range strings.Split(h, ",") {
			token, _, _ := strings.Cut(accepted, ";")
			if strings.ToLower(strings.TrimSpace(token)) == "gzip" {
				return true
			}
		}
	}
	return false
}
