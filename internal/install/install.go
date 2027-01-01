package install

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"text/template"
	"time"
)

//go:embed files
var files embed.FS

// System is what Run needs of the host; tests replace it.
type System interface {
	GOOS() string
	Euid() int
	LookPath(file string) (string, error)
	UserExists(name string) bool
	// Booted reports whether systemd is the running init.
	Booted() bool
	// Run runs a command with its output to w.
	Run(ctx context.Context, w io.Writer, name string, args ...string) error
	// RunInput is Run with input on the command's stdin.
	RunInput(ctx context.Context, w io.Writer, input []byte, name string, args ...string) error
	// Terminal reports whether f is a terminal; NoEcho turns its echo off
	// and returns what turns it back on.
	Terminal(f *os.File) bool
	NoEcho(f *os.File) (restore func())
}

// Options configure Run.
type Options struct {
	Root       string        // where files are written; "/" on a host
	DryRun     bool          // print what would change, change nothing
	Out        io.Writer     // progress and the final report
	System     System        // nil: this host
	HealthBase string        // holocron's address; "" is http://127.0.0.1:8080
	SearXNG    string        // SearXNG's; "" is http://127.0.0.1:8888
	Wait       time.Duration // how long to wait for health; 0 is 60 s
}

const (
	unitPath = "/etc/systemd/system/holocron.service"
	// KeyDir holds plain key files, <provider>.key.
	KeyDir = "/etc/holocron"
	// CredStore holds encrypted keys, holocron.<provider>-key, where
	// systemd-creds puts them.
	CredStore = "/etc/credstore.encrypted"

	settingsPath  = "/etc/searxng/settings.yml"
	containerPath = "/etc/containers/systemd/searxng.container"
	searxngCache  = "/var/cache/searxng"
)

// KeyProviders are the providers that take a key, in their default order.
var KeyProviders = []string{"parallel", "brave"}

// PlainKey is where a provider's plain key file is.
func PlainKey(name string) string { return KeyDir + "/" + name + ".key" }

// EncryptedKey is where a provider's encrypted key is.
func EncryptedKey(name string) string { return CredStore + "/holocron." + name + "-key" }

// Key is one provider's key on the host.
type Key struct {
	Name      string
	Path      string
	Encrypted bool
}

func (o *Options) defaults() {
	if o.System == nil {
		o.System = hostSystem{}
	}
	if o.Root == "" {
		o.Root = "/"
	}
	if o.HealthBase == "" {
		o.HealthBase = "http://127.0.0.1:8080"
	}
	if o.SearXNG == "" {
		o.SearXNG = "http://127.0.0.1:8888"
	}
	if o.Wait == 0 {
		o.Wait = 60 * time.Second
	}
}

// Run sets the host up: checks, user, the keys, SearXNG when the host
// has Podman, holocron's unit, the restarts, and the wait for health. It is
// idempotent.
func Run(ctx context.Context, o Options) error {
	o.defaults()
	in := &installer{Options: o}
	if o.DryRun {
		in.say("dry run: nothing is changed")
	}
	if err := in.checkHost(); err != nil {
		return err
	}

	if !o.System.UserExists("holocron") {
		if err := in.run(ctx, "useradd", "--system", "--user-group", "--no-create-home",
			"--home-dir", "/nonexistent", "--shell", "/usr/sbin/nologin", "holocron"); err != nil {
			return err
		}
	}

	keys, err := in.keys()
	if err != nil {
		return err
	}
	if len(keys) == 0 {
		in.say("no provider key on this host: API mode needs one; add it with: holocron key set parallel")
	}
	_, podmanErr := o.System.LookPath("podman")
	hasPodman := podmanErr == nil
	// What goes wrong with SearXNG is told at the end: API mode works without
	// it, so it never keeps holocron from its new binary or key.
	var oldImage string
	var searxngErr error
	if hasPodman {
		if oldImage, searxngErr = in.searxng(ctx); searxngErr != nil {
			in.say("SearXNG is not installed: %v", searxngErr)
		}
	} else {
		in.say("no podman on this host: SearXNG is not installed, and local mode needs it; sudo apt install podman, then run install again")
	}

	unit, err := render("files/holocron.service.tmpl", map[string]any{"Keys": keys, "SearXNG": hasPodman})
	if err != nil {
		return err
	}
	if err := in.mkdir(filepath.Dir(unitPath)); err != nil {
		return err
	}
	if err := in.write(unitPath, unit, 0o644); err != nil {
		return err
	}
	if err := in.run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if hasPodman && searxngErr == nil {
		searxngErr = in.startSearXNG(ctx, oldImage)
	}
	for _, verb := range []string{"enable", "restart"} {
		if err := in.run(ctx, "systemctl", verb, "holocron.service"); err != nil {
			return errors.Join(err, searxngErr)
		}
	}
	if err := in.wait(ctx, o.HealthBase+"/v1/health", "holocron.service", healthy); err != nil {
		return errors.Join(err, searxngErr)
	}
	in.trySearch()
	if searxngErr != nil {
		return fmt.Errorf("holocron runs, but SearXNG does not, and local mode needs it: %w", searxngErr)
	}
	return nil
}

// startSearXNG restarts SearXNG, waits for it, and removes the image it ran
// before. Its unit is the quadlet's, generated by the reload and wanted by
// multi-user.target already: there is nothing to enable.
func (in *installer) startSearXNG(ctx context.Context, oldImage string) error {
	if err := in.run(ctx, "systemctl", "restart", "searxng.service"); err != nil {
		return fmt.Errorf("%w (its unit comes from a quadlet, which needs Podman 4.4 or later)", err)
	}
	if err := in.wait(ctx, in.SearXNG+"/healthz", "searxng.service", answers); err != nil {
		return err
	}
	if oldImage != "" && oldImage != SearXNGImage {
		in.runQuiet(ctx, "podman", "rmi", oldImage)
	}
	return nil
}

// searxng writes SearXNG's settings and quadlet and pulls its image.
// It returns the image the quadlet named before, "" for none.
func (in *installer) searxng(ctx context.Context) (oldImage string, err error) {
	in.say("SearXNG %s", SearXNGTag)
	secret, err := in.secret()
	if err != nil {
		return "", err
	}
	settings, err := render("files/settings.yml.tmpl", map[string]string{"SecretKey": secret})
	if err != nil {
		return "", err
	}
	container, err := render("files/searxng.container", map[string]string{"Image": SearXNGImage})
	if err != nil {
		return "", err
	}
	if old, err := os.ReadFile(in.path(containerPath)); err == nil {
		if m := imageLine.FindSubmatch(old); m != nil {
			oldImage = string(m[1])
		}
	}
	for _, dir := range []string{filepath.Dir(settingsPath), searxngCache, filepath.Dir(containerPath)} {
		if err := in.mkdir(dir); err != nil {
			return "", err
		}
	}
	// Before the files, so a failed pull leaves the running one as it is.
	// An image named by its digest never changes: one here needs no pull.
	if in.DryRun || in.System.Run(ctx, io.Discard, "podman", "image", "exists", SearXNGImage) != nil {
		if err := in.run(ctx, "podman", "pull", SearXNGImage); err != nil {
			return "", err
		}
	}
	if err := in.write(settingsPath, settings, 0o600); err != nil {
		return "", err
	}
	return oldImage, in.write(containerPath, container, 0o644)
}

var (
	imageLine  = regexp.MustCompile(`(?m)^\s*Image=(\S+)\s*$`)
	secretLine = regexp.MustCompile(`(?m)^\s*secret_key:\s*"([0-9a-f]{64})"\s*$`)
)

// secret returns the secret_key of an existing settings.yml, else a new
// one from crypto/rand.
func (in *installer) secret() (string, error) {
	if old, err := os.ReadFile(in.path(settingsPath)); err == nil {
		if m := secretLine.FindSubmatch(old); m != nil {
			return string(m[1]), nil
		}
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// checkHost fails on a host that lacks what install needs; a dry run
// reports it and goes on.
func (in *installer) checkHost() error {
	missing := in.check()
	if len(missing) == 0 {
		return nil
	}
	msg := "this host lacks: " + strings.Join(missing, "; ")
	if !in.DryRun {
		return errors.New(msg)
	}
	in.say("check: %s (continuing: dry run)", msg)
	return nil
}

// keys finds each provider's key: encrypted first, else a plain file,
// made 0600 if it is not (systemd reads it as root, whoever owns it).
func (in *installer) keys() ([]Key, error) {
	var out []Key
	for _, name := range KeyProviders {
		if fi, err := os.Lstat(in.path(EncryptedKey(name))); err == nil && fi.Mode().IsRegular() {
			in.say("key: %s, encrypted (%s)", name, EncryptedKey(name))
			out = append(out, Key{name, EncryptedKey(name), true})
			continue
		}
		plain := PlainKey(name)
		fi, err := os.Lstat(in.path(plain))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", plain)
		}
		in.say("key: %s, a plain file (%s); encrypt it with: holocron key set %s < %s", name, plain, name, plain)
		if fi.Mode().Perm() != 0o600 {
			if in.DryRun {
				in.say("would chmod 600 %s", plain)
			} else {
				in.say("chmod 600 %s", plain)
				if err := os.Chmod(in.path(plain), 0o600); err != nil {
					return nil, err
				}
			}
		}
		out = append(out, Key{name, plain, false})
	}
	return out, nil
}

// SetKey stores a provider's key read from r: encrypted with
// systemd-creds when the host has it, else a plain 0600 file; then Run.
// The key goes to systemd-creds on its stdin, never in an argument.
func SetKey(ctx context.Context, o Options, name string, r io.Reader) error {
	o.defaults()
	in := &installer{Options: o}
	if err := in.checkHost(); err != nil {
		return err
	}
	_, credsErr := o.System.LookPath("systemd-creds")
	if o.DryRun {
		if credsErr == nil {
			in.say("would read %s's key from stdin and run: systemd-creds encrypt --name=%s-key - %s", name, name, EncryptedKey(name))
		} else {
			in.say("would read %s's key from stdin and write %s (mode 600): this host has no systemd-creds", name, PlainKey(name))
		}
		return Run(ctx, o)
	}
	key, err := readKey(o.System, r, o.Out, name)
	if err != nil {
		return err
	}
	if credsErr == nil {
		if err := in.mkdirMode(CredStore, 0o700); err != nil {
			return err
		}
		line := fmt.Sprintf("systemd-creds encrypt --name=%s-key - %s", name, EncryptedKey(name))
		in.say("run: %s", line)
		if err := o.System.RunInput(ctx, o.Out, []byte(key), "systemd-creds", "encrypt", "--name="+name+"-key", "-", in.path(EncryptedKey(name))); err != nil {
			return fmt.Errorf("%s: %w", line, err)
		}
		if err := os.Chmod(in.path(EncryptedKey(name)), 0o600); err != nil {
			return err
		}
		if _, err := os.Lstat(in.path(PlainKey(name))); err == nil {
			if err := in.remove(PlainKey(name)); err != nil {
				return err
			}
		}
	} else {
		in.say("this host has no systemd-creds: the key is a plain file, readable by root only")
		if err := in.mkdirMode(KeyDir, 0o700); err != nil {
			return err
		}
		if err := in.write(PlainKey(name), []byte(key+"\n"), 0o600); err != nil {
			return err
		}
	}
	return Run(ctx, o)
}

// RemoveKey removes a provider's key, encrypted and plain, then Run.
func RemoveKey(ctx context.Context, o Options, name string) error {
	o.defaults()
	in := &installer{Options: o}
	if err := in.checkHost(); err != nil {
		return err
	}
	removed := false
	for _, p := range []string{EncryptedKey(name), PlainKey(name)} {
		if _, err := os.Lstat(in.path(p)); err == nil {
			if err := in.remove(p); err != nil {
				return err
			}
			removed = true
		}
	}
	if !removed {
		in.say("%s has no key on this host", name)
	}
	return Run(ctx, o)
}

// readKey reads one line from r, with the terminal's echo off when r is
// one. The key is never printed.
func readKey(sys System, r io.Reader, out io.Writer, name string) (string, error) {
	if f, ok := r.(*os.File); ok && sys.Terminal(f) {
		fmt.Fprintf(out, "%s key (not shown), then Enter: ", name)
		restore := sys.NoEcho(f)
		defer func() { restore(); fmt.Fprintln(out) }()
	}
	// One line: a terminal sends it on Enter, a file or pipe may end
	// without a newline.
	line, err := bufio.NewReader(io.LimitReader(r, 4096)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	key := strings.TrimSpace(line)
	if key == "" || strings.ContainsAny(key, " \t\r") {
		return "", fmt.Errorf("%s: no key on stdin (one line, no spaces)", name)
	}
	return key, nil
}

type installer struct {
	Options
}

// runQuiet runs a command whose failure does not matter (a unit already
// gone), saying so.
func (in *installer) runQuiet(ctx context.Context, name string, args ...string) {
	if err := in.run(ctx, name, args...); err != nil && !in.DryRun {
		in.say("(ignored: %v)", err)
	}
}

// remove deletes a file or a directory with its contents.
func (in *installer) remove(p string) error {
	if in.DryRun {
		in.say("would remove %s", p)
		return nil
	}
	in.say("remove %s", p)
	return os.RemoveAll(in.path(p))
}

func (in *installer) say(format string, args ...any) {
	fmt.Fprintf(in.Out, format+"\n", args...)
}

// check returns what the host lacks, by name.
func (in *installer) check() []string {
	var missing []string
	if g := in.System.GOOS(); g != "linux" {
		missing = append(missing, "Linux (this is "+g+")")
	}
	if in.System.Euid() != 0 {
		missing = append(missing, "root (run with sudo)")
	}
	if !in.System.Booted() {
		missing = append(missing, "systemd as init")
	}
	for _, tool := range []string{"systemctl", "useradd"} {
		if _, err := in.System.LookPath(tool); err != nil {
			missing = append(missing, tool+" on PATH")
		}
	}
	return missing
}

func (in *installer) run(ctx context.Context, name string, args ...string) error {
	line := strings.Join(append([]string{name}, args...), " ")
	if in.DryRun {
		in.say("would run: %s", line)
		return nil
	}
	in.say("run: %s", line)
	if err := in.System.Run(ctx, in.Out, name, args...); err != nil {
		return fmt.Errorf("%s: %w", line, err)
	}
	return nil
}

func (in *installer) path(p string) string {
	return filepath.Join(in.Root, p)
}

func (in *installer) mkdir(dir string) error { return in.mkdirMode(dir, 0o755) }

func (in *installer) mkdirMode(dir string, mode fs.FileMode) error {
	if fi, err := os.Stat(in.path(dir)); err == nil && fi.IsDir() {
		return nil
	}
	if in.DryRun {
		in.say("would create %s/", dir)
		return nil
	}
	in.say("create %s/", dir)
	return os.MkdirAll(in.path(dir), mode)
}

// write replaces path with data when they differ, atomically, keeping the
// owner of the file it replaces.
func (in *installer) write(path string, data []byte, mode fs.FileMode) error {
	full := in.path(path)
	old, err := os.ReadFile(full)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if exists && bytes.Equal(old, data) {
		if fi, err := os.Stat(full); err == nil && fi.Mode().Perm() != mode {
			if in.DryRun {
				in.say("would chmod %o %s", mode, path)
				return nil
			}
			in.say("chmod %o %s", mode, path)
			f, err := os.OpenFile(full, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
			if err != nil {
				return err
			}
			return errors.Join(f.Chmod(mode), f.Close())
		}
		in.say("unchanged %s", path)
		return nil
	}
	verb := "create"
	if exists {
		verb = "update"
	}
	if in.DryRun {
		in.say("would %s %s (mode %o)", verb, path, mode)
		return nil
	}
	in.say("%s %s", verb, path)
	tmp, err := os.CreateTemp(filepath.Dir(full), "."+filepath.Base(full)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	// On the open file, never by its name: SearXNG's directory belongs to the
	// container's user, who could put a link in its place.
	err = tmp.Chmod(mode)
	if fi, serr := os.Lstat(full); err == nil && serr == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && in.System.Euid() == 0 {
			err = tmp.Chown(int(st.Uid), int(st.Gid))
		}
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), full)
}

func render(name string, data any) ([]byte, error) {
	t, err := template.ParseFS(files, name)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := t.Execute(&b, data); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// wait waits for probe to accept url, then prints what it said. On timeout
// it prints unit's last journal lines and fails.
func (in *installer) wait(ctx context.Context, url, unit string, probe func(context.Context, *http.Client, string) (string, bool)) error {
	if in.DryRun {
		in.say("would wait up to %s for %s", in.Wait, url)
		return nil
	}
	in.say("wait up to %s for %s", in.Wait, url)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil}}
	deadline := time.Now().Add(in.Wait)
	for {
		said, ok := probe(ctx, client, url)
		if ok {
			in.say("%s: %s", unit, said)
			return nil
		}
		if time.Now().After(deadline) {
			in.say("%s is not healthy after %s (last: %s); the journal:", unit, in.Wait, said)
			in.System.Run(ctx, in.Out, "journalctl", "--no-pager", "-n", "40", "-u", unit)
			return fmt.Errorf("%s did not become healthy within %s", unit, in.Wait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// trySearch prints one three-result search; its failure is the provider's,
// not the install's.
func (in *installer) trySearch() {
	if in.DryRun {
		return
	}
	client := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{Proxy: nil}}
	resp, err := client.Get(in.HealthBase + "/v1/search?n=3&q=" + url.QueryEscape("holocron web search for AI agents"))
	if err != nil {
		in.say("search: %v", err)
		return
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	in.say("search (%s): %s", resp.Status, strings.TrimSpace(string(b)))
}

// answers reports whether u answers 200, as SearXNG's /healthz does.
func answers(ctx context.Context, client *http.Client, u string) (string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err.Error(), false
	}
	resp, err := client.Do(req)
	if err != nil {
		return err.Error(), false
	}
	resp.Body.Close()
	return resp.Status, resp.StatusCode == http.StatusOK
}

// healthy reports whether every provider in /v1/health is ok, with the
// body (or the error) to print.
func healthy(ctx context.Context, client *http.Client, u string) (string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err.Error(), false
	}
	resp, err := client.Do(req)
	if err != nil {
		return err.Error(), false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	body := strings.TrimSpace(string(b))
	var h struct {
		Providers map[string]string `json:"providers"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &h) != nil || len(h.Providers) == 0 {
		return body, false
	}
	for _, state := range h.Providers {
		if state != "ok" {
			return body, false
		}
	}
	return body, true
}

// hostSystem is this machine.
type hostSystem struct{}

func (hostSystem) GOOS() string                         { return runtime.GOOS }
func (hostSystem) Euid() int                            { return os.Geteuid() }
func (hostSystem) LookPath(file string) (string, error) { return exec.LookPath(file) }

func (hostSystem) UserExists(name string) bool {
	_, err := user.Lookup(name)
	return err == nil
}

func (hostSystem) Booted() bool {
	fi, err := os.Stat("/run/systemd/system")
	return err == nil && fi.IsDir()
}

func (hostSystem) Run(ctx context.Context, w io.Writer, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = w, w
	return cmd.Run()
}

func (hostSystem) RunInput(ctx context.Context, w io.Writer, input []byte, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(input), w, w
	return cmd.Run()
}

func (hostSystem) Terminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func (hostSystem) NoEcho(f *os.File) func() {
	stty := func(arg string) {
		cmd := exec.Command("stty", arg)
		cmd.Stdin = f
		cmd.Run()
	}
	stty("-echo")
	return func() { stty("echo") }
}
