// Package metrics is a small instrumentation registry that exposes the
// Prometheus text format.
//
// It is hand-written rather than built on a client library for the same reason
// the Kubernetes runtime provider is: the surface actually used here is narrow
// and the exposition format is stable, so a dependency would cost more than it
// carries. What is deliberately not supported is anything the platform does not
// need — quantile summaries, exemplars, native histograms, and multi-process
// aggregation.
package metrics

import (
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// maxSeriesPerMetric bounds the memory a single metric can occupy. Label values
// are drawn from bounded sets by construction, so reaching this means a caller
// has passed something unbounded — a session or organization identifier, most
// likely. Dropping the series keeps the exporter from growing without limit,
// and metrics_series_dropped_total makes the mistake visible rather than silent.
const maxSeriesPerMetric = 2000

// DefaultBuckets covers the latency range the platform's HTTP handlers and
// upstream calls actually occupy, from a cached read to a slow model response.
var DefaultBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

// collector writes one metric family in the text exposition format.
type collector interface {
	write(w io.Writer)
}

type Registry struct {
	mu         sync.Mutex
	collectors []collector
	names      map[string]bool
	dropped    *CounterVec
}

func NewRegistry() *Registry {
	r := &Registry{names: map[string]bool{}}
	r.dropped = r.Counter("metrics_series_dropped_total",
		"Series dropped because a metric exceeded its series limit, which means a label carries unbounded values.",
		"metric")
	return r
}

// Counter registers a monotonically increasing metric. Registering the same
// name twice panics: it is a wiring mistake, and it happens at startup.
func (r *Registry) Counter(name, help string, labelNames ...string) *CounterVec {
	v := &CounterVec{vec: r.register(name, help, "counter", nil, labelNames)}
	return v
}

// Gauge registers a metric that moves in both directions.
func (r *Registry) Gauge(name, help string, labelNames ...string) *GaugeVec {
	return &GaugeVec{vec: r.register(name, help, "gauge", nil, labelNames)}
}

// Histogram registers a bucketed distribution. Passing nil bounds uses
// DefaultBuckets.
func (r *Registry) Histogram(name, help string, bounds []float64, labelNames ...string) *HistogramVec {
	if bounds == nil {
		bounds = DefaultBuckets
	}
	sorted := append([]float64(nil), bounds...)
	sort.Float64s(sorted)
	return &HistogramVec{vec: r.register(name, help, "histogram", sorted, labelNames)}
}

func (r *Registry) register(name, help, kind string, bounds []float64, labelNames []string) *vec {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.names[name] {
		panic("metrics: " + name + " is already registered")
	}
	r.names[name] = true
	v := &vec{
		registry: r, name: name, help: help, kind: kind,
		bounds: bounds, labelNames: append([]string(nil), labelNames...),
		series: map[string]*series{},
	}
	r.collectors = append(r.collectors, v)
	return v
}

// AddCollector registers a metric family whose values are read at scrape time
// rather than accumulated as the process runs.
func (r *Registry) AddCollector(c collector) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.collectors = append(r.collectors, c)
}

// Render writes every registered metric. Families appear in registration
// order and series within a family in first-observation order, so a diff
// between two scrapes stays readable.
func (r *Registry) Render(w io.Writer) {
	r.mu.Lock()
	collectors := append([]collector(nil), r.collectors...)
	r.mu.Unlock()
	for _, c := range collectors {
		c.write(w)
	}
}

func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		var buf strings.Builder
		r.Render(&buf)
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, buf.String())
	})
}

// vec holds every series of one metric family, keyed by its label values.
type vec struct {
	registry   *Registry
	name       string
	help       string
	kind       string
	bounds     []float64
	labelNames []string

	mu     sync.RWMutex
	series map[string]*series
	order  []*series
	// overflow absorbs writes once the series limit is reached. It is never
	// rendered, so a runaway label costs one series rather than unbounded memory.
	overflow *series
}

type series struct {
	labels  []string
	value   atomicFloat
	sum     atomicFloat
	count   atomic.Uint64
	buckets []atomic.Uint64
	dropped bool
}

// seriesSeparator cannot appear in a label value the platform produces, so
// joining on it identifies a series without the cost of a nested map.
const seriesSeparator = "\x1f"

func (v *vec) get(labels []string) *series {
	if len(labels) != len(v.labelNames) {
		panic("metrics: " + v.name + " takes " + strconv.Itoa(len(v.labelNames)) +
			" label values, got " + strconv.Itoa(len(labels)))
	}
	key := strings.Join(labels, seriesSeparator)
	v.mu.RLock()
	found, ok := v.series[key]
	v.mu.RUnlock()
	if ok {
		return found
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	// Another goroutine may have created it between the two locks.
	if found, ok := v.series[key]; ok {
		return found
	}
	if len(v.order) >= maxSeriesPerMetric {
		if v.overflow == nil {
			v.overflow = v.newSeries(labels)
			v.overflow.dropped = true
		}
		// Counted outside the lock hierarchy of this vec: the dropped counter is
		// its own vec, and it is never itself at the limit.
		if v.registry != nil && v != v.registry.dropped.vec {
			v.registry.dropped.With(v.name).Inc()
		}
		return v.overflow
	}
	created := v.newSeries(labels)
	v.series[key] = created
	v.order = append(v.order, created)
	return created
}

func (v *vec) newSeries(labels []string) *series {
	s := &series{labels: append([]string(nil), labels...)}
	if v.kind == "histogram" {
		s.buckets = make([]atomic.Uint64, len(v.bounds))
	}
	return s
}

func (v *vec) write(w io.Writer) {
	v.mu.RLock()
	order := append([]*series(nil), v.order...)
	v.mu.RUnlock()
	if len(order) == 0 {
		return
	}
	writeHeader(w, v.name, v.help, v.kind)
	for _, s := range order {
		if v.kind == "histogram" {
			v.writeHistogram(w, s)
			continue
		}
		io.WriteString(w, v.name)
		writeLabels(w, v.labelNames, s.labels, "", "")
		io.WriteString(w, " ")
		io.WriteString(w, formatFloat(s.value.load()))
		io.WriteString(w, "\n")
	}
}

func (v *vec) writeHistogram(w io.Writer, s *series) {
	var cumulative uint64
	for i, bound := range v.bounds {
		cumulative += s.buckets[i].Load()
		io.WriteString(w, v.name+"_bucket")
		writeLabels(w, v.labelNames, s.labels, "le", formatFloat(bound))
		io.WriteString(w, " "+strconv.FormatUint(cumulative, 10)+"\n")
	}
	io.WriteString(w, v.name+"_bucket")
	writeLabels(w, v.labelNames, s.labels, "le", "+Inf")
	io.WriteString(w, " "+strconv.FormatUint(s.count.Load(), 10)+"\n")
	io.WriteString(w, v.name+"_sum")
	writeLabels(w, v.labelNames, s.labels, "", "")
	io.WriteString(w, " "+formatFloat(s.sum.load())+"\n")
	io.WriteString(w, v.name+"_count")
	writeLabels(w, v.labelNames, s.labels, "", "")
	io.WriteString(w, " "+strconv.FormatUint(s.count.Load(), 10)+"\n")
}

type CounterVec struct{ *vec }

func (v *CounterVec) With(labels ...string) *Counter {
	return (*Counter)(v.get(labels))
}

type Counter series

func (c *Counter) Inc() { c.Add(1) }

// Add ignores a negative delta rather than corrupting a counter that a rate()
// would then read as a reset.
func (c *Counter) Add(delta float64) {
	if delta < 0 {
		return
	}
	c.value.add(delta)
}

type GaugeVec struct{ *vec }

func (v *GaugeVec) With(labels ...string) *Gauge {
	return (*Gauge)(v.get(labels))
}

type Gauge series

func (g *Gauge) Set(value float64) { g.value.store(value) }
func (g *Gauge) Inc()              { g.value.add(1) }
func (g *Gauge) Dec()              { g.value.add(-1) }
func (g *Gauge) Add(delta float64) { g.value.add(delta) }

type HistogramVec struct{ *vec }

func (v *HistogramVec) With(labels ...string) *Histogram {
	return &Histogram{series: v.get(labels), bounds: v.bounds}
}

type Histogram struct {
	series *series
	bounds []float64
}

// Observe records one value. A NaN would make the sum useless for every later
// scrape, so it is refused.
func (h *Histogram) Observe(value float64) {
	if math.IsNaN(value) {
		return
	}
	h.series.count.Add(1)
	h.series.sum.add(value)
	if h.series.dropped {
		return
	}
	// The buckets are cumulative when rendered, so only the first matching one
	// is incremented here.
	for i, bound := range h.bounds {
		if value <= bound {
			h.series.buckets[i].Add(1)
			return
		}
	}
}

// atomicFloat is a float64 several goroutines may add to. Counters and gauges
// are floats in the exposition format, and token counts already exceed what a
// float32 would hold exactly.
type atomicFloat struct{ bits atomic.Uint64 }

func (f *atomicFloat) load() float64 { return math.Float64frombits(f.bits.Load()) }

func (f *atomicFloat) store(value float64) { f.bits.Store(math.Float64bits(value)) }

func (f *atomicFloat) add(delta float64) {
	for {
		old := f.bits.Load()
		updated := math.Float64bits(math.Float64frombits(old) + delta)
		if f.bits.CompareAndSwap(old, updated) {
			return
		}
	}
}

func writeHeader(w io.Writer, name, help, kind string) {
	io.WriteString(w, "# HELP "+name+" "+escapeHelp(help)+"\n")
	io.WriteString(w, "# TYPE "+name+" "+kind+"\n")
}

// writeLabels renders the label set, optionally appending one extra pair for a
// histogram bucket bound.
func writeLabels(w io.Writer, names, values []string, extraName, extraValue string) {
	if len(names) == 0 && extraName == "" {
		return
	}
	io.WriteString(w, "{")
	for i, name := range names {
		if i > 0 {
			io.WriteString(w, ",")
		}
		io.WriteString(w, name+`="`+escapeLabelValue(values[i])+`"`)
	}
	if extraName != "" {
		if len(names) > 0 {
			io.WriteString(w, ",")
		}
		io.WriteString(w, extraName+`="`+extraValue+`"`)
	}
	io.WriteString(w, "}")
}

var helpEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`)

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func escapeHelp(value string) string { return helpEscaper.Replace(value) }

func escapeLabelValue(value string) string { return labelEscaper.Replace(value) }

// formatFloat renders whole numbers without an exponent, which keeps counters
// readable, and falls back to the shortest exact representation otherwise.
func formatFloat(value float64) string {
	switch {
	case math.IsInf(value, 1):
		return "+Inf"
	case math.IsInf(value, -1):
		return "-Inf"
	case math.IsNaN(value):
		return "NaN"
	case value == math.Trunc(value) && math.Abs(value) < 1e15:
		return strconv.FormatFloat(value, 'f', -1, 64)
	}
	return strconv.FormatFloat(value, 'g', -1, 64)
}
