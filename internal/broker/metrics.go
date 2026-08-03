package broker

import "github.com/bjo4/multiplayer-agents/internal/metrics"

// Kinds of traffic the broker carries. Both directions are counted separately
// because they fail differently: a dropped event costs a console update, while
// a dropped command costs an Agent instruction.
const (
	kindEvent   = "event"
	kindCommand = "command"
)

// Metrics instruments a broker implementation. It lives inside the package
// rather than wrapping the interface from outside because the signal that
// matters most — a delivery dropped into a full subscriber channel — happens
// within the implementations and is invisible to a decorator.
//
// A nil *Metrics records nothing, so a broker constructed without one behaves
// exactly as it did before.
type Metrics struct {
	publishes     *metrics.CounterVec
	deliveries    *metrics.CounterVec
	dropped       *metrics.CounterVec
	decodeErrors  *metrics.CounterVec
	subscriptions *metrics.GaugeVec
}

func NewMetrics(registry *metrics.Registry) *Metrics {
	return &Metrics{
		publishes: registry.Counter("broker_publishes_total",
			"Messages the Control Plane published.", "kind", "result"),
		deliveries: registry.Counter("broker_deliveries_total",
			"Messages handed to a local subscriber.", "kind"),
		dropped: registry.Counter("broker_deliveries_dropped_total",
			"Messages dropped because a subscriber's channel was full. A console or Agent missed these.",
			"kind"),
		decodeErrors: registry.Counter("broker_decode_failures_total",
			"Messages received from NATS that could not be decoded and were discarded.", "kind"),
		subscriptions: registry.Gauge("broker_subscriptions_active",
			"Subscriptions currently held by this instance.", "kind"),
	}
}

func (m *Metrics) published(kind string, err error) {
	if m == nil {
		return
	}
	result := "ok"
	if err != nil {
		result = "error"
	}
	m.publishes.With(kind, result).Inc()
}

// delivered records the outcome of one attempt to hand a message to a
// subscriber. Both outcomes are counted so a drop rate can be read directly.
func (m *Metrics) delivered(kind string, ok bool) {
	if m == nil {
		return
	}
	if ok {
		m.deliveries.With(kind).Inc()
		return
	}
	m.dropped.With(kind).Inc()
}

func (m *Metrics) decodeFailed(kind string) {
	if m == nil {
		return
	}
	m.decodeErrors.With(kind).Inc()
}

func (m *Metrics) subscribed(kind string) {
	if m == nil {
		return
	}
	m.subscriptions.With(kind).Inc()
}

func (m *Metrics) unsubscribed(kind string) {
	if m == nil {
		return
	}
	m.subscriptions.With(kind).Dec()
}
