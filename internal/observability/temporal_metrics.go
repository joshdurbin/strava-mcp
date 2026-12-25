package observability

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	sdkclient "go.temporal.io/sdk/client"
)

// temporalMetricPrefix namespaces SDK metrics next to the strava_mcp_* ones.
const temporalMetricPrefix = "strava_mcp_"

var invalidMetricChars = regexp.MustCompile(`[^a-zA-Z0-9_]`)

// NewTemporalMetricsHandler adapts the Temporal SDK's metrics interface to
// Prometheus directly (the official adapter pulls in tally). The SDK reports
// request/poll latencies, task schedule-to-start latency, workflow and
// activity failures, and worker slot usage; they surface on the worker's
// /metrics endpoint as strava_mcp_temporal_*.
//
// Prometheus allows one label set per metric name while the SDK may tag the
// same name differently; an additional label set is exported under a numbered
// suffix (_v2, ...) instead of failing registration.
func NewTemporalMetricsHandler(reg prometheus.Registerer) sdkclient.MetricsHandler {
	return &promHandler{core: &promCore{reg: reg, collectors: map[string]any{}, variants: map[string]int{}}}
}

type promCore struct {
	reg prometheus.Registerer

	mu         sync.Mutex
	collectors map[string]any // kind|name|labels -> *CounterVec/*GaugeVec/*HistogramVec
	variants   map[string]int // kind|name -> distinct label sets so far
}

// collector returns the cached vec for (kind, name, labelNames), creating and
// registering it with newVec on first use. A nil result means registration
// failed; metrics for it are dropped rather than breaking the worker.
func (c *promCore) collector(kind, name string, labelNames []string, newVec func(exported string) prometheus.Collector) any {
	c.mu.Lock()
	defer c.mu.Unlock()

	key := kind + "|" + name + "|" + strings.Join(labelNames, ",")
	if v, ok := c.collectors[key]; ok {
		return v
	}

	exported := temporalMetricPrefix + invalidMetricChars.ReplaceAllString(name, "_")
	n := c.variants[kind+"|"+name]
	c.variants[kind+"|"+name] = n + 1
	if n > 0 {
		exported = fmt.Sprintf("%s_v%d", exported, n+1)
	}

	vec := newVec(exported)
	if err := c.reg.Register(vec); err != nil {
		c.collectors[key] = nil
		return nil
	}
	c.collectors[key] = vec
	return vec
}

type promHandler struct {
	core *promCore
	tags map[string]string
}

func (h *promHandler) WithTags(tags map[string]string) sdkclient.MetricsHandler {
	merged := make(map[string]string, len(h.tags)+len(tags))
	for k, v := range h.tags {
		merged[k] = v
	}
	for k, v := range tags {
		merged[k] = v
	}
	return &promHandler{core: h.core, tags: merged}
}

// labels returns sorted, sanitized label names and their values.
func (h *promHandler) labels() ([]string, prometheus.Labels) {
	names := make([]string, 0, len(h.tags))
	values := make(prometheus.Labels, len(h.tags))
	for k, v := range h.tags {
		name := invalidMetricChars.ReplaceAllString(k, "_")
		names = append(names, name)
		values[name] = v
	}
	sort.Strings(names)
	return names, values
}

func (h *promHandler) Counter(name string) sdkclient.MetricsCounter {
	names, values := h.labels()
	vec, _ := h.core.collector("counter", name, names, func(exported string) prometheus.Collector {
		return prometheus.NewCounterVec(prometheus.CounterOpts{Name: exported, Help: "Temporal SDK metric " + name}, names)
	}).(*prometheus.CounterVec)
	if vec == nil {
		return counterFn(func(int64) {})
	}
	counter := vec.With(values)
	return counterFn(func(d int64) { counter.Add(float64(d)) })
}

func (h *promHandler) Gauge(name string) sdkclient.MetricsGauge {
	names, values := h.labels()
	vec, _ := h.core.collector("gauge", name, names, func(exported string) prometheus.Collector {
		return prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: exported, Help: "Temporal SDK metric " + name}, names)
	}).(*prometheus.GaugeVec)
	if vec == nil {
		return gaugeFn(func(float64) {})
	}
	gauge := vec.With(values)
	return gaugeFn(gauge.Set)
}

func (h *promHandler) Timer(name string) sdkclient.MetricsTimer {
	names, values := h.labels()
	vec, _ := h.core.collector("timer", name, names, func(exported string) prometheus.Collector {
		return prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    exported + "_seconds",
			Help:    "Temporal SDK latency " + name,
			Buckets: prometheus.ExponentialBuckets(0.001, 2, 18), // 1ms .. ~2min
		}, names)
	}).(*prometheus.HistogramVec)
	if vec == nil {
		return timerFn(func(time.Duration) {})
	}
	obs := vec.With(values)
	return timerFn(func(d time.Duration) { obs.Observe(d.Seconds()) })
}

type counterFn func(int64)

func (f counterFn) Inc(d int64) { f(d) }

type gaugeFn func(float64)

func (f gaugeFn) Update(v float64) { f(v) }

type timerFn func(time.Duration)

func (f timerFn) Record(d time.Duration) { f(d) }
