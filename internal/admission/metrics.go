package admission

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Review results.
const (
	resultAllowed = "allowed"
	resultDenied  = "denied"
	resultError   = "error"
	// resultUnauthenticated is a call refused before any review was read.
	resultUnauthenticated = "unauthenticated"
)

// Metrics are the admission process's counters, served on its /metrics.
type Metrics struct {
	reviews        *prometheus.CounterVec
	duration       *prometheus.HistogramVec
	upstreamErrors *prometheus.CounterVec
}

// NewMetrics creates the metrics and registers them. A nil registerer leaves
// them unregistered.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		reviews: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sindri_admission_reviews_total",
			Help: "Admission reviews answered, by webhook and result.",
		}, []string{"webhook", "result"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "sindri_admission_review_duration_seconds",
			Help:    "Time taken to answer an admission review.",
			Buckets: prometheus.DefBuckets,
		}, []string{"webhook"}),
		upstreamErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sindri_admission_upstream_errors_total",
			Help: "Failures to get an answer from Sindri or the Kubernetes API.",
		}, []string{"target"}),
	}
	if reg != nil {
		reg.MustRegister(m.reviews, m.duration, m.upstreamErrors)
	}
	return m
}

func (m *Metrics) review(webhook, result string, took time.Duration) {
	m.reviews.WithLabelValues(webhook, result).Inc()
	m.duration.WithLabelValues(webhook).Observe(took.Seconds())
}

func (m *Metrics) upstreamError(target string) {
	m.upstreamErrors.WithLabelValues(target).Inc()
}
