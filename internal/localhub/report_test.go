//go:build linux

package localhub_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localconfig"
	"github.com/XertroV/vecnet/internal/localhub"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/testhub"
)

type fakeMainHub struct {
	URL string
	srv *httptest.Server

	mu       sync.Mutex
	status   int
	body     string
	headers  http.Header
	reports  []opapi.HostReport
	auths    []string
	paths    []string
	onReport func(w http.ResponseWriter, r *http.Request) bool // if returns true, handled
}

func fakeMain(t *testing.T, status int, body string) *fakeMainHub {
	t.Helper()
	m := &fakeMainHub{status: status, body: body}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var rep opapi.HostReport
		_ = json.Unmarshal(raw, &rep)

		m.mu.Lock()
		m.reports = append(m.reports, rep)
		m.auths = append(m.auths, r.Header.Get("Authorization"))
		m.paths = append(m.paths, r.URL.Path)
		fn := m.onReport
		st := m.status
		b := m.body
		hdr := m.headers.Clone()
		m.mu.Unlock()

		if fn != nil && fn(w, r) {
			return
		}
		for k, vs := range hdr {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(st)
		if b != "" && st != http.StatusNoContent {
			_, _ = io.WriteString(w, b)
		}
	}))
	m.URL = m.srv.URL
	t.Cleanup(m.srv.Close)
	return m
}

func (m *fakeMainHub) Reports() []opapi.HostReport {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.reports)
}

func (m *fakeMainHub) Auths() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.auths)
}

func (m *fakeMainHub) Answer(status int, body string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status = status
	m.body = body
	m.headers = nil
}

func (m *fakeMainHub) Redirect(status int, location string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status = status
	m.body = ""
	m.headers = http.Header{"Location": {location}}
}

func writeHostWith(t *testing.T, path string, f localapi.HostFile, mode os.FileMode) {
	t.Helper()
	raw, err := json.Marshal(f)
	must(t, err)
	must(t, os.WriteFile(path, raw, mode))
	must(t, os.Chmod(path, mode))
}

func writeHost(t *testing.T, env *testhub.LocalEnv, hubURL string) {
	t.Helper()
	writeHostWith(t, env.Paths.Host, localapi.HostFile{
		HubURL: hubURL,
		HostID: "host_01J00000000000000000000000",
		Secret: "vn_host_testsecret00000000000000000000000000",
	}, 0o600)
}

func webOn(t *testing.T, env *testhub.LocalEnv, hubURL string) {
	t.Helper()
	writeHost(t, env, hubURL)
	must(t, localconfig.Set(env.Paths.Config, "web.list", true))
}

func setStatus(t *testing.T, env *testhub.LocalEnv, pid int, status string) {
	t.Helper()
	env.ClaudeRow(pid, idA, status)
}

func registered(t *testing.T, env *testhub.LocalEnv) int {
	t.Helper()
	const pid = 100
	env.Proc(pid, 1, "claude")
	env.ClaudeRow(pid, idA, "idle")
	env.Hook(pid, start(idA))
	return pid
}

func webStatus(t *testing.T, env *testhub.LocalEnv) localapi.StatusWeb {
	t.Helper()
	st, err := env.Service.Status(ctx)
	must(t, err)
	return st.Web
}

func webState(t *testing.T, env *testhub.LocalEnv) string {
	t.Helper()
	return webStatus(t, env).State
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	must(t, err)
	return raw
}

func TestReportSwitchAndTiming(t *testing.T) {
	env := testhub.StartLocal(t)
	start := env.Clock.Now()
	pid := registered(t, env)
	// Even if a server attempts to return a directive body on 204, the reporter ignores it.
	main := fakeMain(t, http.StatusNoContent, `{"web":{"list":true}}`)
	step := func(after time.Duration, total int) {
		t.Helper()
		env.Service.ReportOnce(ctx, start.Add(after))
		if n := len(main.Reports()); n != total {
			t.Fatalf("at %s: %d requests, want %d", after, n, total)
		}
	}

	writeHost(t, env, main.URL)
	step(0, 0) // a credential alone reports nothing
	if got := webState(t, env); got != "off" {
		t.Fatalf("with web.list off: state = %q, want off", got)
	}

	webOn(t, env, main.URL)
	step(2*time.Second, 1)
	if w := webStatus(t, env); !w.List || w.State != "reporting" || w.HubURL != main.URL || w.HostID != "host_01J00000000000000000000000" || w.LastReportAt == nil {
		t.Fatalf("unexpected web status: %+v", w)
	}
	step(4*time.Second, 1) // unchanged
	setStatus(t, env, pid, "busy")
	step(5*time.Second, 2)
	setStatus(t, env, pid, "idle")
	step(6*time.Second, 2) // changed, but only 1 s after the last
	step(7*time.Second, 3)
	step(34*time.Second, 3)
	step(35*time.Second, 4) // 28 s of quiet
	must(t, localconfig.Set(env.Paths.Config, "web.list", false))
	step(37*time.Second, 5)
	if last := main.Reports()[4]; last.Total != 0 || len(last.Sessions) != 0 {
		t.Fatalf("switch-off report = %+v, want empty", last)
	}
	step(39*time.Second, 5)
	step(10*time.Minute, 5)
	if got := webState(t, env); got != "off" {
		t.Fatalf("after switch off: state = %q, want off", got)
	}
}

func TestReportFailures(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		state  string
		tries  []int
	}{
		{401, `{"error":{"code":"unauthenticated"}}`, "refused", []int{0, 600, 1200}},
		{410, `{"error":{"code":"hub_moved"}}`, "hub_moved", []int{0}},
		{503, `oops`, "retrying", []int{0, 2, 6, 14, 30, 62, 122, 182}},
		{429, `{"error":{"code":"rate_limited"}}`, "retrying", []int{0, 2, 6}},
		{200, `ok`, "retrying", []int{0, 2, 6}},
		{410, `{"error":{"code":"other"}}`, "retrying", []int{0, 2, 6}},
	} {
		t.Run(tc.state+"/"+http.StatusText(tc.status)+"/"+tc.body, func(t *testing.T) {
			env := testhub.StartLocal(t)
			start := env.Clock.Now()
			registered(t, env)
			main := fakeMain(t, tc.status, tc.body)
			webOn(t, env, main.URL)

			before, last := readFile(t, env.Paths.Host), tc.tries[len(tc.tries)-1]
			for at := 0; at <= last+1; at++ {
				had := len(main.Reports())
				env.Service.ReportOnce(ctx, start.Add(time.Duration(at)*time.Second))
				if sent := len(main.Reports()) > had; sent != slices.Contains(tc.tries, at) {
					t.Fatalf("%s at %d s: sent %v (want %v)", tc.state, at, sent, slices.Contains(tc.tries, at))
				}
			}
			if got := webState(t, env); got != tc.state || !bytes.Equal(before, readFile(t, env.Paths.Host)) {
				t.Fatalf("got state %q (want %q), host.json unchanged=%v", got, tc.state, bytes.Equal(before, readFile(t, env.Paths.Host)))
			}
			main.Answer(http.StatusNoContent, "")
			writeHost(t, env, main.URL+"/") // as a new enable --web would
			env.Service.ReportOnce(ctx, start.Add(time.Duration(last+2)*time.Second))
			if got := webState(t, env); got != "reporting" {
				t.Fatalf("after host.json change: state = %q, want reporting", got)
			}
		})
	}
}

func TestReportHangingHub(t *testing.T) {
	env := testhub.StartLocal(t)
	start := env.Clock.Now()
	env.Proc(100, 1, "claude")
	env.ClaudeRow(100, idA, "idle")
	env.Hook(100, startHook(idA))
	env.Proc(200, 1, "claude")
	env.ClaudeRow(200, idB, "idle")
	env.Hook(200, startHook(idB))

	arrived := make(chan struct{})
	release := make(chan struct{})
	main := fakeMain(t, http.StatusNoContent, "")
	t.Cleanup(func() { close(release) })
	main.onReport = func(w http.ResponseWriter, r *http.Request) bool {
		close(arrived)
		select {
		case <-r.Context().Done():
		case <-release:
		}
		return true
	}
	webOn(t, env, main.URL)

	reqCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.Service.ReportOnce(reqCtx, start)
	}()

	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		t.Fatal("report did not reach hanging hub")
	}

	// Local messaging must remain unaffected while ReportOnce waits.
	callerA, err := env.Service.Caller(ctx, 100, localapi.CallerShell)
	must(t, err)
	sendDone := make(chan error, 1)
	go func() {
		_, err := env.Service.Send(ctx, callerA, localapi.SendRequest{
			To: "claude:" + idB, Text: "hello", Key: "hang-send-1",
		})
		sendDone <- err
	}()
	select {
	case err := <-sendDone:
		must(t, err)
	case <-time.After(time.Second):
		t.Fatal("local Send blocked while ReportOnce was waiting on hanging hub")
	}

	// Cancelling the context must end ReportOnce within 1 second.
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ReportOnce did not return within 1 s after context cancel")
	}
}

func startHook(id string) localapi.HookRequest {
	return source("startup", id)
}

func TestReportResumes(t *testing.T) {
	env := testhub.StartLocal(t)
	start := env.Clock.Now()
	pid := registered(t, env)
	main := fakeMain(t, http.StatusServiceUnavailable, "down")
	webOn(t, env, main.URL)

	env.Service.ReportOnce(ctx, start)
	env.Service.ReportOnce(ctx, start.Add(2*time.Second))
	if len(main.Reports()) != 2 || webState(t, env) != "retrying" {
		t.Fatalf("after 2s: reports=%d state=%q", len(main.Reports()), webState(t, env))
	}

	setStatus(t, env, pid, "busy")
	main.Answer(http.StatusNoContent, "")
	env.Service.ReportOnce(ctx, start.Add(4*time.Second))
	if len(main.Reports()) != 2 {
		t.Fatalf("at 4s (before 4s retry wait elapsed): reports=%d, want 2", len(main.Reports()))
	}

	env.Service.ReportOnce(ctx, start.Add(6*time.Second))
	reps := main.Reports()
	if len(reps) != 3 {
		t.Fatalf("at 6s: reports=%d, want 3", len(reps))
	}
	if len(reps[2].Sessions) != 1 || reps[2].Sessions[0].State != string(localapi.StateWorking) {
		t.Fatalf("at 6s report sessions = %+v, want working", reps[2].Sessions)
	}
	if got := webState(t, env); got != "reporting" {
		t.Fatalf("after resume: state = %q, want reporting", got)
	}
}

func TestReportFollowsNoRedirect(t *testing.T) {
	env := testhub.StartLocal(t)
	start := env.Clock.Now()
	registered(t, env)
	target := fakeMain(t, http.StatusNoContent, "")
	main := fakeMain(t, http.StatusNoContent, "")
	main.Redirect(http.StatusTemporaryRedirect, target.URL+"/v1/hosts/report")
	webOn(t, env, main.URL)

	env.Service.ReportOnce(ctx, start)
	if len(main.Reports()) != 1 {
		t.Fatalf("main got %d reports, want 1", len(main.Reports()))
	}
	if len(target.Reports()) != 0 {
		t.Fatalf("redirect target got %d reports, want 0", len(target.Reports()))
	}
	if got := webState(t, env); got != "retrying" {
		t.Fatalf("after 307: state = %q, want retrying", got)
	}
}

func TestReportLeavesOutOptedOut(t *testing.T) {
	env := testhub.StartLocal(t)
	start := env.Clock.Now()
	registered(t, env)
	env.Proc(200, 1, "claude")
	env.ClaudeRow(200, idB, "idle")
	env.Hook(200, startHook(idB))
	must(t, env.Service.Exclude(ctx, 200, localapi.ExcludeRequest{Client: localapi.ClientClaude, SessionID: idB}))

	main := fakeMain(t, http.StatusNoContent, "")
	webOn(t, env, main.URL)
	env.Service.ReportOnce(ctx, start)

	reps := main.Reports()
	if len(reps) != 1 {
		t.Fatalf("got %d reports, want 1", len(reps))
	}
	if reps[0].Total != 1 || len(reps[0].Sessions) != 1 || reps[0].Sessions[0].ID != idA {
		t.Fatalf("report = %+v, want total=1 with only %s", reps[0], idA)
	}
}

func TestReportOptOutLeavesReportOnNextChange(t *testing.T) {
	env := testhub.StartLocal(t)
	start := env.Clock.Now()
	registered(t, env)
	env.Proc(200, 1, "claude")
	env.ClaudeRow(200, idB, "idle")
	h2 := startHook(idB)
	h2.Title = "private-title-opt-out"
	h2.Cwd = "/private/opt-out/path"
	env.Hook(200, h2)

	main := fakeMain(t, http.StatusNoContent, "")
	webOn(t, env, main.URL)

	env.Service.ReportOnce(ctx, start)
	reps := main.Reports()
	if len(reps) != 1 || reps[0].Total != 2 || len(reps[0].Sessions) != 2 {
		t.Fatalf("initial report = %+v, want 2 sessions", reps)
	}

	must(t, env.Service.Exclude(ctx, 200, localapi.ExcludeRequest{Client: localapi.ClientClaude, SessionID: idB}))
	env.Service.ReportOnce(ctx, start.Add(2*time.Second))
	reps = main.Reports()
	if len(reps) != 2 || reps[1].Total != 1 || len(reps[1].Sessions) != 1 || reps[1].Sessions[0].ID != idA {
		t.Fatalf("after exclude report = %+v, want only %s", reps, idA)
	}
	raw, err := json.Marshal(reps[1])
	must(t, err)
	if bytes.Contains(raw, []byte("private-title-opt-out")) || bytes.Contains(raw, []byte("/private/opt-out/path")) {
		t.Fatalf("excluded session text leaked into report: %s", raw)
	}
}

func TestReportIdleCostWhenOff(t *testing.T) {
	for _, withConfig := range []bool{false, true} {
		name := "missing local.toml"
		if withConfig {
			name = "web.list=false"
		}
		t.Run(name, func(t *testing.T) {
			env := testhub.StartLocal(t)
			start := env.Clock.Now()
			registered(t, env)
			if withConfig {
				must(t, os.MkdirAll(filepath.Dir(env.Paths.Config), 0o700))
				must(t, os.WriteFile(env.Paths.Config, []byte("[web]\nlist = false\n"), 0o600))
			}
			// Put an unreadable/unsafe host.json to prove it is never consulted while off.
			must(t, os.WriteFile(env.Paths.Host, []byte("not-json"), 0o644))
			must(t, os.Chmod(env.Paths.Host, 0o644))

			// Hold an exclusive transaction on a second connection so any SQLite read
			// from ReportOnce would block or fail with SQLITE_BUSY.
			other, err := sql.Open("sqlite", "file:"+env.Paths.DB)
			must(t, err)
			defer other.Close()
			tx, err := other.BeginTx(ctx, nil)
			must(t, err)
			_, err = tx.ExecContext(ctx, `DELETE FROM local_notices WHERE 0`)
			must(t, err)
			defer func() { _ = tx.Rollback() }()

			wrote := env.Wrote(func() {
				for i := range 30 {
					env.Service.ReportOnce(ctx, start.Add(time.Duration(i*2)*time.Second))
				}
			})
			if wrote {
				t.Fatal("ReportOnce wrote to the database while web.list was off")
			}
			_ = tx.Rollback()
			if w := webStatus(t, env); w.List || w.State != "off" || w.HubURL != "" || w.HostID != "" || w.LastReportAt != nil {
				t.Fatalf("unexpected web status while off: %+v", w)
			}
		})
	}
}

func TestReportOffSkipsClockReads(t *testing.T) {
	for _, tc := range []struct {
		name     string
		writeCfg bool
		startOn  bool
	}{
		{"missing local.toml", false, false},
		{"web.list=false", true, false},
		{"after switching off from reporting", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var srv *http.Server
				var ln *pipeListener
				var srvDone chan struct{}
				var reqs atomic.Int32
				if tc.startOn {
					ln = newPipeListener()
					restore := localhub.SetReportTransportHook(func(tr *http.Transport) {
						tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
							return ln.Dial(ctx)
						}
					})
					defer restore()
					srv = &http.Server{
						Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							_, _ = io.Copy(io.Discard, r.Body)
							reqs.Add(1)
							w.WriteHeader(http.StatusNoContent)
						}),
					}
					srvDone = make(chan struct{})
					go func() {
						defer close(srvDone)
						_ = srv.Serve(ln)
					}()
					defer func() {
						_ = srv.Close()
						_ = ln.Close()
						<-srvDone
					}()
				}

				env := testhub.StartLocal(t)
				registered(t, env)
				var nowCalls atomic.Int32
				env.Hub.Now = func() time.Time {
					nowCalls.Add(1)
					return time.Now()
				}
				if tc.writeCfg {
					must(t, os.MkdirAll(filepath.Dir(env.Paths.Config), 0o700))
					must(t, os.WriteFile(env.Paths.Config, []byte("[web]\nlist = false\n"), 0o600))
				}
				if tc.startOn {
					webOn(t, env, "http://127.0.0.1")
				}

				runCtx, cancel := context.WithCancel(ctx)
				runDone := make(chan struct{})
				go func() {
					defer close(runDone)
					env.Service.Run(runCtx)
				}()
				defer func() {
					cancel()
					<-runDone
				}()
				synctest.Wait()

				if tc.startOn {
					if reqs.Load() != 1 {
						t.Fatalf("startup reqs = %d, want 1", reqs.Load())
					}
					must(t, localconfig.Set(env.Paths.Config, "web.list", false))
					time.Sleep(2500 * time.Millisecond)
					synctest.Wait()
					if reqs.Load() != 2 {
						t.Fatalf("after switch-off reqs = %d, want 2", reqs.Load())
					}
					// Reset counter after the empty report finished; next 6 s cover 3 idle
					// reporter ticks before scanOnce fires at 10 s.
					nowCalls.Store(0)
					time.Sleep(6 * time.Second)
					synctest.Wait()
				} else {
					// Initial startup prune/recheck finished during synctest.Wait;
					// next 8 s cover 4 idle reporter ticks before scanOnce fires at 10 s.
					nowCalls.Store(0)
					time.Sleep(8 * time.Second)
					synctest.Wait()
				}

				if got := nowCalls.Load(); got != 0 {
					t.Fatalf("Hub.Now called %d times while web.list was off, want 0", got)
				}
			})
		})
	}
}

func TestReportPrePostConfigReread(t *testing.T) {
	env := testhub.StartLocal(t)
	t.Cleanup(env.Service.CloseReportIdle)
	start := env.Clock.Now()
	pid := registered(t, env)
	main := fakeMain(t, http.StatusNoContent, "")
	writeHost(t, env, main.URL)

	// Write 19-byte "[web]\nlist = true \n" so "[web]\nlist = false\n" has the exact same size.
	must(t, os.MkdirAll(filepath.Dir(env.Paths.Config), 0o700))
	must(t, os.WriteFile(env.Paths.Config, []byte("[web]\nlist = true \n"), 0o600))
	st1, err := os.Stat(env.Paths.Config)
	must(t, err)

	env.Service.ReportOnce(ctx, start)
	if n := len(main.Reports()); n != 1 {
		t.Fatalf("initial reports = %d, want 1", n)
	}

	// Overwrite in place keeping identical inode, size, mode, and mtime so only
	// the uncached pre-POST local.toml re-read sees list = false.
	f, err := os.OpenFile(env.Paths.Config, os.O_WRONLY|os.O_TRUNC, 0o600)
	must(t, err)
	_, err = f.WriteString("[web]\nlist = false\n")
	must(t, err)
	must(t, f.Close())
	must(t, os.Chtimes(env.Paths.Config, st1.ModTime(), st1.ModTime()))
	st2, err := os.Stat(env.Paths.Config)
	must(t, err)
	if !os.SameFile(st1, st2) || st1.Size() != st2.Size() || st1.Mode() != st2.Mode() || !st1.ModTime().Equal(st2.ModTime()) {
		t.Fatalf("in-place rewrite altered file stat: before=%+v after=%+v", st1, st2)
	}

	setStatus(t, env, pid, "busy")
	env.Service.ReportOnce(ctx, start.Add(2*time.Second))

	reps := main.Reports()
	if len(reps) != 2 {
		t.Fatalf("reports = %d, want 2 (initial + empty switch-off)", len(reps))
	}
	if reps[1].Total != 0 || len(reps[1].Sessions) != 0 {
		t.Fatalf("pre-POST re-read missed same-stat switch-off: got %+v, want empty", reps[1])
	}
}

type captureLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *captureLog) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *captureLog) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func TestReportHostFilePermissionsSecretsAndLogHygiene(t *testing.T) {
	var logs captureLog
	oldLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(oldLog) })

	const secret = "vn_host_supersecretvalue9876543210abcdef"
	const secretTitle = "confidential-session-title-xyz"
	const secretCwd = "/confidential/workspace/path"

	env := testhub.StartLocal(t)
	start := env.Clock.Now()
	env.Proc(100, 1, "claude")
	env.ClaudeRow(100, idA, "idle")
	h := startHook(idA)
	h.Title = secretTitle
	h.Cwd = secretCwd
	env.Hook(100, h)

	main := fakeMain(t, http.StatusNoContent, "")
	must(t, localconfig.Set(env.Paths.Config, "web.list", true))

	// Missing host.json -> no_credential.
	env.Service.ReportOnce(ctx, start)
	if w := webStatus(t, env); !w.List || w.State != "no_credential" || w.HubURL != "" || w.HostID != "" {
		t.Fatalf("missing host.json: %+v", w)
	}

	// Group/world readable or writable modes must be refused -> no_credential.
	for i, mode := range []os.FileMode{0o644, 0o640, 0o620, 0o602, 0o666} {
		writeHostWith(t, env.Paths.Host, localapi.HostFile{
			HubURL: main.URL, HostID: "host_01J00000000000000000000000", Secret: secret,
		}, mode)
		env.Service.ReportOnce(ctx, start.Add(time.Duration(i+1)*2*time.Second))
		if got := webState(t, env); got != "no_credential" {
			t.Fatalf("mode %04o: state = %q, want no_credential", mode, got)
		}
		if len(main.Reports()) != 0 {
			t.Fatalf("mode %04o sent a report", mode)
		}
	}

	// Symlink to a 0600 file must also be refused (O_NOFOLLOW).
	realHost := filepath.Join(t.TempDir(), "real-host.json")
	writeHostWith(t, realHost, localapi.HostFile{
		HubURL: main.URL, HostID: "host_01J00000000000000000000000", Secret: secret,
	}, 0o600)
	must(t, os.Remove(env.Paths.Host))
	must(t, os.Symlink(realHost, env.Paths.Host))
	env.Service.ReportOnce(ctx, start.Add(20*time.Second))
	if got := webState(t, env); got != "no_credential" || len(main.Reports()) != 0 {
		t.Fatalf("symlink host.json: state=%q reports=%d", got, len(main.Reports()))
	}
	must(t, os.Remove(env.Paths.Host))

	// Bad URLs refused by hubid.CheckHubURL (including userinfo containing secret,
	// query, fragment, plain HTTP on public host) and damaged JSON / control chars.
	for i, content := range []string{
		`{"hub_url":"http://hub.example","host_id":"host_1","secret":"` + secret + `"}`,
		`{"hub_url":"https://u:` + secret + `@hub.example","host_id":"host_1","secret":"` + secret + `"}`,
		`{"hub_url":"https://hub.example?k=` + secret + `","host_id":"host_1","secret":"` + secret + `"}`,
		`{"hub_url":"https://hub.example#` + secret + `","host_id":"host_1","secret":"` + secret + `"}`,
		`{"hub_url":"ftp://hub.example","host_id":"host_1","secret":"` + secret + `"}`,
		`{"hub_url":"` + main.URL + `","host_id":"host_1","secret":"bad\r\nheader"}`,
		`{"hub_url":"` + main.URL + `","host_id":"host_1","secret":"   "}`,
		`{not json ` + secret,
	} {
		must(t, os.WriteFile(env.Paths.Host, []byte(content), 0o600))
		must(t, os.Chmod(env.Paths.Host, 0o600))
		env.Service.ReportOnce(ctx, start.Add(time.Duration(30+i*2)*time.Second))
		w := webStatus(t, env)
		if w.State != "no_credential" || w.HubURL != "" || w.HostID != "" || len(main.Reports()) != 0 {
			t.Fatalf("bad host.json #%d: status=%+v reports=%d", i, w, len(main.Reports()))
		}
	}

	// Now write a valid 0600 host.json and have a hostile server return a bad error code
	// and a huge body (> 16 KiB). The reporter must cap its read and never log bad codes or body.
	writeHostWith(t, env.Paths.Host, localapi.HostFile{
		HubURL: main.URL, HostID: "host_01J00000000000000000000000", Secret: secret,
	}, 0o600)

	main.Answer(http.StatusBadGateway, `{"error":{"code":"BAD CODE\nINJECTED","message":"secret-body-marker"}}`)
	env.Service.ReportOnce(ctx, start.Add(60*time.Second))
	if got := webState(t, env); got != "retrying" {
		t.Fatalf("bad code 502: state=%q, want retrying", got)
	}

	// Also verify a huge 256 KiB error body does not fail or leak.
	huge := `{"error":{"code":"valid_code","message":"` + strings.Repeat("Z", 256<<10) + `"}}`
	main.Answer(http.StatusUnauthorized, huge)
	env.Service.ReportOnce(ctx, start.Add(62*time.Second))
	if got := webState(t, env); got != "refused" {
		t.Fatalf("huge 401: state=%q, want refused", got)
	}

	// Hostile hub echoing a lowercase vn_host_ secret or a non-prefixed host.json
	// secret (exact or as a substring) in error.code must never reach logs.
	// Each case transitions to a new state so setState actually emits a log entry.
	main.Answer(http.StatusBadGateway, `{"error":{"code":"`+secret+`"}}`)
	writeHostWith(t, env.Paths.Host, localapi.HostFile{
		HubURL: main.URL + "/", HostID: "host_01J00000000000000000000000", Secret: secret,
	}, 0o600)
	env.Service.ReportOnce(ctx, start.Add(64*time.Second))
	if got := webState(t, env); got != "retrying" {
		t.Fatalf("secret-echo 502: state=%q, want retrying", got)
	}

	const plainSecret = "plain_host_secret_value_123456"
	writeHostWith(t, env.Paths.Host, localapi.HostFile{
		HubURL: main.URL, HostID: "host_01J00000000000000000000000", Secret: plainSecret,
	}, 0o600)
	main.Answer(http.StatusUnauthorized, `{"error":{"code":"`+plainSecret+`"}}`)
	env.Service.ReportOnce(ctx, start.Add(66*time.Second))
	if got := webState(t, env); got != "refused" {
		t.Fatalf("plain-secret-echo 401: state=%q, want refused", got)
	}
	writeHostWith(t, env.Paths.Host, localapi.HostFile{
		HubURL: main.URL + "/", HostID: "host_01J00000000000000000000000", Secret: plainSecret,
	}, 0o600)
	main.Answer(http.StatusBadGateway, `{"error":{"code":"pre_`+plainSecret+`_suf"}}`)
	env.Service.ReportOnce(ctx, start.Add(68*time.Second))
	if got := webState(t, env); got != "retrying" {
		t.Fatalf("substring-secret-echo 502: state=%q, want retrying", got)
	}

	// Succeed, then check status JSON and logs contain zero secrets/bodies/bad codes/titles/paths.
	main.Answer(http.StatusNoContent, "")
	writeHostWith(t, env.Paths.Host, localapi.HostFile{
		HubURL: main.URL + "/", HostID: "host_01J00000000000000000000000", Secret: secret,
	}, 0o600)
	env.Service.ReportOnce(ctx, start.Add(70*time.Second))
	st, err := env.Service.Status(ctx)
	must(t, err)
	stJSON, err := json.Marshal(st)
	must(t, err)
	if bytes.Contains(stJSON, []byte(secret)) {
		t.Fatalf("Status JSON leaked secret: %s", stJSON)
	}

	logOut := logs.String()
	for _, forbidden := range []string{secret, plainSecret, secretTitle, secretCwd, "BAD CODE", "INJECTED", "secret-body-marker", "ZZZZZZ"} {
		if strings.Contains(logOut, forbidden) {
			t.Fatalf("log leaked %q:\n%s", forbidden, logOut)
		}
	}
	if !strings.Contains(logOut, "state=retrying") || !strings.Contains(logOut, "state=refused") || !strings.Contains(logOut, "state=reporting") {
		t.Fatalf("expected state transitions in logs:\n%s", logOut)
	}

	// Unparseable local.toml counts as off: sends the single empty switch-off report, then nothing.
	beforeBroken := len(main.Reports())
	must(t, os.WriteFile(env.Paths.Config, []byte("[web\nbroken"), 0o600))
	env.Service.ReportOnce(ctx, start.Add(72*time.Second))
	reps := main.Reports()
	if len(reps) != beforeBroken+1 {
		t.Fatalf("broken local.toml sent %d reports, want %d (one empty report)", len(reps), beforeBroken+1)
	}
	if last := reps[len(reps)-1]; last.Total != 0 || len(last.Sessions) != 0 {
		t.Fatalf("broken local.toml switch-off report = %+v, want empty", last)
	}
	setStatus(t, env, 100, "busy")
	env.Service.ReportOnce(ctx, start.Add(74*time.Second))
	env.Service.ReportOnce(ctx, start.Add(110*time.Second))
	if got := len(main.Reports()); got != beforeBroken+1 {
		t.Fatalf("broken local.toml kept reporting: got %d reports, want %d", got, beforeBroken+1)
	}
	if st, err = env.Service.Status(ctx); err != nil || st.ConfigError == "" || st.Web.List || st.Web.State != "off" {
		t.Fatalf("broken local.toml: status=%+v err=%v", st, err)
	}

	// Starting a fresh hub with an unparseable local.toml and valid host.json sends nothing.
	t.Run("starts with broken local.toml", func(t *testing.T) {
		fresh := testhub.StartLocal(t)
		t0 := fresh.Clock.Now()
		pid := registered(t, fresh)
		hub := fakeMain(t, http.StatusNoContent, "")
		writeHost(t, fresh, hub.URL)
		must(t, os.MkdirAll(filepath.Dir(fresh.Paths.Config), 0o700))
		must(t, os.WriteFile(fresh.Paths.Config, []byte("[web\nbroken"), 0o600))

		fresh.Service.ReportOnce(ctx, t0)
		setStatus(t, fresh, pid, "busy")
		fresh.Service.ReportOnce(ctx, t0.Add(2*time.Second))
		fresh.Service.ReportOnce(ctx, t0.Add(30*time.Second))
		if n := len(hub.Reports()); n != 0 {
			t.Fatalf("started with broken local.toml: sent %d reports, want 0", n)
		}
		if st, err := fresh.Service.Status(ctx); err != nil || st.ConfigError == "" || st.Web.List || st.Web.State != "off" {
			t.Fatalf("started with broken local.toml: status=%+v err=%v", st, err)
		}
	})
}

func TestReportAfterHubRestart(t *testing.T) {
	t.Run("web.list still on reports immediately at startup", func(t *testing.T) {
		env := testhub.StartLocal(t)
		registered(t, env)
		arrived := make(chan struct{}, 2)
		main := fakeMain(t, http.StatusNoContent, "")
		main.onReport = func(w http.ResponseWriter, r *http.Request) bool {
			w.WriteHeader(http.StatusNoContent)
			select {
			case arrived <- struct{}{}:
			default:
			}
			return true
		}
		webOn(t, env, main.URL)

		// Fresh Service on the same hub/paths models a restarted local hub process.
		restarted := localhub.New(localhub.Options{
			Hub: env.Hub, Machine: "prn_test", Paths: env.Paths, Tree: env.Tree, Version: "0.0.0-test",
			Poll: 10 * time.Millisecond, WakeCheck: 50 * time.Millisecond,
		})
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			restarted.Run(runCtx)
		}()

		select {
		case <-arrived:
		case <-time.After(time.Second):
			cancel()
			<-done
			t.Fatal("restarted hub did not report immediately at startup")
		}
		cancel()
		<-done
	})

	t.Run("switched off while hub was down sends nothing", func(t *testing.T) {
		env := testhub.StartLocal(t)
		registered(t, env)
		main := fakeMain(t, http.StatusNoContent, "")
		writeHost(t, env, main.URL)
		must(t, localconfig.Set(env.Paths.Config, "web.list", false))

		restarted := localhub.New(localhub.Options{
			Hub: env.Hub, Machine: "prn_test", Paths: env.Paths, Tree: env.Tree, Version: "0.0.0-test",
			Poll: 10 * time.Millisecond, WakeCheck: 50 * time.Millisecond,
		})
		restarted.ReportOnce(ctx, env.Clock.Now())
		restarted.ReportOnce(ctx, env.Clock.Now().Add(2*time.Second))
		if len(main.Reports()) != 0 {
			t.Fatalf("sent %d reports when switched off while down, want 0", len(main.Reports()))
		}
	})
}

func TestReportInFlightRaces(t *testing.T) {
	t.Run("host.json replaced during request", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{"old gets 401", http.StatusUnauthorized, `{"error":{"code":"unauthenticated"}}`},
			{"old gets 410 hub_moved", http.StatusGone, `{"error":{"code":"hub_moved"}}`},
			{"old gets 503", http.StatusServiceUnavailable, `down`},
			{"old gets 204", http.StatusNoContent, ``},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var logs captureLog
				oldLog := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
				t.Cleanup(func() { slog.SetDefault(oldLog) })

				env := testhub.StartLocal(t)
				start := env.Clock.Now()
				registered(t, env)

				arrived := make(chan struct{})
				release := make(chan struct{})
				var oldCount atomic.Int32
				oldHub := fakeMain(t, tc.status, tc.body)
				oldHub.onReport = func(w http.ResponseWriter, r *http.Request) bool {
					if oldCount.Add(1) == 1 {
						close(arrived)
						<-release
						w.WriteHeader(tc.status)
						if tc.body != "" && tc.status != http.StatusNoContent {
							_, _ = io.WriteString(w, tc.body)
						}
						return true
					}
					w.WriteHeader(http.StatusNoContent)
					return true
				}
				newHub := fakeMain(t, http.StatusNoContent, "")

				const oldSecret = "vn_host_oldsecret00000000000000000000000000"
				writeHostWith(t, env.Paths.Host, localapi.HostFile{
					HubURL: oldHub.URL, HostID: "host_old", Secret: oldSecret,
				}, 0o600)
				must(t, localconfig.Set(env.Paths.Config, "web.list", true))

				done := make(chan struct{})
				go func() {
					defer close(done)
					env.Service.ReportOnce(ctx, start)
				}()
				<-arrived

				// Replace host.json while the old request is still in flight.
				writeHostWith(t, env.Paths.Host, localapi.HostFile{
					HubURL: newHub.URL, HostID: "host_new", Secret: "vn_host_newsecret00000000000000000000000000",
				}, 0o600)
				close(release)
				<-done

				// Stale answer for the replaced host.json must not emit a state transition log.
				staleLogs := logs.String()
				for _, bad := range []string{"state=refused", "state=hub_moved", "state=retrying", "state=reporting"} {
					if strings.Contains(staleLogs, bad) {
						t.Fatalf("stale response for replaced host.json logged %q:\n%s", bad, staleLogs)
					}
				}

				w := webStatus(t, env)
				if w.State != "reporting" || w.HostID != "host_new" || w.HubURL != newHub.URL || w.LastReportAt != nil {
					t.Fatalf("after in-flight replacement: status = %+v, want fresh state for host_new with nil last_report_at", w)
				}

				if tc.status == http.StatusNoContent {
					// oldHub accepted the in-flight report, so if newHub fails and web.list
					// turns off, the single empty report must still go to oldHub.
					newHub.Answer(http.StatusServiceUnavailable, "down")
					env.Service.ReportOnce(ctx, start.Add(2*time.Second))
					if len(newHub.Reports()) != 1 || webState(t, env) != "retrying" {
						t.Fatalf("newHub 503: reports=%d state=%q", len(newHub.Reports()), webState(t, env))
					}
					must(t, localconfig.Set(env.Paths.Config, "web.list", false))
					env.Service.ReportOnce(ctx, start.Add(4*time.Second))
					oldReps := oldHub.Reports()
					if len(oldReps) != 2 || oldReps[1].Total != 0 || len(oldReps[1].Sessions) != 0 || oldHub.Auths()[1] != "Bearer "+oldSecret {
						t.Fatalf("switch-off empty report did not go to oldHub: reports=%+v auths=%v", oldReps, oldHub.Auths())
					}
					newHub.Answer(http.StatusNoContent, "")
					must(t, localconfig.Set(env.Paths.Config, "web.list", true))
					env.Service.ReportOnce(ctx, start.Add(6*time.Second))
					if len(newHub.Reports()) != 2 {
						t.Fatalf("newHub got %d reports after re-enable, want 2", len(newHub.Reports()))
					}
					if w := webStatus(t, env); w.State != "reporting" || w.LastReportAt == nil {
						t.Fatalf("after newHub report: status = %+v", w)
					}
					return
				}

				// Next eligible tick sends immediately to newHub (not blocked by old 401/410/503).
				env.Service.ReportOnce(ctx, start.Add(2*time.Second))
				if len(newHub.Reports()) != 1 {
					t.Fatalf("newHub got %d reports, want 1", len(newHub.Reports()))
				}
				if w := webStatus(t, env); w.State != "reporting" || w.LastReportAt == nil {
					t.Fatalf("after newHub report: status = %+v", w)
				}
			})
		}
	})

	t.Run("host.json deleted during request", func(t *testing.T) {
		env := testhub.StartLocal(t)
		start := env.Clock.Now()
		registered(t, env)

		arrived := make(chan struct{})
		release := make(chan struct{})
		main := fakeMain(t, http.StatusUnauthorized, `{"error":{"code":"unauthenticated"}}`)
		main.onReport = func(w http.ResponseWriter, r *http.Request) bool {
			close(arrived)
			<-release
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"code":"unauthenticated"}}`)
			return true
		}
		webOn(t, env, main.URL)

		done := make(chan struct{})
		go func() {
			defer close(done)
			env.Service.ReportOnce(ctx, start)
		}()
		<-arrived
		must(t, os.Remove(env.Paths.Host))
		close(release)
		<-done

		if got := webState(t, env); got != "no_credential" {
			t.Fatalf("state = %q, want no_credential", got)
		}
	})

	t.Run("web.list turned off during request", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			status    int
			wantEmpty int
		}{
			{"in-flight 204 schedules one empty report", http.StatusNoContent, 1},
			{"in-flight 401 sends no empty report", http.StatusUnauthorized, 0},
			{"in-flight 410 sends no empty report", http.StatusGone, 0},
			{"in-flight 503 sends no empty report", http.StatusServiceUnavailable, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var logs captureLog
				oldLog := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
				t.Cleanup(func() { slog.SetDefault(oldLog) })

				env := testhub.StartLocal(t)
				start := env.Clock.Now()
				registered(t, env)

				arrived := make(chan struct{})
				release := make(chan struct{})
				var count atomic.Int32
				main := fakeMain(t, tc.status, `{"error":{"code":"hub_moved"}}`)
				main.onReport = func(w http.ResponseWriter, r *http.Request) bool {
					if count.Add(1) == 1 {
						close(arrived)
						<-release
						w.WriteHeader(tc.status)
						if tc.status == http.StatusGone {
							_, _ = io.WriteString(w, `{"error":{"code":"hub_moved"}}`)
						}
						return true
					}
					w.WriteHeader(http.StatusNoContent)
					return true
				}
				webOn(t, env, main.URL)

				done := make(chan struct{})
				go func() {
					defer close(done)
					env.Service.ReportOnce(ctx, start)
				}()
				<-arrived
				must(t, localconfig.Set(env.Paths.Config, "web.list", false))
				close(release)
				<-done

				// Stale answer after switching off must not log a reporting/error transition.
				staleLogs := logs.String()
				for _, bad := range []string{"state=refused", "state=hub_moved", "state=retrying", "state=reporting"} {
					if strings.Contains(staleLogs, bad) {
						t.Fatalf("stale response after switch-off logged %q:\n%s", bad, staleLogs)
					}
				}

				if w := webStatus(t, env); w.List || w.State != "off" {
					t.Fatalf("after in-flight off: status = %+v, want off", w)
				}
				env.Service.ReportOnce(ctx, start.Add(2*time.Second))
				reps := main.Reports()
				if len(reps) != 1+tc.wantEmpty {
					t.Fatalf("total reports = %d, want %d", len(reps), 1+tc.wantEmpty)
				}
				if tc.wantEmpty == 1 && (reps[1].Total != 0 || len(reps[1].Sessions) != 0) {
					t.Fatalf("empty report = %+v, want total=0 sessions=[]", reps[1])
				}
				env.Service.ReportOnce(ctx, start.Add(4*time.Second))
				if len(main.Reports()) != 1+tc.wantEmpty {
					t.Fatalf("sent extra report after switch-off: %d", len(main.Reports()))
				}
			})
		}

		t.Run("toggling off then on before next tick does not inherit stale failure state", func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				status int
				body   string
			}{
				{"401", http.StatusUnauthorized, `{"error":{"code":"unauthenticated"}}`},
				{"410 hub_moved", http.StatusGone, `{"error":{"code":"hub_moved"}}`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					env := testhub.StartLocal(t)
					start := env.Clock.Now()
					registered(t, env)

					arrived := make(chan struct{})
					release := make(chan struct{})
					var count atomic.Int32
					main := fakeMain(t, tc.status, tc.body)
					main.onReport = func(w http.ResponseWriter, r *http.Request) bool {
						if count.Add(1) == 1 {
							close(arrived)
							<-release
							w.WriteHeader(tc.status)
							_, _ = io.WriteString(w, tc.body)
							return true
						}
						w.WriteHeader(http.StatusNoContent)
						return true
					}
					webOn(t, env, main.URL)

					done := make(chan struct{})
					go func() {
						defer close(done)
						env.Service.ReportOnce(ctx, start)
					}()
					<-arrived
					must(t, localconfig.Set(env.Paths.Config, "web.list", false))
					close(release)
					<-done

					// Re-enable before the next tick without changing host.json:
					// stale 401/410 must not block the next report.
					must(t, localconfig.Set(env.Paths.Config, "web.list", true))
					if got := webState(t, env); got != "off" && got != "reporting" {
						t.Fatalf("after off->on before next tick: state = %q, want off or reporting", got)
					}
					env.Service.ReportOnce(ctx, start.Add(2*time.Second))
					if len(main.Reports()) != 2 {
						t.Fatalf("reports after re-enable = %d, want 2", len(main.Reports()))
					}
					if got := webState(t, env); got != "reporting" {
						t.Fatalf("state after re-enable report = %q, want reporting", got)
					}
				})
			}
		})
	})
}

func TestReportSwitchOffEmptyTargetsLastAccepted(t *testing.T) {
	t.Run("host.json deleted before switch off", func(t *testing.T) {
		env := testhub.StartLocal(t)
		start := env.Clock.Now()
		registered(t, env)
		hubA := fakeMain(t, http.StatusNoContent, "")
		const secretA = "vn_host_secreta000000000000000000000000000"
		writeHostWith(t, env.Paths.Host, localapi.HostFile{
			HubURL: hubA.URL, HostID: "host_a", Secret: secretA,
		}, 0o600)
		must(t, localconfig.Set(env.Paths.Config, "web.list", true))

		env.Service.ReportOnce(ctx, start)
		if len(hubA.Reports()) != 1 {
			t.Fatalf("hubA reports = %d, want 1", len(hubA.Reports()))
		}

		// Delete host.json and have hubA fail the empty report to verify only one attempt.
		must(t, os.Remove(env.Paths.Host))
		hubA.Answer(http.StatusServiceUnavailable, "down")
		must(t, localconfig.Set(env.Paths.Config, "web.list", false))

		env.Service.ReportOnce(ctx, start.Add(2*time.Second))
		env.Service.ReportOnce(ctx, start.Add(4*time.Second))
		env.Service.ReportOnce(ctx, start.Add(60*time.Second))

		reps := hubA.Reports()
		auths := hubA.Auths()
		if len(reps) != 2 {
			t.Fatalf("hubA reports = %d, want 2 (initial + one empty attempt)", len(reps))
		}
		if reps[1].Total != 0 || len(reps[1].Sessions) != 0 {
			t.Fatalf("empty report = %+v", reps[1])
		}
		if auths[1] != "Bearer "+secretA {
			t.Fatalf("empty report auth = %q, want Bearer %s", auths[1], secretA)
		}
	})

	t.Run("host.json replaced by unaccepted hub before switch off", func(t *testing.T) {
		env := testhub.StartLocal(t)
		start := env.Clock.Now()
		registered(t, env)
		hubA := fakeMain(t, http.StatusNoContent, "")
		hubB := fakeMain(t, http.StatusServiceUnavailable, "down")
		const secretA = "vn_host_secreta000000000000000000000000000"
		const secretB = "vn_host_secretb000000000000000000000000000"

		writeHostWith(t, env.Paths.Host, localapi.HostFile{
			HubURL: hubA.URL, HostID: "host_a", Secret: secretA,
		}, 0o600)
		must(t, localconfig.Set(env.Paths.Config, "web.list", true))
		env.Service.ReportOnce(ctx, start)

		// Replace host.json with hubB (which rejects with 503, so hubA still holds last accepted).
		writeHostWith(t, env.Paths.Host, localapi.HostFile{
			HubURL: hubB.URL, HostID: "host_b", Secret: secretB,
		}, 0o600)
		env.Service.ReportOnce(ctx, start.Add(2*time.Second))
		if len(hubB.Reports()) != 1 || webState(t, env) != "retrying" {
			t.Fatalf("hubB reports=%d state=%q", len(hubB.Reports()), webState(t, env))
		}

		// Switch off: empty report must go to hubA with secretA, NOT hubB.
		must(t, localconfig.Set(env.Paths.Config, "web.list", false))
		env.Service.ReportOnce(ctx, start.Add(4*time.Second))

		if len(hubB.Reports()) != 1 {
			t.Fatalf("hubB got %d reports after switch-off, want 1", len(hubB.Reports()))
		}
		repsA := hubA.Reports()
		if len(repsA) != 2 || repsA[1].Total != 0 || len(repsA[1].Sessions) != 0 || hubA.Auths()[1] != "Bearer "+secretA {
			t.Fatalf("hubA reports=%+v auths=%v", repsA, hubA.Auths())
		}
	})
}

func TestReportClockJumps(t *testing.T) {
	t.Run("clock stepped back by hours continues reporting and clamps last_report_at", func(t *testing.T) {
		env := testhub.StartLocal(t)
		pid := registered(t, env)
		main := fakeMain(t, http.StatusNoContent, "")
		webOn(t, env, main.URL)

		t0 := env.Clock.Now()
		env.Service.ReportOnce(ctx, t0)
		if len(main.Reports()) != 1 {
			t.Fatalf("initial reports = %d, want 1", len(main.Reports()))
		}

		// Step clock back 3 hours; Status() even before the next ReportOnce must not lie in the future.
		env.Clock.Advance(-3 * time.Hour)
		back := env.Clock.Now()
		w := webStatus(t, env)
		if w.LastReportAt == nil {
			t.Fatal("LastReportAt is nil")
		}
		gotAt, err := envelope.ParseTime(*w.LastReportAt)
		must(t, err)
		if gotAt.After(back) {
			t.Fatalf("LastReportAt %s is in the future relative to clock %s", gotAt, back)
		}

		// Tick at stepped-back time re-anchors; status change 2 s later reports normally,
		// last_report_at is right again, and keepalive 28 s later fires without waiting 3 hours.
		env.Service.ReportOnce(ctx, back)
		setStatus(t, env, pid, "busy")
		env.Clock.Advance(2 * time.Second)
		env.Service.ReportOnce(ctx, back.Add(2*time.Second))
		if len(main.Reports()) != 2 {
			t.Fatalf("change after backward jump: reports = %d, want 2", len(main.Reports()))
		}
		w = webStatus(t, env)
		if w.LastReportAt == nil {
			t.Fatal("LastReportAt is nil after next report")
		}
		gotAt, err = envelope.ParseTime(*w.LastReportAt)
		must(t, err)
		if !gotAt.Equal(back.Add(2 * time.Second)) {
			t.Fatalf("LastReportAt after next report = %s, want %s", gotAt, back.Add(2*time.Second))
		}
		env.Clock.Advance(28 * time.Second)
		env.Service.ReportOnce(ctx, back.Add(30*time.Second))
		if len(main.Reports()) != 3 {
			t.Fatalf("keepalive after backward jump: reports = %d, want 3", len(main.Reports()))
		}

		// Failure backoff also survives a backward clock jump without stalling for 3 hours.
		main.Answer(http.StatusServiceUnavailable, "down")
		setStatus(t, env, pid, "idle")
		env.Service.ReportOnce(ctx, back.Add(32*time.Second))
		if len(main.Reports()) != 4 || webState(t, env) != "retrying" {
			t.Fatalf("expected failure at +32s: reports=%d state=%q", len(main.Reports()), webState(t, env))
		}
		back2 := back.Add(-4 * time.Hour)
		env.Service.ReportOnce(ctx, back2) // re-anchors retry timer
		env.Service.ReportOnce(ctx, back2.Add(2*time.Second))
		if len(main.Reports()) != 5 {
			t.Fatalf("retry after second backward jump: reports = %d, want 5", len(main.Reports()))
		}
	})

	t.Run("clock stepped forward by hours sends one keepalive and does not loop", func(t *testing.T) {
		env := testhub.StartLocal(t)
		registered(t, env)
		main := fakeMain(t, http.StatusNoContent, "")
		webOn(t, env, main.URL)

		t0 := env.Clock.Now()
		env.Service.ReportOnce(ctx, t0)
		if len(main.Reports()) != 1 {
			t.Fatalf("initial reports = %d, want 1", len(main.Reports()))
		}

		fwd := t0.Add(5 * time.Hour)
		env.Service.ReportOnce(ctx, fwd)
		if len(main.Reports()) != 2 {
			t.Fatalf("after +5h jump: reports = %d, want 2", len(main.Reports()))
		}
		for s := 2; s <= 26; s += 2 {
			env.Service.ReportOnce(ctx, fwd.Add(time.Duration(s)*time.Second))
			if len(main.Reports()) != 2 {
				t.Fatalf("looped at +%ds after forward jump: reports = %d", s, len(main.Reports()))
			}
		}
		env.Service.ReportOnce(ctx, fwd.Add(28*time.Second))
		if len(main.Reports()) != 3 {
			t.Fatalf("keepalive at +28s after forward jump: reports = %d, want 3", len(main.Reports()))
		}
	})

	t.Run("backward clock jump during snapshot never puts last_report_at in future", func(t *testing.T) {
		env := testhub.StartLocal(t)
		t.Cleanup(env.Service.CloseReportIdle)
		pid := registered(t, env)
		main := fakeMain(t, http.StatusNoContent, "")
		webOn(t, env, main.URL)

		var jumped sync.Once
		env.Hub.Now = func() time.Time {
			if pc, _, _, ok := runtime.Caller(1); ok {
				if fn := runtime.FuncForPC(pc); fn != nil && strings.HasSuffix(fn.Name(), ".list") {
					jumped.Do(func() {
						env.Clock.Advance(-3 * time.Hour)
					})
				}
			}
			return env.Clock.Now()
		}

		t0 := env.Hub.Now()
		env.Service.ReportOnce(ctx, t0)

		cur := env.Hub.Now()
		w := webStatus(t, env)
		if w.LastReportAt == nil {
			t.Fatal("LastReportAt is nil")
		}
		gotAt, err := envelope.ParseTime(*w.LastReportAt)
		must(t, err)
		if gotAt.After(cur) {
			t.Fatalf("last_report_at %s lies %s in the future relative to hub clock %s", gotAt, gotAt.Sub(cur), cur)
		}

		// Re-anchor on a tick at the jumped time, then send the next report and check last_report_at is right again.
		env.Service.ReportOnce(ctx, cur)
		setStatus(t, env, pid, "busy")
		env.Clock.Advance(2 * time.Second)
		next := env.Clock.Now()
		env.Service.ReportOnce(ctx, next)
		w = webStatus(t, env)
		if w.LastReportAt == nil {
			t.Fatal("LastReportAt is nil after next report")
		}
		gotAt, err = envelope.ParseTime(*w.LastReportAt)
		must(t, err)
		if !gotAt.Equal(next) {
			t.Fatalf("last_report_at after next report = %s, want %s", gotAt, next)
		}
	})
}

func TestReportRateCeilingSlowSnapshotAndHub(t *testing.T) {
	t.Run("real main hub with slow snapshot avoids 429", func(t *testing.T) {
		main := testhub.Start(t)
		inv, err := main.Hub.CreateHostInvite(ctx, 0)
		must(t, err)
		hostID, secret, err := main.Hub.RedeemHostInvite(ctx, inv.Token, "slow-box")
		must(t, err)

		env := testhub.StartLocal(t)
		t.Cleanup(env.Service.CloseReportIdle)
		registered(t, env)
		writeHostWith(t, env.Paths.Host, localapi.HostFile{
			HubURL: main.URL, HostID: hostID, Secret: secret,
		}, 0o600)
		must(t, localconfig.Set(env.Paths.Config, "web.list", true))

		var slowOnce sync.Once
		env.Hub.Now = func() time.Time {
			if pc, _, _, ok := runtime.Caller(1); ok {
				if fn := runtime.FuncForPC(pc); fn != nil && strings.HasSuffix(fn.Name(), ".list") {
					slowOnce.Do(func() {
						main.Now.Advance(600 * time.Millisecond)
					})
				}
			}
			return main.Now.Now()
		}

		// Report #1 starts at t=0.000s, Sessions() takes 600ms, POST hits main hub at t=0.600s.
		env.Service.ReportOnce(ctx, env.Hub.Now())
		if got := webState(t, env); got != "reporting" {
			t.Fatalf("after report #1: state = %q, want reporting", got)
		}

		// 450ms after report #1 hit the main hub (t=1.050s), credential changes; must wait until >= 1.600s.
		main.Now.Advance(450 * time.Millisecond)
		writeHostWith(t, env.Paths.Host, localapi.HostFile{
			HubURL: main.URL + "/", HostID: hostID, Secret: secret,
		}, 0o600)
		env.Service.ReportOnce(ctx, main.Now.Now())
		if got := webState(t, env); got == "retrying" {
			t.Fatalf("second POST hit main hub 450ms after first and got 429 rate_limited (state=%q)", got)
		}

		// Once >= 1s has elapsed since the end of report #1, the new credential reports cleanly.
		main.Now.Advance(600 * time.Millisecond)
		env.Service.ReportOnce(ctx, main.Now.Now())
		if got := webState(t, env); got != "reporting" {
			t.Fatalf("after 1s gap: state = %q, want reporting", got)
		}
	})

	t.Run("slow snapshot and slow hub across cred change, switch off, and restart", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			type reqSpan struct {
				start, end time.Time
				total      int
			}
			ln := newPipeListener()
			var mu sync.Mutex
			var spans []reqSpan
			reqCount := func() int {
				mu.Lock()
				defer mu.Unlock()
				return len(spans)
			}

			restore := localhub.SetReportTransportHook(func(tr *http.Transport) {
				tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
					return ln.Dial(ctx)
				}
			})
			defer restore()

			srv := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					raw, _ := io.ReadAll(r.Body)
					var rep opapi.HostReport
					_ = json.Unmarshal(raw, &rep)
					start := time.Now()
					time.Sleep(400 * time.Millisecond)
					end := time.Now()
					mu.Lock()
					spans = append(spans, reqSpan{start: start, end: end, total: rep.Total})
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
				}),
			}
			srvDone := make(chan struct{})
			go func() {
				defer close(srvDone)
				_ = srv.Serve(ln)
			}()
			defer func() {
				_ = srv.Close()
				_ = ln.Close()
				<-srvDone
			}()

			env := testhub.StartLocal(t)
			defer env.Service.CloseReportIdle()
			pid := registered(t, env)
			env.Hub.Now = func() time.Time {
				if pc, _, _, ok := runtime.Caller(1); ok {
					if fn := runtime.FuncForPC(pc); fn != nil && strings.HasSuffix(fn.Name(), ".list") {
						time.Sleep(600 * time.Millisecond)
					}
				}
				return time.Now()
			}
			webOn(t, env, "http://127.0.0.1")

			// 1. Initial report: 600ms snapshot + 400ms hub = ends at t=1.0s.
			env.Service.ReportOnce(ctx, time.Now())
			if n := reqCount(); n != 1 {
				t.Fatalf("initial reqs = %d, want 1", n)
			}

			// 2. Changed host.json: must wait 1s from end of req #1 (t=1.0s -> t=2.0s).
			writeHostWith(t, env.Paths.Host, localapi.HostFile{
				HubURL: "http://127.0.0.1/", HostID: "host_changed", Secret: "vn_host_changedsecret00000000000000000000",
			}, 0o600)
			time.Sleep(100 * time.Millisecond) // t=1.1s
			env.Service.ReportOnce(ctx, time.Now())
			time.Sleep(800 * time.Millisecond) // t=1.9s
			env.Service.ReportOnce(ctx, time.Now())
			if n := reqCount(); n != 1 {
				t.Fatalf("after cred change within 1s of req #1 end: reqs = %d, want 1", n)
			}
			time.Sleep(100 * time.Millisecond) // t=2.0s
			env.Service.ReportOnce(ctx, time.Now())
			if n := reqCount(); n != 2 {
				t.Fatalf("after cred change at 1s gap: reqs = %d, want 2", n)
			}
			// req #2 ended at t=3.0s.

			// 3. Switch off: empty report must wait 1s from end of req #2 (t=3.0s -> t=4.0s).
			must(t, localconfig.Set(env.Paths.Config, "web.list", false))
			time.Sleep(100 * time.Millisecond) // t=3.1s
			env.Service.ReportOnce(ctx, time.Now())
			time.Sleep(800 * time.Millisecond) // t=3.9s
			env.Service.ReportOnce(ctx, time.Now())
			if n := reqCount(); n != 2 {
				t.Fatalf("switch-off within 1s of req #2 end: reqs = %d, want 2", n)
			}
			time.Sleep(100 * time.Millisecond) // t=4.0s
			env.Service.ReportOnce(ctx, time.Now())
			if n := reqCount(); n != 3 {
				t.Fatalf("switch-off at 1s gap: reqs = %d, want 3", n)
			}
			// req #3 (empty) ended at t=4.4s.

			// 4. Reporter start and restart in the same process: immediate startup tick must obey 1s ceiling.
			must(t, localconfig.Set(env.Paths.Config, "web.list", true))
			time.Sleep(100 * time.Millisecond) // t=4.5s (100ms after req #3 ended)
			runCtx1, cancel1 := context.WithCancel(ctx)
			run1Done := make(chan struct{})
			go func() {
				defer close(run1Done)
				env.Service.Run(runCtx1)
			}()
			defer func() {
				cancel1()
				<-run1Done
			}()
			synctest.Wait()
			if n := reqCount(); n != 3 {
				t.Fatalf("Run #1 startup tick sent within 1s of req #3 end: reqs = %d, want 3", n)
			}
			time.Sleep(800 * time.Millisecond) // t=5.3s (900ms after req #3 ended)
			synctest.Wait()
			if n := reqCount(); n != 3 {
				t.Fatalf("Run #1 sent before 1s gap: reqs = %d, want 3", n)
			}
			env.Service.ReportOnce(ctx, time.Now()) // more than 1s after the start of req #3
			if n := reqCount(); n != 3 {
				t.Fatalf("sent 900ms after the end of req #3: reqs = %d, want 3", n)
			}
			time.Sleep(2300 * time.Millisecond) // t=7.6s: 2s tick fired at 6.5s, req #4 ended at 7.5s
			synctest.Wait()
			if n := reqCount(); n != 4 {
				t.Fatalf("Run #1 after 2s tick: reqs = %d, want 4", n)
			}
			cancel1()
			synctest.Wait()
			<-run1Done

			// Restart Service.Run on the same Service 100ms after req #4 ended (t=7.6s).
			setStatus(t, env, pid, "busy")
			runCtx2, cancel2 := context.WithCancel(ctx)
			run2Done := make(chan struct{})
			go func() {
				defer close(run2Done)
				env.Service.Run(runCtx2)
			}()
			defer func() {
				cancel2()
				<-run2Done
			}()
			synctest.Wait()
			if n := reqCount(); n != 4 {
				t.Fatalf("Run #2 startup tick sent within 1s of req #4 end: reqs = %d, want 4", n)
			}
			time.Sleep(800 * time.Millisecond) // t=8.4s (900ms after req #4 ended)
			synctest.Wait()
			if n := reqCount(); n != 4 {
				t.Fatalf("Run #2 sent before 1s gap: reqs = %d, want 4", n)
			}
			time.Sleep(2500 * time.Millisecond) // t=10.9s: 2s tick fired at 9.6s, req #5 ended at 10.6s
			synctest.Wait()
			if n := reqCount(); n != 5 {
				t.Fatalf("Run #2 after 2s tick: reqs = %d, want 5", n)
			}

			cancel2()
			synctest.Wait()
			<-run2Done

			mu.Lock()
			defer mu.Unlock()
			if len(spans) != 5 {
				t.Fatalf("got %d requests, want 5", len(spans))
			}
			if spans[2].total != 0 {
				t.Fatalf("req #3 (switch-off) total = %d, want 0", spans[2].total)
			}
			for i := 1; i < len(spans); i++ {
				if gap := spans[i].start.Sub(spans[i-1].end); gap < time.Second {
					t.Fatalf("gap from req #%d end (%v) to req #%d start (%v) = %v, want >= 1s",
						i, spans[i-1].end, i+1, spans[i].start, gap)
				}
			}
		})
	})
}

func TestReportRateCeiling(t *testing.T) {
	env := testhub.StartLocal(t)
	start := env.Clock.Now()
	pid := registered(t, env)
	main := fakeMain(t, http.StatusNoContent, "")
	webOn(t, env, main.URL)

	// 1. Initial report at t=0.
	env.Service.ReportOnce(ctx, start)
	if len(main.Reports()) != 1 {
		t.Fatalf("at 0s: reports = %d, want 1", len(main.Reports()))
	}

	// 2. Replace host.json at t=0.2s -> must still wait until >=1s after t=0.
	writeHost(t, env, main.URL+"/")
	env.Service.ReportOnce(ctx, start.Add(200*time.Millisecond))
	env.Service.ReportOnce(ctx, start.Add(900*time.Millisecond))
	if len(main.Reports()) != 1 {
		t.Fatalf("after cred change within 1s: reports = %d, want 1", len(main.Reports()))
	}
	env.Service.ReportOnce(ctx, start.Add(time.Second))
	if len(main.Reports()) != 2 {
		t.Fatalf("at 1.0s after cred change: reports = %d, want 2", len(main.Reports()))
	}

	// 3. Switch off at t=1.2s -> empty report must wait until >=2.0s, and not be lost.
	must(t, localconfig.Set(env.Paths.Config, "web.list", false))
	env.Service.ReportOnce(ctx, start.Add(1200*time.Millisecond))
	env.Service.ReportOnce(ctx, start.Add(1900*time.Millisecond))
	if len(main.Reports()) != 2 {
		t.Fatalf("switch-off within 1s: reports = %d, want 2", len(main.Reports()))
	}
	env.Service.ReportOnce(ctx, start.Add(2*time.Second))
	reps := main.Reports()
	if len(reps) != 3 || reps[2].Total != 0 || len(reps[2].Sessions) != 0 {
		t.Fatalf("deferred empty report at 2.0s: %+v", reps)
	}

	// 4. Immediately switch back on at t=2.2s -> must wait until >=3.0s.
	setStatus(t, env, pid, "busy")
	must(t, localconfig.Set(env.Paths.Config, "web.list", true))
	env.Service.ReportOnce(ctx, start.Add(2200*time.Millisecond))
	env.Service.ReportOnce(ctx, start.Add(2900*time.Millisecond))
	if len(main.Reports()) != 3 {
		t.Fatalf("re-enable within 1s: reports = %d, want 3", len(main.Reports()))
	}
	env.Service.ReportOnce(ctx, start.Add(3*time.Second))
	if len(main.Reports()) != 4 {
		t.Fatalf("re-enable at 3.0s: reports = %d, want 4", len(main.Reports()))
	}
}

func TestReportConnectionReuse(t *testing.T) {
	env := testhub.StartLocal(t)
	start := env.Clock.Now()
	pid := registered(t, env)

	var newConns atomic.Int32
	var reports atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		reports.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	t.Cleanup(env.Service.CloseReportIdle)

	webOn(t, env, srv.URL)
	env.Service.ReportOnce(ctx, start)
	setStatus(t, env, pid, "busy")
	env.Service.ReportOnce(ctx, start.Add(2*time.Second))
	setStatus(t, env, pid, "idle")
	env.Service.ReportOnce(ctx, start.Add(4*time.Second))
	env.Service.ReportOnce(ctx, start.Add(32*time.Second)) // keepalive
	must(t, localconfig.Set(env.Paths.Config, "web.list", false))
	env.Service.ReportOnce(ctx, start.Add(34*time.Second)) // empty report

	if got := reports.Load(); got != 5 {
		t.Fatalf("reports = %d, want 5", got)
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("new connections = %d, want 1 (connection must be reused)", got)
	}
}

type reportCountingConn struct {
	net.Conn
	reads *atomic.Int64
}

func (c *reportCountingConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.reads.Add(int64(n))
	}
	return n, err
}

type reportCountingListener struct {
	net.Listener
	reads *atomic.Int64
}

func (l *reportCountingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &reportCountingConn{Conn: c, reads: l.reads}, nil
}

func selfSignedReportTLS(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:     time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	must(t, err)
	cert, err := x509.ParseCertificate(der)
	must(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

func TestReportClosesIdleConnWhenNotReporting(t *testing.T) {
	for _, tc := range []struct {
		name       string
		firstCode  int
		firstBody  string
		wantReqs   int32
		wantState  string
		during     bool // transition while the first request is under way
		transition func(t *testing.T, env *testhub.LocalEnv)
	}{
		{
			name:      "switch off after accepted report",
			firstCode: http.StatusNoContent,
			wantReqs:  2,
			wantState: "off",
			transition: func(t *testing.T, env *testhub.LocalEnv) {
				must(t, localconfig.Set(env.Paths.Config, "web.list", false))
			},
		},
		{
			name:      "switch off while retrying",
			firstCode: http.StatusServiceUnavailable,
			firstBody: "down",
			wantReqs:  1,
			wantState: "off",
			transition: func(t *testing.T, env *testhub.LocalEnv) {
				must(t, localconfig.Set(env.Paths.Config, "web.list", false))
			},
		},
		{
			name:      "switch off during a report that fails",
			firstCode: http.StatusServiceUnavailable,
			firstBody: "down",
			wantReqs:  1,
			wantState: "off",
			during:    true,
			transition: func(t *testing.T, env *testhub.LocalEnv) {
				must(t, localconfig.Set(env.Paths.Config, "web.list", false))
			},
		},
		{
			name:      "401 refused",
			firstCode: http.StatusUnauthorized,
			firstBody: `{"error":{"code":"unauthenticated"}}`,
			wantReqs:  1,
			wantState: "refused",
		},
		{
			name:      "410 hub_moved",
			firstCode: http.StatusGone,
			firstBody: `{"error":{"code":"hub_moved"}}`,
			wantReqs:  1,
			wantState: "hub_moved",
		},
		{
			name:      "no_credential after deleting host.json",
			firstCode: http.StatusNoContent,
			wantReqs:  1,
			wantState: "no_credential",
			transition: func(t *testing.T, env *testhub.LocalEnv) {
				must(t, os.Remove(env.Paths.Host))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cert, pool := selfSignedReportTLS(t)
				rawLn := newPipeListener()
				var serverReadBytes atomic.Int64
				ln := tls.NewListener(&reportCountingListener{Listener: rawLn, reads: &serverReadBytes}, &tls.Config{
					Certificates: []tls.Certificate{cert},
					NextProtos:   []string{"h2"},
				})

				restore := localhub.SetReportTransportHook(func(tr *http.Transport) {
					tr.TLSClientConfig = &tls.Config{RootCAs: pool}
					tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
						return rawLn.Dial(ctx)
					}
				})
				defer restore()

				env := testhub.StartLocal(t)
				var reqs atomic.Int32
				srv := &http.Server{
					Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.Copy(io.Discard, r.Body)
						if reqs.Add(1) == 1 {
							if tc.during {
								tc.transition(t, env)
							}
							w.WriteHeader(tc.firstCode)
							if tc.firstBody != "" && tc.firstCode != http.StatusNoContent {
								_, _ = io.WriteString(w, tc.firstBody)
							}
							return
						}
						w.WriteHeader(http.StatusNoContent)
					}),
				}
				srvDone := make(chan struct{})
				go func() {
					defer close(srvDone)
					_ = srv.Serve(ln)
				}()
				defer func() {
					_ = srv.Close()
					_ = ln.Close()
					_ = rawLn.Close()
					<-srvDone
				}()

				registered(t, env)
				env.Hub.Now = time.Now
				webOn(t, env, "https://127.0.0.1")

				runCtx, cancel := context.WithCancel(ctx)
				runDone := make(chan struct{})
				go func() {
					defer close(runDone)
					env.Service.Run(runCtx)
				}()
				defer func() {
					cancel()
					<-runDone
				}()
				synctest.Wait()

				if reqs.Load() != 1 {
					t.Fatalf("startup reqs = %d, want 1", reqs.Load())
				}
				if tc.transition != nil && !tc.during {
					tc.transition(t, env)
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if got := reqs.Load(); got != tc.wantReqs {
					t.Fatalf("reqs after transition = %d, want %d", got, tc.wantReqs)
				}
				if got := webState(t, env); got != tc.wantState {
					t.Fatalf("state = %q, want %q", got, tc.wantState)
				}

				bytesBefore := serverReadBytes.Load()
				// Sleep past SendPingTimeout (20s): an unclosed HTTP/2 connection sends PING frames.
				time.Sleep(25 * time.Second)
				synctest.Wait()
				bytesAfter := serverReadBytes.Load()

				if delta := bytesAfter - bytesBefore; delta > 0 {
					t.Fatalf("reporter sent %d bytes (HTTP/2 PING frames) while in state %q", delta, tc.wantState)
				}
			})
		})
	}
}

func TestReportShutdownClosesIdleConnWhileServerOpen(t *testing.T) {
	var closedConns atomic.Int32
	connIdle := make(chan struct{}, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		switch st {
		case http.StateIdle:
			select {
			case connIdle <- struct{}{}:
			default:
			}
		case http.StateClosed:
			closedConns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	env := testhub.StartLocal(t)
	registered(t, env)
	webOn(t, env, srv.URL)

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.Service.Run(runCtx)
	}()
	select {
	case <-connIdle:
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("initial report connection never became idle")
	}
	// Wait until the client side has also finished postReport and recorded 204
	// so cancelling runCtx cannot abort an in-flight request instead of closing
	// an idle keep-alive connection.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && webStatus(t, env).LastReportAt == nil {
		time.Sleep(5 * time.Millisecond)
	}
	if webStatus(t, env).LastReportAt == nil {
		cancel()
		<-done
		t.Fatal("client did not finish initial report")
	}
	if closedConns.Load() != 0 {
		cancel()
		<-done
		t.Fatalf("conn closed prematurely while still running: %d", closedConns.Load())
	}
	cancel()
	<-done
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) && closedConns.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if closedConns.Load() == 0 {
		t.Fatal("idle keep-alive connection stayed open after Service.Run exited")
	}
}

// pipeListener is a net.Listener fed by net.Pipe connections so http.Server and
// http.Transport run deterministically inside a synctest bubble.
type pipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{ch: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 80} }

func (l *pipeListener) Dial(ctx context.Context) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.ch <- server:
		return client, nil
	case <-l.closed:
		client.Close()
		server.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		client.Close()
		server.Close()
		return nil, ctx.Err()
	}
}

func TestReportDeadConnectionReplacedWithin90sSynctest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ln := newPipeListener()
		var conns atomic.Int32
		var reqs atomic.Int32
		var okReqs atomic.Int32
		blackholed := make(chan struct{})
		releaseBlackhole := make(chan struct{})

		restore := localhub.SetReportTransportHook(func(tr *http.Transport) {
			tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
				conns.Add(1)
				return ln.Dial(ctx)
			}
		})
		defer restore()

		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				n := reqs.Add(1)
				if n == 2 {
					// Simulate a silently dead connection on the reused socket: never answer.
					close(blackholed)
					<-releaseBlackhole
					return
				}
				okReqs.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}),
		}
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			_ = srv.Serve(ln)
		}()

		env := testhub.StartLocal(t)
		pid := registered(t, env)
		// Use Hub's clock backed by synctest's virtual time.Now inside this bubble.
		env.Hub.Now = time.Now
		webOn(t, env, "http://127.0.0.1")

		runCtx, cancel := context.WithCancel(ctx)
		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			env.Service.Run(runCtx)
		}()
		synctest.Wait()

		if okReqs.Load() != 1 || conns.Load() != 1 {
			t.Fatalf("after startup: ok=%d conns=%d, want 1 and 1", okReqs.Load(), conns.Load())
		}

		// Trigger a change -> goes onto conn #1 which silently blackholes.
		start := time.Now()
		setStatus(t, env, pid, "busy")
		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case <-blackholed:
		default:
			t.Fatal("second report did not hit blackholed connection")
		}

		// Advance past the real 15s reportTimeout + 2s retry backoff; well under 90s,
		// the dead connection must be dropped and replaced by conn #2.
		time.Sleep(25 * time.Second)
		synctest.Wait()

		elapsed := time.Since(start)
		if okReqs.Load() < 2 || conns.Load() != 2 || elapsed >= 90*time.Second {
			t.Fatalf("recovery failed: ok=%d conns=%d elapsed=%v", okReqs.Load(), conns.Load(), elapsed)
		}
		if got := webState(t, env); got != "reporting" {
			t.Fatalf("state after replacement = %q, want reporting", got)
		}

		// Clean shutdown inside synctest bubble verifies zero leaked goroutines.
		cancel()
		close(releaseBlackhole)
		_ = srv.Close()
		_ = ln.Close()
		<-runDone
		<-srvDone
	})
}

func TestReportRunSynctestAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ln := newPipeListener()
		var gotReqs atomic.Int32
		var hangNext atomic.Bool
		hung := make(chan struct{})
		releaseHang := make(chan struct{})

		restore := localhub.SetReportTransportHook(func(tr *http.Transport) {
			tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
				return ln.Dial(ctx)
			}
		})
		defer restore()

		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				gotReqs.Add(1)
				if hangNext.Load() {
					close(hung)
					<-releaseHang
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}),
		}
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			_ = srv.Serve(ln)
		}()

		env := testhub.StartLocal(t)
		pid := registered(t, env)
		env.Hub.Now = time.Now
		webOn(t, env, "http://127.0.0.1")

		runCtx, cancel := context.WithCancel(ctx)
		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			env.Service.Run(runCtx)
		}()
		synctest.Wait()

		// Immediate startup report.
		if gotReqs.Load() != 1 {
			t.Fatalf("startup reqs = %d, want 1", gotReqs.Load())
		}

		// Keepalive fires within 30s (at 28s on a 2s tick).
		time.Sleep(28 * time.Second)
		synctest.Wait()
		if gotReqs.Load() != 2 {
			t.Fatalf("after 28s keepalive: reqs = %d, want 2", gotReqs.Load())
		}

		// Start a hanging report, then cancel Run's context: must end well within 1s.
		hangNext.Store(true)
		setStatus(t, env, pid, "busy")
		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case <-hung:
		default:
			t.Fatal("hanging request did not arrive")
		}

		cancelAt := time.Now()
		cancel()
		synctest.Wait()
		select {
		case <-runDone:
		default:
			t.Fatal("Service.Run did not exit immediately on context cancel")
		}
		if d := time.Since(cancelAt); d >= time.Second {
			t.Fatalf("shutdown took %v, want < 1s", d)
		}

		close(releaseHang)
		_ = srv.Close()
		_ = ln.Close()
		<-srvDone
	})
}

func TestReportKeepaliveTimingAndSlowPass(t *testing.T) {
	t.Run("reset drift does not overshoot 30s keepalive", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ln := newPipeListener()
			var mu sync.Mutex
			var arrivals []time.Time

			restore := localhub.SetReportTransportHook(func(tr *http.Transport) {
				tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
					return ln.Dial(ctx)
				}
			})
			defer restore()

			srv := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					mu.Lock()
					arrivals = append(arrivals, time.Now())
					mu.Unlock()
					time.Sleep(1595 * time.Millisecond)
					w.WriteHeader(http.StatusNoContent)
				}),
			}
			srvDone := make(chan struct{})
			go func() {
				defer close(srvDone)
				_ = srv.Serve(ln)
			}()
			defer func() {
				_ = srv.Close()
				_ = ln.Close()
				<-srvDone
			}()

			env := testhub.StartLocal(t)
			registered(t, env)
			start := time.Now()
			env.Hub.Now = func() time.Time {
				if time.Since(start) >= 2*time.Second {
					time.Sleep(10 * time.Millisecond)
				}
				return time.Now()
			}
			webOn(t, env, "http://127.0.0.1")

			runCtx, cancel := context.WithCancel(ctx)
			runDone := make(chan struct{})
			go func() {
				defer close(runDone)
				env.Service.Run(runCtx)
			}()
			defer func() {
				cancel()
				<-runDone
			}()
			synctest.Wait()

			time.Sleep(35 * time.Second)
			synctest.Wait()

			cancel()
			synctest.Wait()
			<-runDone

			mu.Lock()
			defer mu.Unlock()
			if len(arrivals) < 2 {
				t.Fatalf("only %d arrivals, want at least 2", len(arrivals))
			}
			if gap := arrivals[1].Sub(arrivals[0]); gap > 30*time.Second {
				t.Fatalf("keepalive gap = %v (> 30s); arrivals = %v", gap, arrivals)
			}
		})
	})

	t.Run("pass longer than 2s is not followed immediately by next pass", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ln := newPipeListener()
			var mu sync.Mutex
			var starts, ends []time.Time

			restore := localhub.SetReportTransportHook(func(tr *http.Transport) {
				tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
					return ln.Dial(ctx)
				}
			})
			defer restore()

			srv := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					s := time.Now()
					time.Sleep(2500 * time.Millisecond)
					e := time.Now()
					mu.Lock()
					starts = append(starts, s)
					ends = append(ends, e)
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
				}),
			}
			srvDone := make(chan struct{})
			go func() {
				defer close(srvDone)
				_ = srv.Serve(ln)
			}()
			defer func() {
				_ = srv.Close()
				_ = ln.Close()
				<-srvDone
			}()

			env := testhub.StartLocal(t)
			pid := registered(t, env)
			env.Hub.Now = time.Now
			webOn(t, env, "http://127.0.0.1")

			runCtx, cancel := context.WithCancel(ctx)
			runDone := make(chan struct{})
			go func() {
				defer close(runDone)
				env.Service.Run(runCtx)
			}()
			defer func() {
				cancel()
				<-runDone
			}()

			// Change status during the 2.5s first pass so the next tick has a change to send.
			time.Sleep(time.Second)
			setStatus(t, env, pid, "busy")

			// Wait until after the second pass completes (0..2.5s, 2s wait -> 4.5..7.0s).
			time.Sleep(7 * time.Second)
			synctest.Wait()

			cancel()
			synctest.Wait()
			<-runDone

			mu.Lock()
			defer mu.Unlock()
			if len(starts) < 2 {
				t.Fatalf("only %d reports arrived, want at least 2", len(starts))
			}
			if pause := starts[1].Sub(ends[0]); pause < 2*time.Second {
				t.Fatalf("next pass started %v after 2.5s pass ended, want >= 2s pause", pause)
			}
		})
	})
}

// slowList lets each list of the sessions take what d says at that time.
func slowList(env *testhub.LocalEnv, d func(since time.Duration) time.Duration) {
	start := time.Now()
	env.Hub.Now = func() time.Time {
		if pc, _, _, ok := runtime.Caller(1); ok && strings.HasSuffix(runtime.FuncForPC(pc).Name(), ".list") {
			time.Sleep(d(time.Since(start)))
		}
		return time.Now()
	}
}

// reportsTo serves the reports of the bubble with answer and returns when they came.
func reportsTo(t *testing.T, answer http.HandlerFunc) (arrivals func() []time.Duration) {
	ln, start := newPipeListener(), time.Now()
	t.Cleanup(localhub.SetReportTransportHook(func(tr *http.Transport) {
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) { return ln.Dial(ctx) }
	}))
	var mu sync.Mutex
	var came []time.Duration
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		came = append(came, time.Since(start))
		mu.Unlock()
		answer(w, r)
	})}
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); _ = ln.Close(); <-done })
	return func() []time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(came)
	}
}

// runFor runs the service for d and waits for its end.
func runFor(env *testhub.LocalEnv, d time.Duration) {
	runCtx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	env.Service.Run(runCtx)
}

func accepted(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }

// A restart shortly before the keepalive is due must not wait two more seconds.
func TestReportKeepaliveAfterARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		arrivals := reportsTo(t, accepted)
		env := testhub.StartLocal(t)
		registered(t, env)
		slowList(env, func(since time.Duration) time.Duration {
			if since >= 27*time.Second && since < 28*time.Second {
				return 25 * time.Millisecond
			}
			return 0
		})
		webOn(t, env, "http://127.0.0.1")
		runFor(env, 27990*time.Millisecond)
		runFor(env, 4*time.Second)
		got := arrivals()
		if len(got) != 2 || got[1]-got[0] > 30*time.Second {
			t.Errorf("reports at %v, want two at most 30s apart", got)
		}
	})
}

// A slow pass that ends after the keepalive was due is followed by a pause all the same.
func TestReportPauseAfterASlowPassAtTheKeepalive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		arrivals := reportsTo(t, accepted)
		env := testhub.StartLocal(t)
		registered(t, env)
		var ended time.Duration
		slowList(env, func(since time.Duration) time.Duration {
			if since < 25*time.Second || ended != 0 {
				return 0
			}
			ended = since + 3500*time.Millisecond
			return 3500 * time.Millisecond
		})
		webOn(t, env, "http://127.0.0.1")
		runFor(env, 35*time.Second)
		got := arrivals()
		if len(got) != 2 || ended < 28*time.Second || got[1]-ended < 2*time.Second {
			t.Errorf("reports at %v, slow pass until %v, want the second at least 2s after it", got, ended)
		}
	})
}

// A list that cannot be read when the keepalive is due is tried again every 2 s,
// not without a pause.
func TestReportPauseWhileTheListFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		arrivals := reportsTo(t, accepted)
		env := testhub.StartLocal(t)
		registered(t, env)
		webOn(t, env, "http://127.0.0.1")
		runFor(env, 20*time.Second)
		_, err := env.Hub.DB.Exec(`ALTER TABLE local_sessions RENAME TO gone`)
		must(t, err)
		runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		var looks atomic.Int32
		env.Hub.Now = func() time.Time {
			if looks.Add(1) > 1000 { // without a pause the bubble's time stands still
				cancel()
			}
			return time.Now()
		}
		env.Service.Run(runCtx)
		if n := looks.Load(); n > 1000 {
			t.Error("the reporter tries again without a pause")
		}
		if got := arrivals(); len(got) != 1 {
			t.Errorf("reports at %v, want only the first", got)
		}
	})
}

// The wait after a failure begins when the request has ended.
func TestReportRetryWaitsFromTheEndOfTheRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		arrivals := reportsTo(t, func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(400 * time.Millisecond)
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		env := testhub.StartLocal(t)
		defer env.Service.CloseReportIdle()
		registered(t, env)
		slowList(env, func(time.Duration) time.Duration { return 600 * time.Millisecond })
		webOn(t, env, "http://127.0.0.1")
		env.Service.ReportOnce(ctx, time.Now()) // until 1s
		time.Sleep(1900 * time.Millisecond)
		env.Service.ReportOnce(ctx, time.Now())
		if got := arrivals(); len(got) != 1 {
			t.Errorf("reports at %v, want one within 2s after the end of the first", got)
		}
		time.Sleep(100 * time.Millisecond)
		env.Service.ReportOnce(ctx, time.Now())
		if got := arrivals(); len(got) != 2 {
			t.Errorf("reports at %v, want the second 2s after the end of the first", got)
		}
	})
}

// Switched off during a slow list, the time of the last request is that of the
// empty report, not that of the start of the pass.
func TestReportGapAfterSwitchOffDuringASlowList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		arrivals := reportsTo(t, accepted)
		env := testhub.StartLocal(t)
		defer env.Service.CloseReportIdle()
		pid := registered(t, env)
		webOn(t, env, "http://127.0.0.1")
		var off bool
		slowList(env, func(since time.Duration) time.Duration {
			if since < 2*time.Second || off {
				return 0
			}
			off = true
			must(t, localconfig.Set(env.Paths.Config, "web.list", false))
			return 3 * time.Second
		})
		env.Service.ReportOnce(ctx, time.Now())
		setStatus(t, env, pid, "busy")
		time.Sleep(2 * time.Second)
		env.Service.ReportOnce(ctx, time.Now()) // the empty report goes out at 5s
		must(t, localconfig.Set(env.Paths.Config, "web.list", true))
		time.Sleep(900 * time.Millisecond)
		env.Service.ReportOnce(ctx, time.Now())
		want := []time.Duration{0, 5 * time.Second}
		if got := arrivals(); !slices.Equal(got, want) {
			t.Fatalf("reports at %v, want %v", got, want)
		}
		time.Sleep(100 * time.Millisecond)
		env.Service.ReportOnce(ctx, time.Now())
		if got := arrivals(); !slices.Equal(got, append(want, 6*time.Second)) {
			t.Fatalf("reports at %v, want another one at 6s", got)
		}
	})
}

// Nothing goes to the hub of before once host.json names another one: an HTTP/2
// connection that stays open sends a ping every 20 s.
func TestReportClosesTheConnectionToTheHubBefore(t *testing.T) {
	for _, c := range []struct {
		name   string
		during string // what changes while the first report is under way
		first  int    // the answer of the hub before
		status int    // that of the new one
	}{
		{"between two reports", "", http.StatusNoContent, http.StatusNoContent},
		{"between two reports, and the new hub is down", "", http.StatusNoContent, http.StatusServiceUnavailable},
		{"during a report", "hub", http.StatusNoContent, http.StatusNoContent},
		{"off during a report, then on for the new hub", "off", http.StatusNoContent, http.StatusNoContent},
		{"off during a report that fails, then on for the new hub", "off", http.StatusServiceUnavailable, http.StatusNoContent},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cert, pool := selfSignedReportTLS(t)
				env := testhub.StartLocal(t)
				registered(t, env)
				env.Hub.Now = time.Now
				webOn(t, env, "https://127.0.0.1:8441")
				move := func() {
					writeHostWith(t, env.Paths.Host, localapi.HostFile{HubURL: "https://127.0.0.1:8442", HostID: "host_b", Secret: "vn_host_bsecret00000000000000000000000000"}, 0o600)
				}
				type hub struct {
					raw   *pipeListener
					reads atomic.Int64
					reqs  atomic.Int32
				}
				hubs := map[string]*hub{}
				for port, answer := range map[string]http.HandlerFunc{
					"8441": func(w http.ResponseWriter, _ *http.Request) {
						switch c.during {
						case "hub":
							move()
						case "off":
							must(t, localconfig.Set(env.Paths.Config, "web.list", false))
						}
						w.WriteHeader(c.first)
					},
					"8442": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(c.status) },
				} {
					h := &hub{raw: newPipeListener()}
					hubs[port] = h
					ln := tls.NewListener(&reportCountingListener{Listener: h.raw, reads: &h.reads}, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2"}})
					srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.Copy(io.Discard, r.Body)
						h.reqs.Add(1)
						answer(w, r)
					})}
					done := make(chan struct{})
					go func() { defer close(done); _ = srv.Serve(ln) }()
					defer func() { _ = srv.Close(); _ = h.raw.Close(); <-done }()
				}
				defer localhub.SetReportTransportHook(func(tr *http.Transport) {
					tr.TLSClientConfig = &tls.Config{RootCAs: pool}
					tr.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
						_, port, _ := net.SplitHostPort(addr)
						return hubs[port].raw.Dial(ctx)
					}
				})()
				runCtx, cancel := context.WithCancel(ctx)
				done := make(chan struct{})
				go func() { defer close(done); env.Service.Run(runCtx) }()
				defer func() { cancel(); <-done }()
				synctest.Wait()
				if c.during != "hub" {
					move()
				}
				must(t, localconfig.Set(env.Paths.Config, "web.list", true))
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if before, now := hubs["8441"].reqs.Load(), hubs["8442"].reqs.Load(); before != 1 || now != 1 {
					t.Fatalf("%d reports to the hub before and %d to the new one, want 1 and 1", before, now)
				}
				read := hubs["8441"].reads.Load()
				time.Sleep(25 * time.Second)
				synctest.Wait()
				if n := hubs["8441"].reads.Load() - read; n != 0 {
					t.Errorf("the hub before got %d more bytes", n)
				}
			})
		})
	}
}

func TestReportRunRealShutdownAndDeadTCP(t *testing.T) {
	restoreTimeout := localhub.SetReportTimeout(200 * time.Millisecond)
	t.Cleanup(restoreTimeout)

	env := testhub.StartLocal(t)
	pid := registered(t, env)

	var reqs atomic.Int32
	var okReqs atomic.Int32
	firstDone := make(chan struct{})
	recovered := make(chan struct{})
	releaseStall := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch reqs.Add(1) {
		case 1:
			okReqs.Add(1)
			w.WriteHeader(http.StatusNoContent)
			close(firstDone)
		case 2:
			// Stall conn #1 until cleanup; reporter's timeout drops it and retries on conn #2.
			select {
			case <-releaseStall:
			case <-r.Context().Done():
			}
		default:
			okReqs.Add(1)
			w.WriteHeader(http.StatusNoContent)
			select {
			case <-recovered:
			default:
				close(recovered)
			}
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(releaseStall) }) // LIFO: unblocks handler before srv.Close waits

	webOn(t, env, srv.URL)
	baseGoroutines := runtime.NumGoroutine()

	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		env.Service.Run(runCtx)
	}()

	select {
	case <-firstDone:
	case <-time.After(2 * time.Second):
		cancel()
		<-runDone
		t.Fatal("real Run did not send startup report")
	}

	// Trigger a change -> hits stalled conn #1, times out, then recovers on conn #2.
	env.Clock.Advance(2 * time.Second)
	setStatus(t, env, pid, "busy")
	// Advance fake clock periodically so the 2s retry backoff elapses in real Run.
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.After(6 * time.Second)
waitRecover:
	for {
		select {
		case <-recovered:
			break waitRecover
		case <-ticker.C:
			env.Clock.Advance(time.Second)
		case <-deadline:
			cancel()
			<-runDone
			t.Fatalf("real Run did not recover from dead TCP conn (reqs=%d ok=%d)", reqs.Load(), okReqs.Load())
		}
	}

	cancelStart := time.Now()
	cancel()
	select {
	case <-runDone:
	case <-time.After(time.Second):
		t.Fatal("real Service.Run did not stop within 1s")
	}
	if time.Since(cancelStart) >= time.Second {
		t.Fatalf("real Service.Run shutdown took %v", time.Since(cancelStart))
	}
	// Give net/http idle-conn reader goroutines a moment to exit after CloseIdleConnections.
	for range 20 {
		if runtime.NumGoroutine() <= baseGoroutines+2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > baseGoroutines+4 {
		t.Fatalf("goroutine count grew from %d to %d after Run stopped", baseGoroutines, got)
	}
}

func TestReportAgainstRealMainHub(t *testing.T) {
	t.Run("enrol, state changes, switch off, and revoke", func(t *testing.T) {
		main := testhub.Start(t)
		inv, err := main.Hub.CreateHostInvite(ctx, 0)
		must(t, err)
		hostID, secret, err := main.Hub.RedeemHostInvite(ctx, inv.Token, "test-box")
		must(t, err)

		env := testhub.StartLocal(t)
		t.Cleanup(env.Service.CloseReportIdle)
		now := env.Clock.Now()
		pidA := registered(t, env)

		writeHostWith(t, env.Paths.Host, localapi.HostFile{
			HubURL: main.URL, HostID: hostID, Secret: secret,
		}, 0o600)
		must(t, localconfig.Set(env.Paths.Config, "web.list", true))

		step := func(d time.Duration) opapi.Host {
			t.Helper()
			main.Now.Advance(d)
			env.Clock.Advance(d)
			now = now.Add(d)
			env.Service.ReportOnce(ctx, now)
			h, err := main.Hub.HostByID(ctx, hostID)
			must(t, err)
			return h
		}

		// 1. Initial report: 1 idle session.
		got := step(0)
		if !got.Online || got.Total != 1 || len(got.Sessions) != 1 || got.Sessions[0].State != "idle" {
			t.Fatalf("initial host = %+v", got)
		}
		if w := webStatus(t, env); w.State != "reporting" || w.HostID != hostID || w.LastReportAt == nil {
			t.Fatalf("web status = %+v", w)
		}

		// 2. State change to working.
		setStatus(t, env, pidA, "busy")
		got = step(2 * time.Second)
		if !got.Online || got.Total != 1 || len(got.Sessions) != 1 || got.Sessions[0].State != "working" {
			t.Fatalf("working host = %+v", got)
		}

		// 3. Second session joins, then opts out.
		env.Proc(200, 1, "claude")
		env.ClaudeRow(200, idB, "waiting")
		env.Hook(200, startHook(idB))
		got = step(2 * time.Second)
		if got.Total != 2 || len(got.Sessions) != 2 {
			t.Fatalf("two sessions host = %+v", got)
		}
		must(t, env.Service.Exclude(ctx, 200, localapi.ExcludeRequest{Client: localapi.ClientClaude, SessionID: idB}))
		got = step(2 * time.Second)
		if got.Total != 1 || len(got.Sessions) != 1 || got.Sessions[0].ID != idA {
			t.Fatalf("after opt-out host = %+v", got)
		}

		// 4. Switch off sends empty report to real main hub.
		must(t, localconfig.Set(env.Paths.Config, "web.list", false))
		got = step(2 * time.Second)
		if got.Total != 0 || len(got.Sessions) != 0 || webState(t, env) != "off" {
			t.Fatalf("after switch off: host=%+v state=%q", got, webState(t, env))
		}

		// 5. Re-enable, then revoke on the real main hub -> 401 -> refused, host.json intact.
		must(t, localconfig.Set(env.Paths.Config, "web.list", true))
		_ = step(2 * time.Second)
		if webState(t, env) != "reporting" {
			t.Fatalf("state after re-enable = %q, want reporting", webState(t, env))
		}
		beforeHost := readFile(t, env.Paths.Host)
		must(t, main.Hub.RevokeHost(ctx, hostID))
		setStatus(t, env, pidA, "idle")
		main.Now.Advance(2 * time.Second)
		env.Clock.Advance(2 * time.Second)
		now = now.Add(2 * time.Second)
		env.Service.ReportOnce(ctx, now)
		if gotState := webState(t, env); gotState != "refused" {
			t.Fatalf("after revoke: state = %q, want refused", gotState)
		}
		if !bytes.Equal(beforeHost, readFile(t, env.Paths.Host)) {
			t.Fatal("host.json changed after revoke")
		}
	})

	t.Run("relocated real main hub returns 410 hub_moved", func(t *testing.T) {
		main := testhub.Start(t)
		inv, err := main.Hub.CreateHostInvite(ctx, 0)
		must(t, err)
		hostID, secret, err := main.Hub.RedeemHostInvite(ctx, inv.Token, "moved-box")
		must(t, err)
		main.Relocate(t, "https://next.example")

		env := testhub.StartLocal(t)
		t.Cleanup(env.Service.CloseReportIdle)
		registered(t, env)
		writeHostWith(t, env.Paths.Host, localapi.HostFile{
			HubURL: main.URL, HostID: hostID, Secret: secret,
		}, 0o600)
		must(t, localconfig.Set(env.Paths.Config, "web.list", true))

		now := env.Clock.Now()
		env.Service.ReportOnce(ctx, now)
		if got := webState(t, env); got != "hub_moved" {
			t.Fatalf("relocated hub: state = %q, want hub_moved", got)
		}
		// Does not retry while host.json is unchanged.
		env.Service.ReportOnce(ctx, now.Add(20*time.Minute))
		if got := webState(t, env); got != "hub_moved" {
			t.Fatalf("relocated hub after 20m: state = %q, want hub_moved", got)
		}
	})

	t.Run("200 sessions with texts at their limits accepted by real main hub", func(t *testing.T) {
		main := testhub.Start(t)
		inv, err := main.Hub.CreateHostInvite(ctx, 0)
		must(t, err)
		hostID, secret, err := main.Hub.RedeemHostInvite(ctx, inv.Token, "busy-box")
		must(t, err)

		env := testhub.StartLocal(t)
		t.Cleanup(env.Service.CloseReportIdle)
		now := env.Clock.Now()

		// Create 200 live Claude sessions with max-length titles (200 runes) and cwds (1024 bytes).
		maxTitle := strings.Repeat("é", 200) + "trimmed"
		maxCwd := "/" + strings.Repeat("a", 1050)
		maxModel := strings.Repeat("m", 220)
		for i := range 200 {
			pid := 1000 + i
			sid := fmt.Sprintf("sess-%04d-0000-4000-8000-000000000000", i)
			env.Proc(pid, 1, "claude")
			// Write row with blank name/cwd so the hook's limit-length fields survive.
			row, err := json.Marshal(map[string]any{
				"pid": pid, "sessionId": sid, "procStart": strconv.Itoa(5000 + i + 2), "status": "idle",
			})
			must(t, err)
			sessDir := filepath.Join(env.Paths.Home, ".claude/sessions")
			must(t, os.MkdirAll(sessDir, 0o700))
			must(t, os.WriteFile(filepath.Join(sessDir, strconv.Itoa(pid)+".json"), row, 0o600))

			h := startHook(sid)
			h.Title = maxTitle
			h.Cwd = maxCwd
			h.Model = maxModel
			env.Hook(pid, h)
			env.Clock.Advance(time.Millisecond)
		}

		writeHostWith(t, env.Paths.Host, localapi.HostFile{
			HubURL: main.URL, HostID: hostID, Secret: secret,
		}, 0o600)
		must(t, localconfig.Set(env.Paths.Config, "web.list", true))

		env.Service.ReportOnce(ctx, env.Clock.Now())
		if got := webState(t, env); got != "reporting" {
			t.Fatalf("200-session report state = %q, want reporting", got)
		}
		got, err := main.Hub.HostByID(ctx, hostID)
		must(t, err)
		if !got.Online || got.Total != 200 || len(got.Sessions) == 0 || len(got.Sessions) > opapi.MaxHostSessions {
			t.Fatalf("200-session host = online=%v total=%d len=%d", got.Online, got.Total, len(got.Sessions))
		}
		for i, s := range got.Sessions {
			if utf8.RuneCountInString(s.Title) > 200 || len(s.Cwd) > 1024 || utf8.RuneCountInString(s.Model) > 200 {
				t.Fatalf("session[%d] exceeded limits: title=%d cwd=%d model=%d",
					i, utf8.RuneCountInString(s.Title), len(s.Cwd), utf8.RuneCountInString(s.Model))
			}
		}
		_ = now
	})
}
