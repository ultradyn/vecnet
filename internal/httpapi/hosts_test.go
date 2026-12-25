package httpapi_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/httpapi"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/testhub"
)

// newHostInvite is POST /v1/admin/hosts/invites expecting 201.
func newHostInvite(t *testing.T, env *testhub.Env, body any) opapi.HostInvite {
	t.Helper()
	resp, raw := env.Do(env.OperatorSecret, "POST", "/v1/admin/hosts/invites", body)
	if resp.StatusCode != 201 || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("host invite = %d, Cache-Control %q", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
	var inv opapi.HostInvite
	if err := json.Unmarshal(raw, &inv); err != nil {
		t.Fatal(err)
	}
	return inv
}

// newHost invites and redeems over HTTP.
func newHost(t *testing.T, env *testhub.Env, label string) (id, secret string) {
	t.Helper()
	resp, raw := env.Do("", "POST", "/v1/hosts/enrol", map[string]string{"token": newHostInvite(t, env, nil).Token, "label": label})
	if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("host enrol = %d, Cache-Control %q", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
	var got map[string]string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !strings.HasPrefix(got["host_id"], "host_") || !strings.HasPrefix(got["secret"], "vn_host_") {
		t.Fatalf("host enrol answered %d fields, host_id %q", len(got), got["host_id"])
	}
	return got["host_id"], got["secret"]
}

func hostSecret(t *testing.T, env *testhub.Env) string {
	t.Helper()
	_, secret := newHost(t, env, "workstation")
	return secret
}

type hostList struct {
	Now   string
	Hosts []opapi.Host
}

func listHosts(t *testing.T, env *testhub.Env) hostList {
	t.Helper()
	var got hostList
	if err := json.Unmarshal(adminDo(t, env, "GET", "/v1/admin/hosts", nil, 200), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

// oneSession is a report made at now on the machine's clock.
func oneSession(now time.Time, state string) opapi.HostReport {
	return opapi.HostReport{Version: "0.4.0", Label: "workstation", Now: envelope.FormatTime(now), Total: 1, Sessions: []opapi.HostSession{{
		Key: "peer_a", Client: "claude", ID: "a", Name: "astral-golem", Title: "SECRET-TITLE", Cwd: "/secret/path",
		State: state, LastActivity: envelope.FormatTime(now.Add(-5 * time.Minute)),
	}}}
}

// routesInSource returns "METHOD /path" for every route that pattern finds in
// this package's source.
func routesInSource(t *testing.T, pattern *regexp.Regexp) map[string]bool {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	routes := map[string]bool{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range pattern.FindAllStringSubmatch(string(src), -1) {
			routes[cmp.Or(m[1], "GET")+" "+m[2]] = true
		}
	}
	return routes
}

// Every route in this package, with a real host credential.
func TestHostCredentialIsRefusedElsewhere(t *testing.T) {
	env := testhub.Start(t)
	secret := hostSecret(t, env)
	open := map[string]int{ // these ignore the bearer, or are the two host routes
		"GET /favicon.ico": 200, "GET /healthz": 200, "GET /ui": 200, "GET /ui/": 200, "GET /v1/hub/identity": 200,
		"POST /v1/enrol": 400, "POST /v1/ingress/{src_id}": 404, "POST /v1/hosts/enrol": 400, "POST /v1/hosts/report": 204}
	seen := routesInSource(t, regexp.MustCompile(`mux\.Handle(?:Func)?\("(?:([A-Z]+) )?(/[^"]*)"`))
	if len(seen) < 110 {
		t.Fatal("the pattern no longer matches the source:", len(seen))
	}
	for route := range open {
		if !seen[route] {
			t.Errorf("%s is not in the source", route)
		}
	}
	// Streams end at once, so a route that lets the credential in is reported
	// here and does not hang.
	stop := make(chan struct{})
	close(stop)
	env.Configure(func(d *httpapi.Deps) { d.Stop = stop })
	param := regexp.MustCompile(`\{[^}]*\}`)
	for route := range seen {
		method, path, _ := strings.Cut(route, " ")
		resp, body := env.Do(secret, method, param.ReplaceAllString(path, "x"), "{}")
		if want := cmp.Or(open[route], 401); resp.StatusCode != want {
			t.Errorf("%s = %d, want %d: %s", route, resp.StatusCode, want, body)
		}
	}
	// It is registered without a method, and its calls are POSTs.
	resp, body := env.Do(secret, "POST", "/mcp", "{}")
	mustErr(t, resp, body, 401, "unauthenticated")
}

func TestHostInviteRequest(t *testing.T) {
	env := testhub.Start(t)
	expires := func(after time.Duration) string { return envelope.FormatTime(env.Now.Now().Add(after)) }
	for _, tc := range []struct {
		body any
		want string
	}{{nil, expires(24 * time.Hour)}, {"{}", expires(24 * time.Hour)}, {`{"ttl_seconds":3600}`, expires(time.Hour)}} {
		inv := newHostInvite(t, env, tc.body)
		if inv.ExpiresAt != tc.want || !strings.HasPrefix(inv.Token, "vn_hostinvite_") || !strings.Contains(inv.Command, inv.Token) {
			t.Errorf("invite for %v: expires_at %s, want %s", tc.body, inv.ExpiresAt, tc.want)
		}
	}
	// The last one is an hour if the nanoseconds wrap around.
	for _, body := range []string{`{"ttl_seconds":0}`, `{"ttl_seconds":59}`, `{"ttl_seconds":604801}`, `{"ttl_seconds":18446747673}`} {
		resp, raw := env.Do(env.OperatorSecret, "POST", "/v1/admin/hosts/invites", body)
		if e := mustErr(t, resp, raw, 422, "invalid_value"); e.Error.Details["field"] != "ttl_seconds" {
			t.Errorf("%s: details %v", body, e.Error.Details)
		}
	}
	for _, body := range []string{`{"ttl_seconds":"60"}`, `{"ttl":60}`, `[]`} {
		resp, raw := env.Do(env.OperatorSecret, "POST", "/v1/admin/hosts/invites", body)
		mustErr(t, resp, raw, 400, "invalid_body")
	}
}

func TestHostEnrolRefusals(t *testing.T) {
	env := testhub.Start(t)
	token := newHostInvite(t, env, nil).Token
	enrol := func(body any, status int, code string) {
		t.Helper()
		resp, raw := env.Do("", "POST", "/v1/hosts/enrol", body)
		mustErr(t, resp, raw, status, code)
		if strings.Contains(string(raw), token) {
			t.Error("the answer repeats the invite")
		}
	}
	for _, body := range []string{"", "[]", `{"token":"` + token + `"}`, `{"label":"x"}`, `{"token":"` + token + `","label":5}`, `{"token":"` + token + `","label":"x","` + token + `":1}`} {
		enrol(body, 400, "invalid_body")
	}
	for _, label := range []string{" ", strings.Repeat("é", 101)} {
		enrol(map[string]string{"token": token, "label": label}, 422, "invalid_value")
	}
	good := map[string]string{"token": token, "label": strings.Repeat("é", 100)}
	if resp, _ := env.Do("", "POST", "/v1/hosts/enrol", good); resp.StatusCode != 200 {
		t.Fatal("a refused request spent the invite:", resp.StatusCode)
	}
	enrol(good, 401, "unauthenticated")
	token = newHostInvite(t, env, nil).Token
	env.Now.Advance(24 * time.Hour)
	enrol(map[string]string{"token": token, "label": "x"}, 410, "host_invite_expired")
}

func TestHostReadAndRevoke(t *testing.T) {
	env := testhub.Start(t)
	if raw := adminDo(t, env, "GET", "/v1/admin/hosts", nil, 200); !bytes.Contains(raw, []byte(`"hosts":[]`)) {
		t.Fatalf("no hosts: %s", raw)
	}
	id, secret := newHost(t, env, "workstation")
	path := "/v1/admin/hosts/" + id
	read := func() (now string, host opapi.Host) {
		t.Helper()
		var got struct {
			Now  string
			Host *opapi.Host
		}
		raw := adminDo(t, env, "GET", path, nil, 200)
		if err := json.Unmarshal(raw, &got); err != nil || got.Host == nil || got.Host.Sessions == nil {
			t.Fatalf("host: %v %s", err, raw)
		}
		return got.Now, *got.Host
	}
	now := envelope.FormatTime(env.Now.Now())
	if at, h := read(); at != now || h.HostID != id || h.Label != "workstation" || h.Online || h.LastSeen != nil || len(h.Sessions) != 0 {
		t.Fatalf("before a report: %s %+v", at, h)
	}
	if resp, raw := env.Do(secret, "POST", "/v1/hosts/report", oneSession(env.Now.Now(), "working")); resp.StatusCode != 204 || len(raw) != 0 {
		t.Fatalf("report = %d %s", resp.StatusCode, raw)
	}
	if _, h := read(); !h.Online || h.ReceivedAt == nil || *h.ReceivedAt != now || h.Version != "0.4.0" || h.Total != 1 ||
		len(h.Sessions) != 1 || h.Sessions[0].Title != "SECRET-TITLE" || h.Sessions[0].Cwd != "/secret/path" {
		t.Fatalf("after a report: %+v", h)
	}

	adminDo(t, env, "DELETE", path, nil, 204)
	for _, method := range []string{"GET", "DELETE"} {
		resp, raw := env.Do(env.OperatorSecret, method, path, nil)
		mustErr(t, resp, raw, 404, "unknown_host")
	}
	if got := listHosts(t, env); len(got.Hosts) != 0 {
		t.Fatalf("a revoked host is listed: %+v", got)
	}
	resp, raw := env.Do(secret, "POST", "/v1/hosts/report", "{}")
	mustErr(t, resp, raw, 401, "unauthenticated")
}

// The list goes out host by host, because all reports together can be too large
// for the hub's memory, and < > & take one byte each.
func TestHostListIsWrittenHostByHost(t *testing.T) {
	env := testhub.Start(t)
	const title = `a < b && c > "d"`
	for _, label := range []string{"a", "b", "c"} {
		_, secret := newHost(t, env, label)
		report := oneSession(env.Now.Now(), "idle")
		report.Label, report.Sessions[0].Title = label, title
		if resp, raw := env.Do(secret, "POST", "/v1/hosts/report", report); resp.StatusCode != 204 {
			t.Fatalf("report = %d %s", resp.StatusCode, raw)
		}
	}
	raw := adminDo(t, env, "GET", "/v1/admin/hosts", nil, 200)
	if n := bytes.Count(raw, []byte(`a < b && c > \"d\"`)); n != 3 {
		t.Errorf("%d of 3 titles are as they were sent: %s", n, raw)
	}
	got := listHosts(t, env)
	if len(got.Hosts) != 3 || got.Now != envelope.FormatTime(env.Now.Now()) {
		t.Fatalf("list: %+v", got)
	}
	for i, h := range got.Hosts {
		if h.Label != string(rune('a'+i)) || len(h.Sessions) != 1 || h.Sessions[0].Title != title {
			t.Errorf("host %d: %+v", i, h)
		}
	}

	r := httptest.NewRequest("GET", "/v1/admin/hosts", nil)
	r.Header.Set("Authorization", "Bearer "+env.OperatorSecret)
	w := &writeSizes{ResponseRecorder: httptest.NewRecorder()}
	httpapi.New(httpapi.Deps{Hub: env.Hub}).ServeHTTP(w, r)
	if !bytes.Equal(w.Body.Bytes(), raw) || len(w.sizes) == 0 || slices.Max(w.sizes) > len(raw)/2 {
		t.Errorf("writes of %d bytes, %d in all, want %d", w.sizes, w.Body.Len(), len(raw))
	}
	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}
}

// A list that cannot be read is an error, never a list without hosts.
func TestHostListFailureIsNoEmptyList(t *testing.T) {
	env := testhub.Start(t)
	if _, err := env.Hub.DB.Exec(`ALTER TABLE hosts RENAME TO hosts_away`); err != nil {
		t.Fatal(err)
	}
	resp, raw := env.Do(env.OperatorSecret, "GET", "/v1/admin/hosts", nil)
	mustErr(t, resp, raw, 500, "internal")
}

type writeSizes struct {
	*httptest.ResponseRecorder
	sizes []int
}

func (w *writeSizes) Write(p []byte) (int, error) {
	w.sizes = append(w.sizes, len(p))
	return w.ResponseRecorder.Write(p)
}

// The page keeps the answer with the later now, so an answer must not claim a
// time after the one its hosts were read at.
func TestHostAnswersAreStampedBeforeTheRead(t *testing.T) {
	env := testhub.Start(t)
	id, _ := newHost(t, env, "workstation")
	var last atomic.Value
	env.Hub.Now = func() time.Time {
		env.Now.Advance(time.Millisecond)
		now := env.Now.Now()
		last.Store(envelope.FormatTime(now))
		return now
	}
	for _, path := range []string{"/v1/admin/hosts", "/v1/admin/hosts/" + id} {
		var got struct{ Now string }
		if err := json.Unmarshal(adminDo(t, env, "GET", path, nil, 200), &got); err != nil {
			t.Fatal(err)
		}
		if read := last.Load().(string); got.Now == "" || got.Now >= read {
			t.Errorf("%s: now %s, hosts read at %s", path, got.Now, read)
		}
	}
}

func TestHostReportFromNewerMachine(t *testing.T) {
	env := testhub.Start(t)
	secret := hostSecret(t, env)
	now := envelope.FormatTime(env.Now.Now())
	resp, body := env.Do(secret, "POST", "/v1/hosts/report", `{"version":"9.0.0","label":"w","now":"`+now+`","total":1,"uptime":5,
		"sessions":[{"key":"k","client":"newclient","id":"i","state":"paused","cost":1}]}`)
	if resp.StatusCode != 204 {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	got := listHosts(t, env)
	if got.Now != now || len(got.Hosts) != 1 || got.Hosts[0].Sessions[0].State != "" || got.Hosts[0].Sessions[0].Client != "newclient" {
		t.Fatal(got)
	}
}

func TestHostReportRefusals(t *testing.T) {
	env := testhub.Start(t)
	secret := hostSecret(t, env)
	_, peerSecret := env.NewPeer("session", "reader")
	_, principalSecret := env.NewPrincipal("reader principal")
	for _, bearer := range []string{"", "vn_host_junk", env.OperatorSecret, peerSecret, principalSecret} {
		resp, body := env.Do(bearer, "POST", "/v1/hosts/report", "{}")
		mustErr(t, resp, body, 401, "unauthenticated")
	}
	large := `{"version":"` + strings.Repeat("v", 256<<10) + `"}`
	for _, tc := range []struct {
		body   any
		status int
		code   string
	}{
		{"[]", 400, "invalid_body"},
		{"null", 400, "invalid_body"},
		{"", 400, "invalid_body"},
		{"{}{}", 400, "invalid_body"},
		{opapi.HostReport{Sessions: make([]opapi.HostSession, 201)}, 422, "invalid_value"},
		{large, 413, "payload_too_large"},
		{io.MultiReader(strings.NewReader(large)), 413, "payload_too_large"}, // sent without a Content-Length
	} {
		env.Now.Advance(time.Second)
		resp, body := env.Do(secret, "POST", "/v1/hosts/report", tc.body)
		mustErr(t, resp, body, tc.status, tc.code)
	}
	// Only POST is public; without a bearer every other method is 401.
	for _, path := range []string{"/v1/hosts/enrol", "/v1/hosts/report"} {
		resp, body := env.Do("", "GET", path, nil)
		mustErr(t, resp, body, 401, "unauthenticated")
	}
}

// A session of three bytes takes 160 in memory, so the sessions of a report
// within the size limit must be counted before they are decoded.
func TestHostReportTooManySessionsIsCheap(t *testing.T) {
	env := testhub.Start(t)
	secret := hostSecret(t, env)
	list := "[" + strings.Repeat("{},", (opapi.MaxHostReport-64)/3) + "{}]"
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"one list", `{"sessions":` + list + `}`, 422},
		{"hidden by a second list", `{"sessions":` + list + `,"sessions":[]}`, 204}, // the last one counts
	} {
		env.Now.Advance(time.Second)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		resp, body := env.Do(secret, "POST", "/v1/hosts/report", tc.body)
		runtime.ReadMemStats(&after)
		if resp.StatusCode != tc.status {
			t.Errorf("%s: %d, want %d: %s", tc.name, resp.StatusCode, tc.status, body)
		} else if tc.status == 422 {
			if e := mustErr(t, resp, body, 422, "invalid_value"); e.Error.Details["field"] != "sessions" {
				t.Errorf("%s: details %v", tc.name, e.Error.Details)
			}
		}
		if n := (after.TotalAlloc - before.TotalAlloc) >> 20; n > 18 { // 11 as it is, 24 when all are decoded after the count
			t.Errorf("%s: the report allocated %d MB", tc.name, n)
		}
	}
}

func TestHostReportRate(t *testing.T) { // a second host, other, is not affected
	env := testhub.Start(t)
	secret, other := hostSecret(t, env), hostSecret(t, env)
	report := func(bearer, state string) (*http.Response, []byte) {
		return env.Do(bearer, "POST", "/v1/hosts/report", oneSession(env.Now.Now(), state))
	}
	sub := env.Hub.Activity.Subscribe(t.Context())
	if resp, body := report(secret, "idle"); resp.StatusCode != 204 {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	for range 100 {
		resp, body := report(secret, "working")
		if e := mustErr(t, resp, body, 429, "rate_limited"); e.Error.Details["retry_after_seconds"] != 1.0 || resp.Header.Get("Retry-After") != "1" {
			t.Fatalf("Retry-After %q: %s", resp.Header.Get("Retry-After"), body)
		}
	}
	resp, body := env.Do(secret, "POST", "/v1/hosts/report", "[]") // refused before its body is read
	mustErr(t, resp, body, 429, "rate_limited")
	if got := listHosts(t, env).Hosts[0].Sessions; len(got) != 1 || got[0].State != "idle" || len(sub.C) != 1 {
		t.Fatal("a refused report must change and publish nothing:", got, len(sub.C))
	}
	if resp, _ := report(other, "idle"); resp.StatusCode != 204 {
		t.Fatal(resp.StatusCode)
	}
	env.Now.Advance(time.Second)
	if resp, _ := report(secret, "working"); resp.StatusCode != 204 {
		t.Fatal(resp.StatusCode)
	}
}

// The credential is good when the request starts and revoked before its body
// has arrived.
func TestHostRevokedDuringReport(t *testing.T) {
	env := testhub.Start(t)
	id, secret := newHost(t, env, "workstation")
	accepted := make(chan struct{})
	var once sync.Once
	env.Hub.Now = func() time.Time { once.Do(func() { close(accepted) }); return env.Now.Now() } // first read by the rate check
	body, w := io.Pipe()
	revoked := make(chan error, 1)
	go func() {
		defer w.Close()
		_, _ = io.WriteString(w, "{") // the headers leave with the first bytes
		select {
		case <-accepted:
		case <-time.After(30 * time.Second):
			t.Error("the credential was not checked before the body was read")
		}
		revoked <- env.Hub.RevokeHost(context.Background(), id)
		_, _ = io.WriteString(w, "}")
	}()
	resp, raw := env.Do(secret, "POST", "/v1/hosts/report", body)
	mustErr(t, resp, raw, 401, "unauthenticated")
	if err := <-revoked; err != nil {
		t.Fatal(err)
	}
}

func TestHostLimiter(t *testing.T) {
	env := testhub.Start(t)
	secret := hostSecret(t, env)
	limited(env, 2, false) // two tokens
	junk := func() (*http.Response, []byte) {
		return env.Do("", "POST", "/v1/hosts/enrol", `{"token":"vn_hostinvite_junk","label":"x"}`)
	}
	for range 2 {
		resp, body := junk()
		mustErr(t, resp, body, 401, "unauthenticated")
	}
	resp, _ := junk()
	want429(t, resp, "third junk invite")
	resp, body := env.Do("", "POST", "/v1/hosts/report", "{}")
	mustErr(t, resp, body, 429, "client_rate_limited")
	if resp, _ := env.Do(secret, "POST", "/v1/hosts/report", "{}"); resp.StatusCode != 204 {
		t.Fatal("a good host was limited:", resp.StatusCode)
	}
}

// Only a refused credential costs a token on the report route.
func TestHostReportFailureCostsToken(t *testing.T) {
	env := testhub.Start(t)
	secret := hostSecret(t, env)
	lim := limited(env, 1, false)
	for _, want := range []int{204, 429} { // the second is too fast
		if resp, _ := env.Do(secret, "POST", "/v1/hosts/report", "{}"); resp.StatusCode != want {
			t.Fatalf("report = %d, want %d", resp.StatusCode, want)
		}
	}
	if ok, _ := lim.Check("127.0.0.1"); !ok {
		t.Fatal("a good host spent a token")
	}
	resp, body := env.Do("vn_host_junk", "POST", "/v1/hosts/report", "{}")
	mustErr(t, resp, body, 401, "unauthenticated")
	if ok, _ := lim.Check("127.0.0.1"); ok {
		t.Fatal("a refused credential cost nothing")
	}
}

// The feed names the host that changed and says nothing else of it.
func TestHostActivityFrame(t *testing.T) {
	env := testhub.Start(t)
	id, secret := newHost(t, env, "workstation")
	s := (&sseStream{resp: openActivity(t, env, env.OperatorSecret), frames: make(chan sseFrame, 64)}).start()
	for s.next(t, 10*time.Second).Event != "ready" {
	}
	if resp, raw := env.Do(secret, "POST", "/v1/hosts/report", oneSession(env.Now.Now(), "idle")); resp.StatusCode != 204 {
		t.Fatalf("report = %d %s", resp.StatusCode, raw)
	}
	want := `{"host_id":"` + id + `","at":"` + envelope.FormatTime(env.Now.Now()) + `"}`
	if f := s.nextEvent(t, 10*time.Second); f.Event != "host" || f.Data != want || f.HasID {
		t.Fatalf("frame %+v, want event: host with %s and no id", f, want)
	}
}

// Titles and paths reach the operator's answers and nothing else.
func TestHostReportTextStaysPrivate(t *testing.T) {
	env := testhub.Start(t)
	secret := hostSecret(t, env)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	many := oneSession(env.Now.Now(), "idle")
	for len(many.Sessions) < 201 {
		many.Sessions = append(many.Sessions, many.Sessions[0])
	}
	for _, tc := range []struct {
		body   any
		status int
	}{
		{oneSession(env.Now.Now(), "idle"), 204},
		{many, 422},
		{`{"sessions":[{"title":"SECRET-TITLE","cwd":"/secret/path","unnamed":"SECRET-TITLE"}]}`, 400},
		{`{"total":"SECRET-TITLE"}`, 400},
		{`{"sessions":[{"title":"SECRET-TITLE","cwd":"/secret/path"`, 400},
		{`"SECRET-TITLE"`, 400},
	} {
		env.Now.Advance(time.Second)
		resp, raw := env.Do(secret, "POST", "/v1/hosts/report", tc.body)
		if resp.StatusCode != tc.status || bytes.Contains(raw, []byte("SECRET-TITLE")) || bytes.Contains(raw, []byte("/secret/path")) {
			t.Errorf("report = %d, want %d: %s", resp.StatusCode, tc.status, raw)
		}
	}
	audited := string(adminDo(t, env, "GET", "/v1/admin/audit", nil, 200))
	if !strings.Contains(audited, "host_enrol") {
		t.Fatalf("audit: %s", audited)
	}
	for name, text := range map[string]string{"log": logs.String(), "audit": audited} {
		if strings.Contains(text, "SECRET-TITLE") || strings.Contains(text, "/secret/path") || strings.Contains(text, secret) {
			t.Errorf("the %s holds a report's text or its credential: %s", name, text)
		}
	}
}
