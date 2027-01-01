package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tildaslashalef/holocron/internal/fetch"
	"github.com/tildaslashalef/holocron/internal/provider"
	"github.com/tildaslashalef/holocron/internal/provider/local"
)

// settingsServer has Parallel and SearXNG, but no key for Brave.
func settingsServer(t *testing.T, file string) (*Server, *fakeProvider, *bytes.Buffer) {
	t.Helper()
	searx := &fakeProvider{res: results(2)}
	set := provider.NewSet(
		&traceProvider{name: "parallel", res: results(3)},
		namedProvider{searx, "searxng"},
		local.New(&fakeFetcher{page: &fetch.Page{Status: 200, Text: "x"}}, ExtractSlots, SlotWait),
	)
	routes, err := set.Routes(provider.Settings{})
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	return NewServer(Options{Version: "1", Routes: routes, Set: set, SettingsFile: file, Dashboard: true,
		Log: slog.New(slog.NewTextHandler(&log, nil))}), searx, &log
}

func put(s *Server, body string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPut, "http://search.example.com/v1/settings", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func searchBy(t *testing.T, s *Server) string {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/search?q=x", nil))
	var a Search
	if err := jsonDecode(rec, &a); err != nil {
		t.Fatal(err)
	}
	return a.Provider
}

// A change is kept in the file, and the next request is answered by
// the new provider; the other's cached answers are not its own.
func TestSettingsChange(t *testing.T) {
	file := filepath.Join(t.TempDir(), "settings.json")
	s, searx, log := settingsServer(t, file)
	if by := searchBy(t, s); by != "parallel" {
		t.Errorf("before: %s", by)
	}
	rec := put(s, `{"mode":"local"}`, "Origin", "http://search.example.com", "Sec-Fetch-Site", "same-origin")
	var body SettingsBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != 200 || err != nil {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body)
	}
	if body.Mode != "local" || body.Provider != "searxng" || !body.Kept || body.Routes["/v1/search"][0] != "searxng" ||
		len(body.Routes["/v1/context"]) != 0 || body.Routes["/v1/fetch"][0] != "local" {
		t.Errorf("PUT answered %+v", body)
	}
	if by := searchBy(t, s); by != "searxng" || searx.calls.Load() != 1 {
		t.Errorf("after: %s, %d calls", by, searx.calls.Load())
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/context?q=x", nil))
	if rec.Code != 501 {
		t.Errorf("context in local mode: %d", rec.Code)
	}
	if st, ok, err := LoadSettings(file); !ok || err != nil || st != (provider.Settings{Mode: "local", Provider: "searxng"}) {
		t.Errorf("file: %+v %v %v", st, ok, err)
	}
	if fi, _ := os.Stat(file); fi.Mode().Perm() != 0o600 {
		t.Errorf("file mode %o", fi.Mode().Perm())
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(file), ".settings*")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
	if !strings.Contains(log.String(), `msg="settings changed" mode=local provider=searxng from_mode=api from_provider=parallel`) {
		t.Errorf("log:\n%s", log)
	}
}

func TestSettingsBody(t *testing.T) {
	s, searx, _ := settingsServer(t, "")
	searx.health = errDown
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/settings", nil))
	var b SettingsBody
	if err := json.Unmarshal(rec.Body.Bytes(), &b); rec.Code != 200 || err != nil {
		t.Fatalf("%d %v", rec.Code, err)
	}
	if b.Mode != "api" || b.Provider != "parallel" || b.Kept || len(b.Modes) != 2 || len(b.Modes[0].Providers) != 2 || len(b.Modes[1].Providers) != 1 {
		t.Fatalf("body %+v", b)
	}
	if p := b.Modes[0].Providers[0]; p.Name != "parallel" || !p.Available || p.State != "ok" || p.Why != "" {
		t.Errorf("parallel %+v", p)
	}
	if p := b.Modes[0].Providers[1]; p.Name != "brave" || p.Available || p.State != "" || p.Why != "brave has no key on this server: holocron key set brave" {
		t.Errorf("brave %+v", p)
	}
	if p := b.Modes[1].Providers[0]; p.Name != "searxng" || !p.Available || p.State != "down" || p.Why != "down" {
		t.Errorf("searxng %+v", p)
	}
}

// A refused or failed change changes nothing.
func TestSettingsRefused(t *testing.T) {
	file := filepath.Join(t.TempDir(), "settings.json")
	s, _, _ := settingsServer(t, file)
	for _, tt := range []struct {
		body    string
		headers []string
		status  int
		code    string
	}{
		{`{"mode":"api","provider":"brave"}`, nil, 400, "bad_request"}, // no key
		{`{"mode":"cloud"}`, nil, 400, "bad_request"},
		{`{"mode":"local","provider":"parallel"}`, nil, 400, "bad_request"},
		{`{}`, nil, 400, "bad_request"},
		{``, nil, 400, "bad_request"},
		{`{"mode":"local","key":"x"}`, nil, 400, "bad_request"},
		{`{"mode":"local"} {"mode":"api"}`, nil, 400, "bad_request"},
		{`{"mode":"` + strings.Repeat("x", maxSettings) + `"}`, nil, 400, "bad_request"},
		{`{"mode":"local"}`, []string{"Content-Type", "text/plain"}, 400, "bad_request"},
		// Another site's page, in a browser that says so and in one that only
		// sends Origin.
		{`{"mode":"local"}`, []string{"Sec-Fetch-Site", "cross-site"}, 403, "cross_origin"},
		{`{"mode":"local"}`, []string{"Origin", "https://evil.example"}, 403, "cross_origin"},
	} {
		rec := put(s, tt.body, tt.headers...)
		var eb ErrorBody
		json.Unmarshal(rec.Body.Bytes(), &eb)
		if rec.Code != tt.status || eb.Error.Code != tt.code || eb.Error.Message == "" {
			t.Errorf("%.60s %v: %d %+v", tt.body, tt.headers, rec.Code, eb)
		}
	}
	if s.routes.Load().Settings.Provider != "parallel" {
		t.Errorf("settings are %+v", s.routes.Load().Settings)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("a file was written: %v", err)
	}

	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/settings", nil))
	if rec.Code != 405 || rec.Header().Get("Allow") != "GET, PUT" {
		t.Errorf("POST: %d %q", rec.Code, rec.Header().Get("Allow"))
	}

	// A file that cannot be written: the change is refused, not half made.
	s, _, log := settingsServer(t, filepath.Join(t.TempDir(), "missing", "settings.json"))
	if rec := put(s, `{"mode":"local"}`); rec.Code != 500 || s.routes.Load().Settings.Mode != "api" || !strings.Contains(log.String(), "settings not saved") {
		t.Errorf("unwritable: %d, %+v\n%s", rec.Code, s.routes.Load().Settings, log)
	}

	// Without the dashboard, or without a choice, there is no such path.
	s, _, _ = settingsServer(t, "")
	s.dashboard = false
	if rec := put(s, `{"mode":"local"}`); rec.Code != 405 || s.routes.Load().Settings.Mode != "api" {
		t.Errorf("no dashboard: %d", rec.Code)
	}
}

// Requests and changes at once: run under -race.
func TestSettingsConcurrent(t *testing.T) {
	s, _, _ := settingsServer(t, filepath.Join(t.TempDir(), "settings.json"))
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			mode := []string{"api", "local"}[i%2]
			if rec := put(s, `{"mode":"`+mode+`"}`); rec.Code != 200 {
				t.Errorf("%d %s", rec.Code, rec.Body)
			}
			for _, path := range []string{"/v1/search?q=x", "/v1/stats", "/v1/health", "/v1/metrics"} {
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				if rec.Code != 200 {
					t.Errorf("%s: %d", path, rec.Code)
				}
			}
		})
	}
	wg.Wait()
}

func TestLoadSettings(t *testing.T) {
	if _, ok, err := LoadSettings(""); ok || err != nil {
		t.Errorf("no path: %v %v", ok, err)
	}
	file := filepath.Join(t.TempDir(), "s.json")
	if _, ok, err := LoadSettings(file); ok || err != nil {
		t.Errorf("no file: %v %v", ok, err)
	}
	os.WriteFile(file, []byte("half a fi"), 0o600)
	if _, ok, err := LoadSettings(file); ok || err == nil || !strings.Contains(err.Error(), file) {
		t.Errorf("garbage: %v %v", ok, err)
	}
}

// A site that points its own name here has holocron's origin, but no
// certificate: over plain HTTP only names no site can own are accepted.
func TestSettingsRebinding(t *testing.T) {
	for _, tt := range []struct {
		host    string
		headers []string
		status  int
	}{
		{"evil.example:8080", []string{"Origin", "http://evil.example:8080"}, 403},
		{"search.example.com", []string{"Origin", "https://search.example.com", "Sec-Fetch-Site", "same-origin"}, 200},
		{"192.168.1.20:8080", []string{"Origin", "http://192.168.1.20:8080"}, 200},
		{"[fd00::1]:8080", []string{"Origin", "http://[fd00::1]:8080"}, 200},
		{"localhost:8080", []string{"Origin", "http://localhost:8080"}, 200},
		{"search:8080", []string{"Origin", "http://search:8080"}, 200},
		{"search.home.arpa", []string{"Origin", "http://search.home.arpa"}, 200},
		{"search.example.com", nil, 200}, // curl
	} {
		s, _, _ := settingsServer(t, "")
		req := httptest.NewRequest(http.MethodPut, "http://"+tt.host+"/v1/settings", strings.NewReader(`{"mode":"local"}`))
		req.Header.Set("Content-Type", "application/json")
		for i := 0; i < len(tt.headers); i += 2 {
			req.Header.Set(tt.headers[i], tt.headers[i+1])
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != tt.status || (s.routes.Load().Settings.Mode == "local") != (tt.status == 200) {
			t.Errorf("%s %v: %d %s", tt.host, tt.headers, rec.Code, rec.Body)
		}
	}
}

// Why the saved settings are not in use is shown until the next choice.
func TestSettingsNotice(t *testing.T) {
	s, _, _ := settingsServer(t, "")
	s.settings.notice = "the saved settings are not in use: x"
	get := func(path string) string {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Body.String()
	}
	for _, path := range []string{"/v1/settings", "/v1/stats"} {
		if !strings.Contains(get(path), `"notice":"the saved settings are not in use: x"`) {
			t.Errorf("%s has no notice", path)
		}
	}
	put(s, `{"mode":"api"}`)
	if strings.Contains(get("/v1/settings")+get("/v1/stats"), "notice") {
		t.Error("the notice stayed")
	}
}
