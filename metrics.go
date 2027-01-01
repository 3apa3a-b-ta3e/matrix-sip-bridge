package main

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Numbers for Prometheus (metrics.listen; README.md, "Monitoring"). No label names a user or a number.

const (
	in  = "in"
	out = "out"

	resultAnswered  = "answered"
	resultNoAnswer  = "no_answer"
	resultBusy      = "busy"
	resultCancelled = "cancelled" // by the caller, before an answer
	resultDeclined  = "declined"
	resultRefused   = "refused" // by the bridge's rules and limits, or the PBX's
	resultNotFound  = "not_found"
	resultFailed    = "failed"
)

type metrics struct {
	reg    *prometheus.Registry
	calls  *prometheus.CounterVec
	talked *prometheus.CounterVec
	ring   *prometheus.HistogramVec
	// registrations lists the SIP accounts' (registration mode; nil: none)
	registrations func() []RegStatus
}

func newMetrics(active func() int) *metrics {
	m := &metrics{
		reg: prometheus.NewRegistry(),
		calls: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "sipbridge_calls_total",
			Help: "Calls that have ended, by direction (in, out) and result."}, []string{"direction", "result"}),
		talked: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "sipbridge_call_seconds_total",
			Help: "How long answered calls lasted, all together."}, []string{"direction"}),
		ring: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "sipbridge_answer_seconds",
			Help: "How long it took until a call was answered and connected.", Buckets: []float64{1, 2, 5, 10, 15, 20, 30, 45, 60, 120}}, []string{"direction"}),
	}
	gauge := func(name, help string, f func() int) prometheus.Collector {
		return prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: name, Help: help}, func() float64 { return float64(f()) })
	}
	m.reg.MustRegister(m.calls, m.talked, m.ring,
		gauge("sipbridge_calls_active", "Calls going on now, ringing ones included.", active),
		gauge("sipbridge_accounts", "SIP accounts the bridge registers.", func() int { return len(m.accounts()) }),
		gauge("sipbridge_accounts_registered", "SIP accounts that are registered now.", func() int {
			n := 0
			for _, a := range m.accounts() {
				if a.Registered {
					n++
				}
			}
			return n
		}),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "sipbridge_info", Help: "The version, as a label.",
			ConstLabels: prometheus.Labels{"version": version}}, func() float64 { return 1 }),
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	for _, d := range []string{in, out} { // there from the start, so that the first one counts as an increase
		for _, r := range []string{resultAnswered, resultNoAnswer, resultCancelled, resultFailed} {
			m.calls.WithLabelValues(d, r)
		}
		m.talked.WithLabelValues(d)
	}
	return m
}

func (m *metrics) accounts() []RegStatus {
	if m.registrations == nil {
		return nil
	}
	return m.registrations()
}

func (m *metrics) handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
}

// ended: a call is over, or came to nothing.
func (m *metrics) ended(direction, result string) { m.calls.WithLabelValues(direction, result).Inc() }

func (m *metrics) answered(direction string, after time.Duration) {
	m.ring.WithLabelValues(direction).Observe(after.Seconds())
}

// finished: a call ended that had been answered, or was being connected or dialled.
func (m *metrics) finished(inbound bool, state callState, lasted time.Duration) {
	direction, result := out, resultCancelled
	if inbound { // answered in Element, but not connected
		direction, result = in, resultFailed
	}
	if state == connected {
		result = resultAnswered
		m.talked.WithLabelValues(direction).Add(max(0, lasted).Seconds())
	}
	m.ended(direction, result)
}

// resultOf is the result of a call out that wasn't answered.
func resultOf(err error) string {
	switch whyNot(err) {
	case "no answer.":
		return resultNoAnswer
	case "busy.":
		return resultBusy
	case "number not found.":
		return resultNotFound
	case "not allowed by the office phone system.":
		return resultRefused
	}
	return resultFailed
}

// resultOfMissed is the result of a call in that nobody answered, from what the user is told.
func resultOfMissed(why string) string {
	switch why {
	case "no answer":
		return resultNoAnswer
	case "declined":
		return resultDeclined
	case "they hung up":
		return resultCancelled
	case "you were in a call":
		return resultBusy
	}
	return resultFailed
}
