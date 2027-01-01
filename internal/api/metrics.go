package api

import (
	"bytes"
	"context"
	"net/http"
	"runtime"
	rtmetrics "runtime/metrics"
	"strconv"
	"time"

	"github.com/tildaslashalef/holocron/internal/metrics"
)

// endpoints are the endpoint label's values; any other path is "other",
// so a scanner's paths cannot grow the series.
var endpoints = map[string]bool{"/v1/search": true, "/v1/context": true, "/v1/fetch": true, "/v1/health": true}

// cacheKinds are the kind label's values by endpoint.
var cacheKinds = map[string]string{"/v1/search": "search", "/v1/context": "context", "/v1/fetch": "fetch"}

// serverMetrics are the families counted per request.
type serverMetrics struct {
	requests *metrics.Counter
	duration *metrics.Histogram
	billed   *metrics.Counter
	cost     *metrics.Counter
	saved    *metrics.Counter
	failures *metrics.Counter
	engines  *metrics.Counter
	lookups  *metrics.Counter
	busy     *metrics.Counter
}

func newServerMetrics() *serverMetrics {
	return &serverMetrics{
		requests: metrics.NewCounter("holocron_requests_total",
			"Requests by endpoint, error code, cache result and answering provider, as the log line has them.",
			"endpoint", "code", "cache", "answered_by"),
		duration: metrics.NewHistogram("holocron_request_duration_seconds", "Request durations.",
			[]float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}, "endpoint"),
		billed: metrics.NewCounter("holocron_billed_total",
			"Units a metered provider billed (requests, or URLs extracted); once per call.", "provider"),
		cost: metrics.NewCounter("holocron_cost_usd_total",
			"Estimated cost of what metered providers billed, in US dollars, from their price lists.", "provider"),
		saved: metrics.NewCounter("holocron_cache_saved_usd_total",
			"Estimated cost of the calls that cache hits and stale answers did not repeat, in US dollars."),
		failures: metrics.NewCounter("holocron_provider_failures_total",
			"Calls a provider failed, by provider and reason; once per call.", "provider", "reason"),
		engines: metrics.NewCounter("holocron_engine_failures_total",
			"Searches a SearXNG engine did not answer, by engine; once per call.", "engine"),
		lookups: metrics.NewCounter("holocron_cache_lookups_total",
			"Requests that reached the cache, by kind and result.", "kind", "result"),
		busy: metrics.NewCounter("holocron_busy_total", "busy answers: every slot stayed taken."),
	}
}

// record counts one request with the values of its log line.
func (m *serverMetrics) record(r *http.Request, e *entry, d time.Duration) {
	endpoint := r.URL.Path
	if !endpoints[endpoint] {
		endpoint = "other"
	}
	m.requests.Inc(endpoint, e.code, e.cache, e.answeredBy)
	m.duration.Observe(d.Seconds(), endpoint)
	for name, b := range e.billed {
		m.billed.Add(float64(b.Units), name)
		m.cost.Add(float64(b.Micros)/1e6, name)
	}
	if e.saved > 0 {
		m.saved.Add(float64(e.saved) / 1e6)
	}
	// Once per upstream call: not by each request that shared it, nor on a
	// hit, which repeats an older call's answer.
	if e.firstOfCall {
		if f, ok := e.trace.Failure(); ok {
			m.failures.Inc(f.Provider, f.Reason)
		}
		for _, name := range e.trace.Engines() {
			m.engines.Inc(name)
		}
	}
	if kind, ok := cacheKinds[endpoint]; ok && e.cache != "" {
		m.lookups.Inc(kind, e.cache)
	}
	if e.code == "busy" {
		m.busy.Inc()
	}
}

// serveMetrics writes the metrics in Prometheus's text format.
func (s *Server) serveMetrics(w http.ResponseWriter, r *http.Request) {
	var b bytes.Buffer
	m := s.metrics
	m.requests.Write(&b)
	m.duration.Write(&b)
	m.billed.Write(&b)
	m.cost.Write(&b)
	m.saved.Write(&b)
	m.failures.Write(&b)
	m.engines.Write(&b)

	ctx, cancel := context.WithTimeout(r.Context(), HealthTimeout)
	defer cancel()
	var up []metrics.LabeledValue
	for _, p := range s.routes.Load().Providers() {
		v := 1.0
		if p.Health(ctx) != nil {
			v = 0
		}
		up = append(up, metrics.LabeledValue{Labels: [][2]string{{"provider", p.Name()}}, Value: v})
	}
	metrics.Gauge(&b, "holocron_provider_up", "1 when a provider in use is ok, as /v1/health says; a metered provider's check makes no call.", up...)

	var entries, sizes []metrics.LabeledValue
	for _, k := range s.cache.kinds() {
		n, bytes := k.len()
		label := [][2]string{{"kind", k.kind}}
		entries = append(entries, metrics.LabeledValue{Labels: label, Value: float64(n)})
		sizes = append(sizes, metrics.LabeledValue{Labels: label, Value: float64(bytes)})
	}
	metrics.Gauge(&b, "holocron_cache_entries", "Entries in each cache.", entries...)
	metrics.Gauge(&b, "holocron_cache_bytes", "Bytes in each cache, as its bound counts them.", sizes...)
	m.lookups.Write(&b)

	var inUse, maxSlots []metrics.LabeledValue
	for _, pool := range s.pools() {
		label := [][2]string{{"pool", pool.name}}
		inUse = append(inUse, metrics.LabeledValue{Labels: label, Value: float64(pool.inUse)})
		maxSlots = append(maxSlots, metrics.LabeledValue{Labels: label, Value: float64(pool.max)})
	}
	metrics.Gauge(&b, "holocron_slots_in_use", "Slots taken, by pool: upstream calls, and local extraction.", inUse...)
	metrics.Gauge(&b, "holocron_slots_max", "Slots, by pool.", maxSlots...)
	m.busy.Write(&b)
	metrics.Gauge(&b, "holocron_build_info", "Always 1; the labels name the build.", metrics.LabeledValue{
		Labels: [][2]string{{"version", s.version}, {"goversion", runtime.Version()}},
		Value:  1,
	})
	writeRuntime(&b)

	h := w.Header()
	h.Set("Content-Type", metrics.ContentType)
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(b.Len()))
	w.WriteHeader(http.StatusOK)
	w.Write(b.Bytes())
}

// pool is one set of slots.
type pool struct {
	name       string
	inUse, max int
}

// slotter is a provider with slots of its own: local extraction.
type slotter interface {
	Slots() (inUse, max int)
}

// pools are the upstream slots and each provider's own.
func (s *Server) pools() []pool {
	out := []pool{{"upstream", len(s.slots), cap(s.slots)}}
	for _, p := range s.providers() {
		if sl, ok := p.(slotter); ok {
			n, m := sl.Slots()
			out = append(out, pool{"extract", n, m})
		}
	}
	return out
}

// writeRuntime writes the Go runtime basics from runtime/metrics.
func writeRuntime(b *bytes.Buffer) {
	samples := []rtmetrics.Sample{
		{Name: "/sched/goroutines:goroutines"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/total:bytes"},
		{Name: "/gc/cycles/total:gc-cycles"},
	}
	rtmetrics.Read(samples)
	value := func(s rtmetrics.Sample) float64 {
		if s.Value.Kind() == rtmetrics.KindUint64 {
			return float64(s.Value.Uint64())
		}
		return 0
	}
	metrics.Gauge(b, "go_goroutines", "Goroutines.", metrics.LabeledValue{Value: value(samples[0])})
	metrics.Gauge(b, "go_heap_objects_bytes", "Bytes in live and not yet swept heap objects.", metrics.LabeledValue{Value: value(samples[1])})
	metrics.Gauge(b, "go_memory_total_bytes", "Bytes the Go runtime has mapped.", metrics.LabeledValue{Value: value(samples[2])})
	metrics.CounterFunc(b, "go_gc_cycles_total", "Completed GC cycles.", value(samples[3]))
}
