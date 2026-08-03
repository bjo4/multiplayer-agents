package metrics

import (
	"io"
	runtimemetrics "runtime/metrics"
	"strconv"
)

// goRuntime reports a small, fixed set of process health signals. They are read
// at scrape time rather than accumulated, because the runtime already keeps
// them; runtime/metrics is used in preference to ReadMemStats so a scrape does
// not stop the world.
type goRuntime struct {
	samples []runtimemetrics.Sample
	exposed []goRuntimeMetric
}

type goRuntimeMetric struct {
	runtimeName string
	name        string
	help        string
	kind        string
}

// AddGoRuntimeCollector exposes goroutine count, heap and total memory, GC
// cycles, and GC CPU time. That is enough to tell a leaking process from a
// saturated one without carrying the full client library surface.
func AddGoRuntimeCollector(r *Registry) {
	exposed := []goRuntimeMetric{
		{"/sched/goroutines:goroutines", "go_goroutines", "Goroutines that currently exist.", "gauge"},
		{"/memory/classes/heap/objects:bytes", "go_memory_heap_objects_bytes", "Memory occupied by live heap objects.", "gauge"},
		{"/memory/classes/total:bytes", "go_memory_total_bytes", "Memory mapped by the runtime for all purposes.", "gauge"},
		{"/gc/cycles/total:gc-cycles", "go_gc_cycles_total", "Completed garbage collection cycles.", "counter"},
		{"/cpu/classes/gc/total:cpu-seconds", "go_gc_cpu_seconds_total", "CPU seconds spent in garbage collection.", "counter"},
	}
	collector := &goRuntime{}
	// A metric absent from this Go version is skipped rather than reported as
	// zero, which would read as a healthy process that simply never collects.
	supported := map[string]bool{}
	for _, description := range runtimemetrics.All() {
		supported[description.Name] = true
	}
	for _, metric := range exposed {
		if !supported[metric.runtimeName] {
			continue
		}
		collector.exposed = append(collector.exposed, metric)
		collector.samples = append(collector.samples, runtimemetrics.Sample{Name: metric.runtimeName})
	}
	r.AddCollector(collector)
}

func (g *goRuntime) write(w io.Writer) {
	// Read is not safe for concurrent use over one sample slice, and two
	// scrapes can overlap, so each pass works on its own copy.
	samples := make([]runtimemetrics.Sample, len(g.samples))
	copy(samples, g.samples)
	runtimemetrics.Read(samples)
	for i, metric := range g.exposed {
		var rendered string
		switch samples[i].Value.Kind() {
		case runtimemetrics.KindUint64:
			rendered = strconv.FormatUint(samples[i].Value.Uint64(), 10)
		case runtimemetrics.KindFloat64:
			rendered = formatFloat(samples[i].Value.Float64())
		default:
			continue
		}
		writeHeader(w, metric.name, metric.help, metric.kind)
		io.WriteString(w, metric.name+" "+rendered+"\n")
	}
}
