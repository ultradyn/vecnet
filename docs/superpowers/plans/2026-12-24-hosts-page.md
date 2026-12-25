# Hosts Page Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** The main hub's web UI shows each machine whose owner turned reporting on, and the agent sessions on it, including sessions that no hook has reported.

**Architecture:** The main hub gets host invites, a separate host credential, an in-memory snapshot per host, and an operator-only Hosts page. On the machine, the local hub (stage 1) gets a process scan and a reporter that posts a snapshot while `web.list` is true. Part A (main hub, tasks 1 to 7) is merged and deployed before Part B (machine, tasks 8 to 12) is released.

**Tech Stack:** Go 1.26, SQLite (`modernc.org/sqlite`), plain JavaScript modules, `node:test`, Playwright screen scripts.

**Spec:** `docs/superpowers/specs/2026-12-24-local-sessions-design.md`: section 7, the scan in 4.2, and their lines in 9, 11 and 12.

**Contract:** `docs/superpowers/specs/2026-12-24-local-sessions-interfaces.md`, which stage 1 adds: section 6 for the host endpoints, 7.3 and 10.5 for the scan.

## Global Constraints

- Report: a full snapshot on change, at most every **2 seconds** and at least every **30 seconds**. A new last-activity time alone is not a change.
- At most **200 sessions** and **256 KiB**, cut to the most recently active; the page says so.
- The main hub takes at most **one report per host per second**, whatever the machine sends.
- Host offline and its list dropped after **90 seconds** without a report. Last-seen saved at most **once a minute**. Snapshots live in memory only; no history.
- Scan: ignore excluded processes and any session first seen less than **30 seconds** ago. Never change an id.
- `web.list` is `false` unless `--web` sets it. Only the local hub reads it. Turning it off sends **one empty report**, then nothing.
- A report holds no message text, prompt text, transcript content, command lines or environment.
- A host credential can only post its own host's report. Every other endpoint that needs a credential answers **401**.
- Nothing on the page acts on a host or session. Titles and paths are rendered as text.
- Linux only on the machine side. `cmd/vecnet` must not import `internal/hub`, `internal/localhub` or `internal/agystate`, nor `internal/store` directly.
- Commands run through `scripts/bb/bin/build2`, written `build2` below, with `-p 2` for Go and `--test-concurrency=2` for node.
- Local-hub tests use `testhub.StartLocal` (stage 1) and its fake process tree, never the real `/proc`. Real-client tests run only in stage 1's lab, `scripts/e2e/local_lab.py`: isolated `HOME`, no session bus, stub models, own process namespace and a private tmux socket.

Test code below omits imports, helper bodies and repeated error checks. `must(t, err)` fails the test on an error. `wantAPI(t, err, status, code)` checks an `*hub.APIError`.

## Review Focus

| # | What can go wrong | Pinned by |
|---|---|---|
| 1 | A session started with `VECNET_LOCAL=0` before `enable` has run no hook, so nothing recorded its exclusion, and the scan lists and reports it | Task 8 `TestScanListsOnlyWhatItMay`, Task 12 |
| 2 | The scan sees every process of the OS user, so a hub in a test or second `HOME` lists, and reports, sessions that belong to another one | Task 8 `TestScanListsOnlyWhatItMay`, Task 12 |
| 3 | Versions differ: a newer machine sends a field or state the hub does not know, or an older hub answers 401 and the machine throws away a good credential | Task 4 `TestHostReportFromNewerMachine`, Task 10 `TestReportFailures` |
| 4 | Wrong times and stale data: the machine's clock is hours off, a session idle for days looks active because the scan just found it, or a slow list answer overwrites a newer host answer | Task 3 `TestHostTimesUseTheHubClock`, Task 8 `TestScanListsOnlyWhatItMay`, Task 6 `an older answer never replaces a newer one` |
| 5 | A child disappears from the page because its parent was cut from the list, or two rows name each other as parent | Task 6 `every session shows exactly once` |

## Part A: main hub

### Task 1: Host ids, tables and wire types

**Files:** create `internal/store/migrations/0044_hosts.sql`, `internal/opapi/hosts.go`, `internal/opapi/hosts_test.go`; modify `internal/ids/ids.go` (constants and `known`); test `internal/ids/ids_test.go`.

**Interfaces**
- Consumes: migration `0043` from stage 1. Numbers must be contiguous: take the next free one at merge.
- Produces: `ids.Host Prefix = "host"`, and in `internal/opapi` the only definition of these:

```go
const (
	MaxHostSessions = 200
	MaxHostReport   = 256 << 10 // bytes of JSON
	MaxHostLabel    = 100       // characters
)

type HostReport struct {
	Version  string        `json:"version"`
	Label    string        `json:"label"`
	Now      string        `json:"now"`   // the machine's clock
	Total    int           `json:"total"` // sessions before cutting
	Sessions []HostSession `json:"sessions"`
}
type HostSession struct {
	Key          string  `json:"key"` // local peer id; unique where a client's id is not
	Client       string  `json:"client"`
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Unnamed      bool    `json:"unnamed"`
	Title        string  `json:"title"`
	Cwd          string  `json:"cwd"`
	Model        string  `json:"model"`
	State        string  `json:"state"` // working, idle, waiting, not_running or ""
	LastActivity string  `json:"last_activity"`
	Parent       *string `json:"parent"` // another session's key
}
type Host struct {
	HostID     string        `json:"host_id"`
	Label      string        `json:"label"`
	Online     bool          `json:"online"`
	CreatedAt  string        `json:"created_at"`
	LastSeen   *string       `json:"last_seen"`
	ReceivedAt *string       `json:"received_at"` // null when offline
	Version    string        `json:"version"`
	Total      int           `json:"total"`
	Sessions   []HostSession `json:"sessions"` // never null
}
type HostInvite struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
	Command   string `json:"command"`
}

func (r *HostReport) Clip() // applies the length limits; the machine and the hub both call it
```

`Clip`: label to 100 characters, title and every other string to 200 characters, `cwd` to 1,024 **bytes** at a character boundary, an unknown state to `""`, `Total` to at least `len(Sessions)`, nil `Sessions` to an empty slice. It does not drop sessions.

- [ ] **Step 1: Write the failing tests**

```go
func TestHostID(t *testing.T) { // internal/ids
	if id := ids.New(ids.Host); !strings.HasPrefix(id, "host_") || !ids.Is(ids.Host, id) { t.Fatal(id) }
}

func TestHostReportClip(t *testing.T) { // internal/opapi
	r := opapi.HostReport{Label: strings.Repeat("l", 150), Version: strings.Repeat("v", 300), Sessions: []opapi.HostSession{
		{Title: strings.Repeat("é", 300), Cwd: strings.Repeat("€", 400), State: "dreaming"}, {State: "waiting"}}}
	r.Clip()
	s := r.Sessions[0]
	got := []any{len(r.Label), len(r.Version), r.Total, utf8.RuneCountInString(s.Title), len(s.Cwd), s.State, r.Sessions[1].State}
	if want := []any{100, 200, 2, 200, 1023, "", "waiting"}; !slices.Equal(got, want) { t.Fatal(got) } // € is 3 bytes
	var empty opapi.HostReport
	if empty.Clip(); empty.Sessions == nil { t.Fatal("nil sessions") }
}
```
- [ ] **Step 2: See them fail.** `build2 go test -p 2 -run 'TestHostID|TestHostReportClip' ./internal/ids/ ./internal/opapi/`. Expected: `undefined: ids.Host`, `undefined: opapi.HostReport`.
- [ ] **Step 3: Implement.** The migration is the SQL of the contract's section 4.2, unchanged.
- [ ] **Step 4: See them pass**, then `build2 go test -p 2 -run 'Migration' ./internal/store/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(hub): host ids, tables and report types`.

### Task 2: Invite, redeem, authenticate, revoke

**Files:** create `internal/hub/hosts.go`, `internal/hub/hosts_test.go`.

**Interfaces**
- Consumes: Task 1; `auth.NewSecret`, `auth.HashSecret`, `auth.ErrUnauthenticated`, `auth.DefaultEnrolTTL`, `auth.MaxEnrolTTL`, `MinEnrolTTL`, `audit.Record`.
- Produces:

```go
func (h *Hub) CreateHostInvite(ctx context.Context, ttl time.Duration) (opapi.HostInvite, error) // 0 means 24 h
func (h *Hub) RedeemHostInvite(ctx context.Context, token, label string) (hostID, secret string, err error)
func (h *Hub) AuthenticateHost(ctx context.Context, bearer string) (hostID string, err error)
func (h *Hub) RevokeHost(ctx context.Context, hostID string) error
```

Rules
- Secret kinds are `hostinvite` and `host`. Only hashes are stored.
- `Command` is built here and nowhere else: `printf %s '<token>' | vecnet local enable --web --hub <Cfg.PublicURL> --token - --write`.
- A ttl outside 60 s to 7 days is 422 `invalid_value` with `details.field` = `ttl_seconds`. `checkEnrolTTL` names another field, so do not reuse it.
- Redeem trims the label and refuses an empty one or one over 100 characters (422 `invalid_value`, field `label`) before spending the invite. Unknown or used is `auth.ErrUnauthenticated`; unused but expired is 410 `host_invite_expired`.
- Redeem reads the invite **before** opening a write transaction, as `Hub.Enrol` does, then spends it with `UPDATE … WHERE token_hash = ? AND used_at IS NULL` and requires one changed row.
- `AuthenticateHost` reads only `hosts`, with `revoked_at IS NULL`. Do not touch `credentials` or `Resolver.Resolve`.
- Audit: `host_invite` (actor `operator`, no target), `host_enrol` (actor and target the host id, detail `label`), `host_revoke` (actor `operator`, target the host id). An unknown or already revoked id is 404 `unknown_host`.

- [ ] **Step 1: Write the failing tests**

```go
func TestHostInviteIsSpentOnce(t *testing.T) {
	inv, err := env.Hub.CreateHostInvite(ctx, 0); must(t, err)
	if inv.ExpiresAt != envelope.FormatTime(env.Now.Now().Add(24*time.Hour)) || !strings.HasPrefix(inv.Token, "vn_hostinvite_") ||
		inv.Command != "printf %s '"+inv.Token+"' | vecnet local enable --web --hub "+env.URL+" --token - --write" { t.Fatal(inv.Command) }
	_, _, err = env.Hub.RedeemHostInvite(ctx, inv.Token, "  "); wantAPI(t, err, 422, "invalid_value") // the invite is still good
	id, secret, err := env.Hub.RedeemHostInvite(ctx, inv.Token, "workstation"); must(t, err)
	if !ids.Is(ids.Host, id) || !strings.HasPrefix(secret, "vn_host_") { t.Fatal(id) }
	if _, _, err := env.Hub.RedeemHostInvite(ctx, inv.Token, "workstation"); !errors.Is(err, auth.ErrUnauthenticated) { t.Fatal(err) }
	if got, err := env.Hub.AuthenticateHost(ctx, secret); err != nil || got != id { t.Fatal(got, err) }
	must(t, env.Hub.RevokeHost(ctx, id))
	if _, err := env.Hub.AuthenticateHost(ctx, secret); !errors.Is(err, auth.ErrUnauthenticated) { t.Fatal(err) }
	wantAPI(t, env.Hub.RevokeHost(ctx, id), 404, "unknown_host")
}

func TestHostInviteLimits(t *testing.T) {
	for _, ttl := range []time.Duration{59 * time.Second, 7*24*time.Hour + time.Second} {
		_, err := env.Hub.CreateHostInvite(ctx, ttl); wantAPI(t, err, 422, "invalid_value")
	}
	inv, _ := env.Hub.CreateHostInvite(ctx, time.Minute)
	_, _, err := env.Hub.RedeemHostInvite(ctx, inv.Token, strings.Repeat("x", 101)); wantAPI(t, err, 422, "invalid_value")
	env.Now.Advance(time.Minute)
	_, _, err = env.Hub.RedeemHostInvite(ctx, inv.Token, "late"); wantAPI(t, err, 410, "host_invite_expired")
}
```
- [ ] **Step 2: See them fail.** `build2 go test -p 2 -run 'TestHostInvite' ./internal/hub/`. Expected: `env.Hub.CreateHostInvite undefined`.
- [ ] **Step 3: Implement** the four methods.
- [ ] **Step 4: See them pass** with the same command.
- [ ] **Step 5: Commit** `feat(hub): host invites and credentials`.

### Task 3: Reports, snapshots and going offline

**Files:** modify `internal/hub/hosts.go`, `hub.go` (field `hosts hostTable` on `Hub`; the zero value is ready), `activity.go`, `tickers.go` (`Tick` calls `h.sweepHosts(now)` first, because later steps wait on the database); test `internal/hub/hosts_test.go`.

**Interfaces**
- Consumes: Tasks 1 and 2, `ActivityFeed.Publish`.
- Produces: `ActivityEvent.HostID string` with `json:"host_id,omitempty"`, declared before `At`, because Go writes fields in that order; `ThreadID` gains `omitempty` (every existing publisher sets it, so no existing frame changes); and

```go
const hostOfflineAfter, hostSaveEvery = 90 * time.Second, time.Minute

func (h *Hub) TakeHostReport(hostID string) error // nil, or 429 rate_limited
func (h *Hub) ReportHost(ctx context.Context, hostID string, r opapi.HostReport) error
func (h *Hub) Hosts(ctx context.Context) ([]opapi.Host, error) // by label, then id; revoked left out
func (h *Hub) HostByID(ctx context.Context, hostID string) (opapi.Host, error) // 404 unknown_host
func (h *Hub) sweepHosts(now time.Time)
```

Rules
- `TakeHostReport` allows one report per host per second on the hub's clock. A faster one is 429 `rate_limited` with `details.retry_after_seconds` 1. It is a method of its own so that the handler can call it before it reads the body.
- More than 200 sessions is 422 `invalid_value`, field `sessions`. Otherwise `Clip`, then replace the snapshot.
- Shift every `last_activity` by hub time minus the report's `now`, and never past the time of receipt. An unreadable `now` shifts nothing. An unreadable `last_activity` becomes `""`.
- Publish `{Type: "host", HostID, At}` when anything except times changed (including the first report after being offline), when the sweep drops a snapshot, and on revoke. Never on a times-only report: the queue is shared with thread activity and holds 64 entries.
- Save `label` and `last_seen` together, at most once a minute per host. Mark it saved under the table's lock, write after releasing the lock, and only log a failure. An empty reported label keeps the stored one.
- `Online`, `Sessions` and `ReceivedAt` are computed at read time, so a host is offline at exactly 90 s even if the sweep has not run. `LastSeen` is the later of the row and the snapshot.
- `RevokeHost` also drops the snapshot.

- [ ] **Step 1: Write the failing tests.** `newHost(t, env, label)` invites and redeems. `oneSession(now, state)` is a report with one session: title `SECRET-TITLE`, cwd `/secret/path`, last activity `now` minus 5 minutes.

```go
func TestHostGoesOffline(t *testing.T) {
	a, _ := newHost(t, env, "same")
	b, _ := newHost(t, env, "same") // two machines with one name stay separate
	must(t, env.Hub.ReportHost(ctx, a, oneSession(env.Now.Now(), "idle")))
	if all, err := env.Hub.Hosts(ctx); err != nil || len(all) != 2 || a == b { t.Fatal(all, err) }
	env.Now.Advance(89 * time.Second)
	if h, _ := env.Hub.HostByID(ctx, a); !h.Online || len(h.Sessions) != 1 || h.ReceivedAt == nil { t.Fatal(h) }
	env.Now.Advance(time.Second)
	if h, _ := env.Hub.HostByID(ctx, a); h.Online || h.Sessions == nil || len(h.Sessions) != 0 || h.ReceivedAt != nil || h.LastSeen == nil { t.Fatal(h) }
}

func TestHostTimesUseTheHubClock(t *testing.T) {
	hubNow := env.Now.Now()
	r := oneSession(hubNow.Add(3*time.Hour), "idle") // the machine's clock is 3 hours fast
	future := r.Sessions[0]
	future.Key, future.LastActivity = "future", envelope.FormatTime(hubNow.Add(9*time.Hour))
	r.Sessions = append(r.Sessions, future)
	must(t, env.Hub.ReportHost(ctx, id, r))
	h, _ := env.Hub.HostByID(ctx, id)
	if got := h.Sessions[0].LastActivity; got != envelope.FormatTime(hubNow.Add(-5*time.Minute)) { t.Fatal(got) }
	if got := h.Sessions[1].LastActivity; got != envelope.FormatTime(hubNow) { t.Fatal(got) }
}

func TestHostActivityOnlyOnChange(t *testing.T) {
	sub := env.Hub.Activity.Subscribe(t.Context())
	want := func(step string, n int) {
		if len(sub.C) != n { t.Fatal(step, len(sub.C), "want", n) }
		for range n {
			ev := <-sub.C
			if raw, _ := json.Marshal(ev); ev.Type != "host" || string(raw) != `{"host_id":"`+id+`","at":"`+ev.At+`"}` { t.Fatal(step, string(raw)) }
		}
	}
	report := func(state string) { must(t, env.Hub.ReportHost(ctx, id, oneSession(env.Now.Now(), state))) }
	report("idle");                            want("first report", 1)
	env.Now.Advance(30 * time.Second)
	report("idle");                            want("times only", 0)
	report("working");                         want("state", 1)
	env.Now.Advance(90 * time.Second)
	env.Hub.Tick(ctx, false); env.Hub.Tick(ctx, false); want("offline, once", 1)
	must(t, env.Hub.RevokeHost(ctx, id));      want("revoke", 1)
}

func TestHostDatabaseRow(t *testing.T) {
	start := env.Now.Now()
	for _, tc := range []struct{ after, saved time.Duration }{{0, 0}, {59 * time.Second, 0}, {time.Minute, time.Minute}} {
		env.Now.Advance(start.Add(tc.after).Sub(env.Now.Now()))
		must(t, env.Hub.ReportHost(ctx, id, oneSession(env.Now.Now(), "idle")))
		if seen := lastSeenColumn(t, env, id); seen != envelope.FormatTime(start.Add(tc.saved)) { t.Fatal(tc.after, seen) }
	}
	raw := vacuumedCopy(t, env) // VACUUM INTO a temporary file, then read it
	if len(raw) == 0 || bytes.Contains(raw, []byte("SECRET-TITLE")) || bytes.Contains(raw, []byte("/secret/path")) { t.Fatal("reached the database") }
}
```
- [ ] **Step 2: See them fail.** `build2 go test -p 2 -run 'TestHost' ./internal/hub/`. Expected: `env.Hub.ReportHost undefined`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: See them pass**, then `build2 go test -p 2 -run 'TestActivity' ./internal/hub/ ./internal/httpapi/`: PASS, so thread frames are unchanged.
- [ ] **Step 5: Commit** `feat(hub): host snapshots in memory, offline after 90 seconds`.

### Task 4: HTTP routes and the credential boundary

**Files:** create `internal/httpapi/hosts.go`, `hosts_test.go`; modify `internal/httpapi/server.go` (`routes` calls `s.hostRoutes(mux)`), `middleware.go` (`isPublic`), `ratelimit.go` (`classify`, `throttle`), `docs/PROTOCOL.md`; test also `op_test.go`, `relocated_test.go`, `deploy_audit_test.go`.

**Interfaces**
- Consumes: Tasks 2 and 3.
- Produces:

| Route | Credential | Success | Errors |
|---|---|---|---|
| `POST /v1/hosts/enrol` `{"token","label"}`, strict | the token | 200 `{"host_id","secret"}`, `Cache-Control: no-store` | 401 `unauthenticated`, 410 `host_invite_expired`, 422 `invalid_value` |
| `POST /v1/hosts/report` `HostReport`, unknown fields ignored | `Bearer vn_host_…` | 204 | 401, 429 `rate_limited`, 400 `invalid_body`, 422 `invalid_value`, 413 `payload_too_large` |
| `POST /v1/admin/hosts/invites` optional `{"ttl_seconds"}` | operator | 201 `HostInvite`, `no-store` | 422 |
| `GET /v1/admin/hosts` | operator | `{"now","hosts":[Host]}` | |
| `GET /v1/admin/hosts/{id}` | operator | `{"now","host":Host}` | 404 `unknown_host` |
| `DELETE /v1/admin/hosts/{id}` | operator | 204 | 404 |

Rules
- `isPublic` admits the two `/v1/hosts/` paths for POST only; both handlers authenticate themselves. The report handler authenticates, then calls `TakeHostReport`, then reads the body.
- `classify`, for POST only: enrol is `throttleEach`, report is `throttleFailure`. Add the report path to the `credentialed` exemption in `throttle`, so one broken client cannot block good machines behind the same address.
- Register routes with literal `mux.HandleFunc("METHOD /path", …)` patterns: the boundary test reads them from source.
- `NewLocal` (stage 1) registers none of these.

- [ ] **Step 1: Write the failing tests.** `hostSecret(t, env)` invites and redeems over HTTP; `oneSession` is Task 3's helper, copied.

```go
func TestHostCredentialIsRefusedElsewhere(t *testing.T) { // every route in this package, with a real host credential
	open := map[string]int{ // these ignore the bearer, or are the two host routes
		"GET /favicon.ico": 200, "GET /healthz": 200, "GET /ui": 200, "GET /ui/": 200, "GET /v1/hub/identity": 200,
		"POST /v1/enrol": 400, "POST /v1/ingress/{src_id}": 404, "POST /v1/hosts/enrol": 400, "POST /v1/hosts/report": 204}
	// routesInSource matches the pattern below in every non-test .go file here; no method means GET.
	seen := routesInSource(t, regexp.MustCompile(`mux\.Handle(?:Func)?\("(?:([A-Z]+) )?(/[^"]*)"`))
	if len(seen) < 110 { t.Fatal("the pattern no longer matches the source:", len(seen)) }
	for route := range seen {
		method, path, _ := strings.Cut(route, " ")
		resp, body := env.Do(secret, method, regexp.MustCompile(`\{[^}]*\}`).ReplaceAllString(path, "x"), "{}")
		if want := cmp.Or(open[route], 401); resp.StatusCode != want { t.Errorf("%s = %d, want %d: %s", route, resp.StatusCode, want, body) }
	}
}

func TestHostReportFromNewerMachine(t *testing.T) {
	resp, body := env.Do(secret, "POST", "/v1/hosts/report", `{"version":"9.0.0","label":"w","now":"`+now+`","total":1,"uptime":5,
		"sessions":[{"key":"k","client":"newclient","id":"i","state":"paused","cost":1}]}`)
	if resp.StatusCode != 204 { t.Fatalf("%d %s", resp.StatusCode, body) }
	got := listHosts(t, env) // GET /v1/admin/hosts
	if got.Now != now || len(got.Hosts) != 1 || got.Hosts[0].Sessions[0].State != "" || got.Hosts[0].Sessions[0].Client != "newclient" { t.Fatal(got) }
}

func TestHostReportRefusals(t *testing.T) {
	for _, bearer := range []string{"", "vn_host_junk", env.OperatorSecret, peerSecret, principalSecret} {
		resp, body := env.Do(bearer, "POST", "/v1/hosts/report", "{}"); mustErr(t, resp, body, 401, "unauthenticated")
	}
	for _, tc := range []struct{ body any; status int; code string }{
		{"[]", 400, "invalid_body"},
		{opapi.HostReport{Sessions: make([]opapi.HostSession, 201)}, 422, "invalid_value"},
		{`{"version":"` + strings.Repeat("v", 256<<10) + `"}`, 413, "payload_too_large"},
	} {
		env.Now.Advance(time.Second)
		resp, body := env.Do(secret, "POST", "/v1/hosts/report", tc.body); mustErr(t, resp, body, tc.status, tc.code)
	}
}

func TestHostReportRate(t *testing.T) { // a second host, other, is not affected
	report := func(bearer, state string) (*http.Response, []byte) { return env.Do(bearer, "POST", "/v1/hosts/report", oneSession(env.Now.Now(), state)) }
	sub := env.Hub.Activity.Subscribe(t.Context())
	if resp, body := report(secret, "idle"); resp.StatusCode != 204 { t.Fatalf("%d %s", resp.StatusCode, body) }
	for range 100 { resp, body := report(secret, "working"); mustErr(t, resp, body, 429, "rate_limited") }
	if got := listHosts(t, env).Hosts[0].Sessions[0].State; got != "idle" || len(sub.C) != 1 { t.Fatal("a refused report must change and publish nothing:", got, len(sub.C)) }
	if resp, _ := report(other, "idle"); resp.StatusCode != 204 { t.Fatal(resp.StatusCode) }
	env.Now.Advance(time.Second)
	if resp, _ := report(secret, "working"); resp.StatusCode != 204 { t.Fatal(resp.StatusCode) }
}

func TestHostLimiter(t *testing.T) {
	limited(env, 2, false) // two tokens, after hostSecret
	junk := func() (*http.Response, []byte) { return env.Do("", "POST", "/v1/hosts/enrol", `{"token":"vn_hostinvite_junk","label":"x"}`) }
	for range 2 { resp, body := junk(); mustErr(t, resp, body, 401, "unauthenticated") }
	resp, _ := junk(); want429(t, resp, "third junk invite")
	if resp, _ := env.Do(secret, "POST", "/v1/hosts/report", "{}"); resp.StatusCode != 204 { t.Fatal("a good host was limited:", resp.StatusCode) }
}
```

Also add: `{"GET", "/v1/admin/hosts"}` to `TestOpRoutesOperatorOnly`; the two `/v1/hosts/` paths and `GET /v1/admin/hosts` to `TestRelocatedAnswers410`; `/v1/hosts/..%2fadmin/peers` to `TestAuditPublicPathConfusion`; and `TestAuditGarbageHostInviteSkipsWriteLock`, a copy of `TestAuditGarbageEnrolSkipsWriteLock` that posts `{"token":"vn_hostinvite_not-real","label":"x"}` to `/v1/hosts/enrol`.

- [ ] **Step 2: See them fail.** `build2 go test -p 2 -run 'TestHost|TestOpRoutes|TestRelocatedAnswers410|TestAudit' ./internal/httpapi/`. Expected: `hostSecret` fails with 404 on `/v1/admin/hosts/invites`.
- [ ] **Step 3: Implement** with `readObject`, `opResult` and `writeJSON`, and a `json.Decoder` without `DisallowUnknownFields` for the report. `now` is `h.Now()`, at the top level, because the UI sets its hub clock from it.
- [ ] **Step 4: See them pass** with the same command.
- [ ] **Step 5: Document.** PROTOCOL 1.3 (`host_`), 2.1 (index), 2.12 (admin rows), 2.13 and "Activity feed" (`event: host`, `{host_id, at}`), 12 (credential table, three audit actions) and 20.2 (cost table).
- [ ] **Step 6: Commit** `feat(hub): host enrol, report and operator endpoints`.

### Task 5: `vecnet host`

**Files:** create `internal/cli/host.go`, `host_test.go`; modify `internal/cli/commands.go` (`usageText`, `case "host"` in `dispatchOnce`, `"host": "host"` in the kind names of `checkArgumentID`).

**Interfaces**
- Consumes: Task 4; `a.call`, `parseFlags`, `parseTTL`, `copyClipboard`, `checkArgumentID`, `flatten`, `unbidi`.
- Produces: `func (a *app) cmdHost(args []string) error` for:

```
host invite [--ttl 24h] [--copy]    prints the command to run on the machine, once
host list                           machines that may report, and when each last did
host revoke <host_id>
```

`invite` prints `command` alone on stdout, and the expiry with `Shown once.` on stderr. `list` prints one line per host: `<host_id> <label> online|offline sessions=<total> last_seen=<time or never> version=<v or ->`. `revoke` prints `revoked <host_id>`. `--json` prints the response body.

- [ ] **Step 1: Write the failing test**

```go
func TestHostCommands(t *testing.T) {
	u := profileUser(t, env.URL, env.OperatorSecret)
	code, out, errs := u.run("host", "invite", "--ttl", "1h")
	if code != 0 || !strings.HasPrefix(out, "printf %s 'vn_hostinvite_") || !strings.HasSuffix(out, " --token - --write\n") ||
		strings.Contains(errs, "vn_hostinvite_") || !strings.Contains(errs, "Shown once.") { t.Fatal(code, errs) }
	bidi := string(rune(0x202e))
	id, _, err := env.Hub.RedeemHostInvite(ctx, strings.Split(out, "'")[1], "bad\x1b[31m"+bidi+"label"); must(t, err)
	line := u.mustRun("host", "list")
	if !strings.HasPrefix(line, id+" ") || !strings.Contains(line, " offline sessions=0 last_seen=never version=-") || strings.ContainsAny(line, "\x1b"+bidi) { t.Fatalf("%q", line) }
	if out := u.mustRun("host", "revoke", id); out != "revoked "+id+"\n" { t.Fatal(out) }
	if out := u.mustRun("host", "list"); out != "" { t.Fatal(out) }
	for _, args := range [][]string{{"host"}, {"host", "revoke"}, {"host", "revoke", env.OperatorPeer}, {"host", "invite", "x"}, {"host", "list", "x"}} {
		if code, _, _ := u.run(args...); code != 1 { t.Error(args, code) }
	}
	if !strings.Contains(u.mustRun("--help"), "host invite [--ttl 24h]") { t.Error("help") }
}
```
- [ ] **Step 2: See it fail.** `build2 go test -p 2 -run 'TestHostCommands' ./internal/cli/`. Expected: exit 1, unknown command.
- [ ] **Step 3: Implement.** Leave `host` out of `localMaintenanceCommand`.
- [ ] **Step 4: See it pass.**
- [ ] **Step 5: Commit** `feat(cli): vecnet host invite, list and revoke`.

### Task 6: Page model and API methods

**Files:** create `internal/ui/static/hosts-model.js`, `internal/ui/jstest/hosts.test.mjs`; modify `internal/ui/static/api.js`, `internal/ui/jstest/api.test.mjs`.

**Interfaces**
- Consumes: Task 4 responses; `ago` from `format.js`.
- Produces: `api.hosts()`, `api.host(id)`, `api.createHostInvite()` (`GET /v1/admin/hosts`, `GET /v1/admin/hosts/{id}`, `POST /v1/admin/hosts/invites`), and with no DOM and no clock:

```js
export function mergeList(view, answer)   // view: Map host_id → {asOf, host}; answer: {now, hosts}; returns a new Map
export function mergeOne(view, answer)    // answer: {now, host}
export function hostTree(sessions)        // [{session, depth, parentName}] in display order
export function stateText(state)
export function hostStatus(host, nowMs)
export function hostNote(host)
```

Merging compares each answer's `now`: the later one wins, and a list removes a host only if the list is later than what is held. Order within a level: not `not_running` first, then newest `last_activity`, then `key`. Sessions reachable from no top-level row (a cycle) follow the others, entering at the first in that order. A row whose parent is missing or is itself is top-level. Children of a repeated key go under its first row.

- [ ] **Step 1: Write the failing tests**

```js
const s = (key, parent = null, over = {}) => ({ key, parent, client: 'claude', id: key, name: key, unnamed: true, title: '', cwd: '/w', model: '', state: 'idle', last_activity: '2026-12-24T10:00:00.000Z', ...over });
const shape = sessions => hostTree(sessions).map(r => [r.session.key, r.depth]);
const host = (id, over = {}) => ({ host_id: id, label: id, online: true, last_seen: null, received_at: null, version: '', total: 0, sessions: [], ...over });
const at = n => `2026-12-24T10:00:0${n}.000Z`;

test('children sit under their parent; running first, then newest', () => {
  assert.deepEqual(shape([
    s('older', 'p', { last_activity: '2026-12-24T09:00:00.000Z' }),
    s('stopped', null, { state: 'not_running', last_activity: '2026-12-24T11:00:00.000Z' }),
    s('p'), s('newer', 'p'), s('grandchild', 'older'),
  ]), [['p', 0], ['newer', 1], ['older', 1], ['grandchild', 2], ['stopped', 0]]);
});
test('every session shows exactly once: cut parent, cycle, repeated key, own parent', () => {
  assert.deepEqual(shape([s('orphan', 'cut-away'), s('a', 'b'), s('b', 'a'), s('dup'), s('dup'), s('me', 'me')]),
    [['dup', 0], ['dup', 0], ['me', 0], ['orphan', 0], ['a', 0], ['b', 1]]);
});
test('an older answer never replaces a newer one', () => {
  let v = mergeList(new Map(), { now: at(1), hosts: [host('a', { total: 1 }), host('b')] });
  v = mergeOne(v, { now: at(3), host: host('a', { total: 3 }) });
  v = mergeList(v, { now: at(2), hosts: [host('a', { total: 2 })] });
  assert.equal(v.get('a').host.total, 3);
  assert.equal(v.has('b'), false);
  assert.equal(mergeList(v, { now: at(4), hosts: [] }).size, 0);
});
test('words for states, status and a cut list', () => {
  assert.deepEqual(['working', 'idle', 'waiting', 'not_running', '', 'new'].map(stateText), ['working', 'idle', 'waiting for its user', 'not running', '', '']);
  const now = Date.parse('2026-12-24T10:05:00.000Z');
  assert.equal(hostStatus(host('a'), now), 'online');
  assert.equal(hostStatus(host('a', { online: false, last_seen: at(0) }), now), 'offline · last seen 5m ago');
  assert.equal(hostStatus(host('a', { online: false }), now), 'offline · no report yet');
  assert.equal(hostNote(host('a', { total: 240, sessions: Array.from({ length: 200 }, (_, i) => s('k' + i)) })), 'Showing the 200 most recently active of 240 sessions.');
  assert.equal(hostNote(host('a', { total: 1, sessions: [s('k')] })), '');
});
```

Add the three methods to the table in `api.test.mjs`, "every method calls its route with the secret only in the header".

- [ ] **Step 2: See them fail.** `build2 node --test --test-concurrency=2 internal/ui/jstest/hosts.test.mjs internal/ui/jstest/api.test.mjs`. Expected: `ERR_MODULE_NOT_FOUND` for `hosts-model.js`; `api.hosts is not a function`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: See them pass.**
- [ ] **Step 5: Commit** `feat(ui): hosts model and API methods`.

### Task 7: The Hosts page

**Files:** create `internal/ui/static/hosts.js`, `hosts.css`, `scripts/ui/hosts.mjs`; modify `internal/ui/static/app.js` (`SCREENS`, `parseRoute`, the label map and nav names in `renderNav`), `index.html` (nav link after Peers, stylesheet), `base.css` (`hosts` in the two `body[data-route=…]` lists that hide `aside` and set two columns), `internal/httpapi/ui_test.go` (`uiMaxBytes`), `scripts/ui/invite.mjs`, `scripts/ui/prefs.mjs`, `docs/plans/shots/oui/README.md`, `docs/OPERATOR.md`, `GLOSSARY.md`, `CHANGELOG.md`; test `internal/ui/jstest/hosts.test.mjs`.

**Interfaces**
- Consumes: Task 6; `ctx.api`, `ctx.store`, `ctx.activity`, `ctx.toast`; `h`, `chip`, `copyText`; the `inv-*` styles.
- Produces: `export function mount(root, ctx)`, returning an unmount function. Route `#hosts`, element id `nav-hosts`.

Rules
- One `section.host-sec` per host: label, status, version, the note, then a table with the columns Client, Session, State, Directory, Model, Last activity. Session shows the name, a chip `unnamed` when the name was generated, then the title. A child row has class `host-d1` to `host-d4` (deeper rows use `host-d4`) and a `↳` whose `aria-label` is `started by <parent name>`. Do not set `style`: the CSP blocks it.
- All text goes through `h()`. No links, buttons or inputs inside a section. Never pass a session `key` to `peerLink`: it is not a peer of this hub.
- Load the list on mount, every 30 s, and on `ready` or `resync`. On `host`, fetch that host, with one request per host at a time and one more if it changed meanwhile. A 404 reloads the list. Other failures keep what is shown until the next reload.
- Redraw a section only when that host changed, so selecting a path on one machine survives updates from another.
- "Add host" calls `createHostInvite` and shows `command` in a dialog, set with `textContent`, with Copy, the expiry and `Shown once. Run it on the machine you want to list.` Closing it, leaving the page or signing out removes it. The token never enters an attribute, storage or the URL.
- Texts: no hosts, `No hosts yet. Add one, then run the command it gives you on that machine.` Online and empty, `No sessions.` Offline shows only the status line.

- [ ] **Step 1: Write the failing tests.** `HostEl` extends the fixture's `El` with `showModal`, `close` and `isConnected`; `world(t, answers)` mounts with the real `createStore`, a fake `activity` and mocked `setInterval`, and records calls; `settle()` drains microtasks.

```js
test('peer text stays text and a section offers no action', async t => {
  const w = world(t, { list: () => ({ now: at(1), hosts: [host('host_a', { total: 1, sessions: [s('k', null, { title: '<img src=x onerror=alert(1)>', cwd: '/srv/<b>app</b>' })] })] }) });
  await w.settle();
  const sec = w.root.querySelector('.host-sec');
  for (const want of ['<img src=x onerror=alert(1)>', '/srv/<b>app</b>', 'unnamed']) assert.ok(sec.textContent.includes(want), want);
  for (const tag of ['img', 'b', 'a', 'button', 'input']) assert.equal(sec.querySelector(tag), null, tag);
});
test('a host event refetches that host only, once at a time, and leaves other sections alone', async t => {
  const gates = [];
  const w = world(t, { list: () => ({ now: at(1), hosts: [host('host_a'), host('host_b')] }),
    one: id => new Promise(done => gates.push(() => done({ now: at(2), host: host(id, { total: 1, sessions: [s('k')] }) }))) });
  await w.settle();
  const other = w.root.querySelectorAll('.host-sec')[1];
  for (let i = 0; i < 5; i++) w.emit({ type: 'host', data: { host_id: 'host_a', at: at(2) } });
  await w.settle(); assert.deepEqual(w.calls, ['list', 'host_a']);
  gates.shift()(); await w.settle(); assert.deepEqual(w.calls, ['list', 'host_a', 'host_a']);
  gates.shift()(); await w.settle(); assert.equal(w.root.querySelectorAll('.host-sec')[1], other);
  w.emit({ type: 'resync', data: {} }); await w.settle(); assert.equal(w.calls.at(-1), 'list');
});
test('the invite is shown once and goes with the page', async t => {
  const w = world(t, { list: () => ({ now: at(1), hosts: [] }) });
  await w.settle(); assert.match(w.root.textContent, /No hosts yet\./);
  w.root.querySelector('button').on.click(); await w.settle();
  assert.equal(w.body.querySelector('pre').textContent, w.command);
  w.off();
  assert.equal(w.body.querySelector('dialog'), null);
  assert.equal(w.feed.size, 0);
});
```
- [ ] **Step 2: See them fail.** `build2 node --test --test-concurrency=2 internal/ui/jstest/hosts.test.mjs`. Expected: `ERR_MODULE_NOT_FOUND` for `hosts.js`.
- [ ] **Step 3: Implement** the page, route, nav entry and styles. Put the table in a container with `overflow-x:auto` and `min-width:760px` on the table.
- [ ] **Step 4: See them pass**, then `just test-ui`. CI does not run these until lane `ci-coverage-and-scripts` lands.
- [ ] **Step 5: Raise the size cap.** `build2 go test -p 2 -run 'TestUI' ./internal/httpapi/ ./internal/ui/`. `TestUIUnderSizeCap` will probably fail: the UI was about 11 KB below its cap when this was planned, and UI lanes add to it. If it does, raise `uiMaxBytes` to the next 16 KiB step above the size you measure and record the size in its comment, as earlier raises did. Rerun: PASS.
- [ ] **Step 6: Screen script.** `scripts/ui/hosts.mjs`, using `withDemo`, `asPeer('operator', …)` and `fetch`: create an invite, redeem it, post a report with a parent and a child; assert the page shows both without a reload and the child row has `host-d1`; revoke, assert the section goes; assert no horizontal page scroll at 390 px. Shots `hosts-dark`, `hosts-light`, `hosts-phone`, each listed once in the shots README; none shows a token. Add `nav-hosts` after `nav-peers` to the id lists in `invite.mjs` and `prefs.mjs`. Run `build2 node scripts/ui/hosts.mjs`, then the other two.
- [ ] **Step 7: Document.** A "Hosts" section in `docs/OPERATOR.md`: inviting, what a report contains, offline after 90 seconds, revoking, that nothing is stored but id, label, credential hash and times, and that **anyone holding the operator secret can read every host's report, whose titles can quote a conversation**. Add "Host" to `GLOSSARY.md` and a CHANGELOG entry.
- [ ] **Step 8: Commit** `feat(ui): Hosts page`.

## Part B: machine

Merge Part A and deploy it to the main hub before releasing any of this.

### Task 8: Scan for sessions no hook reported

**Files:** create `internal/localhub/scan.go`, `scan_test.go`; modify `internal/clientproc/proc_linux.go`, `proc_other.go`, `claude_linux.go`, `internal/agystate/agystate.go`, `internal/localhub/service.go` (`Run` starts the scan), `sessions.go`, `export_test.go`; test `internal/clientproc/proc_linux_test.go`, `internal/agystate/agystate_test.go`.

**Interfaces**
- Consumes, from stages 1 and 2: `Service.register(ctx, tx, registration, "scan")`, which creates a record or does nothing when the process already has one; `Service.endGone(ctx) error`, the check that ends records whose process is gone; `Tree.ID`, `Launch`, `ClaudeRow`, `AgyConversation`; `localapi.ValidSessionID`; table `local_excluded`.
- Produces:

```go
package clientproc

type Candidate struct { PID int; Client string } // localapi.ClientClaude or ClientAgy
func (t Tree) Candidates() ([]Candidate, error)   // every process for which Client(pid) is claude or agy
// Env returns only the named variables a process started with; ok is false
// when they cannot be read. It keeps and logs nothing else.
func (t Tree) Env(pid int, names ...string) (vars map[string]string, ok bool)
// ClaudeRow and agystate.Row gain: Updated time.Time, when the client last wrote its state; zero if absent

package localhub

const scanEvery, scanSettle = 10 * time.Second, 30 * time.Second
func (s *Service) scanOnce(ctx context.Context, now time.Time) error // exported to tests as ScanOnce
```

`ClaudeRow.Updated` is `statusUpdatedAt`, else `updatedAt`: integers, Unix milliseconds. `agystate.Row.Updated` is `CAST(last_modified_time AS TEXT)` parsed as `2006-01-02 15:04:05.999999999Z07:00`. Both formats were read from files those clients wrote.

`Candidates` must use `Client`, not `comm` alone. Claude teammates run under a version number, and other programs run from Claude's executable (seen on live processes).

One pass:
1. `endGone`.
2. For each candidate, skip it if its process has a current record or a row in `local_excluded`.
3. Read `HOME`, `VECNET_LOCAL` and, for Claude only, `CLAUDE_CONFIG_DIR` with `Env`. Skip the process if they cannot be read, if `VECNET_LOCAL` is `0`, or if its `HOME` is not the hub's own after resolving symlinks. A session with another `HOME` talks to another hub.
4. Skip teammates (`Launch.AgentID`) and Claude's daemon (`Launch.Daemon`).
5. Find the id: Claude from `ClaudeRow` in `CLAUDE_CONFIG_DIR`, else `<HOME>/.claude`; agy from `AgyConversation`. Skip if there is none or it is not valid.
6. Remember when this process **and id** were first seen. After 30 seconds it is due. Register what is due in order of process start time (a number of clock ticks), oldest first, each with `register` in its own short transaction, with `Updated` as the last activity (or `now` if zero). A link by ancestry is made only when a record is created, so a child registered before its parent would stay unlinked. Forget entries not seen in this pass.

`Sessions` returns the later of the stored last activity and `Updated`, so a session without hooks does not freeze. This writes nothing.

- [ ] **Step 1: Write the failing tests.** `liveClaude(t, env, c)` adds a process to the fixture's fake tree with its `environ`, writes a session row under the config directory, and returns the pid. `Comm` defaults to `claude`.

```go
func TestEnvReturnsOnlyNamedVariables(t *testing.T) { // 42/environ: HOME=/h, VECNET_LOCAL=0, API_TOKEN=x, VECNET_LOCAL=1
	got, ok := tree.Env(42, "HOME", "VECNET_LOCAL", "CLAUDE_CONFIG_DIR")
	if want := map[string]string{"HOME": "/h", "VECNET_LOCAL": "0"}; !ok || !maps.Equal(got, want) { t.Fatal(got, ok) }
	if _, ok := tree.Env(43, "HOME"); ok { t.Fatal("a missing process must not look like an empty environment") }
}

func TestScanListsOnlyWhatItMay(t *testing.T) {
	now, home := env.Clock.Now(), "HOME="+env.Paths.Home
	idle := now.Add(-240 * time.Hour)
	liveClaude(t, env, claudeProc{PID: 101, ID: "plain", Env: []string{home}, Updated: idle})
	liveClaude(t, env, claudeProc{PID: 102, ID: "opted-out", Env: []string{home, "VECNET_LOCAL=0"}})
	liveClaude(t, env, claudeProc{PID: 103, ID: "other-home", Env: []string{"HOME=/elsewhere", "CLAUDE_CONFIG_DIR=" + env.Paths.Home + "/.claude"}})
	liveClaude(t, env, claudeProc{PID: 104, ID: "teammate", Comm: "2.1.357", Env: []string{home}, Args: []string{"--agent-id", "x", "--parent-session-id", "plain"}})
	liveClaude(t, env, claudeProc{PID: 105, ID: "unreadable"}) // no environ file
	liveClaude(t, env, claudeProc{PID: 106, ID: "helper", Comm: "2.1.357", Args0: "ugrep", Env: []string{home}}) // Claude's executable, not a session
	for _, tc := range []struct{ after time.Duration; want int }{{0, 0}, {29 * time.Second, 0}, {30 * time.Second, 1}, {40 * time.Second, 1}} {
		must(t, env.Service.ScanOnce(ctx, now.Add(tc.after)))
		list, _ := env.Service.Sessions(ctx, true)
		if len(list) != tc.want { t.Fatal(tc.after, list) }
		if tc.want == 1 && (list[0].ID != "plain" || list[0].LastActiveAt != envelope.FormatTime(idle)) { t.Fatal(list[0]) }
	}
}

func TestScanNeverChangesAnID(t *testing.T) {
	pid := liveClaude(t, env, claudeProc{PID: 101, ID: "row-lags", Env: []string{"HOME=" + env.Paths.Home}})
	hook := localapi.HookRequest{Client: "claude", Event: "prompt", SessionID: "from-hook", ClientDir: env.Paths.Home + "/.claude"}
	first := env.Hook(pid, hook)
	for _, after := range []time.Duration{0, 30 * time.Second, time.Minute} { must(t, env.Service.ScanOnce(ctx, now.Add(after))) }
	if list, _ := env.Service.Sessions(ctx, true); len(list) != 1 || list[0].ID != "from-hook" { t.Fatal(list) }
	if again := env.Hook(pid, hook); again.Peer != first.Peer { t.Fatal(first.Peer, again.Peer) }
	env.Kill(pid)
	must(t, env.Service.ScanOnce(ctx, now.Add(70*time.Second)))
	if list, _ := env.Service.Sessions(ctx, true); list[0].State != localapi.StateNotRunning || list[0].EndedAt == nil { t.Fatal(list[0]) }
}

func TestScanLinksParentBeforeChild(t *testing.T) { // both were open before enable; the parent has the higher pid
	home := "HOME=" + env.Paths.Home
	liveClaude(t, env, claudeProc{PID: 900, ID: "parent", Env: []string{home}}) // added first, so it started first
	env.Proc(901, 900, "bash")
	env.Proc(300, 901, "agy"); env.Environ(300, home); env.AgyLock(300, "child")
	for _, after := range []time.Duration{0, 30 * time.Second} { must(t, env.Service.ScanOnce(ctx, now.Add(after))) }
	list, _ := env.Service.Sessions(ctx, true)
	peer := map[string]localapi.Session{}
	for _, s := range list { peer[s.ID] = s }
	if len(list) != 2 || peer["child"].ParentPeer == "" || peer["child"].ParentPeer != peer["parent"].Peer { t.Fatal(list) }
}
```

Also `TestScanThenHookKeepsThePeer` (scan finds `plain`, then a prompt hook with `plain`: same peer, one session), `TestScanFindsAgy` (stage 1's presence-lock fixture; listed after 30 s with title and `Updated` from the summaries table), `TestScanSkipsExcluded` (a process excluded by `Exclude` whose environment file lacks the variable), and `TestAgyUpdatedFormats` with `2026-12-24 10:00:00+00:00` and `2026-12-24 20:00:00.123456789+10:00`.

- [ ] **Step 2: See them fail.** `build2 go test -p 2 -run 'TestEnv|TestScan|TestAgyUpdated' ./internal/clientproc/ ./internal/agystate/ ./internal/localhub/`. Expected: `tree.Env undefined`, `ScanOnce undefined`.
- [ ] **Step 3: Implement.** `Run` calls `scanOnce` every 10 s whether or not `web.list` is on.
- [ ] **Step 4: See them pass.**
- [ ] **Step 5: Commit** `feat(local): list live sessions no hook has reported`.

### Task 9: Build the report

**Files:** create `internal/localhub/report.go`, `report_internal_test.go`.

**Interfaces**
- Consumes: Task 1 types; `Service.Sessions(ctx, false)`: running, or stopped less than 7 days ago, with opted-out sessions and `terminal` already left out. Stage 1 fills `Session.Peer` and `Session.ParentPeer`, which are never sent.
- Produces:

```go
// buildReport maps, orders by last activity, clips, and cuts to 200 sessions
// and MaxHostReport bytes. It returns the report and its JSON.
func buildReport(list []localapi.Session, label, version string, now time.Time) (opapi.HostReport, []byte, error)
func sameReport(a, b opapi.HostReport) bool // ignores Now and every LastActivity
```

`Total` is the count before cutting. Encode with `SetEscapeHTML(false)`. To fit the byte limit, add up the encoded size of each row and drop rows from the least recently active end. `label` is `os.Hostname()`, or `unnamed` if that fails.

- [ ] **Step 1: Write the failing tests**

```go
func TestReportHoldsOnlyWhatTheSpecLists(t *testing.T) {
	parent := localapi.Session{Peer: "peer_p", Client: "agy", ID: "p", LastActiveAt: envelope.FormatTime(now)}
	child := localapi.Session{Peer: "peer_c", ParentPeer: "peer_p", Client: "claude", ID: "c", State: localapi.StateWaiting, PID: 4242, TmuxPane: "%3", LastActiveAt: envelope.FormatTime(now.Add(-time.Second))}
	rep, body, err := buildReport([]localapi.Session{child, parent}, "w", "0.4.0", now); must(t, err)
	if rep.Sessions[0].Key != "peer_p" || rep.Sessions[0].Parent != nil || *rep.Sessions[1].Parent != "peer_p" || rep.Sessions[1].State != "waiting" { t.Fatal(rep) }
	want := []string{"client", "cwd", "id", "key", "last_activity", "model", "name", "parent", "state", "title", "unnamed"}
	if got := sessionKeys(t, body, 1); !slices.Equal(got, want) { t.Fatal(got) } // sorted JSON keys of sessions[1]
}

func TestReportIsCutToTheNewest(t *testing.T) { // many(n, cwd): peer_000 … peer_<n-1>, one minute apart, the last one newest
	rep, _, _ := buildReport(many(240, "/w"), "w", "v", now)
	if rep.Total != 240 || len(rep.Sessions) != 200 || rep.Sessions[0].Key != "peer_239" || rep.Sessions[199].Key != "peer_040" { t.Fatal(rep.Total, len(rep.Sessions)) }
	rep, body, _ := buildReport(many(200, strings.Repeat("\x01", 4096)), "w", "v", now) // JSON writes \x01 as 6 bytes
	if len(body) > opapi.MaxHostReport || rep.Total != 200 || len(rep.Sessions) >= 200 || len(rep.Sessions) < 30 || rep.Sessions[0].Key != "peer_199" { t.Fatal(len(body), len(rep.Sessions)) }
}

func TestSameReportIgnoresTimes(t *testing.T) {
	a := opapi.HostReport{Now: "1", Sessions: []opapi.HostSession{{Key: "k", LastActivity: "1", State: "idle"}}}
	b := opapi.HostReport{Now: "2", Sessions: []opapi.HostSession{{Key: "k", LastActivity: "2", State: "idle"}}}
	if !sameReport(a, b) || a.Sessions[0].LastActivity != "1" { t.Fatal("times alone are not a change, and comparing must not modify") }
	if b.Sessions[0].State = "working"; sameReport(a, b) { t.Fatal("a new state is a change") }
}
```
- [ ] **Step 2: See them fail.** `build2 go test -p 2 -run 'TestReport|TestSameReport' ./internal/localhub/`. Expected: `undefined: buildReport`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: See them pass.**
- [ ] **Step 5: Commit** `feat(local): build the host report`.

### Task 10: The reporter

**Files:** modify `internal/localhub/report.go`, `service.go` (`Run` starts it; `Status` fills `web`), `export_test.go`; test `internal/localhub/report_test.go`.

**Interfaces**
- Consumes: Task 9; `localconfig.Load`; `Paths.Config`, `Paths.Host`; `hubid.CheckHubURL`.
- Produces: `localapi.Status.Web` with `state` one of `off`, `reporting`, `retrying`, `refused`, `hub_moved`, `no_credential`, plus `hub_url`, `host_id` and `last_report_at`; `host.json` as `{"hub_url","host_id","secret"}`, 0600, written by the CLI; and

```go
const (
	reportEvery     = 2 * time.Second
	reportKeepalive = 28 * time.Second // on a 2 s tick, 28 keeps every gap within 30
	reportTimeout   = 15 * time.Second
	refusedRetry    = 10 * time.Minute
)
func (s *Service) reportOnce(ctx context.Context, now time.Time) // at most one request; exported to tests as ReportOnce
```

Rules
- One goroutine, one request at a time, no lock or transaction held while posting.
- Read `local.toml` immediately before every post. A file that does not parse counts as off.
- Send when the report differs from the last accepted one, or 28 s after it. Each retry sends a fresh snapshot.
- Off after a report was accepted in this process: one attempt with `total` 0 and no sessions, then nothing. If it is lost, the hub's 90 seconds cover it.
- 204 is success and any body is ignored: the main hub cannot instruct the machine.
- 401 is `refused`: keep the credential, because a hub without these routes also answers 401, and retry every 10 minutes. 410 with code `hub_moved` stops until `host.json` changes. Anything else, 429 included, is `retrying`: 2, 4, 8, 16, 32, then 60 seconds. A changed `host.json` resets all of these.
- A missing or unreadable `host.json`, or a URL `CheckHubURL` refuses, is `no_credential`.
- HTTP client: a clone of `http.DefaultTransport` with `HTTP2: &http.HTTP2Config{SendPingTimeout: 20 * time.Second, PingTimeout: 15 * time.Second}`, redirects not followed. The CLI waits 60 s for a ping's answer because large uploads may be queued before it. A report is small, and a dead connection must be replaced well within the hub's 90 seconds. Not `internal/egress`, which refuses the private addresses a hub may have.
- Log only the state change, status and error code. Never a body, title, path or secret.

- [ ] **Step 1: Write the failing tests.** `fakeMain(t, status, body)` records decoded reports and can change its answer. `writeHost` writes `host.json`; `webOn` also sets `web.list`. `setStatus` rewrites the fake Claude row. `registered` makes one hooked, idle Claude session. `webState(env)` reads `Status`.

```go
func TestReportSwitchAndTiming(t *testing.T) { // the fake hub answers 204 with the body {"web":{"list":true}}
	step := func(after time.Duration, total int) { // requests so far
		env.Service.ReportOnce(ctx, start.Add(after))
		if n := len(main.Reports()); n != total { t.Fatalf("at %s: %d requests, want %d", after, n, total) }
	}
	writeHost(t, env, main.URL)
	step(0, 0) // a credential alone reports nothing
	webOn(t, env, main.URL)
	step(2*time.Second, 1)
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
	if last := main.Reports()[4]; last.Total != 0 || len(last.Sessions) != 0 { t.Fatal(last) }
	step(39*time.Second, 5)
	step(10*time.Minute, 5)
	if got := webState(env); got != "off" { t.Fatal(got) }
}

func TestReportFailures(t *testing.T) { // tries: seconds from the first request at which one is expected
	for _, tc := range []struct{ status int; body, state string; tries []int }{
		{401, `{"error":{"code":"unauthenticated"}}`, "refused", []int{0, 600, 1200}},
		{410, `{"error":{"code":"hub_moved"}}`, "hub_moved", []int{0}},
		{503, `oops`, "retrying", []int{0, 2, 6, 14, 30, 62, 122, 182}},
	} {
		before, last := readFile(t, env.Paths.Host), tc.tries[len(tc.tries)-1]
		for at := 0; at <= last+1; at++ {
			had := len(main.Reports())
			env.Service.ReportOnce(ctx, start.Add(time.Duration(at)*time.Second))
			if sent := len(main.Reports()) > had; sent != slices.Contains(tc.tries, at) { t.Fatalf("%s at %d s: sent %v", tc.state, at, sent) }
		}
		if webState(env) != tc.state || !bytes.Equal(before, readFile(t, env.Paths.Host)) { t.Fatal(tc.state, webState(env)) }
		main.Answer(204, "")
		writeHost(t, env, main.URL+"/") // as a new enable --web would
		env.Service.ReportOnce(ctx, start.Add(time.Duration(last+2)*time.Second))
		if got := webState(env); got != "reporting" { t.Fatal(tc.state, got) }
	}
}
```

Also:
- `TestReportHangingHub`: a server that accepts and never answers; while `ReportOnce` waits, `Send` between two local sessions returns within 1 second, and cancelling the context ends `ReportOnce` within 1 second.
- `TestReportResumes`: 503 at 0 and 2 s, then 204; the request at 6 s carries the state set at 4 s, and the state is `reporting`.
- `TestReportFollowsNoRedirect`: a 307 to a second server; that server sees no request, and the state is `retrying`.
- `TestReportLeavesOutOptedOut`: one registered session and one excluded with `Exclude`; the report has `total` 1.

- [ ] **Step 2: See them fail.** `build2 go test -p 2 -run 'TestReport' ./internal/localhub/`. Expected: `ReportOnce undefined`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: See them pass.**
- [ ] **Step 5: Commit** `feat(local): report this machine's sessions while web.list is on`.

### Task 11: `vecnet local enable --web`

**Files:** create `internal/cli/localhub_web.go`, `localhub_web_test.go`; modify `internal/cli/localhub.go` (flags, `status` text), `localhub_install.go` (calls), `docs/connectors/local.md`, `README.md`, `npm/README.md`, `CHANGELOG.md`.

**Interfaces**
- Consumes: Task 4's redeem endpoint, Task 10's `host.json`, `localconfig.Set`, stage 1's `enable` and its test fixture.
- Produces: flags `--web`, `--hub URL`, `--token -` on `vecnet local enable`, and

```go
// redeemHost exchanges the invite and returns what host.json must hold.
func redeemHost(ctx context.Context, hubURL, token, label string) (hostID, secret string, err error)
```

Order with `--write`: check flags, URL, token shape and that there is a credential or a token; run stage 1's steps; create and sync a 0600 temporary file beside `host.json`; redeem; write the credential to it, sync and rename; set `web.list` last. If a step fails, `web.list` stays as it was, and local messaging already works. The temporary file comes first, because an invite works only once: a full or read-only disk must be found before it is spent.

| Input | Result |
|---|---|
| `--web`, stored credential, no token | no request; `web.list = true` |
| `--web`, no credential, no token | exit 2: `this machine has no host credential. Create an invite in the web UI under Hosts, or run: vecnet host invite` |
| `--hub` or `--token` without the other or without `--web`; `--token` other than `-` | exit 1 |
| plain http to a public host, or any URL `CheckHubURL` refuses | exit 1 before anything changes |
| no `--write` | prints `would redeem the invite at <hub> and list this machine there as "<label>"`; reads no stdin, sends nothing |
| 401 | exit 2: `the main hub refused the invite. It was already used, or that hub is too old to list hosts.` |
| 410 `host_invite_expired` | exit 2: `the invite has expired. Create a new one.` |
| `host.json` cannot be written after all | exit 2: `the invite was used, but this machine could not store its credential: <reason>. Remove the entry with: vecnet host revoke <host_id>, then create a new invite.` |
| success over an old credential | also prints `the previous entry stays listed until you run: vecnet host revoke <old host_id>` |

`disable --purge` prints the same `vecnet host revoke` hint for the credential it deletes. The token and secret are never printed. `status` says what each `web.state` means and what to do about `refused`, `hub_moved` and `no_credential`.

- [ ] **Step 1: Write the failing test.** `localUser(t)` is stage 1's fixture (isolated home, fake `systemctl`). `web(stdin, args…)` runs `local enable --web` with `args`. `listed()` is `web.list` read from `local.toml`. `inv` comes from `main.Hub.CreateHostInvite(ctx, 0)`.

```go
func TestEnableWeb(t *testing.T) {
	redeem := []string{"--hub", main.URL, "--token", "-"}
	if code, _, errs := web("", "--write"); code != 2 || !strings.Contains(errs, "run: vecnet host invite") || listed() { t.Fatal(code, errs) }
	if code, out, _ := web(inv.Token, redeem...); code != 0 || !strings.Contains(out, "would redeem the invite at "+main.URL) { t.Fatal(code, out) }
	if hosts, _ := main.Hub.Hosts(ctx); len(hosts) != 0 || listed() { t.Fatal("a preview must not spend the invite or turn the switch on") }

	code, out, errs := web(inv.Token+"\n", append(redeem, "--write")...)
	file, mode := readHost(t, paths.Host) // decoded host.json and its permissions
	if code != 0 || mode != 0o600 || file.HubURL != main.URL || !listed() || strings.Contains(out+errs, "vn_host") { t.Fatal(code, mode, file.HubURL) }
	if id, err := main.Hub.AuthenticateHost(ctx, file.Secret); err != nil || id != file.HostID { t.Fatal(id, err) }

	must(t, localconfig.Set(paths.Config, "web.list", false))
	if code, _, errs := web(inv.Token, append(redeem, "--write")...); code != 2 || !strings.Contains(errs, "refused the invite") || listed() { t.Fatal(code, errs) }
	if after, _ := readHost(t, paths.Host); after != file { t.Fatal("a refused invite must not replace a working credential") }
	if code, _, _ := web("", "--write"); code != 0 || !listed() { t.Fatal(code) } // the stored credential is enough
	for _, args := range [][]string{{"--hub", main.URL}, {"--token", "-"}, {"--hub", main.URL, "--token", inv.Token}, {"--hub", "http://hub.example.com", "--token", "-"}} {
		if code, _, _ := web(inv.Token, append(args, "--write")...); code != 1 { t.Error(args, code) }
	}
}
```

`TestEnableWebKeepsTheInvite`, with two seams of `localhub_web.go`, `hostFileCreate` and `hostFileRename`. When creating the temporary file fails, the exit code is 2, no request is made, and the same invite can still be redeemed. When the rename fails, the exit code is 2, and stderr has `vecnet host revoke` with the new host id, and no secret.

- [ ] **Step 2: See them fail.** `build2 go test -p 2 -run 'TestEnableWeb' ./internal/cli/`. Expected: exit 1, unknown flag `--web`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: See them pass**, then `build2 go list -deps ./cmd/vecnet`: no `internal/hub`, `internal/localhub` or `internal/agystate`.
- [ ] **Step 5: Document** in `docs/connectors/local.md`: listing a machine, turning it off (`list = false` under `[web]`, no restart), what is sent, `VECNET_LOCAL=0`, and what the scan reads. State these limits:
  - A session found by the scan gets messages only once vecnet's hooks run in it.
  - A session without hooks keeps its first id after `/clear`.
  - The scan reads three named variables from a client process's starting environment (two for agy) and keeps none. The agy hook still reads no process environment.
- [ ] **Step 6: Commit** `feat(cli): vecnet local enable --web`.

### Task 12: Acceptance

**Files:** create `internal/localhub/hosts_e2e_test.go`, `scripts/e2e/local_hosts_cost.py`; modify `scripts/e2e/local_messaging.py` (three scenarios).

**Interfaces:** consumes everything above; produces the evidence for the pull request.

- [ ] **Step 1: Write the end-to-end test.** `TestMachineAppearsOnTheMainHub` connects `testhub.Start` (main) to `testhub.StartLocal`. A hooked parent, a teammate child, a scanned session and an opted-out one; redeem, switch on, `ScanOnce` at 0 and 30 s, `ReportOnce`. Assert through `GET /v1/admin/hosts` with the operator secret: one host, `online` true, `total` 3, the child's `parent` equal to the parent's `key`, no opted-out id anywhere in the body. Then `DELETE` the host, change a state, `ReportOnce`: status `refused`, and the list is empty. Also assert `POST /v1/hosts/enrol` over the local socket is 404 `not_found`.
- [ ] **Step 2: Run it.** `build2 go test -p 2 -run 'TestMachineAppears' ./internal/localhub/`. It should pass at once. If it fails, fix the task that owns the fault. To show that it can fail, make the scan skip its `VECNET_LOCAL` check, see the opted-out id reported, and restore the check.
- [ ] **Step 3: Real clients, stub models.** Add as `@scenario` functions to `scripts/e2e/local_messaging.py`, then run `build2 python3 scripts/e2e/local_messaging.py 'scan-*'`. Expected: one `ok <name>` line each.
  - `scan-before-enable`: Claude Code and agy sessions are open, with a conversation, before `enable`. Both are listed within 45 seconds, and the next prompt keeps the same peer.
  - `scan-opted-out`: the same with `VECNET_LOCAL=0`. Neither is ever in `vecnet local sessions --all` or in a report recorded by a fake main hub, watched for 60 seconds.
  - `scan-other-home`: a client under a second isolated `HOME` is not listed.
- [ ] **Step 4: Idle cost.** `local_hosts_cost.py` starts the built `vecnet-hub --local` in an isolated `HOME` with `web.list` on, a loopback fake main hub, and 40 sleeping processes named `claude` with idle session rows. It reads user plus system time from the hub's `/proc/<pid>/stat` over 600 seconds, after a 60-second warm-up, and prints the percentage and the number of processes on the machine. Pass: under 1% of one core, on a machine that is not overloaded. Reading `comm` for 3,100 processes took 28 ms in a probe, and also reading each executable link took about a third longer: roughly 0.4% at one pass every 10 seconds. If the total is over 1%, stop re-reading a client state file whose size and modification time are unchanged (for agy, its `-wal` file too), and measure again.
- [ ] **Step 5: Commit** `test(local): hosts acceptance and idle cost`.

## Order and dependencies

**Parallel work.** Part A: 1, then 2, 3, 4 in order; then 5 and 6 together; then 7. Part B needs stage 1 merged, and Task 1 for the types: 8 and 9 together, then 10; 11 needs 4 and the `host.json` format of 10; 12 is last. Tasks 8 to 11 can be written while Part A is in review, but not released. Stage 2 comes first in the spec's order: Task 8 uses its `Launch.Daemon`, and `TestScanLinksParentBeforeChild` its links.

**Fix lanes that must merge first**

| Lane | Needed by | Why |
|---|---|---|
| `codex-system-error`, `hub-peer-lifecycle` | 1 | migrations 0041 and 0042; otherwise renumber |
| `cli-commands`, `cli-profile-safety`, `cli-hook-paging`, `windows-file-replace` | 5 | `commands.go`; the last two change little there, so rebasing is enough |
| `webui-thread-performance`, `webui-connection` | 6, 7 | `app.js`, `api.js`, `store.js`, `base.css`; `webui-connection` may close the stream in hidden tabs, which `ready` covers |
| `cli-claude-registration` | 8 | without it, group-writable Claude session rows are refused and the scan finds no Claude session |

Rebase only: `hub-input-limits`, `hub-reachability-writes`, `hub-notifications-egress` (`hub.go`), `ui-asset-caching`, `webui-lists`. `hub-delivery-queries` (`tickers.go`) and `webui-quick-fixes` have merged. After `hub-writer-gate`, a direct write inside a `Tx` callback can deadlock; the last-seen save is outside one.

**Release**
1. Merge Part A on green CI, after running `just test-ui` and `scripts/ui/hosts.mjs` by hand.
2. Deploy the main hub. Check that `vecnet host list` with the operator profile succeeds and that `#hosts` opens.
3. Merge Part B on green CI, with Task 12's results in the pull request.
4. Publish the npm release. Its notes say that a main hub must be updated before `enable --web`, that reporting is off by default, and what a report contains.
5. On one machine, run the command from "Add host" and see it on the page. Then set `list = false` and see its sessions go within seconds.
