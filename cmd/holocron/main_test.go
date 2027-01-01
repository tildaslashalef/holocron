package main

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	tests := []struct {
		args   []string
		code   int
		stdout string
		stderr string
	}{
		{nil, 2, "", "usage:"},
		{[]string{"version"}, 0, "holocron dev (", ""},
		{[]string{"help"}, 0, "usage:", ""},
		{[]string{"bogus"}, 2, "", `unknown command "bogus"`},
		{[]string{"fetch"}, 2, "", "fetch needs one URL"},
		{[]string{"fetch", "a", "b"}, 2, "", "fetch needs one URL"},
		{[]string{"fetch", "--bogus", "x"}, 2, "", "flag provided but not defined"},
		{[]string{"fetch", "http://192.168.1.20:8443/"}, 1, "", "blocked_address: 192.168.1.20 is not a public address"},
		{[]string{"fetch", "http://nas/", "--text"}, 1, "", "blocked_address"},
		{[]string{"fetch", "https://example.org:8443/"}, 1, "", "bad_request"},
		{[]string{"fetch", "--max-chars", "0", "https://example.org/"}, 2, "", "--max-chars"},
		{[]string{"search"}, 2, "", "search needs a QUERY"},
		{[]string{"search", "x", "--provider", "bing"}, 2, "", `unknown provider "bing" (known: parallel, brave, searxng)`},
		{[]string{"search", "x", "--mode", "cloud"}, 2, "", `unknown mode "cloud" (known: api, local)`},
		{[]string{"search", "x", "--mode", "local", "--provider", "brave"}, 2, "", "brave is not a provider of local mode"},
		{[]string{"search", "x", "--searxng", "127.0.0.1:8888"}, 2, "", `"127.0.0.1:8888" is not an http(s) base URL`},
		{[]string{"search", "x", "--provider", "brave"}, 1, "", "brave has no key on this server: holocron key set brave"},
		{[]string{"search", "x", "--provider", "parallel", "--parallel-key-file", "/nonexistent/key"}, 1, "", "parallel: the key file"},
		{[]string{"search", "x", "--searxng", "http://127.0.0.1:1"}, 1, "", "provider_unavailable: searxng at 127.0.0.1:1 is unreachable"},
		{[]string{"search", "x", "--parallel-search-mode", "slow"}, 2, "", "--parallel-search-mode must be one of turbo, fast, basic, advanced"},
		{[]string{"context"}, 2, "", "context needs a QUERY"},
		{[]string{"search", "x", "--freshness", "lastweek"}, 2, "", "--freshness must be"},
		{[]string{"context", "x", "--freshness", "2026-10-02to2026-10-01"}, 2, "", "--freshness must be"},
		{[]string{"context", "x", "--tokens", "10"}, 2, "", "--tokens must be 1024 or more"},
		{[]string{"context", "x"}, 1, "", "not_available: this server's provider has no context"},
		{[]string{"serve", "extra"}, 2, "", "serve takes no arguments"},
		{[]string{"serve", "--provider", "kagi"}, 2, "", `unknown provider "kagi"`},
		{[]string{"serve", "--mode", "api"}, 1, "", "parallel has no key on this server"},
		{[]string{"serve", "--parallel-context-mode", "slow"}, 2, "", "--parallel-context-mode must be one of"},
		{[]string{"serve", "-h"}, 0, "usage:", ""},
		{[]string{"key"}, 2, "", "key needs set or rm, and a provider"},
		{[]string{"key", "frob", "parallel"}, 2, "", "key needs set or rm"},
		{[]string{"key", "set", "parallel", "extra"}, 2, "", "key needs set or rm"},
		{[]string{"key", "set", "kagi"}, 2, "", `unknown provider "kagi" (keys: parallel, brave)`},
		{[]string{"install", "now"}, 2, "", "install takes no arguments"},
		{[]string{"check", "a", "b"}, 2, "", "at most one BASE_URL"},
		{[]string{"check", "http://127.0.0.1:1"}, 1, "FAIL health", "checks failed"},
	}
	t.Setenv("CREDENTIALS_DIRECTORY", "") // no key from the host
	for _, tt := range tests {
		var stdout, stderr bytes.Buffer
		code := run(tt.args, strings.NewReader(""), &stdout, &stderr)
		if code != tt.code {
			t.Errorf("run(%q) = %d, want %d (stderr %q)", tt.args, code, tt.code, stderr.String())
		}
		if !strings.Contains(stdout.String(), tt.stdout) {
			t.Errorf("run(%q) stdout = %q, want it to contain %q", tt.args, stdout.String(), tt.stdout)
		}
		if !strings.Contains(stderr.String(), tt.stderr) {
			t.Errorf("run(%q) stderr = %q, want it to contain %q", tt.args, stderr.String(), tt.stderr)
		}
	}
}

func TestParseInterleaved(t *testing.T) {
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	text := fs.Bool("text", false, "")
	n := fs.Int("n", 0, "")
	pos, err := parse(fs, []string{"--n", "3", "first", "--text", "second"})
	if err != nil || !*text || *n != 3 || !slices.Equal(pos, []string{"first", "second"}) {
		t.Errorf("parse = %v %v, text %v n %d", pos, err, *text, *n)
	}
}

// Settings that no longer hold start no bill: local mode answers, unless the
// flags chose.
func TestStartRoutes(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	os.WriteFile(key, []byte("k"), 0o600)
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	build := providerFlags(fs)
	fs.Parse([]string{"--parallel-key-file", key})
	set, flags, err := build()
	if err != nil || flags.Settings.Provider != "parallel" {
		t.Fatalf("%+v %v", flags.Settings, err)
	}
	for _, tt := range []struct {
		saved    string // "" for no file
		chosen   bool
		provider string
		from     string
		notice   string
	}{
		{"", false, "parallel", "flags", ""},
		{`{"mode":"local","provider":"searxng"}`, true, "searxng", "saved", ""},
		{`{"mode":"api","provider":"brave"}`, false, "searxng", "default", "The saved settings are not in use: brave has no key"},
		{`{"mode":"api","provider":"brave"}`, true, "parallel", "flags", "The saved settings are not in use: brave has no key"},
		{`half a fi`, false, "searxng", "default", "The saved settings are not in use: "},
	} {
		file := filepath.Join(t.TempDir(), "settings.json")
		if tt.saved != "" {
			os.WriteFile(file, []byte(tt.saved), 0o600)
		}
		r, from, notice := startRoutes(set, flags, tt.chosen, file)
		if r.Settings.Provider != tt.provider || from != tt.from || !strings.HasPrefix(notice, tt.notice) || (notice == "") != (tt.notice == "") {
			t.Errorf("%q: %+v from %s, notice %q", tt.saved, r.Settings, from, notice)
		}
	}
}
