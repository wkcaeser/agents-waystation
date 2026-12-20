package internal

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Metrics is a deliberately small Prometheus text-exposition registry. It
// avoids pulling a metrics client dependency into the server while keeping
// label cardinality bounded at the call sites (route patterns, known methods,
// command kinds/states, rate-limit scopes).
type Metrics struct {
	mu       sync.Mutex
	families map[string]*metricFamily

	HTTPRequestsTotal          *CounterVec
	HTTPRequestDuration        *HistogramVec
	WSClientConnections        *Gauge
	WSConnectorConnections     *Gauge
	CommandsCreated            *CounterVec
	CommandTransitions         *CounterVec
	ConversationEventsIngested *Counter
	HistoryEventsFiltered      *Counter
	CommandsCleaned            *Counter
	QueueDepth                 *Gauge
	QueueWaitSeconds           *HistogramVec
	QueueDispatchTotal         *CounterVec
	QueueConflictTotal         *Counter
	SteerTotal                 *CounterVec
	RateLimited                *CounterVec
	RedisUp                    *Gauge
	PGPoolAcquiredConns        *Gauge
	PGPoolIdleConns            *Gauge
	PGPoolTotalConns           *Gauge
	PGPoolMaxConns             *Gauge
	// Windowed session log.
	SessionTurnsEvicted      *Counter
	SessionLogsDropped       *Counter
	EventWindowBytes         *Gauge
	HistoryPageRequests      *CounterVec
	HistoryPageBytes         *Counter
	AttachmentsCleaned       *Counter
	TransientDeltasBroadcast *Counter
}

type metricFamily struct {
	name       string
	help       string
	kind       string
	labelNames []string
	buckets    []float64
	samples    map[string]*metricSample
}

type metricSample struct {
	labelValues  []string
	value        float64
	bucketCounts []uint64
	sum          float64
	count        uint64
}

type Counter struct {
	metrics *Metrics
	sample  *metricSample
}

func (c *Counter) Inc() { c.Add(1) }

func (c *Counter) Add(delta float64) {
	if c == nil || c.metrics == nil {
		return
	}
	c.metrics.mu.Lock()
	c.sample.value += delta
	c.metrics.mu.Unlock()
}

type CounterVec struct {
	metrics *Metrics
	family  *metricFamily
}

func (v *CounterVec) WithLabelValues(values ...string) *Counter {
	if v == nil {
		return nil
	}
	return &Counter{metrics: v.metrics, sample: v.metrics.sampleFor(v.family, values)}
}

type GaugeVec struct {
	metrics *Metrics
	family  *metricFamily
}

func (v *GaugeVec) WithLabelValues(values ...string) *Gauge {
	if v == nil {
		return nil
	}
	return &Gauge{metrics: v.metrics, sample: v.metrics.sampleFor(v.family, values)}
}

type Gauge struct {
	metrics *Metrics
	sample  *metricSample
}

func (g *Gauge) Set(value float64) {
	if g == nil || g.metrics == nil {
		return
	}
	g.metrics.mu.Lock()
	g.sample.value = value
	g.metrics.mu.Unlock()
}

func (g *Gauge) Add(delta float64) {
	if g == nil || g.metrics == nil {
		return
	}
	g.metrics.mu.Lock()
	g.sample.value += delta
	g.metrics.mu.Unlock()
}

func (g *Gauge) Inc() { g.Add(1) }
func (g *Gauge) Dec() { g.Add(-1) }

type HistogramVec struct {
	metrics *Metrics
	family  *metricFamily
}

func (v *HistogramVec) WithLabelValues(values ...string) *Histogram {
	if v == nil {
		return nil
	}
	return &Histogram{metrics: v.metrics, sample: v.metrics.sampleFor(v.family, values), buckets: v.family.buckets}
}

type Histogram struct {
	metrics *Metrics
	sample  *metricSample
	buckets []float64
}

func (h *Histogram) Observe(value float64) {
	if h == nil || h.metrics == nil {
		return
	}
	h.metrics.mu.Lock()
	defer h.metrics.mu.Unlock()
	h.sample.sum += value
	h.sample.count++
	index := sort.SearchFloat64s(h.buckets, value)
	if index < len(h.sample.bucketCounts) {
		h.sample.bucketCounts[index]++
	}
}

func NewMetrics() *Metrics {
	m := &Metrics{families: map[string]*metricFamily{}}
	m.HTTPRequestsTotal = m.newCounterVec("waystation_http_requests_total", "Total HTTP requests processed.", "method", "route", "status")
	m.HTTPRequestDuration = m.newHistogramVec("waystation_http_request_duration_seconds", "HTTP request duration in seconds.",
		[]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}, "method", "route")
	m.WSClientConnections = m.newGauge("waystation_ws_client_connections", "Current authenticated client WebSocket connections.")
	m.WSConnectorConnections = m.newGauge("waystation_ws_connector_connections", "Current connector WebSocket connections.")
	m.CommandsCreated = m.newCounterVec("waystation_commands_created_total", "Commands accepted into the durable outbox.", "kind")
	m.CommandTransitions = m.newCounterVec("waystation_command_transitions_total", "Command state transitions applied by the server.", "kind", "state")
	m.ConversationEventsIngested = m.newCounter("waystation_conversation_events_ingested_total", "Conversation events accepted from connectors.")
	m.HistoryEventsFiltered = m.newCounter("waystation_conversation_events_history_filtered_total", "Incoming events dropped by the older-history prefilter.")
	m.CommandsCleaned = m.newCounter("waystation_commands_cleaned_total", "Terminal commands deleted by retention cleanup.")
	m.QueueDepth = m.newGauge("waystation_queue_depth", "Total inbox-visible queue items across sessions.")
	m.QueueWaitSeconds = m.newHistogramVec("waystation_queue_wait_seconds", "Time from enqueue to dispatch.",
		[]float64{0.5, 1, 2, 5, 10, 30, 60, 120, 300, 600})
	m.QueueDispatchTotal = m.newCounterVec("waystation_queue_dispatch_total", "Queue dispatch attempts by result.", "result")
	m.QueueConflictTotal = m.newCounter("waystation_queue_conflict_total", "Queue revision conflicts returned to clients.")
	m.SteerTotal = m.newCounterVec("waystation_steer_total", "Steer attempts by harness and result.", "harness", "result")
	m.RateLimited = m.newCounterVec("waystation_rate_limited_total", "Requests or WebSocket frames rejected by rate limiting.", "scope")
	m.RedisUp = m.newGauge("waystation_redis_up", "Whether Redis is configured and reachable (1) or not (0).")
	m.PGPoolAcquiredConns = m.newGauge("waystation_pgxpool_acquired_conns", "Connections currently acquired from the PostgreSQL pool.")
	m.PGPoolIdleConns = m.newGauge("waystation_pgxpool_idle_conns", "Idle connections in the PostgreSQL pool.")
	m.PGPoolTotalConns = m.newGauge("waystation_pgxpool_total_conns", "Total connections in the PostgreSQL pool.")
	m.PGPoolMaxConns = m.newGauge("waystation_pgxpool_max_conns", "Configured maximum PostgreSQL pool connections.")
	m.SessionTurnsEvicted = m.newCounter("waystation_session_turns_evicted_total", "Events dropped by turn retention (gate A).")
	m.SessionLogsDropped = m.newCounter("waystation_session_logs_dropped_total", "Session logs dropped by idle/budget GC (gate B/C).")
	m.EventWindowBytes = m.newGauge("waystation_event_window_bytes", "Approximate retained event payload bytes.")
	m.HistoryPageRequests = m.newCounterVec("waystation_history_page_requests_total", "Relayed native history pages by result.", "result")
	m.HistoryPageBytes = m.newCounter("waystation_history_page_bytes", "Relayed native history payload bytes.")
	m.AttachmentsCleaned = m.newCounter("waystation_attachments_cleaned_total", "Unreferenced attachments deleted by retention.")
	m.TransientDeltasBroadcast = m.newCounter("waystation_transient_deltas_broadcast_total", "Transient assistant deltas relayed to subscribers.")
	return m
}

func (m *Metrics) newFamily(name, help, kind string, labelNames []string, buckets []float64) *metricFamily {
	if m == nil {
		return nil
	}
	if _, exists := m.families[name]; exists {
		panic("duplicate metric family " + name)
	}
	family := &metricFamily{name: name, help: help, kind: kind, labelNames: labelNames, buckets: buckets, samples: map[string]*metricSample{}}
	m.families[name] = family
	return family
}

func (m *Metrics) newCounter(name, help string) *Counter {
	family := m.newFamily(name, help, "counter", nil, nil)
	return &Counter{metrics: m, sample: m.sampleFor(family, nil)}
}

func (m *Metrics) newCounterVec(name, help string, labelNames ...string) *CounterVec {
	return &CounterVec{metrics: m, family: m.newFamily(name, help, "counter", labelNames, nil)}
}

func (m *Metrics) newGaugeVec(name, help string, labelNames ...string) *GaugeVec {
	return &GaugeVec{metrics: m, family: m.newFamily(name, help, "gauge", labelNames, nil)}
}

func (m *Metrics) newGauge(name, help string) *Gauge {
	family := m.newFamily(name, help, "gauge", nil, nil)
	return &Gauge{metrics: m, sample: m.sampleFor(family, nil)}
}

func (m *Metrics) newHistogramVec(name, help string, buckets []float64, labelNames ...string) *HistogramVec {
	return &HistogramVec{metrics: m, family: m.newFamily(name, help, "histogram", labelNames, buckets)}
}

func (m *Metrics) sampleFor(family *metricFamily, values []string) *metricSample {
	if family == nil {
		return nil
	}
	if len(values) != len(family.labelNames) {
		panic(fmt.Sprintf("metric %s: got %d label values, want %d", family.name, len(values), len(family.labelNames)))
	}
	key := strings.Join(values, "\xff")
	m.mu.Lock()
	defer m.mu.Unlock()
	if sample, ok := family.samples[key]; ok {
		return sample
	}
	sample := &metricSample{labelValues: append([]string(nil), values...)}
	if family.kind == "histogram" {
		sample.bucketCounts = make([]uint64, len(family.buckets))
	}
	family.samples[key] = sample
	return sample
}

// Middleware records method/route/status and duration for HTTP handlers. Route
// labels come from the ServeMux pattern (for example "/api/v1/assets/{id}"),
// never from the raw URL.
func (m *Metrics) Middleware(next http.Handler) http.Handler {
	if m == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		recorder := &metricsResponseWriter{ResponseWriter: w}
		websocket := isWebSocketUpgrade(r)
		next.ServeHTTP(recorder, r)
		status := recorder.status
		if status == 0 {
			status = http.StatusOK
		}
		method := normalizeHTTPMethod(r.Method)
		route := routeLabel(r)
		m.HTTPRequestsTotal.WithLabelValues(method, route, strconv.Itoa(status)).Inc()
		if !websocket {
			m.HTTPRequestDuration.WithLabelValues(method, route).Observe(time.Since(start).Seconds())
		}
	})
}

type metricsResponseWriter struct {
	http.ResponseWriter
	status int
}

func (w *metricsResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *metricsResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

// Unwrap lets net/http optional interfaces (notably http.Hijacker used by the
// WebSocket upgrade) pass through the wrapper.
func (w *metricsResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket")
}

func normalizeHTTPMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return method
	default:
		return "OTHER"
	}
}

func routeLabel(r *http.Request) string {
	if r.Pattern != "" {
		pattern := r.Pattern
		if _, path, ok := strings.Cut(r.Pattern, " "); ok && path != "" {
			pattern = path
		}
		// The SPA static fallback catches every unmatched path. Keep unknown
		// API paths in one bounded bucket instead of labeling them "/".
		if pattern == "/" && strings.HasPrefix(r.URL.Path, "/api/") {
			return "unmatched"
		}
		return pattern
	}
	if r.Method == http.MethodOptions {
		return "preflight"
	}
	return "unmatched"
}

// Write renders the registry in Prometheus text exposition format.
func (m *Metrics) Write(w io.Writer) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make([]string, 0, len(m.families))
	for name := range m.families {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		family := m.families[name]
		_, _ = fmt.Fprintf(w, "# HELP %s %s\n", family.name, escapeHelp(family.help))
		_, _ = fmt.Fprintf(w, "# TYPE %s %s\n", family.name, family.kind)
		keys := make([]string, 0, len(family.samples))
		for key := range family.samples {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			sample := family.samples[key]
			switch family.kind {
			case "counter", "gauge":
				writeMetricSample(w, family.name, family.labelNames, sample.labelValues, sample.value)
			case "histogram":
				cumulative := uint64(0)
				for index, bucket := range family.buckets {
					cumulative += sample.bucketCounts[index]
					writeMetricSampleWithBucket(w, family.name+"_bucket", family.labelNames, sample.labelValues, formatBound(bucket), float64(cumulative))
				}
				writeMetricSampleWithBucket(w, family.name+"_bucket", family.labelNames, sample.labelValues, "+Inf", float64(sample.count))
				writeMetricSample(w, family.name+"_sum", family.labelNames, sample.labelValues, sample.sum)
				writeMetricSample(w, family.name+"_count", family.labelNames, sample.labelValues, float64(sample.count))
			}
		}
	}
}

func writeMetricSample(w io.Writer, name string, labelNames, labelValues []string, value float64) {
	writeMetricSampleWithBucket(w, name, labelNames, labelValues, "", value)
}

func writeMetricSampleWithBucket(w io.Writer, name string, labelNames, labelValues []string, bucket string, value float64) {
	labels := make([]string, 0, len(labelNames)+1)
	for index, label := range labelNames {
		labels = append(labels, label+"=\""+escapeLabel(labelValues[index])+"\"")
	}
	if bucket != "" {
		labels = append(labels, `le="`+bucket+`"`)
	}
	if len(labels) == 0 {
		_, _ = fmt.Fprintf(w, "%s %s\n", name, formatMetricValue(value))
		return
	}
	_, _ = fmt.Fprintf(w, "%s{%s} %s\n", name, strings.Join(labels, ","), formatMetricValue(value))
}

func escapeLabel(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, "\n", `\n`)
	value = strings.ReplaceAll(value, `"`, `\"`)
	return value
}

func escapeHelp(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, "\n", `\n`)
	return value
}

func formatMetricValue(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}

func formatBound(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}
