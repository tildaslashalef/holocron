package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tildaslashalef/holocron/internal/cache"
	"github.com/tildaslashalef/holocron/internal/fetch"
	"github.com/tildaslashalef/holocron/internal/provider"
)

// Serving limits.
const (
	Slots         = 32 // upstream calls in flight; local extraction has its own (ExtractSlots)
	ExtractSlots  = 4
	SlotWait      = 2 * time.Second
	SearchBudget  = 10 * time.Second
	ContextBudget = 20 * time.Second
	FetchBudget   = fetch.Budget
	HealthTimeout = 3 * time.Second
)

// Options configure NewServer.
type Options struct {
	Version    string
	Routes     provider.Routes
	Log        *slog.Logger
	LogQueries bool // false: the log and the stats keep hosts, not queries or URLs
	Dashboard  bool // serve the dashboard at /, /v1/stats and /v1/settings

	// Set is the providers /v1/settings chooses from, and SettingsFile
	// where it keeps the choice ("": until the process ends). A nil Set
	// serves Routes as they are.
	Set          *provider.Set
	SettingsFile string

	// Notice is why the saved settings are not in use, shown to the operator
	// until they choose again; "" when they are, or there are none.
	Notice string
}

// Server is the v1 handler. Upstream calls share Slots request slots;
// health, metrics, stats and the dashboard take none.
type Server struct {
	version    string
	routes     atomic.Pointer[provider.Routes] // replaced whole by /v1/settings
	settings   settingsControl
	log        *slog.Logger
	logQueries bool
	dashboard  bool
	slots      chan struct{}
	slotWait   time.Duration
	cache      *caches
	metrics    *serverMetrics
	stats      *stats
}

// NewServer returns the handler.
func NewServer(o Options) *Server {
	s := &Server{
		version:    o.Version,
		settings:   settingsControl{set: o.Set, file: o.SettingsFile, notice: o.Notice},
		log:        o.Log,
		logQueries: o.LogQueries,
		dashboard:  o.Dashboard,
		slots:      make(chan struct{}, Slots),
		slotWait:   SlotWait,
		cache:      newCaches(),
		metrics:    newServerMetrics(),
		stats:      newStats(time.Now()),
	}
	s.routes.Store(&o.Routes)
	return s
}

// providers are every provider this server can route to, whether the
// settings use it now or not.
func (s *Server) providers() []provider.Provider {
	if s.settings.set != nil {
		return s.settings.set.All()
	}
	return s.routes.Load().Providers()
}

// entry is one request's log line, filled in by its handler.
type entry struct {
	status   int
	code     string
	provider string // the endpoint's provider
	host     string
	query    string
	url      string
	finalURL string
	cache    string
	message  string // the error answer's message
	detail   string // for internal errors

	// How a search, context or fetch was answered.
	answeredBy    string
	results       int
	enginesFailed []string
	trace         *provider.Trace
	saved         int64 // a hit's or stale answer's cost of its call, in micro-dollars
	// For the request that claimed its call's trace: what happened once
	// per call.
	firstOfCall bool
	billed      map[string]provider.Bill
}

// answered records an answer for the log line.
func (e *entry) answered(by string, results int) {
	e.answeredBy, e.results = by, results
}

// answer is what a handler returns: a body to encode, or an error; and
// for a request past validation, how the cache answered.
type answer struct {
	body   any
	err    error
	cache  string    // hit, miss or stale; "" before the lookup
	stored time.Time // a hit or stale entry's
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// For the operator: no slot, no cache, not logged or counted.
	if r.Method == http.MethodGet {
		switch {
		case r.URL.Path == "/v1/metrics":
			s.serveMetrics(w, r)
			return
		case s.dashboard && r.URL.Path == "/v1/stats":
			s.serveStats(w, r)
			return
		case s.dashboard && isAsset(r.URL.Path):
			serveAsset(w, r)
			return
		}
	}
	if s.dashboard && s.settings.set != nil && r.URL.Path == "/v1/settings" {
		s.serveSettings(w, r)
		return
	}
	start := time.Now()
	e := &entry{}
	a := s.dispatch(r, e)
	status, body := http.StatusOK, a.body
	if a.err != nil {
		ae := Classify(a.err)
		status, e.code, e.message = ae.Status, ae.Code, ae.Message
		var eb ErrorBody
		eb.Error.Code, eb.Error.Message = ae.Code, ae.Message
		body = eb
		if ae.Code == "internal" && e.detail == "" {
			e.detail = a.err.Error()
			if p, ok := errors.AsType[*fetch.PanicError](a.err); ok {
				e.detail += "\n" + string(p.Stack)
			}
			if p, ok := errors.AsType[*cache.PanicError](a.err); ok {
				e.detail += "\n" + string(p.Stack)
			}
		}
	}
	if a.cache != "" {
		e.cache = a.cache
		w.Header().Set("X-Search-Cache", a.cache)
		if a.cache != cacheMiss {
			age := max(s.cache.now().Sub(a.stored), 0)
			w.Header().Set("Age", strconv.FormatInt(int64(age/time.Second), 10))
		}
	}
	e.status = status
	if e.firstOfCall = e.trace.Claim(); e.firstOfCall {
		e.billed = e.trace.Billed()
	}
	write(w, status, body)
	d := time.Since(start)
	s.logRequest(r, e, d)
	s.metrics.record(r, e, d)
	s.stats.record(r, e, d, s.logQueries)
}

// dispatch routes and recovers: a panic is internal, and the process keeps
// serving.
func (s *Server) dispatch(r *http.Request, e *entry) (a answer) {
	defer func() {
		if v := recover(); v != nil {
			e.detail = fmt.Sprintf("panic: %v\n%s", v, debug.Stack())
			a = answer{err: fmt.Errorf("panic: %v", v)}
		}
	}()
	if r.Method != http.MethodGet {
		return answer{err: &Error{"method_not_allowed", http.StatusMethodNotAllowed, r.Method + " is not allowed; only GET is"}}
	}
	switch r.URL.Path {
	case "/v1/search":
		return s.search(r, e)
	case "/v1/context":
		return s.context(r, e)
	case "/v1/fetch":
		return s.fetch(r, e)
	case "/v1/health":
		return s.health(r)
	}
	return answer{err: &Error{"not_found", http.StatusNotFound, r.URL.Path + " is not part of the contract"}}
}

// queryParam reads and bounds q.
func queryParam(q url.Values) (string, error) {
	query := strings.TrimSpace(q.Get("q"))
	if query == "" {
		return "", badRequest("q is empty")
	}
	if len(query) > MaxQuery {
		return "", badRequest(fmt.Sprintf("q is longer than %d bytes", MaxQuery))
	}
	return query, nil
}

func (s *Server) search(r *http.Request, e *entry) answer {
	p := s.routes.Load().Search
	e.provider = nameOf(p)
	q := r.URL.Query()
	e.query = strings.TrimSpace(q.Get("q"))
	query, err := queryParam(q)
	if err != nil {
		return answer{err: err}
	}
	n, err := intParam(q, "n", DefaultN, 1, MaxN)
	if err != nil {
		return answer{err: err}
	}
	freshness, err := freshnessParam(q)
	if err != nil {
		return answer{err: err}
	}
	if p == nil {
		return answer{err: &provider.NotAvailableError{Msg: "no search provider is configured"}}
	}

	c := s.cache
	key := searchKey(p.Name(), query, freshness)
	out, how, stored, trace, err := cachedCall(s, r, c.searches, &c.searchCalls, key, SearchBudget,
		func(ctx context.Context) (*Search, error) {
			// Every n is a slice of the 10 results kept.
			res, err := p.Search(ctx, provider.SearchRequest{Query: query, N: MaxN, Freshness: freshness})
			if err != nil {
				return nil, failed(ctx, p, err)
			}
			provider.TraceOf(ctx).FailEngines(res.EnginesFailed)
			out := NewSearch(query, res, p.Name(), MaxN)
			out.cost = provider.TraceOf(ctx).Cost()
			return out, nil
		},
		(*Search).size)
	e.trace = trace
	if err != nil {
		e.enginesFailed = trace.Engines()
		return answer{err: err, cache: how}
	}
	body := out.slice(query, n)
	if how != cacheMiss {
		e.saved = out.cost
	}
	e.answered(body.Provider, len(body.Results))
	e.enginesFailed = body.EnginesFailed
	return answer{body: body, cache: how, stored: stored}
}

func (s *Server) context(r *http.Request, e *entry) answer {
	p := s.routes.Load().Context
	e.provider = nameOf(p)
	q := r.URL.Query()
	e.query = strings.TrimSpace(q.Get("q"))
	query, err := queryParam(q)
	if err != nil {
		return answer{err: err}
	}
	tokens, err := intParam(q, "tokens", DefaultTokens, MinTokens, MaxTokens)
	if err != nil {
		return answer{err: err}
	}
	urls, err := intParam(q, "urls", DefaultURLs, 1, MaxURLs)
	if err != nil {
		return answer{err: err}
	}
	freshness, err := freshnessParam(q)
	if err != nil {
		return answer{err: err}
	}
	if p == nil {
		return answer{err: &provider.NotAvailableError{Msg: "this server's provider has no context; use /v1/search and /v1/fetch"}}
	}
	c := s.cache
	key := fmt.Sprintf("%s\x00%d\x00%d", searchKey(p.Name(), query, freshness), tokens, urls)
	out, how, stored, trace, err := cachedCall(s, r, c.contexts, &c.contextCalls, key, ContextBudget,
		func(ctx context.Context) (*Context, error) {
			res, err := p.Context(ctx, provider.ContextRequest{Query: query, Tokens: tokens, URLs: urls, Freshness: freshness})
			if err != nil {
				return nil, failed(ctx, p, err)
			}
			out := NewContext(query, res, p.Name(), tokens)
			out.cost = provider.TraceOf(ctx).Cost()
			return out, nil
		},
		(*Context).size)
	e.trace = trace
	if err != nil {
		return answer{err: err, cache: how}
	}
	body := out.slice(query)
	if how != cacheMiss {
		e.saved = out.cost
	}
	e.answered(body.Provider, len(body.Sources))
	return answer{body: body, cache: how, stored: stored}
}

// nameOf is a route's provider's name, "" for none.
func nameOf(p provider.Provider) string {
	if p == nil {
		return ""
	}
	return p.Name()
}

// failed records a provider's failure in the call's trace and returns it.
func failed(ctx context.Context, p provider.Provider, err error) error {
	provider.TraceOf(ctx).Fail(p.Name(), err)
	return err
}

// cachedCall answers search and context through the cache: the lookup unless
// the request sent no-cache, else one shared call per key under budget and a
// slot, its answer stored under its size, and an expired entry answered
// instead of provider_unavailable. trace is how the call got its answer; nil
// on a hit.
func cachedCall[T any](s *Server, r *http.Request, lru *cache.LRU[T], group *cache.Group[traced[T]], key string, budget time.Duration,
	call func(context.Context) (T, error), size func(T) int64) (v T, how string, stored time.Time, trace *provider.Trace, err error) {
	c := s.cache
	refresh := noCache(r)
	var stale *cache.Entry[T]
	if !refresh {
		if ent, ok := lru.Get(key, c.now()); ok {
			if ent.Fresh {
				return ent.Value, cacheHit, ent.Stored, nil, nil
			}
			stale = &ent
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), budget)
	defer cancel()
	t, err := group.Do(ctx, key, func(ctx context.Context) (traced[T], error) {
		t := traced[T]{trace: &provider.Trace{}}
		release, err := s.acquire(ctx)
		if err != nil {
			return t, err
		}
		defer release()
		ctx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		ctx = provider.WithTrace(ctx, t.trace)
		if refresh {
			ctx = provider.WithNoCache(ctx)
		}
		v, err := call(ctx)
		if err != nil {
			return t, err
		}
		t.v = v
		lru.Put(key, v, int64(len(key))+size(v), c.now(), SearchTTL, StaleMax)
		return t, nil
	})
	if err != nil {
		err = waited(ctx, err, budget)
		if stale != nil && Classify(err).Code == "provider_unavailable" {
			return stale.Value, cacheStale, stale.Stored, t.trace, nil
		}
		return t.v, cacheMiss, time.Time{}, t.trace, err
	}
	return t.v, cacheMiss, time.Time{}, t.trace, nil
}

func (s *Server) fetch(r *http.Request, e *entry) answer {
	p := s.routes.Load().Fetch
	e.provider = nameOf(p)
	q := r.URL.Query()
	raw := q.Get("url")
	e.url = raw
	if u, err := url.Parse(raw); err == nil {
		e.host = u.Hostname()
	}
	if raw == "" {
		return answer{err: badRequest("url is missing")}
	}
	start, err := intParam(q, "start", 0, 0, -1)
	if err != nil {
		return answer{err: err}
	}
	maxChars, err := intParam(q, "max_chars", DefaultMaxChars, 1, MaxMaxChars)
	if err != nil {
		return answer{err: err}
	}
	focus := strings.TrimSpace(q.Get("q"))
	e.query = focus
	if len(focus) > MaxFocus {
		return answer{err: badRequest(fmt.Sprintf("q is longer than %d bytes", MaxFocus))}
	}
	// A URL the guard refuses outright needs no slot, and never reaches
	// the cache.
	u, err := fetch.Parse(raw)
	if err != nil {
		return answer{err: err}
	}
	if p == nil {
		return answer{err: &provider.NotAvailableError{Msg: "no fetch provider is configured"}}
	}

	c := s.cache
	key := pageKey(p.Name(), u, focus)
	// page is one request's answer from a shared document.
	page := func(pe pageEntry, how string, stored time.Time) answer {
		e.finalURL = pe.page.FinalURL
		own := *pe.page
		own.URL = raw
		body := NewFetch(&own, pe.by, start, maxChars)
		e.answered(body.Provider, 1)
		if how != cacheMiss {
			e.saved = pe.cost
		}
		return answer{body: body, cache: how, stored: stored}
	}
	if !noCache(r) {
		if ent, ok := c.pages.Get(key, c.now()); ok && ent.Fresh {
			if ent.Value.err != nil {
				return answer{err: ent.Value.err, cache: cacheHit, stored: ent.Stored}
			}
			return page(ent.Value, cacheHit, ent.Stored)
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), FetchBudget)
	defer cancel()
	ttl := FetchTTL
	if focus != "" {
		ttl = FocusTTL
	}
	t, err := c.fetchCalls.Do(ctx, key, func(ctx context.Context) (traced[pageEntry], error) {
		t := traced[pageEntry]{trace: &provider.Trace{}}
		release, err := s.acquire(ctx)
		if err != nil {
			return t, err
		}
		defer release()
		ctx, cancel := context.WithTimeout(ctx, FetchBudget)
		defer cancel()
		ctx = provider.WithTrace(ctx, t.trace)
		if noCache(r) {
			ctx = provider.WithNoCache(ctx)
		}
		doc, err := p.Extract(ctx, provider.ExtractRequest{URL: raw, Focus: focus})
		if err != nil {
			failed(ctx, p, err)
			if code := Classify(err).Code; code == "upstream_failed" || code == "unsupported_content" {
				pe := pageEntry{err: err}
				c.pages.Put(key, pe, int64(len(key))+pageSize(pe), c.now(), FailTTL, FailTTL)
			}
			return t, err
		}
		t.v = pageEntry{page: doc, by: p.Name(), cost: t.trace.Cost()}
		c.pages.Put(key, t.v, int64(len(key))+pageSize(t.v), c.now(), ttl, ttl)
		return t, nil
	})
	e.trace = t.trace
	if err != nil {
		return answer{err: waited(ctx, err, FetchBudget), cache: cacheMiss}
	}
	return page(t.v, cacheMiss, time.Time{})
}

// endpointsOf lists what the routes answer, as health's endpoints.
func endpointsOf(r *provider.Routes) []string {
	out := []string{}
	if r.Search != nil {
		out = append(out, "/v1/search")
	}
	if r.Context != nil {
		out = append(out, "/v1/context")
	}
	if r.Fetch != nil {
		out = append(out, "/v1/fetch")
	}
	return out
}

// routeNames is each endpoint's provider, as a list of one, or of none.
func routeNames(r *provider.Routes) map[string][]string {
	names := func(p provider.Provider) []string {
		if p == nil {
			return []string{}
		}
		return []string{p.Name()}
	}
	return map[string][]string{"/v1/search": names(r.Search), "/v1/context": names(r.Context), "/v1/fetch": names(r.Fetch)}
}

func (s *Server) health(r *http.Request) answer {
	ctx, cancel := context.WithTimeout(r.Context(), HealthTimeout)
	defer cancel()
	routes := s.routes.Load()
	h := Health{Version: s.version, Mode: routes.Settings.Mode, Providers: map[string]string{}, Routes: routeNames(routes), Endpoints: endpointsOf(routes), Cache: s.cache.stats()}
	for _, p := range routes.Providers() {
		state := "ok"
		if err := p.Health(ctx); err != nil {
			state = "down"
		}
		h.Providers[p.Name()] = state
	}
	for _, p := range s.providers() {
		if b, ok := p.(provider.Biller); ok {
			if h.Billed == nil {
				h.Billed = map[string]int64{}
			}
			h.Billed[p.Name()] = b.Billed().Units
		}
		if q, ok := p.(provider.Quotaer); ok {
			if quota, ok := q.Quota(); ok {
				if h.Quota == nil {
					h.Quota = map[string]QuotaStats{}
				}
				h.Quota[p.Name()] = QuotaStats{Remaining: quota.Remaining, ResetsInS: int64(quota.ResetsIn / time.Second)}
			}
		}
	}
	return answer{body: h}
}

// acquire takes a request slot, waiting at most slotWait; release gives it
// back exactly once.
func (s *Server) acquire(ctx context.Context) (release func(), err error) {
	var once sync.Once
	release = func() { once.Do(func() { <-s.slots }) }
	select {
	case s.slots <- struct{}{}:
		return release, nil
	default:
	}
	t := time.NewTimer(s.slotWait)
	defer t.Stop()
	select {
	case s.slots <- struct{}{}:
	case <-t.C:
		return nil, &Error{"busy", http.StatusServiceUnavailable,
			fmt.Sprintf("all %d request slots stayed taken for %s", cap(s.slots), s.slotWait)}
	case <-ctx.Done():
		return nil, &Error{"busy", http.StatusServiceUnavailable, "the request ended while waiting for a slot"}
	}
	return release, nil
}

// freshnessParam reads freshness: "" when absent, bad_request when
// not one of its forms.
func freshnessParam(q url.Values) (string, error) {
	f := q.Get("freshness")
	if f != "" && !ValidFreshness(f) {
		return "", badRequest(fmt.Sprintf("freshness %q is not pd, pw, pm, py or YYYY-MM-DDtoYYYY-MM-DD", f))
	}
	return f, nil
}

// ValidFreshness reports one of the freshness forms: pd, pw, pm, py, or
// a date range YYYY-MM-DDtoYYYY-MM-DD whose start is not after its end.
func ValidFreshness(f string) bool {
	switch f {
	case "pd", "pw", "pm", "py":
		return true
	}
	from, to, ok := strings.Cut(f, "to")
	if !ok {
		return false
	}
	a, err1 := time.Parse(time.DateOnly, from)
	b, err2 := time.Parse(time.DateOnly, to)
	return err1 == nil && err2 == nil && !a.After(b)
}

// intParam reads an integer parameter: def when absent, bad_request when
// not an integer or below lo, clamped to hi (hi < 0: no bound).
func intParam(q url.Values, name string, def, lo, hi int) (int, error) {
	raw := q.Get(name)
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, badRequest(fmt.Sprintf("%s is not an integer: %q", name, raw))
	}
	if v < lo {
		return 0, badRequest(fmt.Sprintf("%s is below %d", name, lo))
	}
	if hi >= 0 && v > hi {
		v = hi
	}
	return v, nil
}

func write(w http.ResponseWriter, status int, body any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(body); err != nil {
		status = http.StatusInternalServerError
		buf.Reset()
		buf.WriteString(`{"error":{"code":"internal","message":"encoding the answer failed"}}` + "\n")
	}
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Length", strconv.Itoa(buf.Len()))
	if status == http.StatusMethodNotAllowed && h.Get("Allow") == "" {
		h.Set("Allow", http.MethodGet)
	}
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}

// levels is the log level by whose fault a failure is: WARN for the
// upstream's or holocron's capacity, and for a refused address (someone
// tried); ERROR for a bug; INFO otherwise, success and the client's own
// mistakes.
var levels = map[string]slog.Level{
	"upstream_failed":      slog.LevelWarn,
	"upstream_timeout":     slog.LevelWarn,
	"provider_unavailable": slog.LevelWarn,
	"busy":                 slog.LevelWarn,
	"blocked_address":      slog.LevelWarn,
	"internal":             slog.LevelError,
}

// logRequest writes the one line per request.
func (s *Server) logRequest(r *http.Request, e *entry, d time.Duration) {
	attrs := []slog.Attr{
		slog.String("endpoint", r.URL.Path),
		slog.Int("status", e.status),
	}
	if e.code != "" {
		attrs = append(attrs, slog.String("code", e.code))
	}
	attrs = append(attrs, slog.Int64("ms", d.Milliseconds()))
	if e.provider != "" {
		attrs = append(attrs, slog.String("provider", e.provider))
	}
	if e.answeredBy != "" {
		attrs = append(attrs, slog.String("answered_by", e.answeredBy))
	}
	if f, ok := e.trace.Failure(); ok {
		attrs = append(attrs, slog.String("failed", f.Provider+":"+f.Reason))
	}
	if e.answeredBy != "" {
		attrs = append(attrs, slog.Int("results", e.results))
	}
	if len(e.enginesFailed) > 0 {
		attrs = append(attrs, slog.String("engines_failed", strings.Join(e.enginesFailed, ",")))
	}
	for _, name := range slices.Sorted(maps.Keys(e.billed)) {
		b := e.billed[name]
		attrs = append(attrs, slog.Int64(name+"_billed", b.Units), slog.String(name+"_cost_usd", usd(b.Micros)))
	}
	quotas := e.trace.Quotas()
	for _, name := range slices.Sorted(maps.Keys(quotas)) {
		q := quotas[name]
		attrs = append(attrs, slog.Int64(name+"_remaining", q.Remaining), slog.Int64(name+"_resets_in_s", int64(q.ResetsIn/time.Second)))
	}
	if e.host != "" {
		attrs = append(attrs, slog.String("host", e.host))
	}
	if e.cache != "" {
		attrs = append(attrs, slog.String("cache", e.cache))
	}
	if s.logQueries {
		if e.query != "" {
			attrs = append(attrs, slog.String("q", e.query))
		}
		if e.url != "" {
			attrs = append(attrs, slog.String("url", e.url))
		}
		if e.finalURL != "" && e.finalURL != e.url {
			attrs = append(attrs, slog.String("final_url", e.finalURL))
		}
	}
	// The message can quote the request (a URL that does not parse), so it
	// follows --log-queries.
	if e.message != "" && s.logQueries {
		attrs = append(attrs, slog.String("error", e.message))
	}
	attrs = append(attrs, slog.String("ua", r.UserAgent()))
	level := levels[e.code]
	if e.detail != "" {
		level = slog.LevelError
		attrs = append(attrs, slog.String("detail", e.detail))
	}
	s.log.LogAttrs(context.Background(), level, "request", attrs...)
}

// usd formats micro-dollars as dollars with six decimals.
func usd(micros int64) string {
	return strconv.FormatFloat(float64(micros)/1e6, 'f', 6, 64)
}
