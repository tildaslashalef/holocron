package provider

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

type named string

func (n named) Name() string               { return string(n) }
func (named) Health(context.Context) error { return nil }

type searcher struct{ named }

func (searcher) Search(context.Context, SearchRequest) (Results, error) { return Results{}, nil }

type contexter struct{ searcher }

func (contexter) Context(context.Context, ContextRequest) (Context, error) { return Context{}, nil }

type everything struct{ contexter }

func (everything) Extract(context.Context, ExtractRequest) (*Page, error) { return &Page{}, nil }

type extractor struct{ named }

func (extractor) Extract(context.Context, ExtractRequest) (*Page, error) { return &Page{}, nil }

var (
	parallelP = everything{contexter{searcher{"parallel"}}}
	braveP    = contexter{searcher{"brave"}}
	searxngP  = searcher{"searxng"}
	localP    = extractor{"local"}
)

// A mode and its provider route each endpoint to one provider, or to
// none.
func TestRoutes(t *testing.T) {
	all := NewSet(parallelP, braveP, searxngP, localP)
	name := func(p Provider) string {
		if p == nil {
			return "-"
		}
		return p.Name()
	}
	for _, tt := range []struct {
		name string
		set  *Set
		want Settings
		got  string // mode provider: search context fetch
	}{
		{"nothing chosen", all, Settings{}, "api parallel: parallel parallel parallel"},
		{"only Brave has a key", NewSet(braveP, searxngP, localP), Settings{}, "api brave: brave brave local"},
		{"no key at all", NewSet(searxngP, localP), Settings{}, "local searxng: searxng - local"},
		{"api", all, Settings{Mode: "api"}, "api parallel: parallel parallel parallel"},
		{"api, only Brave", NewSet(braveP, searxngP, localP), Settings{Mode: "api"}, "api brave: brave brave local"},
		{"brave", all, Settings{Provider: "brave"}, "api brave: brave brave local"},
		{"api brave", all, Settings{"api", "brave"}, "api brave: brave brave local"},
		{"local", all, Settings{Mode: "local"}, "local searxng: searxng - local"},
		{"searxng", all, Settings{Provider: "searxng"}, "local searxng: searxng - local"},
	} {
		r, err := tt.set.Routes(tt.want)
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		got := r.Settings.Mode + " " + r.Settings.Provider + ": " + name(r.Search) + " " + name(r.Context) + " " + name(r.Fetch)
		if got != tt.got {
			t.Errorf("%s: %s, want %s", tt.name, got, tt.got)
		}
	}

	r, _ := all.Routes(Settings{Mode: "local"})
	var names []string
	for _, p := range r.Providers() {
		names = append(names, p.Name())
	}
	if !slices.Equal(names, []string{"searxng", "local"}) {
		t.Errorf("providers %v", names)
	}
}

func TestRoutesRefused(t *testing.T) {
	s := NewSet(searxngP, localP)
	for _, tt := range []struct {
		want    Settings
		msg     string
		unknown bool
	}{
		{Settings{Mode: "cloud"}, `unknown mode "cloud" (known: api, local)`, true},
		{Settings{Provider: "kagi"}, `unknown provider "kagi" (known: parallel, brave, searxng)`, true},
		{Settings{"api", "searxng"}, "searxng is not a provider of api mode (known: parallel, brave)", true},
		{Settings{"local", "brave"}, "brave is not a provider of local mode (known: searxng)", true},
		{Settings{Provider: "local"}, `unknown provider "local"`, true}, // the fetcher is not a choice
		{Settings{Mode: "api"}, "parallel has no key on this server: holocron key set parallel", false},
		{Settings{"api", "brave"}, "brave has no key on this server: holocron key set brave", false},
	} {
		_, err := s.Routes(tt.want)
		if err == nil || !strings.Contains(err.Error(), tt.msg) {
			t.Errorf("%+v: %v, want %q", tt.want, err, tt.msg)
		}
		if _, ok := errors.AsType[*UnknownError](err); ok != tt.unknown {
			t.Errorf("%+v: unknown %v", tt.want, ok)
		}
	}
}

func TestTraceFailure(t *testing.T) {
	for _, tt := range []struct {
		err    error
		reason string
	}{
		{&UnavailableError{Msg: "down", Reason: ReasonQuota}, "quota"},
		{&UnavailableError{Msg: "down"}, "error"},
		{&TimeoutError{"slow"}, "timeout"},
		{&BadQueryError{"too long"}, ""},
	} {
		tr := &Trace{}
		tr.Fail("brave", tt.err)
		if f, ok := tr.Failure(); ok != (tt.reason != "") || f.Reason != tt.reason {
			t.Errorf("%v: %+v %v", tt.err, f, ok)
		}
	}
	var none *Trace
	none.Fail("brave", &TimeoutError{"slow"})
	if _, ok := none.Failure(); ok {
		t.Error("a nil trace")
	}
}

func TestNoCache(t *testing.T) {
	if !NoCache(WithNoCache(context.Background())) || NoCache(context.Background()) {
		t.Error("NoCache")
	}
}
