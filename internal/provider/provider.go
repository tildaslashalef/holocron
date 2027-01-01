// Package provider is the provider interfaces, the modes that choose one
// provider per endpoint, and what a request records of how it was answered.
// The HTTP layer applies the contract's bounds to every provider's answers.
package provider

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Provider is a backend: a search API, an extraction API, or holocron's
// own fetcher. What it can answer is the capability interfaces it also
// implements: Searcher, Contexter, Extractor.
type Provider interface {
	Name() string
	Health(ctx context.Context) error
}

// SearchRequest is one search, its bounds applied.
type SearchRequest struct {
	Query     string
	N         int
	Freshness string // pd, pw, pm, py, YYYY-MM-DDtoYYYY-MM-DD, or ""
}

// Result is one search result as the provider gave it.
type Result struct {
	Title     string
	URL       string
	Snippet   string
	Snippets  []string // more passages from the page
	Published string   // an ISO date, or ""
}

// Results is one search answer: the items in the provider's rank order,
// and the query it searched when it corrected this one ("" when it did
// not).
type Results struct {
	Items        []Result
	AlteredQuery string
	// EnginesFailed are the search engines a metasearch provider could not
	// reach for this answer; nil for a provider with an index of its own.
	EnginesFailed []string
}

// Searcher is a provider of /v1/search.
type Searcher interface {
	Provider
	Search(ctx context.Context, r SearchRequest) (Results, error)
}

// ContextRequest is one request for context, its bounds applied.
type ContextRequest struct {
	Query     string
	Tokens    int
	URLs      int
	Freshness string // as SearchRequest's
}

// Source is one page's passages.
type Source struct {
	URL       string
	Title     string
	Published string // an ISO date, or ""
	Snippets  []string
}

// Context is the answer to one.
type Context struct {
	Sources []Source
}

// Contexter is a provider of /v1/context.
type Contexter interface {
	Provider
	Context(ctx context.Context, r ContextRequest) (Context, error)
}

// ExtractRequest is one fetch: a URL that passed guard.CheckURL, and the question
// its text should answer ("" for the whole page).
type ExtractRequest struct {
	URL   string
	Focus string
}

// Page is one extracted document. Status and ContentType are 0 and ""
// when the provider does not report them (an extraction API).
type Page struct {
	URL         string
	FinalURL    string
	Status      int
	ContentType string // the media type alone, e.g. "text/html"
	Title       string
	Published   string // an ISO date, or ""
	Text        string
	Focused     bool // Text is the parts relevant to the request's Focus
	Truncated   bool // the source was cut before extraction
}

// Extractor is a provider of /v1/fetch.
type Extractor interface {
	Provider
	Extract(ctx context.Context, r ExtractRequest) (*Page, error)
}

// Quota is a metered provider's remaining requests.
type Quota struct {
	Remaining int64
	ResetsIn  time.Duration
}

// Quotaer is a metered provider; ok is false before its first answer,
// and when its plan has no monthly limit.
type Quotaer interface {
	Quota() (q Quota, ok bool)
}

// Bill is what a provider charged, as far as holocron can count it: the
// billed units (requests, or URLs for an extraction) and their estimated
// cost in millionths of a US dollar, from its price list.
type Bill struct {
	Units  int64
	Micros int64
}

// Add returns b with o added.
func (b Bill) Add(o Bill) Bill { return Bill{b.Units + o.Units, b.Micros + o.Micros} }

// Biller is a metered provider: what it billed since the process started.
type Biller interface {
	Billed() Bill
}

// UnavailableError is a provider that cannot answer: unreachable, held
// back, failing (provider_unavailable). Reason is the category logged: quota,
// key_refused, rate_limited, timeout; "" is error.
type UnavailableError struct {
	Msg     string
	Reason  string
	Engines []string // the search engines that failed a metasearch provider
}

func (e *UnavailableError) Error() string { return e.Msg }

// TimeoutError is a provider that exceeded the budget (upstream_timeout).
type TimeoutError struct{ Msg string }

func (e *TimeoutError) Error() string { return e.Msg }

// BadQueryError is a query the provider refuses (bad_request).
type BadQueryError struct{ Msg string }

func (e *BadQueryError) Error() string { return e.Msg }

// NotAvailableError is an endpoint no configured provider has
// (not_available).
type NotAvailableError struct{ Msg string }

func (e *NotAvailableError) Error() string { return e.Msg }

// The reasons a provider fails.
const (
	ReasonQuota       = "quota"
	ReasonKeyRefused  = "key_refused"
	ReasonRateLimited = "rate_limited"
	ReasonTimeout     = "timeout"
	ReasonUnreadable  = "unreadable" // a page the provider could not read
	ReasonError       = "error"
)

// Failure is a provider that could not answer, and why.
type Failure struct {
	Provider string
	Reason   string
}

// Trace collects how one call was answered, for its log line: the
// provider's failure, a metered provider's quota after its answer, and
// what it billed. It is safe for concurrent use; a nil
// *Trace ignores everything.
type Trace struct {
	mu      sync.Mutex
	failure Failure
	engines []string
	quotas  map[string]Quota
	billed  map[string]Bill
	claimed bool
}

// Bill records what provider billed for this call.
func (t *Trace) Bill(provider string, b Bill) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.billed == nil {
		t.billed = map[string]Bill{}
	}
	t.billed[provider] = t.billed[provider].Add(b)
}

// Claim reports true to its first caller only: of the requests sharing one
// call, the one that logs and counts what happens once per call, such as
// its bill.
func (t *Trace) Claim() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	first := !t.claimed
	t.claimed = true
	return first
}

// Billed returns what each provider billed.
func (t *Trace) Billed() map[string]Bill {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]Bill, len(t.billed))
	for k, v := range t.billed {
		out[k] = v
	}
	return out
}

// Cost is the call's estimated cost in micro-dollars, all providers.
func (t *Trace) Cost() int64 {
	var n int64
	for _, b := range t.Billed() {
		n += b.Micros
	}
	return n
}

// Fail records err as provider's failure when it is one of its own: it
// was unavailable, or did not answer in time. A query it refused and a
// page that does not exist are answers, not failures.
func (t *Trace) Fail(provider string, err error) {
	if t == nil {
		return
	}
	var reason string
	var engines []string
	if u, ok := errors.AsType[*UnavailableError](err); ok {
		if reason = u.Reason; reason == "" {
			reason = ReasonError
		}
		engines = u.Engines
	} else if _, ok := errors.AsType[*TimeoutError](err); ok {
		reason = ReasonTimeout
	} else {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.failure = Failure{provider, reason}
	t.engines = engines
}

// FailEngines records the engines that failed a provider that answered.
func (t *Trace) FailEngines(names []string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.engines = names
}

// Engines returns the search engines that failed, the provider answering or
// not.
func (t *Trace) Engines() []string {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.engines
}

// SetQuota records provider's quota from its answer.
func (t *Trace) SetQuota(provider string, q Quota) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.quotas == nil {
		t.quotas = map[string]Quota{}
	}
	t.quotas[provider] = q
}

// Failure is the recorded failure; ok is false when there was none.
func (t *Trace) Failure() (f Failure, ok bool) {
	if t == nil {
		return Failure{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.failure, t.failure.Provider != ""
}

// Quotas returns the recorded quotas by provider.
func (t *Trace) Quotas() map[string]Quota {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]Quota, len(t.quotas))
	for k, v := range t.quotas {
		out[k] = v
	}
	return out
}

type traceKey struct{}

// WithTrace makes t the trace of requests under ctx.
func WithTrace(ctx context.Context, t *Trace) context.Context {
	return context.WithValue(ctx, traceKey{}, t)
}

// TraceOf returns ctx's trace, or nil.
func TraceOf(ctx context.Context) *Trace {
	t, _ := ctx.Value(traceKey{}).(*Trace)
	return t
}

type noCacheKey struct{}

// WithNoCache marks ctx as a request that asked for Cache-Control:
// no-cache, for a provider that has a cache of its own.
func WithNoCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, noCacheKey{}, true)
}

// NoCache reports WithNoCache.
func NoCache(ctx context.Context) bool {
	v, _ := ctx.Value(noCacheKey{}).(bool)
	return v
}
