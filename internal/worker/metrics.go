package worker

import (
	"time"

	"github.com/bjo4/multiplayer-agents/internal/metrics"
)

// startBuckets reach further than the default latency scale because starting a
// Session includes pulling an image the node has never seen.
var startBuckets = []float64{0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600}

// Metrics is the Worker's instrumentation. The runner label is the Runner
// identity this process serves, which is fixed for the process's lifetime, so
// no label here can grow with tenant data.
//
// A nil *Metrics records nothing.
type Metrics struct {
	runner     string
	starts     *metrics.CounterVec
	startTime  *metrics.HistogramVec
	active     *metrics.GaugeVec
	exits      *metrics.CounterVec
	recoveries *metrics.CounterVec
	claims     *metrics.CounterVec
	stdioCalls *metrics.CounterVec
	stdioTime  *metrics.HistogramVec
}

func NewMetrics(registry *metrics.Registry, runnerID string) *Metrics {
	return &Metrics{
		runner: runnerID,
		starts: registry.Counter("agent_session_starts_total",
			"Attempts to start an Agent Session on this Runner.", "runner", "result"),
		startTime: registry.Histogram("agent_session_start_duration_seconds",
			"How long it took to prepare and launch an Agent workload, including image pulls.",
			startBuckets, "runner"),
		active: registry.Gauge("agent_sessions_active",
			"Agent Sessions this Worker is currently supervising.", "runner"),
		exits: registry.Counter("agent_session_exits_total",
			"Agent workloads that stopped, by why they stopped.", "runner", "outcome"),
		recoveries: registry.Counter("agent_runtime_recoveries_total",
			"Sessions adopted after a Worker restart, by what was found.", "runner", "outcome"),
		claims: registry.Counter("agent_runtime_claims_total",
			"Poll results from the Control Plane job queue.", "runner", "result"),
		stdioCalls: registry.Counter("mcp_stdio_executions_total",
			"stdio MCP tool calls this Worker ran.", "runner", "result"),
		stdioTime: registry.Histogram("mcp_stdio_execution_duration_seconds",
			"How long a stdio MCP tool call took to run, including its container.",
			startBuckets, "runner"),
	}
}

// SessionStarted records the outcome of a start attempt. A failure is recorded
// with the time it took too: a slow failure is usually an image pull that never
// completed, and that reads differently from an immediate rejection.
func (m *Metrics) SessionStarted(elapsed time.Duration, err error) {
	if m == nil {
		return
	}
	result := "ok"
	if err != nil {
		result = "error"
	}
	m.starts.With(m.runner, result).Inc()
	m.startTime.With(m.runner).Observe(elapsed.Seconds())
}

// SessionSupervised brackets the period this Worker is responsible for a
// workload, so the gauge reflects what this process would lose if it died.
func (m *Metrics) SessionSupervised() {
	if m == nil {
		return
	}
	m.active.With(m.runner).Inc()
}

func (m *Metrics) SessionReleased(outcome string) {
	if m == nil {
		return
	}
	m.active.With(m.runner).Dec()
	m.exits.With(m.runner, outcome).Inc()
}

func (m *Metrics) Recovered(outcome string) {
	if m == nil {
		return
	}
	m.recoveries.With(m.runner, outcome).Inc()
}

func (m *Metrics) Claimed(result string) {
	if m == nil {
		return
	}
	m.claims.With(m.runner, result).Inc()
}

func (m *Metrics) StdioCall(elapsed time.Duration, err error) {
	if m == nil {
		return
	}
	result := "ok"
	if err != nil {
		result = "error"
	}
	m.stdioCalls.With(m.runner, result).Inc()
	m.stdioTime.With(m.runner).Observe(elapsed.Seconds())
}
