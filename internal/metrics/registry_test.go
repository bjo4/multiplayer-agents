package metrics

import (
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func render(t *testing.T, r *Registry) string {
	t.Helper()
	var buf strings.Builder
	r.Render(&buf)
	return buf.String()
}

func requireContains(t *testing.T, output string, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if !strings.Contains(output, line) {
			t.Fatalf("expected %q in:\n%s", line, output)
		}
	}
}

func TestCounterAndGaugeExposition(t *testing.T) {
	r := NewRegistry()
	requests := r.Counter("http_requests_total", "Requests handled.", "route", "status")
	inFlight := r.Gauge("http_requests_in_flight", "Requests being handled.")

	requests.With("/api/v1/sessions", "201").Inc()
	requests.With("/api/v1/sessions", "201").Add(2)
	requests.With("/api/v1/sessions", "500").Inc()
	inFlight.With().Inc()
	inFlight.With().Inc()
	inFlight.With().Dec()

	output := render(t, r)
	requireContains(t, output,
		"# HELP http_requests_total Requests handled.",
		"# TYPE http_requests_total counter",
		`http_requests_total{route="/api/v1/sessions",status="201"} 3`,
		`http_requests_total{route="/api/v1/sessions",status="500"} 1`,
		"# TYPE http_requests_in_flight gauge",
		"http_requests_in_flight 1",
	)
	// A gauge with no labels must not render an empty label set, which some
	// parsers reject.
	if strings.Contains(output, "http_requests_in_flight{}") {
		t.Fatalf("unlabelled gauge rendered an empty label set:\n%s", output)
	}
}

// A counter that went backwards would read as a reset to every rate() over it.
func TestCounterRefusesNegativeAdd(t *testing.T) {
	r := NewRegistry()
	counter := r.Counter("things_total", "Things.")
	counter.With().Add(5)
	counter.With().Add(-3)
	requireContains(t, render(t, r), "things_total 5")
}

func TestHistogramBucketsAreCumulative(t *testing.T) {
	r := NewRegistry()
	durations := r.Histogram("request_duration_seconds", "How long requests took.",
		[]float64{0.1, 1}, "route")

	for _, value := range []float64{0.05, 0.5, 0.5, 30} {
		durations.With("/healthz").Observe(value)
	}

	output := render(t, r)
	requireContains(t, output,
		"# TYPE request_duration_seconds histogram",
		`request_duration_seconds_bucket{route="/healthz",le="0.1"} 1`,
		`request_duration_seconds_bucket{route="/healthz",le="1"} 3`,
		`request_duration_seconds_bucket{route="/healthz",le="+Inf"} 4`,
		`request_duration_seconds_sum{route="/healthz"} 31.05`,
		`request_duration_seconds_count{route="/healthz"} 4`,
	)
}

// Unsorted bounds would make the cumulative rendering nonsense, so the registry
// sorts them at registration.
func TestHistogramSortsBounds(t *testing.T) {
	r := NewRegistry()
	durations := r.Histogram("sorted_seconds", "Durations.", []float64{1, 0.1, 0.5})
	durations.With().Observe(0.2)
	requireContains(t, render(t, r),
		`sorted_seconds_bucket{le="0.1"} 0`,
		`sorted_seconds_bucket{le="0.5"} 1`,
		`sorted_seconds_bucket{le="1"} 1`,
	)
}

func TestNaNIsNotObserved(t *testing.T) {
	r := NewRegistry()
	durations := r.Histogram("nan_seconds", "Durations.", []float64{1})
	durations.With().Observe(nan())
	durations.With().Observe(0.5)
	requireContains(t, render(t, r), "nan_seconds_sum 0.5", "nan_seconds_count 1")
}

func nan() float64 {
	zero := 0.0
	return zero / zero
}

func TestHelpAndLabelValuesAreEscaped(t *testing.T) {
	r := NewRegistry()
	counter := r.Counter("escaped_total", "Help with a \\ and a\nnewline.", "target")
	counter.With(`https://example.com/a"b`).Inc()
	requireContains(t, render(t, r),
		`# HELP escaped_total Help with a \\ and a\nnewline.`,
		`escaped_total{target="https://example.com/a\"b"} 1`,
	)
}

// An unbounded label would otherwise grow the exporter until the process died.
func TestSeriesLimitDropsRatherThanGrows(t *testing.T) {
	r := NewRegistry()
	counter := r.Counter("sessions_total", "Sessions.", "sessionId")
	for i := range maxSeriesPerMetric + 50 {
		counter.With("session-" + string(rune('a'+i%26)) + string(rune(i))).Inc()
	}
	output := render(t, r)
	if got := strings.Count(output, "sessions_total{"); got != maxSeriesPerMetric {
		t.Fatalf("expected %d series, got %d", maxSeriesPerMetric, got)
	}
	requireContains(t, output, `metrics_series_dropped_total{metric="sessions_total"} 50`)
}

// A metric nothing has touched yet renders nothing, so a scrape does not carry
// families that only ever exist as a definition.
func TestUntouchedMetricIsNotRendered(t *testing.T) {
	r := NewRegistry()
	r.Counter("never_used_total", "Unused.")
	if output := render(t, r); strings.Contains(output, "never_used_total") {
		t.Fatalf("untouched metric was rendered:\n%s", output)
	}
}

func TestDuplicateRegistrationPanics(t *testing.T) {
	r := NewRegistry()
	r.Counter("duplicate_total", "First.")
	defer func() {
		if recover() == nil {
			t.Fatal("registering a duplicate name did not panic")
		}
	}()
	r.Counter("duplicate_total", "Second.")
}

func TestWrongLabelCountPanics(t *testing.T) {
	r := NewRegistry()
	counter := r.Counter("labelled_total", "Labelled.", "a", "b")
	defer func() {
		if recover() == nil {
			t.Fatal("passing the wrong number of label values did not panic")
		}
	}()
	counter.With("only-one").Inc()
}

func TestHandlerServesTheTextFormat(t *testing.T) {
	r := NewRegistry()
	r.Counter("served_total", "Served.").With().Inc()
	recorder := httptest.NewRecorder()
	r.Handler().ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))

	if recorder.Code != 200 {
		t.Fatalf("expected 200, got %d", recorder.Code)
	}
	if contentType := recorder.Header().Get("Content-Type"); contentType != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("unexpected content type %q", contentType)
	}
	requireContains(t, recorder.Body.String(), "served_total 1")
}

func TestGoRuntimeCollector(t *testing.T) {
	r := NewRegistry()
	AddGoRuntimeCollector(r)
	requireContains(t, render(t, r), "# TYPE go_goroutines gauge", "go_goroutines ")
}

// The registry is written from every request handler at once, so concurrent
// observation and scraping must not race. Run with -race for this to mean
// anything.
func TestConcurrentUseIsSafe(t *testing.T) {
	r := NewRegistry()
	counter := r.Counter("concurrent_total", "Concurrent.", "worker")
	durations := r.Histogram("concurrent_seconds", "Concurrent.", []float64{0.5}, "worker")
	gauge := r.Gauge("concurrent_active", "Concurrent.")

	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			label := string(rune('a' + worker))
			for range 250 {
				counter.With(label).Inc()
				durations.With(label).Observe(0.1)
				gauge.With().Inc()
				gauge.With().Dec()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 100 {
			render(t, r)
		}
	}()
	wg.Wait()

	output := render(t, r)
	for worker := range 8 {
		requireContains(t, output,
			`concurrent_total{worker="`+string(rune('a'+worker))+`"} 250`,
			`concurrent_seconds_count{worker="`+string(rune('a'+worker))+`"} 250`)
	}
	requireContains(t, output, "concurrent_active 0")
}
