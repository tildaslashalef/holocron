package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sync"

	"github.com/tildaslashalef/holocron/internal/guard"
	"github.com/tildaslashalef/holocron/internal/provider"
)

// maxSettings bounds the body of a PUT and the settings file.
const maxSettings = 4 << 10

// settingsControl is what /v1/settings changes: one of set's
// providers, kept in file. The lock orders changes, so the file and the
// routes agree.
type settingsControl struct {
	mu     sync.Mutex
	set    *provider.Set
	file   string
	notice string // why the saved settings are not in use
}

func (c *settingsControl) why() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.notice
}

// SettingsBody is /v1/settings's answer: the choice, and what it can be.
// It is for the operator, not part of the client contract.
type SettingsBody struct {
	provider.Settings
	Kept   bool                `json:"kept"`             // a change outlives a restart
	Notice string              `json:"notice,omitempty"` // why the saved settings are not in use
	Routes map[string][]string `json:"routes"`
	Modes  []ModeBody          `json:"modes"`
}

// ModeBody is one mode and its providers.
type ModeBody struct {
	Mode      string         `json:"mode"`
	Providers []ProviderBody `json:"providers"`
}

// ProviderBody is one provider a mode can use.
type ProviderBody struct {
	Name      string              `json:"name"`
	Available bool                `json:"available"` // it has its key, or needs none
	State     string              `json:"state"`     // ok or down; "" when not available
	Why       string              `json:"why,omitempty"`
	Routes    map[string][]string `json:"routes"` // what choosing it would route
}

// LoadSettings reads the settings file. ok is false when there is none: no
// path, or nothing was ever saved.
func LoadSettings(path string) (st provider.Settings, ok bool, err error) {
	if path == "" {
		return st, false, nil
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return st, false, nil
	}
	if err != nil {
		return st, false, err
	}
	defer f.Close()
	if st, err = decodeSettings(f); err != nil {
		return st, false, fmt.Errorf("%s: %w", path, err)
	}
	return st, true, nil
}

// decodeSettings reads exactly one settings object from r.
func decodeSettings(r io.Reader) (provider.Settings, error) {
	var st provider.Settings
	b, err := io.ReadAll(io.LimitReader(r, maxSettings+1))
	if err != nil {
		return st, err
	}
	if len(b) > maxSettings {
		return st, fmt.Errorf("longer than %d bytes", maxSettings)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil {
		return st, fmt.Errorf("not settings: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return st, errors.New("not settings: more than one JSON value")
	}
	return st, nil
}

// saveSettings replaces the settings file atomically.
func saveSettings(path string, st provider.Settings) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".settings.*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(b, '\n'))
	if err == nil {
		err = tmp.Sync()
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// serveSettings answers GET with the settings and PUT with what they
// became. There is no authentication, here as anywhere; a page of
// another site is refused, so a browser on the network cannot be made to
// change them.
func (s *Server) serveSettings(w http.ResponseWriter, r *http.Request) {
	fail := func(err error) {
		ae := Classify(err)
		var eb ErrorBody
		eb.Error.Code, eb.Error.Message = ae.Code, ae.Message
		write(w, ae.Status, eb)
	}
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut:
		if err := s.changeSettings(w, r); err != nil {
			fail(err)
			return
		}
	default:
		w.Header().Set("Allow", "GET, PUT")
		fail(&Error{"method_not_allowed", http.StatusMethodNotAllowed, r.Method + " is not allowed; only GET and PUT are"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), HealthTimeout)
	defer cancel()
	write(w, http.StatusOK, s.settingsBody(ctx))
}

// changeSettings applies a PUT: checked, saved, then routed to. Requests
// already being answered keep the provider they started with.
func (s *Server) changeSettings(w http.ResponseWriter, r *http.Request) error {
	if err := http.NewCrossOriginProtection().Check(r); err != nil {
		return &Error{"cross_origin", http.StatusForbidden, "settings are changed from holocron's own page, not another site's"}
	}
	if rebindable(r) {
		return &Error{"cross_origin", http.StatusForbidden, "over plain HTTP, settings are changed at holocron's address or a local name; use those, or HTTPS"}
	}
	if ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || ct != "application/json" {
		return badRequest("the settings are application/json")
	}
	want, err := decodeSettings(http.MaxBytesReader(w, r.Body, maxSettings+1))
	if err != nil {
		return badRequest(err.Error())
	}
	if want.Mode == "" && want.Provider == "" {
		return badRequest("mode and provider are both missing")
	}

	c := &s.settings
	c.mu.Lock()
	defer c.mu.Unlock()
	routes, err := c.set.Routes(want)
	if err != nil {
		return badRequest(err.Error())
	}
	from := s.routes.Load().Settings
	if c.file != "" {
		if err := saveSettings(c.file, routes.Settings); err != nil {
			s.log.Error("settings not saved", "err", err)
			return &Error{"internal", http.StatusInternalServerError, "the settings could not be saved, and are unchanged; the log has the detail"}
		}
	}
	s.routes.Store(&routes)
	c.notice = ""
	s.log.LogAttrs(context.Background(), slog.LevelInfo, "settings changed",
		slog.String("mode", routes.Settings.Mode), slog.String("provider", routes.Settings.Provider),
		slog.String("from_mode", from.Mode), slog.String("from_provider", from.Provider),
		slog.String("ua", r.UserAgent()))
	return nil
}

// rebindable reports a browser's request that another site could have made
// by pointing its own name at this server: then its page and holocron have
// one origin. Browsers send Sec-Fetch-Site only over HTTPS, where that site
// has no certificate to show, or to this machine; without it, the name asked
// for must be one no site can own. A client that is not a browser sends no
// Origin, and nobody made it ask.
func rebindable(r *http.Request) bool {
	if r.Header.Get("Origin") == "" || r.Header.Get("Sec-Fetch-Site") != "" {
		return false
	}
	u := url.URL{Scheme: "http", Host: r.Host}
	host := u.Hostname()
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	_, local := errors.AsType[*guard.BlockedError](guard.CheckURL(&url.URL{Scheme: "http", Host: host}))
	return !local
}

func (s *Server) settingsBody(ctx context.Context) SettingsBody {
	current := s.routes.Load()
	out := SettingsBody{Settings: current.Settings, Kept: s.settings.file != "", Notice: s.settings.why(), Routes: routeNames(current)}
	for _, mode := range provider.Modes {
		m := ModeBody{Mode: mode}
		for _, name := range provider.ModeProviders[mode] {
			b := ProviderBody{Name: name, Routes: map[string][]string{}}
			if routes, err := s.settings.set.Routes(provider.Settings{Mode: mode, Provider: name}); err != nil {
				b.Why = err.Error()
			} else {
				b.Available, b.State, b.Routes = true, "ok", routeNames(&routes)
				if err := s.settings.set.Get(name).Health(ctx); err != nil {
					b.State, b.Why = "down", err.Error()
				}
			}
			m.Providers = append(m.Providers, b)
		}
		out.Modes = append(out.Modes, m)
	}
	return out
}
