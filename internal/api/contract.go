// Package api is the v1 contract: its types and error codes, the handlers,
// the request slots, and the server around them.
package api

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/tildaslashalef/holocron/internal/extract"
	"github.com/tildaslashalef/holocron/internal/fetch"
	"github.com/tildaslashalef/holocron/internal/guard"
	"github.com/tildaslashalef/holocron/internal/provider"
	"github.com/tildaslashalef/holocron/internal/provider/local"
)

// The contract's bounds.
const (
	MaxQuery        = 400
	DefaultN        = 8
	MaxN            = 10
	MaxTitle        = 200
	MaxSnippet      = 500
	DefaultMaxChars = 20_000
	MaxMaxChars     = 100_000
	MinTokens       = 1_024
	DefaultTokens   = 4_096
	MaxTokens       = 16_384
	DefaultURLs     = 8
	MaxURLs         = 20
	MaxFocus        = 400 // a fetch's q
	CharsPerToken   = 8   // the backstop on the snippets' total
)

// Search is /v1/search's answer.
type Search struct {
	Query           string   `json:"query"`
	Provider        string   `json:"provider"`
	Results         []Result `json:"results"`
	AlteredQuery    *string  `json:"altered_query"`
	ProvidersFailed []string `json:"providers_failed"`         // always empty: there is no fallback
	EnginesFailed   []string `json:"engines_failed,omitempty"` // SearXNG's

	cost int64 // what the call that got it cost, in micro-dollars
}

// Result is one search result within the contract's bounds.
type Result struct {
	Title     string   `json:"title"`
	URL       string   `json:"url"`
	Snippet   string   `json:"snippet"`
	Snippets  []string `json:"snippets"`
	Published *string  `json:"published"`
}

// MaxSnippets bounds a result's snippets.
const MaxSnippets = 5

// Fetch is /v1/fetch's answer.
type Fetch struct {
	URL             string   `json:"url"`
	FinalURL        string   `json:"final_url"`
	Provider        string   `json:"provider"`
	ProvidersFailed []string `json:"providers_failed"`
	Status          *int     `json:"status"`
	ContentType     *string  `json:"content_type"`
	Title           string   `json:"title"`
	Published       *string  `json:"published"`
	Focused         bool     `json:"focused"`
	Text            string   `json:"text"`
	Start           int      `json:"start"`
	Chars           int      `json:"chars"`
	Truncated       bool     `json:"truncated"`
}

// Context is /v1/context's answer.
type Context struct {
	Query           string   `json:"query"`
	Provider        string   `json:"provider"`
	Sources         []Source `json:"sources"`
	ProvidersFailed []string `json:"providers_failed"`

	cost int64
}

// Source is one page's passages within the contract's bounds.
type Source struct {
	URL       string   `json:"url"`
	Title     string   `json:"title"`
	Published *string  `json:"published"`
	Snippets  []string `json:"snippets"`
}

// Health is /v1/health's answer.
type Health struct {
	Version   string                `json:"version"`
	Mode      string                `json:"mode,omitempty"`
	Providers map[string]string     `json:"providers"`
	Routes    map[string][]string   `json:"routes"`
	Endpoints []string              `json:"endpoints"`
	Billed    map[string]int64      `json:"billed,omitempty"`
	Quota     map[string]QuotaStats `json:"quota,omitempty"`
	Cache     *CacheStats           `json:"cache,omitempty"`
}

// QuotaStats is a metered provider's remaining requests.
type QuotaStats struct {
	Remaining int64 `json:"remaining"`
	ResetsInS int64 `json:"resets_in_s"`
}

// Error is a failure with its code and status.
type Error struct {
	Code    string
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// ErrorBody is the body of every error.
type ErrorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func badRequest(msg string) *Error {
	return &Error{"bad_request", http.StatusBadRequest, msg}
}

// Classify maps any error to its code. An error it does not know is a
// bug: internal.
func Classify(err error) *Error {
	var (
		apiErr      *Error
		badURL      *guard.BadURLError
		blocked     *guard.BlockedError
		unsupported *fetch.UnsupportedError
		upstream    *fetch.UpstreamError
		fetchTime   *fetch.TimeoutError
		provTime    *provider.TimeoutError
		unavailable *provider.UnavailableError
		badQuery    *provider.BadQueryError
		notAvail    *provider.NotAvailableError
		busy        *local.BusyError
	)
	switch {
	case errors.As(err, &apiErr):
		return apiErr
	case errors.As(err, &badURL):
		return badRequest(badURL.Msg)
	case errors.As(err, &blocked):
		return &Error{"blocked_address", http.StatusForbidden, blocked.Msg}
	case errors.As(err, &unsupported):
		return &Error{"unsupported_content", http.StatusUnsupportedMediaType, unsupported.Msg}
	case errors.As(err, &upstream):
		return &Error{"upstream_failed", http.StatusBadGateway, upstream.Msg}
	case errors.As(err, &fetchTime):
		return &Error{"upstream_timeout", http.StatusGatewayTimeout, fetchTime.Msg}
	case errors.As(err, &provTime):
		return &Error{"upstream_timeout", http.StatusGatewayTimeout, provTime.Msg}
	case errors.As(err, &unavailable):
		return &Error{"provider_unavailable", http.StatusServiceUnavailable, unavailable.Msg}
	case errors.As(err, &badQuery):
		return badRequest(badQuery.Msg)
	case errors.As(err, &notAvail):
		return &Error{"not_available", http.StatusNotImplemented, notAvail.Msg}
	case errors.As(err, &busy):
		return &Error{"busy", http.StatusServiceUnavailable, busy.Msg}
	}
	return &Error{"internal", http.StatusInternalServerError, "a bug in holocron; the log has the detail"}
}

// NewSearch applies the contract's bounds to a provider's answer: http(s) URLs
// only, deduplicated, at most n, titles and snippets clipped.
func NewSearch(query string, res provider.Results, by string, n int) *Search {
	out := &Search{Query: query, Provider: by, Results: []Result{}, ProvidersFailed: []string{}, EnginesFailed: res.EnginesFailed}
	if res.AlteredQuery != "" {
		a := res.AlteredQuery
		out.AlteredQuery = &a
	}
	seen := map[string]bool{}
	for _, it := range res.Items {
		if len(out.Results) == n {
			break
		}
		key, ok := httpURL(it.URL)
		if !ok || seen[key] {
			continue
		}
		seen[key] = true
		r := Result{
			Title:     extract.Clip(collapse(it.Title), MaxTitle),
			URL:       key,
			Snippet:   extract.Clip(collapse(it.Snippet), MaxSnippet),
			Snippets:  []string{},
			Published: date(it.Published),
		}
		for _, e := range it.Snippets {
			if e = extract.Clip(collapse(e), MaxSnippet); e != "" && e != r.Snippet && len(r.Snippets) < MaxSnippets {
				r.Snippets = append(r.Snippets, e)
			}
		}
		out.Results = append(out.Results, r)
	}
	return out
}

// NewContext applies the contract's bounds to a provider's answer: http(s) URLs
// only, deduplicated, titles clipped, the snippets' total cut at
// CharsPerToken × tokens characters.
func NewContext(query string, res provider.Context, by string, tokens int) *Context {
	out := &Context{Query: query, Provider: by, Sources: []Source{}, ProvidersFailed: []string{}}
	budget := CharsPerToken * tokens
	seen := map[string]bool{}
	for _, it := range res.Sources {
		if budget <= 0 {
			break
		}
		key, ok := httpURL(it.URL)
		if !ok || seen[key] {
			continue
		}
		seen[key] = true
		src := Source{URL: key, Title: extract.Clip(collapse(it.Title), MaxTitle), Published: date(it.Published), Snippets: []string{}}
		for _, sn := range it.Snippets {
			if budget <= 0 {
				break
			}
			if n := utf8.RuneCountInString(sn); n > budget {
				sn, _ = window(sn, 0, budget)
			}
			budget -= utf8.RuneCountInString(sn)
			src.Snippets = append(src.Snippets, sn)
		}
		out.Sources = append(out.Sources, src)
	}
	return out
}

// NewFetch pages an extracted document: maxChars characters from start,
// counted in code points.
func NewFetch(p *provider.Page, by string, start, maxChars int) *Fetch {
	text, chars := window(p.Text, start, maxChars)
	f := &Fetch{
		URL:             p.URL,
		FinalURL:        p.FinalURL,
		Provider:        by,
		ProvidersFailed: []string{},
		Title:           extract.Clip(collapse(p.Title), MaxTitle),
		Published:       date(p.Published),
		Focused:         p.Focused,
		Text:            text,
		Start:           start,
		Chars:           chars,
		Truncated:       p.Truncated || start+utf8.RuneCountInString(text) < chars,
	}
	if p.Status != 0 {
		s := p.Status
		f.Status = &s
	}
	if p.ContentType != "" {
		ct := p.ContentType
		f.ContentType = &ct
	}
	return f
}

// httpURL is raw normalized when it is an absolute http(s) URL.
func httpURL(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	return u.String(), true
}

// date is a pointer to an ISO date, or nil for "".
func date(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// window returns at most n code points of s from code point start, and the
// number of code points in s.
func window(s string, start, n int) (string, int) {
	chars := utf8.RuneCountInString(s)
	if start >= chars {
		return "", chars
	}
	from, to, i := len(s), len(s), 0
	for off := range s {
		if i == start {
			from = off
		}
		if i == start+n {
			to = off
			break
		}
		i++
	}
	return s[from:to], chars
}

func collapse(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
