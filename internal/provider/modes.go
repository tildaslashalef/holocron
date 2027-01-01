package provider

import (
	"fmt"
	"slices"
	"strings"
)

// The modes: who searches.
const (
	ModeAPI   = "api"   // a search API with a key: Parallel or Brave
	ModeLocal = "local" // holocron's own SearXNG
)

// Modes are the modes in the order the dashboard shows them.
var Modes = []string{ModeAPI, ModeLocal}

// ModeProviders are the search providers of each mode, the default first.
var ModeProviders = map[string][]string{
	ModeAPI:   {"parallel", "brave"},
	ModeLocal: {"searxng"},
}

// fetcher reads pages for a mode whose search provider does not.
const fetcher = "local"

// Settings choose the routes: a mode, and one of its providers.
type Settings struct {
	Mode     string `json:"mode"`
	Provider string `json:"provider"`
}

// Routes are the one provider of each endpoint; nil for an endpoint that
// has none. There is no fallback: a provider's failure is the answer.
type Routes struct {
	Settings Settings
	Search   Searcher
	Context  Contexter
	Fetch    Extractor
}

// Providers returns every distinct provider of the routes, in the order
// search, context, fetch.
func (r Routes) Providers() []Provider {
	var out []Provider
	add := func(p Provider) {
		if !slices.ContainsFunc(out, func(q Provider) bool { return q.Name() == p.Name() }) {
			out = append(out, p)
		}
	}
	if r.Search != nil {
		add(r.Search)
	}
	if r.Context != nil {
		add(r.Context)
	}
	if r.Fetch != nil {
		add(r.Fetch)
	}
	return out
}

// Set is the providers this process has: each built once, so a change of
// settings keeps its bill, its holds and its connections.
type Set struct {
	list []Provider
}

// NewSet returns the set of ps.
func NewSet(ps ...Provider) *Set { return &Set{list: ps} }

// All returns the providers in the order given to NewSet.
func (s *Set) All() []Provider { return s.list }

// Get returns the provider called name, or nil.
func (s *Set) Get(name string) Provider {
	for _, p := range s.list {
		if p.Name() == name {
			return p
		}
	}
	return nil
}

// UnknownError is a setting that names no mode, or no provider of its mode.
type UnknownError struct{ Msg string }

func (e *UnknownError) Error() string { return e.Msg }

// Complete checks want's names and fills in what it leaves empty: the mode
// from the provider, the provider from the mode, and with neither the
// first API provider this set has, else local mode.
func (s *Set) Complete(want Settings) (Settings, error) {
	if want.Mode != "" && !slices.Contains(Modes, want.Mode) {
		return want, &UnknownError{fmt.Sprintf("unknown mode %q (known: %s)", want.Mode, strings.Join(Modes, ", "))}
	}
	if want.Provider != "" {
		for _, mode := range Modes {
			if !slices.Contains(ModeProviders[mode], want.Provider) {
				continue
			}
			if want.Mode != "" && want.Mode != mode {
				return want, &UnknownError{fmt.Sprintf("%s is not a provider of %s mode (known: %s)", want.Provider, want.Mode, strings.Join(ModeProviders[want.Mode], ", "))}
			}
			return Settings{mode, want.Provider}, nil
		}
		var known []string
		for _, mode := range Modes {
			known = append(known, ModeProviders[mode]...)
		}
		return want, &UnknownError{fmt.Sprintf("unknown provider %q (known: %s)", want.Provider, strings.Join(known, ", "))}
	}
	if want.Mode != ModeLocal {
		for _, name := range ModeProviders[ModeAPI] {
			if s.Get(name) != nil {
				return Settings{ModeAPI, name}, nil
			}
		}
	}
	if want.Mode == "" {
		want.Mode = ModeLocal
	}
	return Settings{want.Mode, ModeProviders[want.Mode][0]}, nil
}

// Routes resolves want to its routes: its provider answers every endpoint
// it can, and holocron's own fetcher reads pages when it cannot.
func (s *Set) Routes(want Settings) (Routes, error) {
	want, err := s.Complete(want)
	if err != nil {
		return Routes{}, err
	}
	p := s.Get(want.Provider)
	if p == nil {
		return Routes{}, fmt.Errorf("%s has no key on this server: holocron key set %s", want.Provider, want.Provider)
	}
	r := Routes{Settings: want}
	r.Search, _ = p.(Searcher)
	r.Context, _ = p.(Contexter)
	var ok bool
	if r.Fetch, ok = p.(Extractor); !ok {
		r.Fetch, _ = s.Get(fetcher).(Extractor)
	}
	return r, nil
}
