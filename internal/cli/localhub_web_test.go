//go:build linux

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localconfig"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/testhub"
)

type failReader struct{ read atomic.Bool }

func (r *failReader) Read([]byte) (int, error) {
	r.read.Store(true)
	return 0, errors.New("preview must not read stdin")
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

func runLocalWeb(ctx context.Context, u *localUserEnv, stdin io.Reader, args ...string) (int, string, string) {
	u.settle()
	defer u.settle()
	var out, errs bytes.Buffer
	env := make(map[string]string, len(u.Env))
	for k, v := range u.Env {
		env[k] = v
	}
	code := RunContext(ctx, append([]string{"local"}, args...), stdin, &out, &errs, func(k string) string { return env[k] })
	return code, out.String(), errs.String()
}

func readHostFile(t *testing.T, path string) (localapi.HostFile, fs.FileMode) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var f localapi.HostFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return f, st.Mode().Perm()
}

func TestEnableWeb(t *testing.T) {
	ctx := context.Background()
	u := localUser(t)
	main := testhub.Start(t)
	inv, err := main.Hub.CreateHostInvite(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}

	origHost := localHostname
	localHostname = func() (string, error) { return "workbox", nil }
	t.Cleanup(func() { localHostname = origHost })

	web := func(stdin string, args ...string) (int, string, string) {
		return runLocalWeb(ctx, u, strings.NewReader(stdin), append([]string{"enable", "--web"}, args...)...)
	}
	listed := func() bool {
		cfg, err := localconfig.Load(u.Paths.Config)
		if err != nil {
			t.Fatalf("load local.toml: %v", err)
		}
		return cfg.WebList
	}

	redeem := []string{"--hub", main.URL + "/", "--token", "-"} // stored and shown without the slash

	// --web with no stored credential and no token refuses with exit 2.
	if code, _, errs := web("", "--write"); code != 2 || !strings.Contains(errs, "run: vecnet host invite") || listed() {
		t.Fatalf("no cred: code=%d errs=%q listed=%v", code, errs, listed())
	}

	// Preview reads no stdin, sends nothing, writes nothing.
	before := tree(t, u.Home)
	var fr failReader
	code, out, errs := runLocalWeb(ctx, u, &fr, append([]string{"enable", "--web"}, redeem...)...)
	if code != 0 || fr.read.Load() || !strings.Contains(out, `would redeem the invite at `+main.URL+` and list this machine there as "workbox"`) || errs != "" {
		t.Fatalf("preview: code=%d read=%v out=%q errs=%q", code, fr.read.Load(), out, errs)
	}
	if hosts, err := main.Hub.Hosts(ctx); err != nil || len(hosts) != 0 || listed() || tree(t, u.Home) != before {
		t.Fatalf("preview modified state: hosts=%d err=%v listed=%v", len(hosts), err, listed())
	}

	// Redeem with --write stores 0600 host.json, turns web.list on, never prints vn_host*.
	code, out, errs = web(inv.Token+"\n", append(redeem, "--write")...)
	if code != 0 || errs != "" {
		t.Fatalf("redeem: code=%d out=%q errs=%q", code, out, errs)
	}
	file, mode := readHostFile(t, u.Paths.Host)
	if mode != 0o600 || file.HubURL != main.URL || !listed() || strings.Contains(out+errs, "vn_host") {
		t.Fatalf("after redeem: mode=%o file=%+v listed=%v out=%q errs=%q", mode, file, listed(), out, errs)
	}
	if id, err := main.Hub.AuthenticateHost(ctx, file.Secret); err != nil || id != file.HostID {
		t.Fatalf("authenticate host: id=%q err=%v want=%q", id, err, file.HostID)
	}
	if rawInstall, ok := u.Read(".local/share/vecnet/local/install.json").(string); !ok || strings.Contains(rawInstall, "vn_host") {
		t.Fatalf("install.json leaked token/secret or missing: %v", ok)
	}
	if hosts, err := main.Hub.Hosts(ctx); err != nil || len(hosts) != 1 || hosts[0].Label != "workbox" {
		t.Fatalf("hub hosts: %+v err=%v", hosts, err)
	}

	// Reusing the spent invite gets 401, does not replace the working credential or turn web.list on.
	if err := localconfig.Set(u.Paths.Config, "web.list", false); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := web(inv.Token, append(redeem, "--write")...); code != 2 || !strings.Contains(errs, "refused the invite") || !strings.Contains(errs, "too old") || listed() || strings.Contains(errs, "vn_host") {
		t.Fatalf("reused invite: code=%d errs=%q listed=%v", code, errs, listed())
	}
	if after, _ := readHostFile(t, u.Paths.Host); after != file {
		t.Fatalf("refused invite replaced credential: got %+v want %+v", after, file)
	}

	// Stored credential alone turns web.list back on without a hub request.
	if code, _, errs := web("", "--write"); code != 0 || errs != "" || !listed() {
		t.Fatalf("stored cred: code=%d errs=%q listed=%v", code, errs, listed())
	}

	// Redeeming a fresh invite over an existing credential prints the revoke hint for the old host id.
	inv2, err := main.Hub.CreateHostInvite(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	code, out, errs = web(inv2.Token+"\r\n", append(redeem, "--write")...)
	if code != 0 || errs != "" || !strings.Contains(out, "the previous entry stays listed until you run: vecnet host revoke "+file.HostID) || strings.Contains(out+errs, "vn_host") {
		t.Fatalf("replace cred: code=%d out=%q errs=%q", code, out, errs)
	}
	file2, mode2 := readHostFile(t, u.Paths.Host)
	if mode2 != 0o600 || file2.HostID == file.HostID {
		t.Fatalf("replaced file: mode=%o file2=%+v old=%+v", mode2, file2, file)
	}
	if id, err := main.Hub.AuthenticateHost(ctx, file2.Secret); err != nil || id != file2.HostID {
		t.Fatalf("auth replaced host: id=%q err=%v", id, err)
	}

	// Flag and URL errors exit 1 before touching anything.
	for _, args := range [][]string{
		{"enable", "--web", "--hub", main.URL, "--write"},
		{"enable", "--web", "--token", "-", "--write"},
		{"enable", "--web", "--hub", main.URL, "--token", inv.Token, "--write"},
		{"enable", "--web", "--hub", "http://hub.example.com", "--token", "-", "--write"},
		{"enable", "--web", "--hub", "https://user:pass@hub.example.com", "--token", "-", "--write"},
		{"enable", "--web", "--hub", "https://hub.example.com?a=1", "--token", "-", "--write"},
		{"enable", "--hub", main.URL, "--token", "-", "--write"},
	} {
		code, _, errs := runLocalWeb(ctx, u, strings.NewReader(inv.Token), args...)
		if code != 1 || strings.Contains(errs, "vn_host") || strings.Contains(errs, "allow-insecure-http") { // local enable has no such flag
			t.Errorf("%v: code=%d errs=%q", args, code, errs)
		}
	}

	// enable without --web and refresh leave web.list and host.json unchanged.
	if err := localconfig.Set(u.Paths.Config, "web.list", true); err != nil {
		t.Fatal(err)
	}
	u.Run(0, "enable", "--write")
	u.Run(0, "refresh")
	if !listed() {
		t.Fatal("enable without --web or refresh turned web.list off")
	}
	if after, _ := readHostFile(t, u.Paths.Host); after != file2 {
		t.Fatalf("host.json changed: %+v vs %+v", after, file2)
	}
	if err := localconfig.Set(u.Paths.Config, "web.list", false); err != nil {
		t.Fatal(err)
	}
	u.Run(0, "enable", "--write")
	if listed() {
		t.Fatal("enable without --web turned web.list on")
	}
}

func TestEnableWebKeepsTheInvite(t *testing.T) {
	ctx := context.Background()
	u := localUser(t)
	main := testhub.Start(t)
	inv, err := main.Hub.CreateHostInvite(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}

	// 0. If host.json is a directory, refuse before spending the invite.
	if err := os.MkdirAll(u.Paths.Host, 0o700); err != nil {
		t.Fatal(err)
	}
	code, _, errs := runLocalWeb(ctx, u, strings.NewReader(inv.Token), "enable", "--web", "--hub", main.URL, "--token", "-", "--write")
	if err := os.Remove(u.Paths.Host); err != nil {
		t.Fatal(err)
	}
	if code != 2 || !strings.Contains(errs, "not used") || strings.Contains(errs, "vn_host") {
		t.Fatalf("dir at host.json: code=%d errs=%q", code, errs)
	}
	if hosts, err := main.Hub.Hosts(ctx); err != nil || len(hosts) != 0 {
		t.Fatalf("dir at host.json spent invite: hosts=%d err=%v", len(hosts), err)
	}

	// 1. Failing to create the temporary file exits 2, makes no request, and leaves the invite usable.
	origCreate := hostFileCreate
	hostFileCreate = func(string) (*os.File, error) {
		return nil, errors.New("read-only file system")
	}
	code, _, errs = runLocalWeb(ctx, u, strings.NewReader(inv.Token), "enable", "--web", "--hub", main.URL, "--token", "-", "--write")
	hostFileCreate = origCreate
	if code != 2 || !strings.Contains(errs, "read-only file system") || strings.Contains(errs, "vn_host") {
		t.Fatalf("create fail: code=%d errs=%q", code, errs)
	}
	if hosts, err := main.Hub.Hosts(ctx); err != nil || len(hosts) != 0 {
		t.Fatalf("create fail spent invite: hosts=%d err=%v", len(hosts), err)
	}
	if cfg, _ := localconfig.Load(u.Paths.Config); cfg.WebList {
		t.Fatal("create fail set web.list")
	}

	// The same invite can still be redeemed; now fail the rename.
	origRename := hostFileRename
	hostFileRename = func(string, string) error {
		return errors.New("disk full on rename")
	}
	code, out, errs := runLocalWeb(ctx, u, strings.NewReader(inv.Token), "enable", "--web", "--hub", main.URL, "--token", "-", "--write")
	hostFileRename = origRename
	if code != 2 {
		t.Fatalf("rename fail: code=%d out=%q errs=%q", code, out, errs)
	}
	hosts, err := main.Hub.Hosts(ctx)
	if err != nil || len(hosts) != 1 {
		t.Fatalf("expected 1 enrolled host after rename fail: hosts=%+v err=%v", hosts, err)
	}
	wantRevoke := "vecnet host revoke " + hosts[0].HostID
	if !strings.Contains(errs, wantRevoke) || !strings.Contains(errs, "disk full on rename") || strings.Contains(out+errs, "vn_host") {
		t.Fatalf("rename fail stderr missing revoke or leaked secret: out=%q errs=%q", out, errs)
	}
	if cfg, _ := localconfig.Load(u.Paths.Config); cfg.WebList {
		t.Fatal("rename fail set web.list")
	}
	// Temp file must have been cleaned up.
	entries, err := filepath.Glob(filepath.Join(u.Paths.Dir, ".host.json.*"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("leftover temp files after rename fail: %v %v", entries, err)
	}

	// Dir sync failure after rename: credential IS in host.json, so report that
	// it is stored (may be lost on power loss), do not tell the user to revoke the
	// working entry, keep web.list unchanged, and name `vecnet local enable --web --write`.
	inv2, err := main.Hub.CreateHostInvite(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	origSync := hostDirSync
	hostDirSync = func(*os.File) error { return errors.New("sync dir io error") }
	code, out, errs = runLocalWeb(ctx, u, strings.NewReader(inv2.Token), "enable", "--web", "--hub", main.URL, "--token", "-", "--write")
	hostDirSync = origSync
	if code != 2 || !strings.Contains(errs, "stored") || !strings.Contains(errs, "sync dir io error") ||
		!strings.Contains(errs, "loses power") || !strings.Contains(errs, "vecnet local enable --web --write") ||
		strings.Contains(errs, "vecnet host revoke") || strings.Contains(out+errs, "vn_host") {
		t.Fatalf("dir sync fail: code=%d out=%q errs=%q", code, out, errs)
	}
	if cfg, _ := localconfig.Load(u.Paths.Config); cfg.WebList {
		t.Fatal("dir sync fail set web.list")
	}
	stored1, mode1 := readHostFile(t, u.Paths.Host)
	if mode1 != 0o600 {
		t.Fatalf("dir sync fail host.json mode=%o", mode1)
	}
	if id, err := main.Hub.AuthenticateHost(ctx, stored1.Secret); err != nil || id != stored1.HostID {
		t.Fatalf("dir sync fail stored credential invalid: id=%q err=%v", id, err)
	}

	// Replacing an existing host.json when dir sync fails must still print the
	// revoke hint for the displaced host_id right after the rename, without telling
	// the user to revoke the new working host_id.
	inv3, err := main.Hub.CreateHostInvite(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	hostDirSync = func(*os.File) error { return errors.New("sync dir io error") }
	code, out, errs = runLocalWeb(ctx, u, strings.NewReader(inv3.Token), "enable", "--web", "--hub", main.URL, "--token", "-", "--write")
	hostDirSync = origSync
	if code != 2 {
		t.Fatalf("replace dir sync fail: code=%d out=%q errs=%q", code, out, errs)
	}
	stored2, _ := readHostFile(t, u.Paths.Host)
	if stored2.HostID == stored1.HostID {
		t.Fatalf("expected host.json to be replaced on dir sync fail")
	}
	if !strings.Contains(out, "the previous entry stays listed until you run: vecnet host revoke "+stored1.HostID) {
		t.Fatalf("replace dir sync fail dropped previous host revoke hint: out=%q errs=%q", out, errs)
	}
	if !strings.Contains(errs, "stored") || !strings.Contains(errs, "loses power") ||
		!strings.Contains(errs, "vecnet local enable --web --write") ||
		strings.Contains(errs, "vecnet host revoke") || strings.Contains(out+errs, "vn_host") {
		t.Fatalf("replace dir sync fail stderr: out=%q errs=%q", out, errs)
	}
	if cfg, _ := localconfig.Load(u.Paths.Config); cfg.WebList {
		t.Fatal("replace dir sync fail set web.list")
	}

	// Following the named command finishes turning web.list on without a new invite.
	if code, _, errs := runLocalWeb(ctx, u, strings.NewReader(""), "enable", "--web", "--write"); code != 0 || errs != "" {
		t.Fatalf("recover after dir sync fail: code=%d errs=%q", code, errs)
	}
	if cfg, err := localconfig.Load(u.Paths.Config); err != nil || !cfg.WebList {
		t.Fatalf("web.list after recovery: %+v %v", cfg, err)
	}

	// When web.list is already true and dir sync fails during replacement, web.list stays true.
	inv4, err := main.Hub.CreateHostInvite(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	hostDirSync = func(*os.File) error { return errors.New("sync dir io error") }
	code, out, errs = runLocalWeb(ctx, u, strings.NewReader(inv4.Token), "enable", "--web", "--hub", main.URL, "--token", "-", "--write")
	hostDirSync = origSync
	if code != 2 || !strings.Contains(out, "vecnet host revoke "+stored2.HostID) || strings.Contains(errs, "vecnet host revoke") {
		t.Fatalf("replace dir sync fail with web.list=true: code=%d out=%q errs=%q", code, out, errs)
	}
	if cfg, err := localconfig.Load(u.Paths.Config); err != nil || !cfg.WebList {
		t.Fatalf("web.list changed when already true: %+v %v", cfg, err)
	}

	// Context cancellation while redeeming removes the temporary file and says that the invite may be spent.
	started := make(chan struct{})
	release := make(chan struct{})
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	}))
	defer func() {
		close(release)
		hang.Close()
	}()
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		code, _, errs = runLocalWeb(cctx, u, strings.NewReader("vn_hostinvite_"+strings.Repeat("C", 43)), "enable", "--web", "--hub", hang.URL, "--token", "-", "--write")
	}()
	<-started
	cancel()
	<-done
	if code != 2 || !strings.Contains(errs, "the invite may have been used") || !strings.Contains(errs, "vecnet host revoke <host_id>") {
		t.Errorf("interrupted while redeeming: code=%d errs=%q", code, errs)
	}
	entries, err = filepath.Glob(filepath.Join(u.Paths.Dir, ".host.json.*"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("leftover temp files after interrupt: %v %v", entries, err)
	}
}

func TestEnableWebFailuresAndValidation(t *testing.T) {
	ctx := context.Background()
	u := localUser(t)
	validToken := "vn_hostinvite_" + strings.Repeat("A", 43)

	// Invalid stdin tokens are refused before anything changes (no request, no files).
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	before := tree(t, u.Home)
	for name, in := range map[string]string{
		"empty":        "",
		"newline only": "\r\n",
		"wrong prefix": "vn_enrol_" + strings.Repeat("A", 43),
		"too short":    "vn_hostinvite_short",
		"whole block":  "printf %s '" + validToken + "' | vecnet local enable --web --hub " + srv.URL + " --token - --write\n",
		"multiline":    validToken + "\nextra\n",
		"oversized":    "vn_hostinvite_" + strings.Repeat("A", 5000),
	} {
		code, _, errs := runLocalWeb(ctx, u, strings.NewReader(in), "enable", "--web", "--hub", srv.URL, "--token", "-", "--write")
		if code == 0 || hits.Load() != 0 || strings.Contains(errs, "vn_host") {
			t.Errorf("%s: code=%d hits=%d errs=%q", name, code, hits.Load(), errs)
		}
	}
	if tree(t, u.Home) != before {
		t.Fatal("bad token modified files")
	}

	// Stdin reading is bounded to maxHostInviteBytes+1 even if the input starts with a valid token.
	t.Run("bounded_stdin_read", func(t *testing.T) {
		cr := &countingReader{r: strings.NewReader(validToken + strings.Repeat("\n", maxHostInviteBytes*4))}
		code, _, errs := runLocalWeb(ctx, u, cr, "enable", "--web", "--hub", srv.URL, "--token", "-", "--write")
		if code != 1 || hits.Load() != 0 || !strings.Contains(errs, "too long") || strings.Contains(errs, "vn_host") {
			t.Fatalf("bounded read: code=%d hits=%d errs=%q", code, hits.Load(), errs)
		}
		if cr.n > maxHostInviteBytes+1 {
			t.Fatalf("readHostInvite read %d bytes, want at most %d", cr.n, maxHostInviteBytes+1)
		}
	})

	// Token comes from stdin only, never VECNET_ENROL_TOKEN.
	u.Env["VECNET_ENROL_TOKEN"] = validToken
	code, _, errs := runLocalWeb(ctx, u, strings.NewReader(""), "enable", "--web", "--hub", srv.URL, "--token", "-", "--write")
	delete(u.Env, "VECNET_ENROL_TOKEN")
	if code == 0 || hits.Load() != 0 || strings.Contains(errs, "vn_host") {
		t.Fatalf("env token should not be read: code=%d hits=%d errs=%q", code, hits.Load(), errs)
	}

	// Terminal stdin writes the invite prompt to stderr; non-terminal stdin emits no prompt.
	t.Run("tty_prompt", func(t *testing.T) {
		uTTY := localUser(t)
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"host_id":"host_01J00000000000000000000001","secret":"vn_host_`+strings.Repeat("B", 43)+`"}`)
		}))
		defer s.Close()

		origTTY := localStdinIsTerminal
		t.Cleanup(func() { localStdinIsTerminal = origTTY })

		localStdinIsTerminal = func(any) bool { return true }
		code, out, errs := runLocalWeb(ctx, uTTY, strings.NewReader(validToken+"\n"), "enable", "--web", "--hub", s.URL, "--token", "-", "--write")
		if code != 0 || !strings.Contains(errs, "waiting for the host invite on stdin") || strings.Contains(out+errs, "vn_host") {
			t.Fatalf("tty valid token: code=%d out=%q errs=%q", code, out, errs)
		}
		code, _, errs = runLocalWeb(ctx, uTTY, strings.NewReader(""), "enable", "--web", "--hub", s.URL, "--token", "-", "--write")
		if code == 0 || !strings.Contains(errs, "waiting for the host invite on stdin") {
			t.Fatalf("tty empty stdin: code=%d errs=%q", code, errs)
		}

		localStdinIsTerminal = func(any) bool { return false }
		code, out, errs = runLocalWeb(ctx, uTTY, strings.NewReader(validToken+"\n"), "enable", "--web", "--hub", s.URL, "--token", "-", "--write")
		if code != 0 || errs != "" || strings.Contains(out, "vn_host") {
			t.Fatalf("non-tty valid token should emit no prompt: code=%d out=%q errs=%q", code, out, errs)
		}
	})

	// Combinations with --auto-update and --claude-config-dir work in preview and --write.
	t.Run("combined_flags", func(t *testing.T) {
		u2 := localUser(t)
		main2 := testhub.Start(t)
		inv2, err := main2.Hub.CreateHostInvite(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		extra := filepath.Join(u2.Home, "extra-claude")
		u2.Write("extra-claude/settings.json", "{}")
		var fr failReader
		code, out, errs := runLocalWeb(ctx, u2, &fr, "enable", "--claude-config-dir", extra, "--auto-update", "--web", "--hub", main2.URL, "--token", "-")
		if code != 0 || errs != "" || fr.read.Load() || !strings.Contains(out, "updates.auto = true") || !strings.Contains(out, "would redeem the invite at "+main2.URL) {
			t.Fatalf("combined preview: code=%d read=%v out=%q errs=%q", code, fr.read.Load(), out, errs)
		}
		code, out, errs = runLocalWeb(ctx, u2, strings.NewReader(inv2.Token), "enable", "--claude-config-dir", extra, "--auto-update", "--web", "--hub", main2.URL, "--token", "-", "--write")
		if code != 0 || errs != "" || strings.Contains(out+errs, "vn_host") {
			t.Fatalf("combined write: code=%d out=%q errs=%q", code, out, errs)
		}
		cfg, err := localconfig.Load(u2.Paths.Config)
		if err != nil || !cfg.UpdatesAuto || !cfg.WebList {
			t.Fatalf("combined local.toml: %+v %v", cfg, err)
		}
		wantClaudeEntries(t, u2.Read("extra-claude/settings.json"), u2.Bin)
	})

	// Unparseable local.toml refuses before spending the invite.
	main := testhub.Start(t)
	inv, err := main.Hub.CreateHostInvite(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	u.Write(".config/vecnet/local.toml", "[web\nlist = true\n")
	code, _, errs = runLocalWeb(ctx, u, strings.NewReader(inv.Token), "enable", "--web", "--hub", main.URL, "--token", "-", "--write")
	if code != 2 || errs == "" {
		t.Fatalf("bad toml: code=%d errs=%q", code, errs)
	}
	if hosts, _ := main.Hub.Hosts(ctx); len(hosts) != 0 {
		t.Fatalf("bad toml spent invite: %+v", hosts)
	}
	u.Write(".config/vecnet/local.toml", nil)

	// Broken symlink at local.toml refuses before spending the invite.
	t.Run("broken_config_symlink", func(t *testing.T) {
		if err := os.MkdirAll(filepath.Dir(u.Paths.Config), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(u.Home, "does-not-exist.toml"), u.Paths.Config); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(u.Paths.Config) })
		code, _, errs := runLocalWeb(ctx, u, strings.NewReader(inv.Token), "enable", "--web", "--hub", main.URL, "--token", "-", "--write")
		if code != 2 || !strings.Contains(errs, "symlink") || strings.Contains(errs, "vn_host") {
			t.Fatalf("broken symlink: code=%d errs=%q", code, errs)
		}
		if hosts, _ := main.Hub.Hosts(ctx); len(hosts) != 0 {
			t.Fatalf("broken symlink spent invite: %+v", hosts)
		}
	})

	// Stored host.json with an unusable plain-HTTP public hub_url is refused without turning web.list on.
	t.Run("stored_bad_hub_url", func(t *testing.T) {
		uBad := localUser(t)
		uBad.Write(".local/share/vecnet/local/host.json", `{"hub_url":"http://hub.example.com","host_id":"host_01J00000000000000000000001","secret":"vn_host_`+strings.Repeat("B", 43)+`"}`)
		code, _, errs := runLocalWeb(ctx, uBad, strings.NewReader(""), "enable", "--web", "--write")
		if code != 2 || !strings.Contains(errs, "unusable hub URL") || !strings.Contains(errs, "vecnet host invite") || strings.Contains(errs, "vn_host") {
			t.Fatalf("stored bad hub_url: code=%d errs=%q", code, errs)
		}
		if cfg, err := localconfig.Load(uBad.Paths.Config); err != nil || cfg.WebList {
			t.Fatalf("stored bad hub_url turned web.list on: %+v %v", cfg, err)
		}
	})

	// 410 host_invite_expired.
	t.Run("410_expired", func(t *testing.T) {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" {
				t.Errorf("unexpected Authorization header on enrol")
			}
			w.WriteHeader(http.StatusGone)
			_, _ = w.Write([]byte(`{"error":{"code":"host_invite_expired","message":"expired"}}`))
		}))
		defer s.Close()
		code, _, errs := runLocalWeb(ctx, u, strings.NewReader(validToken), "enable", "--web", "--hub", s.URL, "--token", "-", "--write")
		if code != 2 || !strings.Contains(errs, "the invite has expired. Create a new one.") {
			t.Fatalf("code=%d errs=%q", code, errs)
		}
	})

	// 410 hub_moved with valid new_url, hostile/blank new_url, and absent new_url.
	t.Run("410_hub_moved", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			want string
		}{
			{
				name: "with_new_url",
				body: `{"error":{"code":"hub_moved","message":"moved","details":{"new_url":"https://new-hub.example"}}}`,
				want: "the main hub moved to https://new-hub.example; create a new invite there",
			},
			{
				name: "hostile_new_url",
				body: `{"error":{"code":"hub_moved","message":"moved","details":{"new_url":"https://new-hub.example/\u001b[31m\u202e` + validToken + `"}}}`,
				want: "the main hub moved; create a new invite at the new hub",
			},
			{
				name: "new_url_echoes_token",
				body: `{"error":{"code":"hub_moved","message":"moved","details":{"new_url":"https://new-hub.example/` + validToken + `"}}}`,
				want: "the main hub moved to https://new-hub.example/[redacted]; create a new invite there",
			},
			{
				name: "blank_after_clean",
				body: `{"error":{"code":"hub_moved","message":"moved","details":{"new_url":"\u0007\u202e   "}}}`,
				want: "the main hub moved; create a new invite at the new hub",
			},
			{
				name: "without_new_url",
				body: `{"error":{"code":"hub_moved","message":"moved"}}`,
				want: "the main hub moved; create a new invite at the new hub",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusGone)
					_, _ = io.WriteString(w, tc.body)
				}))
				defer s.Close()
				code, _, errs := runLocalWeb(ctx, u, strings.NewReader(validToken), "enable", "--web", "--hub", s.URL, "--token", "-", "--write")
				if code != 2 || !strings.Contains(errs, tc.want) || strings.ContainsAny(errs, "\x1b\u202e") || strings.Contains(errs, "vn_host") {
					t.Fatalf("code=%d errs=%q want=%q", code, errs, tc.want)
				}
			})
		}
	})

	// 404 old hub.
	t.Run("404_old_hub", func(t *testing.T) {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"nope"}}`))
		}))
		defer s.Close()
		code, _, errs := runLocalWeb(ctx, u, strings.NewReader(validToken), "enable", "--web", "--hub", s.URL, "--token", "-", "--write")
		if code != 2 || !strings.Contains(errs, "too old") {
			t.Fatalf("code=%d errs=%q", code, errs)
		}
	})

	// 307 redirect is never followed.
	t.Run("no_redirect", func(t *testing.T) {
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()
		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/v1/hosts/enrol", http.StatusTemporaryRedirect)
		}))
		defer redir.Close()
		code, _, errs := runLocalWeb(ctx, u, strings.NewReader(validToken), "enable", "--web", "--hub", redir.URL, "--token", "-", "--write")
		if code != 2 || targetHits.Load() != 0 || strings.Contains(errs, "vn_host") {
			t.Fatalf("code=%d targetHits=%d errs=%q", code, targetHits.Load(), errs)
		}
	})

	// 200 with bad body (missing/invalid host_id, missing/invalid secret, non-JSON, oversized).
	goodID := "host_01J00000000000000000000001"
	goodSecret := "vn_host_" + strings.Repeat("B", 43)
	for name, body := range map[string]string{
		"missing host_id":       `{"secret":"` + goodSecret + `"}`,
		"missing secret":        `{"host_id":"` + goodID + `"}`,
		"short host_id":         `{"host_id":"host_1","secret":"` + goodSecret + `"}`,
		"hostile host_id":       `{"host_id":"` + goodID + `; id","secret":"` + goodSecret + `"}`,
		"lowercase host_id":     `{"host_id":"host_01j00000000000000000000001","secret":"` + goodSecret + `"}`,
		"wrong id prefix":       `{"host_id":"peer_01J00000000000000000000001","secret":"` + goodSecret + `"}`,
		"wrong secret prefix":   `{"host_id":"` + goodID + `","secret":"vn_peer_` + strings.Repeat("B", 43) + `"}`,
		"invite secret prefix":  `{"host_id":"` + goodID + `","secret":"vn_hostinvite_` + strings.Repeat("B", 43) + `"}`,
		"bare secret prefix":    `{"host_id":"` + goodID + `","secret":"vn_host_"}`,
		"secret with crlf":      `{"host_id":"` + goodID + `","secret":"vn_host_abc\r\nX-Injected: 1"}`,
		"secret with space":     `{"host_id":"` + goodID + `","secret":"vn_host_abc def"}`,
		"secret with tab":       `{"host_id":"` + goodID + `","secret":"vn_host_abc\tdef"}`,
		"secret with control":   `{"host_id":"` + goodID + `","secret":"vn_host_abc\u0007def"}`,
		"secret with non-ascii": `{"host_id":"` + goodID + `","secret":"vn_host_abcé"}`,
		"secret leading space":  `{"host_id":"` + goodID + `","secret":" ` + goodSecret + `"}`,
		"not json":              `<html>ok</html>`,
		"oversized":             `{"host_id":"` + goodID + `","secret":"` + goodSecret + `","pad":"` + strings.Repeat("x", 70<<10) + `"}`,
	} {
		t.Run("bad_200_"+name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			}))
			defer s.Close()
			code, out, errs := runLocalWeb(ctx, u, strings.NewReader(validToken), "enable", "--web", "--hub", s.URL, "--token", "-", "--write")
			if code != 2 || !strings.Contains(errs, "vecnet host list") || !strings.Contains(errs, "vecnet host revoke") ||
				strings.Contains(out+errs, "vn_host") || strings.Contains(out+errs, "X-Injected") || strings.Contains(out+errs, "; id") || strings.Contains(out+errs, goodID) {
				t.Fatalf("code=%d out=%q errs=%q", code, out, errs)
			}
			if _, err := os.Stat(u.Paths.Host); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("bad 200 wrote host.json: %v", err)
			}
		})
	}

	// Non-ids.Host host_id in host.json is never interpolated into `vecnet host revoke <id>`
	// on replacement, store failure, or disable --purge; all three fall back to `vecnet host list`.
	t.Run("unvalidated_host_id_revoke_fallback", func(t *testing.T) {
		u2 := localUser(t)
		main2 := testhub.Start(t)
		inv2, err := main2.Hub.CreateHostInvite(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		u2.Run(0, "enable", "--write")
		u2.Write(".local/share/vecnet/local/host.json", `{"hub_url":"https://hub.example","host_id":"bad; id","secret":"vn_host_ok"}`)

		// 1. Replacement prints vecnet host list fallback instead of "bad; id".
		code, out, errs := runLocalWeb(ctx, u2, strings.NewReader(inv2.Token), "enable", "--web", "--hub", main2.URL, "--token", "-", "--write")
		if code != 0 || errs != "" || strings.Contains(out+errs, "bad; id") || !strings.Contains(out, "vecnet host list") || !strings.Contains(out, "vecnet host revoke <host_id>") {
			t.Fatalf("replace tampered host.json: code=%d out=%q errs=%q", code, out, errs)
		}

		// 2. disable --purge prints vecnet host list fallback instead of "bad; id".
		u2.Write(".local/share/vecnet/local/host.json", `{"hub_url":"https://hub.example","host_id":"bad; id","secret":"vn_host_ok"}`)
		purgeOut := u2.Run(0, "disable", "--purge")
		if strings.Contains(purgeOut, "bad; id") || !strings.Contains(purgeOut, "vecnet host list") || !strings.Contains(purgeOut, "vecnet host revoke <host_id>") {
			t.Fatalf("disable --purge tampered host.json:\n%s", purgeOut)
		}

		// 3. storeHostFailure gates host_id on ids.Is(ids.Host, ...) too.
		badErr := storeHostFailure("bad; id", errors.New("disk full")).Error()
		if strings.Contains(badErr, "bad; id") || !strings.Contains(badErr, "vecnet host list") || !strings.Contains(badErr, "vecnet host revoke <host_id>") {
			t.Fatalf("storeHostFailure invalid id: %q", badErr)
		}
		goodErr := storeHostFailure(goodID, errors.New("disk full")).Error()
		if !strings.Contains(goodErr, "vecnet host revoke "+goodID) {
			t.Fatalf("storeHostFailure valid id: %q", goodErr)
		}
	})

	// Hostile error text from hub is cleaned and never leaks token.
	t.Run("hostile_error_cleaned", func(t *testing.T) {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"code":"boom","message":"bad \u001b[31m\u202e `+validToken+`"}}`)
		}))
		defer s.Close()
		code, _, errs := runLocalWeb(ctx, u, strings.NewReader(validToken), "enable", "--web", "--hub", s.URL, "--token", "-", "--write")
		if code != 2 || strings.ContainsAny(errs, "\x1b\u202e") || strings.Contains(errs, validToken) || strings.Contains(errs, "vn_host") {
			t.Fatalf("code=%d errs=%q", code, errs)
		}
	})

	// Transport error BEFORE reaching hub (refused port) vs AFTER reaching hub (timeout / closed connection).
	t.Run("transport_before_vs_after", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		closedAddr := ln.Addr().String()
		ln.Close()
		code, _, errs := runLocalWeb(ctx, u, strings.NewReader(validToken), "enable", "--web", "--hub", "http://"+closedAddr, "--token", "-", "--write")
		if code != 2 || !strings.Contains(errs, "not used") {
			t.Fatalf("before connect: code=%d errs=%q", code, errs)
		}

		// Close connection after accepting request.
		drop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				conn.Close()
			}
		}))
		defer drop.Close()
		code, _, errs = runLocalWeb(ctx, u, strings.NewReader(validToken), "enable", "--web", "--hub", drop.URL, "--token", "-", "--write")
		if code != 2 || !strings.Contains(errs, "may have been used") {
			t.Fatalf("connection closed: code=%d errs=%q", code, errs)
		}

		// Timeout after server receives request.
		origTimeout := hostEnrolTimeout
		hostEnrolTimeout = 150 * time.Millisecond
		t.Cleanup(func() { hostEnrolTimeout = origTimeout })
		release := make(chan struct{})
		hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-release
		}))
		defer func() {
			close(release)
			hang.Close()
		}()
		code, _, errs = runLocalWeb(ctx, u, strings.NewReader(validToken), "enable", "--web", "--hub", hang.URL, "--token", "-", "--write")
		if code != 2 || !strings.Contains(errs, "may have been used") {
			t.Fatalf("timeout: code=%d errs=%q", code, errs)
		}
	})

	// Label normalization: blank/error -> "unnamed"; long -> clipped to opapi.MaxHostLabel.
	t.Run("label_normalization", func(t *testing.T) {
		var gotLabels []string
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Token string `json:"token"`
				Label string `json:"label"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			gotLabels = append(gotLabels, req.Label)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"host_id":"host_01J00000000000000000000001","secret":"vn_host_`+strings.Repeat("B", 43)+`"}`)
		}))
		defer s.Close()
		origHost := localHostname
		t.Cleanup(func() { localHostname = origHost })

		localHostname = func() (string, error) { return "   ", nil }
		if code, _, errs := runLocalWeb(ctx, u, strings.NewReader(validToken), "enable", "--web", "--hub", s.URL, "--token", "-", "--write"); code != 0 {
			t.Fatalf("blank host: code=%d errs=%q", code, errs)
		}
		localHostname = func() (string, error) { return "", errors.New("no host") }
		if code, _, errs := runLocalWeb(ctx, u, strings.NewReader(validToken), "enable", "--web", "--hub", s.URL, "--token", "-", "--write"); code != 0 {
			t.Fatalf("err host: code=%d errs=%q", code, errs)
		}
		localHostname = func() (string, error) { return strings.Repeat("a", opapi.MaxHostLabel+25), nil }
		if code, _, errs := runLocalWeb(ctx, u, strings.NewReader(validToken), "enable", "--web", "--hub", s.URL, "--token", "-", "--write"); code != 0 {
			t.Fatalf("long host: code=%d errs=%q", code, errs)
		}
		if len(gotLabels) != 3 || gotLabels[0] != "unnamed" || gotLabels[1] != "unnamed" || len(gotLabels[2]) != opapi.MaxHostLabel {
			t.Fatalf("labels=%q", gotLabels)
		}
	})

	// Damaged host.json: --web alone refuses cleanly; redeeming a new invite replaces it without manual deletion.
	t.Run("damaged_host_json_recoverable", func(t *testing.T) {
		u.Write(".local/share/vecnet/local/host.json", "{broken")
		if code, _, errs := runLocalWeb(ctx, u, strings.NewReader(""), "enable", "--web", "--write"); code != 2 || !strings.Contains(errs, "vecnet host invite") {
			t.Fatalf("damaged no token: code=%d errs=%q", code, errs)
		}
		if code, _, errs := runLocalWeb(ctx, u, strings.NewReader(inv.Token), "enable", "--web", "--hub", main.URL, "--token", "-", "--write"); code != 0 {
			t.Fatalf("damaged recover: code=%d errs=%q", code, errs)
		}
		f, mode := readHostFile(t, u.Paths.Host)
		if mode != 0o600 || f.HubURL != main.URL {
			t.Fatalf("recovered host.json: mode=%o %+v", mode, f)
		}
	})

	// When local.toml cannot be updated after host.json was stored, stderr must
	// state that the credential is saved in host.json and name `vecnet local enable --web --write`.
	t.Run("post_redeem_config_failure", func(t *testing.T) {
		// 1. Valid TOML that localconfig.Set refuses to edit in place (dotted key).
		u1 := localUser(t)
		main1 := testhub.Start(t)
		inv1, err := main1.Hub.CreateHostInvite(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		u1.Write(".config/vecnet/local.toml", "web.list = false\n")
		code, out, errs := runLocalWeb(ctx, u1, strings.NewReader(inv1.Token), "enable", "--web", "--hub", main1.URL, "--token", "-", "--write")
		if code != 2 || !strings.Contains(errs, u1.Paths.Host) || !strings.Contains(errs, u1.Paths.Config) ||
			!strings.Contains(errs, "vecnet local enable --web --write") || strings.Contains(out+errs, "vn_host") {
			t.Fatalf("uneditable toml: code=%d out=%q errs=%q", code, out, errs)
		}
		f1, mode1 := readHostFile(t, u1.Paths.Host)
		if mode1 != 0o600 {
			t.Fatalf("host.json mode=%o", mode1)
		}
		if id, err := main1.Hub.AuthenticateHost(ctx, f1.Secret); err != nil || id != f1.HostID {
			t.Fatalf("saved credential invalid: id=%q err=%v", id, err)
		}

		// 2. Read-only ~/.config/vecnet directory fails localconfig.Set after host.json is saved;
		// restoring permissions and running `vecnet local enable --web --write` finishes without a new invite.
		u2 := localUser(t)
		inv2, err := main1.Hub.CreateHostInvite(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		cfgDir := filepath.Dir(u2.Paths.Config)
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(cfgDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(cfgDir, 0o700) })
		code, out, errs = runLocalWeb(ctx, u2, strings.NewReader(inv2.Token), "enable", "--web", "--hub", main1.URL, "--token", "-", "--write")
		if code != 2 || !strings.Contains(errs, u2.Paths.Host) || !strings.Contains(errs, u2.Paths.Config) ||
			!strings.Contains(errs, "vecnet local enable --web --write") || strings.Contains(out+errs, "vn_host") {
			t.Fatalf("read-only config dir: code=%d out=%q errs=%q", code, out, errs)
		}
		f2, mode2 := readHostFile(t, u2.Paths.Host)
		if mode2 != 0o600 || f2.HubURL != main1.URL {
			t.Fatalf("read-only config dir host.json: mode=%o %+v", mode2, f2)
		}
		if err := os.Chmod(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if code, _, errs := runLocalWeb(ctx, u2, strings.NewReader(""), "enable", "--web", "--write"); code != 0 || errs != "" {
			t.Fatalf("finish after chmod: code=%d errs=%q", code, errs)
		}
		if cfg, err := localconfig.Load(u2.Paths.Config); err != nil || !cfg.WebList {
			t.Fatalf("web.list after finish: %+v %v", cfg, err)
		}

		// 3. local.toml becomes unparseable while redeemHost is in flight (post-redeem checkLocalConfigWritable fails).
		u3 := localUser(t)
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u3.Write(".config/vecnet/local.toml", "[web\nlist = true\n")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"host_id":"`+goodID+`","secret":"`+goodSecret+`"}`)
		}))
		defer s.Close()
		code, out, errs = runLocalWeb(ctx, u3, strings.NewReader(validToken), "enable", "--web", "--hub", s.URL, "--token", "-", "--write")
		if code != 2 || !strings.Contains(errs, u3.Paths.Host) || !strings.Contains(errs, u3.Paths.Config) ||
			!strings.Contains(errs, "vecnet local enable --web --write") || strings.Contains(out+errs, "vn_host") {
			t.Fatalf("concurrently broken toml: code=%d out=%q errs=%q", code, out, errs)
		}
		if f3, mode3 := readHostFile(t, u3.Paths.Host); mode3 != 0o600 || f3.HostID != goodID {
			t.Fatalf("concurrently broken toml host.json: mode=%o %+v", mode3, f3)
		}
	})
}

func TestEnableWebConcurrent(t *testing.T) {
	ctx := context.Background()
	u := localUser(t)
	// localUser's fake programs share one FIFO pair, so serialize fakeProgram
	// calls from s.begin() (which runs before lockInstall) without serializing
	// lockInstall or HTTP requests.
	prevRunner := localHubRunner
	var runnerMu sync.Mutex
	localHubRunner = func(cmd *exec.Cmd) ([]byte, error) {
		runnerMu.Lock()
		defer runnerMu.Unlock()
		return prevRunner(cmd)
	}
	t.Cleanup(func() { localHubRunner = prevRunner })

	main := testhub.Start(t)
	targetURL, err := url.Parse(main.URL)
	if err != nil {
		t.Fatal(err)
	}
	// Proxy main hub to verify two enable --web runs never overlap inside enrol.
	var inFlight, maxInFlight atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			m := maxInFlight.Load()
			if cur <= m || maxInFlight.CompareAndSwap(m, cur) {
				break
			}
		}
		time.Sleep(150 * time.Millisecond)
		httputil.NewSingleHostReverseProxy(targetURL).ServeHTTP(w, r)
		inFlight.Add(-1)
	}))
	defer proxy.Close()

	inv1, err := main.Hub.CreateHostInvite(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	inv2, err := main.Hub.CreateHostInvite(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	results := make([]int, 2)
	outs := make([]string, 2)
	errs := make([]string, 2)
	tokens := []string{inv1.Token, inv2.Token}
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], outs[i], errs[i] = runLocalWeb(ctx, u, strings.NewReader(tokens[i]), "enable", "--web", "--hub", proxy.URL, "--token", "-", "--write")
		}(i)
	}
	wg.Wait()
	if results[0] != 0 || results[1] != 0 {
		t.Fatalf("concurrent runs failed: codes=%v errs=%q", results, errs)
	}
	if maxInFlight.Load() != 1 {
		t.Fatalf("expected install lock to serialize enrols, saw maxInFlight=%d", maxInFlight.Load())
	}
	hosts, err := main.Hub.Hosts(ctx)
	if err != nil || len(hosts) != 2 {
		t.Fatalf("want exactly 2 hosts (1 per run): hosts=%+v err=%v", hosts, err)
	}
	file, mode := readHostFile(t, u.Paths.Host)
	if mode != 0o600 {
		t.Fatalf("mode=%o", mode)
	}
	if id, err := main.Hub.AuthenticateHost(ctx, file.Secret); err != nil || id != file.HostID {
		t.Fatalf("final credential invalid: id=%q err=%v file=%+v", id, err, file)
	}
	if cfg, err := localconfig.Load(u.Paths.Config); err != nil || !cfg.WebList {
		t.Fatalf("web.list not true: %+v %v", cfg, err)
	}
	// The second run to acquire the lock must have printed the revoke hint for the first.
	if !strings.Contains(outs[0]+outs[1], "vecnet host revoke ") {
		t.Fatalf("neither concurrent run printed revoke hint:\n0: %s\n1: %s", outs[0], outs[1])
	}

	// Two concurrent runs with the SAME invite: one succeeds, one gets 401, and
	// host.json holds the working credential from the winner.
	invSame, err := main.Hub.CreateHostInvite(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], outs[i], errs[i] = runLocalWeb(ctx, u, strings.NewReader(invSame.Token), "enable", "--web", "--hub", proxy.URL, "--token", "-", "--write")
		}(i)
	}
	wg.Wait()
	if !((results[0] == 0 && results[1] == 2) || (results[0] == 2 && results[1] == 0)) {
		t.Fatalf("same-invite concurrent runs: codes=%v errs=%q", results, errs)
	}
	hosts, err = main.Hub.Hosts(ctx)
	if err != nil || len(hosts) != 3 {
		t.Fatalf("expected 3 total hosts (1 for same-invite race): hosts=%+v err=%v", hosts, err)
	}
	file3, _ := readHostFile(t, u.Paths.Host)
	if id, err := main.Hub.AuthenticateHost(ctx, file3.Secret); err != nil || id != file3.HostID || file3.HostID == file.HostID {
		t.Fatalf("final credential after same-invite race invalid: id=%q err=%v file=%+v", id, err, file3)
	}
}

func TestLocalStatusWeb(t *testing.T) {
	ts := "2026-12-24T10:00:00.000Z"
	cases := []struct {
		name  string
		web   localapi.StatusWeb
		wants []string
		no    []string
	}{
		{
			name:  "off",
			web:   localapi.StatusWeb{List: false, State: "off"},
			wants: []string{"web: off"},
		},
		{
			name:  "reporting",
			web:   localapi.StatusWeb{List: true, State: "reporting", HubURL: "https://hub.example", HostID: "host_1", LastReportAt: &ts},
			wants: []string{"web: reporting", "https://hub.example", "host_1", ts},
		},
		{
			name:  "retrying",
			web:   localapi.StatusWeb{List: true, State: "retrying", HubURL: "https://hub.example", HostID: "host_1"},
			wants: []string{"web: retrying", "https://hub.example"},
		},
		{
			name:  "refused",
			web:   localapi.StatusWeb{List: true, State: "refused", HubURL: "https://hub.example", HostID: "host_1"},
			wants: []string{"web: refused", "vecnet host invite", "vecnet local enable --web"},
		},
		{
			name:  "hub_moved",
			web:   localapi.StatusWeb{List: true, State: "hub_moved", HubURL: "https://hub.example", HostID: "host_1"},
			wants: []string{"web: hub_moved", "vecnet local enable --web"},
		},
		{
			name:  "no_credential",
			web:   localapi.StatusWeb{List: true, State: "no_credential"},
			wants: []string{"web: no_credential", "vecnet host invite", "vecnet local enable --web"},
		},
		{
			name:  "unknown_state",
			web:   localapi.StatusWeb{List: true, State: "future_state"},
			wants: []string{"web: future_state"},
		},
		{
			name:  "hostile_text_cleaned",
			web:   localapi.StatusWeb{List: true, State: "reporting", HubURL: "https://hub.example/\x1b[31m\u202e", HostID: "host_1\nfake"},
			wants: []string{"web: reporting"},
			no:    []string{"\x1b", "\u202e", "\nfake"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := localapi.Status{
				API: 1, Version: "0.3.1", StartedAt: "2026-12-24T09:00:00.000Z",
				Web: tc.web,
			}
			p := standIn(t, &localRequests{answers: map[string]any{"/v1/local/status": st}})
			out := localRun(t, p, "", 0, "status")
			for _, w := range tc.wants {
				if !strings.Contains(out, w) {
					t.Errorf("status missing %q:\n%s", w, out)
				}
			}
			for _, bad := range tc.no {
				if strings.Contains(out, bad) {
					t.Errorf("status contains forbidden %q:\n%s", bad, out)
				}
			}
			// JSON output stays raw status JSON.
			raw := localRun(t, p, "", 0, "status", "--json")
			var got localapi.Status
			if err := json.Unmarshal([]byte(raw), &got); err != nil || got.Web.State != tc.web.State {
				t.Fatalf("json status: err=%v got=%+v", err, got.Web)
			}
		})
	}
}

func TestLocalDisableWeb(t *testing.T) {
	ctx := context.Background()
	u := localUser(t)
	main := testhub.Start(t)
	inv, err := main.Hub.CreateHostInvite(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}

	code, _, errs := runLocalWeb(ctx, u, strings.NewReader(inv.Token), "enable", "--web", "--hub", main.URL, "--token", "-", "--write")
	if code != 0 {
		t.Fatalf("enable: code=%d errs=%q", code, errs)
	}
	file, _ := readHostFile(t, u.Paths.Host)

	// disable without --purge keeps host.json and web.list, and says main hub shows machine offline.
	out := u.Run(0, "disable")
	if !strings.Contains(out, "offline") {
		t.Fatalf("disable without --purge should mention offline:\n%s", out)
	}
	if after, _ := readHostFile(t, u.Paths.Host); after != file {
		t.Fatalf("disable deleted or changed host.json: %+v", after)
	}
	if cfg, err := localconfig.Load(u.Paths.Config); err != nil || !cfg.WebList {
		t.Fatalf("disable changed web.list: %+v %v", cfg, err)
	}

	// disable --purge prints vecnet host revoke <host_id> and deletes host.json and local.toml.
	out = u.Run(0, "disable", "--purge")
	if !strings.Contains(out, "vecnet host revoke "+file.HostID) || strings.Contains(out, "vn_host") {
		t.Fatalf("disable --purge missing revoke hint or leaked secret:\n%s", out)
	}
	if _, err := os.Stat(u.Paths.Host); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("host.json still exists: %v", err)
	}

	// disable --purge also succeeds when host.json is damaged.
	u.Run(0, "enable", "--write")
	u.Write(".local/share/vecnet/local/host.json", "{not json with vn_host_secret")
	out = u.Run(0, "disable", "--purge")
	if strings.Contains(out, "vn_host_secret") {
		t.Fatalf("disable --purge leaked damaged host.json:\n%s", out)
	}
	if _, err := os.Stat(u.Paths.Dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("data dir still exists: %v", err)
	}
}

// Nothing tells the main hub that a machine's local hub was removed. The operator sees the
// machine offline, and its sessions are gone, once it has been silent for 90 s.
func TestDisableLeavesTheHostOffline(t *testing.T) {
	u, main := localUser(t), testhub.Start(t)
	inv, err := main.Hub.CreateHostInvite(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	host := func() opapi.Host {
		t.Helper()
		resp, raw := main.Do(main.OperatorSecret, "GET", "/v1/admin/hosts", nil)
		var list struct{ Hosts []opapi.Host }
		if err := json.Unmarshal(raw, &list); err != nil || resp.StatusCode != http.StatusOK || len(list.Hosts) != 1 {
			t.Fatalf("hosts: %d %s, %v, want one", resp.StatusCode, raw, err)
		}
		return list.Hosts[0]
	}
	const id = "aaaaaaaa-0000-4000-8000-000000000001"
	u.Hub.Proc(100, 1, "claude")
	u.Hub.ClaudeRow(100, id, "idle")
	u.Hub.Hook(100, localapi.HookRequest{Client: "claude", Event: "session-start", Source: "startup", SessionID: id})
	code, _, errs := runLocalWeb(context.Background(), u, strings.NewReader(inv.Token), "enable", "--web", "--hub", main.URL, "--token", "-", "--write")
	if code != 0 {
		t.Fatalf("enable: code=%d errs=%q", code, errs)
	}

	// The fake systemd serves the hub's requests; its timers run here, and end with it.
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		u.Hub.Service.Run(ctx)
	}()
	end := func() { cancel(); <-ended }
	t.Cleanup(end)
	for deadline := time.Now().Add(30 * time.Second); !host().Online; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no report within 30 s")
		}
	}
	u.Run(0, "disable")
	if u.Running() {
		t.Fatal("the local hub runs after disable")
	}
	end()

	main.Now.Advance(89 * time.Second)
	if h := host(); !h.Online || len(h.Sessions) != 1 || h.Sessions[0].ID != id {
		t.Fatalf("89 s after the last report: %+v, want it online with its session", h)
	}
	main.Now.Advance(time.Second)
	if h := host(); h.Online || h.Total != 0 || len(h.Sessions) != 0 {
		t.Fatalf("90 s after the last report: %+v, want it offline without sessions", h)
	}
}

// A purge that stops halfway must still name the entry on the main hub: the host id is
// only in host.json.
func TestDisablePurgeThatFailsNamesTheHost(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root deletes from read-only directories")
	}
	for _, c := range []struct {
		name     string
		readOnly func(u *localUserEnv) string
		first    bool // whether the failing run names the host
	}{
		{"local.toml stays", func(u *localUserEnv) string { return filepath.Dir(u.Paths.Config) }, false},
		{"something in the data directory stays", func(u *localUserEnv) string {
			u.Write(".local/share/vecnet/local/kept/file", "x")
			return filepath.Join(u.Paths.Dir, "kept")
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			u := localUser(t)
			main := testhub.Start(t)
			inv, err := main.Hub.CreateHostInvite(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			if code, _, errs := runLocalWeb(ctx, u, strings.NewReader(inv.Token), "enable", "--web", "--hub", main.URL, "--token", "-", "--write"); code != 0 {
				t.Fatalf("enable: code=%d errs=%q", code, errs)
			}
			file, _ := readHostFile(t, u.Paths.Host)
			hint := "vecnet host revoke " + file.HostID

			dir := c.readOnly(u)
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			if out := u.Run(1, "disable", "--purge"); strings.Contains(out, hint) != c.first {
				t.Errorf("the failing run: %q named = %v, want %v:\n%s", hint, !c.first, c.first, out)
			}
			if _, err := os.Lstat(u.Paths.Host); errors.Is(err, fs.ErrNotExist) != c.first {
				t.Errorf("host.json after the failing run: %v", err)
			}
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if out := u.Run(0, "disable", "--purge"); strings.Contains(out, hint) == c.first {
				t.Errorf("the second run: %q named = %v, want %v:\n%s", hint, c.first, !c.first, out)
			}
			for _, path := range []string{u.Paths.Dir, u.Paths.Config} {
				if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s after the second run: %v", path, err)
				}
			}
		})
	}
}

func TestSweepLocalInstallTemps(t *testing.T) {
	ctx := context.Background()
	u := localUser(t)
	main := testhub.Start(t)

	const (
		hostTmp1    = ".host.json.0123456789abcdef01234567"
		installTmp1 = ".install.json.fedcba9876543210abcdef01"
		hostDirTmp  = ".host.json.aaaaaaaaaaaaaaaaaaaaaaaa"
		instDirTmp  = ".install.json.bbbbbbbbbbbbbbbbbbbbbbbb"
		hostLinkTmp = ".host.json.cccccccccccccccccccccccc"
		instLinkTmp = ".install.json.dddddddddddddddddddddddd"
	)
	keepFiles := []string{
		".host.json.bak",
		".host.json.1234",
		".host.json.0123456789ABCDEF01234567",  // uppercase hex is not made by platform.CreateTemp
		".host.json.0123456789abcdef0123456",   // 23 hex digits
		".host.json.0123456789abcdef012345678", // 25 hex digits
		".install.json.save",
		".other.json.0123456789abcdef01234567",
	}

	// Create target outside p.Dir for symlinks and nested subdir inside p.Dir.
	linkTarget := filepath.Join(u.Home, "keep-target.txt")
	if err := os.WriteFile(linkTarget, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(u.Paths.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{hostDirTmp, instDirTmp, "subdir"} {
		if err := os.MkdirAll(filepath.Join(u.Paths.Dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(u.Paths.Dir, "subdir", hostTmp1), []byte("nested"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{hostLinkTmp, instLinkTmp} {
		if err := os.Symlink(linkTarget, filepath.Join(u.Paths.Dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range keepFiles {
		if err := os.WriteFile(filepath.Join(u.Paths.Dir, name), []byte("user"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	plant := func() {
		t.Helper()
		for _, name := range []string{hostTmp1, installTmp1} {
			if err := os.WriteFile(filepath.Join(u.Paths.Dir, name), []byte(`{"secret":"vn_host_leaked"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	assertKept := func(label string) {
		t.Helper()
		for _, d := range []string{hostDirTmp, instDirTmp} {
			st, err := os.Lstat(filepath.Join(u.Paths.Dir, d))
			if err != nil || !st.IsDir() {
				t.Fatalf("%s: directory %s should stay: st=%v err=%v", label, d, st, err)
			}
		}
		for _, link := range []string{hostLinkTmp, instLinkTmp} {
			st, err := os.Lstat(filepath.Join(u.Paths.Dir, link))
			if err != nil || st.Mode()&fs.ModeSymlink == 0 {
				t.Fatalf("%s: symlink %s should stay: st=%v err=%v", label, link, st, err)
			}
		}
		if _, err := os.Stat(linkTarget); err != nil {
			t.Fatalf("%s: symlink target should stay: %v", label, err)
		}
		if _, err := os.Stat(filepath.Join(u.Paths.Dir, "subdir", hostTmp1)); err != nil {
			t.Fatalf("%s: nested file should stay: %v", label, err)
		}
		for _, name := range keepFiles {
			if _, err := os.Stat(filepath.Join(u.Paths.Dir, name)); err != nil {
				t.Fatalf("%s: user file %s should stay: %v", label, name, err)
			}
		}
	}
	assertSwept := func(label string) {
		t.Helper()
		for _, name := range []string{hostTmp1, installTmp1} {
			if _, err := os.Lstat(filepath.Join(u.Paths.Dir, name)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s: temp file %s was not removed: err=%v", label, name, err)
			}
		}
		assertKept(label)
	}

	// Behind a data directory that is a link, the files are not ours.
	plant()
	link := filepath.Join(u.Home, "link")
	if err := os.Symlink(u.Paths.Dir, link); err != nil {
		t.Fatal(err)
	}
	(&app{stderr: io.Discard}).sweepLocalInstallTemps(localapi.Paths{Host: filepath.Join(link, "host.json"), Install: filepath.Join(link, "install.json")})
	for _, name := range []string{hostTmp1, installTmp1} {
		if _, err := os.Lstat(filepath.Join(u.Paths.Dir, name)); err != nil {
			t.Errorf("removed through a link: %v", err)
		}
	}

	// Preview (no --write, no lock) must NEVER sweep temp files.
	plant()
	if code, _, errs := runLocalWeb(ctx, u, strings.NewReader(""), "enable"); code != 0 || errs != "" {
		t.Fatalf("preview enable: code=%d errs=%q", code, errs)
	}
	if code, _, errs := runLocalWeb(ctx, u, strings.NewReader(""), "enable", "--web", "--hub", main.URL, "--token", "-"); code != 0 || errs != "" {
		t.Fatalf("preview enable --web: code=%d errs=%q", code, errs)
	}
	for _, name := range []string{hostTmp1, installTmp1} {
		if _, err := os.Lstat(filepath.Join(u.Paths.Dir, name)); err != nil {
			t.Fatalf("preview without lock removed %s: %v", name, err)
		}
	}

	// 1. enable --write (without --web) sweeps both temp file kinds and preserves everything else.
	if code, _, errs := runLocalWeb(ctx, u, strings.NewReader(""), "enable", "--write"); code != 0 || errs != "" {
		t.Fatalf("enable --write: code=%d errs=%q", code, errs)
	}
	assertSwept("enable --write")

	// 2. enable --web --write sweeps both temp file kinds (even with a real invite).
	plant()
	inv, err := main.Hub.CreateHostInvite(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if code, _, errs := runLocalWeb(ctx, u, strings.NewReader(inv.Token), "enable", "--web", "--hub", main.URL, "--token", "-", "--write"); code != 0 || errs != "" {
		t.Fatalf("enable --web --write: code=%d errs=%q", code, errs)
	}
	assertSwept("enable --web --write")

	// 3. refresh sweeps both temp file kinds.
	plant()
	if code, _, errs := runLocalWeb(ctx, u, strings.NewReader(""), "refresh"); code != 0 || errs != "" {
		t.Fatalf("refresh: code=%d errs=%q", code, errs)
	}
	assertSwept("refresh")

	// 4. disable (without --purge) sweeps both temp file kinds while keeping host.json and other files.
	plant()
	if code, _, errs := runLocalWeb(ctx, u, strings.NewReader(""), "disable"); code != 0 || errs != "" {
		t.Fatalf("disable: code=%d errs=%q", code, errs)
	}
	assertSwept("disable")
	if _, err := os.Stat(u.Paths.Host); err != nil {
		t.Fatalf("disable removed host.json: %v", err)
	}

	// 5. A temp file that cannot be removed produces a warning on stderr, not a failure.
	// Here install.json was removed by disable above, so refresh and disable do not need
	// to write to p.Dir while still sweeping under lockInstall.
	plant()
	if err := os.Chmod(u.Paths.Dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(u.Paths.Dir, 0o700) })
	for _, cmd := range []string{"refresh", "disable"} {
		code, _, errs := runLocalWeb(ctx, u, strings.NewReader(""), cmd)
		if code != 0 || !strings.Contains(errs, "warning:") || !strings.Contains(errs, hostTmp1) || !strings.Contains(errs, installTmp1) || strings.Contains(errs, "vn_host_leaked") {
			t.Fatalf("%s with unremovable temp should warn and succeed: code=%d errs=%q", cmd, code, errs)
		}
	}
	if err := os.Chmod(u.Paths.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
}
