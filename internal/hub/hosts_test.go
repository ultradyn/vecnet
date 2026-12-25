package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/testhub"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestHostInviteIsSpentOnce(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	inv, err := env.Hub.CreateHostInvite(ctx, 0)
	must(t, err)
	if want := envelope.FormatTime(env.Now.Now().Add(24 * time.Hour)); inv.ExpiresAt != want {
		t.Fatalf("expires_at = %s, want %s", inv.ExpiresAt, want)
	}
	if !strings.HasPrefix(inv.Token, "vn_hostinvite_") {
		t.Fatalf("token = %s", inv.Token)
	}
	if want := "printf %s '" + inv.Token + "' | vecnet local enable --web --hub " + env.URL + " --token - --write"; inv.Command != want {
		t.Fatalf("command = %s, want %s", inv.Command, want)
	}

	_, _, err = env.Hub.RedeemHostInvite(ctx, inv.Token, "  ")
	apiErr(t, err, 422, "invalid_value", "label") // the invite is still good
	id, secret, err := env.Hub.RedeemHostInvite(ctx, inv.Token, " workstation\n")
	must(t, err)
	if !ids.Is(ids.Host, id) || !strings.HasPrefix(secret, "vn_host_") {
		t.Fatalf("host id %s, secret %s", id, secret)
	}
	if n := count(t, env, `SELECT count(*) FROM hosts WHERE host_id = ? AND label = 'workstation'`, id); n != 1 {
		t.Fatal("the label was not trimmed")
	}
	if _, _, err := env.Hub.RedeemHostInvite(ctx, inv.Token, "workstation"); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("second redeem: %v", err)
	}

	if got, err := env.Hub.AuthenticateHost(ctx, secret); err != nil || got != id {
		t.Fatalf("authenticate = %s, %v; want %s", got, err, id)
	}
	must(t, env.Hub.RevokeHost(ctx, id))
	if _, err := env.Hub.AuthenticateHost(ctx, secret); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("authenticate after revoke: %v", err)
	}
	apiErr(t, env.Hub.RevokeHost(ctx, id), 404, "unknown_host", "")
	apiErr(t, env.Hub.RevokeHost(ctx, ids.New(ids.Host)), 404, "unknown_host", "")
}

// The operator pastes the command into a shell, and the hub starts with any of
// these as its public URL.
func TestHostInviteCommandQuotesHubURL(t *testing.T) {
	env := testhub.Start(t)
	for url, want := range map[string]string{
		"https://hub.example":                "https://hub.example",
		"http://192.0.2.7:8080/":             "http://192.0.2.7:8080",
		"https://hub.example/~team/a_b-c%20": "https://hub.example/~team/a_b-c%20",
		"http://[::1]:8080":                  "'http://[::1]:8080'",
		"https://hub.example/$(touch PWNED)": "'https://hub.example/$(touch PWNED)'",
		"https://hub.example/a&b":            "'https://hub.example/a&b'",
		"https://hub.example/a b/":           "'https://hub.example/a b'",
		"https://hub.example/it's":           `'https://hub.example/it'"'"'s'`,
	} {
		env.Hub.Cfg.PublicURL = url
		inv, err := env.Hub.CreateHostInvite(context.Background(), 0)
		must(t, err)
		if want := "printf %s '" + inv.Token + "' | vecnet local enable --web --hub " + want + " --token - --write"; inv.Command != want {
			t.Errorf("public URL %s: command = %s, want %s", url, inv.Command, want)
		}
	}
}

func TestHostInviteLimits(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	for _, ttl := range []time.Duration{-time.Second, 59 * time.Second, 7*24*time.Hour + time.Second} {
		_, err := env.Hub.CreateHostInvite(ctx, ttl)
		apiErr(t, err, 422, "invalid_value", "ttl_seconds")
	}
	week, err := env.Hub.CreateHostInvite(ctx, 7*24*time.Hour)
	must(t, err)
	inv, err := env.Hub.CreateHostInvite(ctx, time.Minute)
	must(t, err)

	_, _, err = env.Hub.RedeemHostInvite(ctx, inv.Token, strings.Repeat("x", 101))
	apiErr(t, err, 422, "invalid_value", "label")
	env.Now.Advance(time.Minute)
	_, _, err = env.Hub.RedeemHostInvite(ctx, inv.Token, "late")
	apiErr(t, err, 410, "host_invite_expired", "")

	// The limit counts characters, not bytes.
	_, _, err = env.Hub.RedeemHostInvite(ctx, week.Token, strings.Repeat("é", 100))
	must(t, err)
	// A used invite stays 401 after its expiry, like one that never existed.
	env.Now.Advance(7 * 24 * time.Hour)
	for _, token := range []string{week.Token, "", "vn_hostinvite_unknown"} {
		if _, _, err := env.Hub.RedeemHostInvite(ctx, token, "late"); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Fatalf("redeem %q: %v", token, err)
		}
	}
}

// Two machines with one invite: both can read it as unused before either
// spends it, and still only one becomes a host.
func TestHostInviteRace(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	inv, err := env.Hub.CreateHostInvite(ctx, 0)
	must(t, err)

	// A redeem reads the clock once, between its read of the invite and its
	// transaction: neither goes on before both have read.
	var read sync.WaitGroup
	read.Add(2)
	env.Hub.Now = func() time.Time {
		read.Done()
		read.Wait()
		return env.Now.Now()
	}
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, _, err := env.Hub.RedeemHostInvite(ctx, inv.Token, "workstation")
			errs <- err
		}()
	}

	first, second := <-errs, <-errs
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, auth.ErrUnauthenticated) {
		t.Fatalf("redeems = %v and %v, want one success and one ErrUnauthenticated", first, second)
	}
	if n := count(t, env, `SELECT count(*) FROM hosts`); n != 1 {
		t.Fatalf("%d hosts, want 1", n)
	}
}

// Host credentials live apart from the others: neither kind works as the other.
func TestHostCredentialIsSeparate(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	inv, err := env.Hub.CreateHostInvite(ctx, 0)
	must(t, err)
	_, secret, err := env.Hub.RedeemHostInvite(ctx, inv.Token, "workstation")
	must(t, err)

	for _, bearer := range []string{inv.Token, secret} {
		if _, err := env.Hub.Auth.Resolve(ctx, bearer); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Fatalf("a host credential resolved as a caller: %v", err)
		}
	}
	_, peerSecret := env.NewPeer("session", "peer")
	for _, bearer := range []string{"", inv.Token, peerSecret, env.OperatorSecret} {
		if _, err := env.Hub.AuthenticateHost(ctx, bearer); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Fatalf("another credential authenticated as a host: %v", err)
		}
	}
}

func TestHostAuditAndStoredHashes(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	inv, err := env.Hub.CreateHostInvite(ctx, 0)
	must(t, err)
	// The label is stored, shown and audited, so credentials in it are masked,
	// and bytes that are not UTF-8 are replaced.
	oldSecret, _ := auth.NewSecret("host")
	id, secret, err := env.Hub.RedeemHostInvite(ctx, inv.Token, " a\xff "+inv.Token+" "+oldSecret+" "+env.OperatorSecret+" ")
	must(t, err)
	const label = "a\ufffd vn_hostinvite_[redacted] vn_host_[redacted] vn_operator_[redacted]"
	if n := count(t, env, `SELECT count(*) FROM hosts WHERE host_id = ? AND label = ?`, id, label); n != 1 {
		t.Fatal("the stored label is not the masked one")
	}
	must(t, env.Hub.RevokeHost(ctx, id))
	// What is refused leaves no row.
	_, _, err = env.Hub.RedeemHostInvite(ctx, inv.Token, "again")
	if err == nil {
		t.Fatal("a used invite was redeemed")
	}
	apiErr(t, env.Hub.RevokeHost(ctx, id), 404, "unknown_host", "")

	rows, err := env.Hub.DB.Query(`SELECT actor || ' ' || action || ' ' || target_ids || ' ' || detail FROM audit
		WHERE action IN ('host_invite', 'host_enrol', 'host_revoke') ORDER BY id`)
	must(t, err)
	defer rows.Close()
	var got []string
	for rows.Next() {
		var row string
		must(t, rows.Scan(&row))
		got = append(got, row)
	}
	must(t, rows.Err())
	want := []string{
		`operator host_invite [] {}`,
		id + ` host_enrol ["` + id + `"] {"label":"` + label + `"}`,
		`operator host_revoke ["` + id + `"] {}`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("audit = %q, want %q", got, want)
	}

	if n := count(t, env, `SELECT count(*) FROM hosts JOIN host_invites USING (host_id)
		WHERE host_id = ? AND secret_hash = ? AND token_hash = ? AND used_at IS NOT NULL`,
		id, auth.HashSecret(secret), auth.HashSecret(inv.Token)); n != 1 {
		t.Fatal("the host and its invite are not stored as hashes that name each other")
	}
}

// newHost enrols a machine named label.
func newHost(t *testing.T, env *testhub.Env, label string) (id, secret string) {
	t.Helper()
	inv, err := env.Hub.CreateHostInvite(t.Context(), 0)
	must(t, err)
	id, secret, err = env.Hub.RedeemHostInvite(t.Context(), inv.Token, label)
	must(t, err)
	return id, secret
}

// oneSession is a report made at now on the machine's clock.
func oneSession(now time.Time, state string) opapi.HostReport {
	return opapi.HostReport{Version: "0.4.0", Label: "workstation", Now: envelope.FormatTime(now), Total: 1, Sessions: []opapi.HostSession{{
		Key: "peer_a", Client: "claude", ID: "a", Name: "astral-golem", Title: "SECRET-TITLE", Cwd: "/secret/path",
		State: state, LastActivity: envelope.FormatTime(now.Add(-5 * time.Minute)),
	}}}
}

func lastSeenColumn(t *testing.T, env *testhub.Env, id string) string {
	t.Helper()
	var seen string
	must(t, env.Hub.DB.QueryRow(`SELECT coalesce(last_seen, '') FROM hosts WHERE host_id = ?`, id).Scan(&seen))
	return seen
}

// vacuumedCopy returns the bytes of the whole database, the WAL included.
func vacuumedCopy(t *testing.T, env *testhub.Env) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "copy.db")
	_, err := env.Hub.DB.Exec(`VACUUM INTO ?`, path)
	must(t, err)
	raw, err := os.ReadFile(path)
	must(t, err)
	return raw
}

func TestHostGoesOffline(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	a, _ := newHost(t, env, "same")
	b, _ := newHost(t, env, "same") // two machines with one name stay separate
	must(t, env.Hub.ReportHost(ctx, a, oneSession(env.Now.Now(), "idle")))
	env.Now.Advance(30 * time.Second) // too soon to be saved, and still the last-seen time
	must(t, env.Hub.ReportHost(ctx, a, oneSession(env.Now.Now(), "idle")))
	received := envelope.FormatTime(env.Now.Now())
	if all, err := env.Hub.Hosts(ctx); err != nil || len(all) != 2 || a == b {
		t.Fatal(all, err)
	}

	env.Now.Advance(89 * time.Second)
	h, err := env.Hub.HostByID(ctx, a)
	must(t, err)
	if !h.Online || len(h.Sessions) != 1 || h.Total != 1 || h.Version != "0.4.0" || h.ReceivedAt == nil || *h.ReceivedAt != received {
		t.Fatalf("after 89 s: %+v", h)
	}

	// Offline from the 90th second, before and after the sweep drops the list.
	env.Now.Advance(time.Second)
	for _, step := range []string{"before the sweep", "after the sweep"} {
		h, err := env.Hub.HostByID(ctx, a)
		must(t, err)
		if h.Online || h.Sessions == nil || len(h.Sessions) != 0 || h.Total != 0 || h.Version != "" || h.ReceivedAt != nil || h.LastSeen == nil || *h.LastSeen != received {
			t.Fatalf("%s: %+v", step, h)
		}
		env.Hub.Tick(ctx, false)
	}
}

func TestHostTimesUseTheHubClock(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	id, _ := newHost(t, env, "workstation")
	hubNow := env.Now.Now()
	activity := func(r opapi.HostReport) (got []string) {
		t.Helper()
		must(t, env.Hub.ReportHost(ctx, id, r))
		h, err := env.Hub.HostByID(ctx, id)
		must(t, err)
		for _, s := range h.Sessions {
			got = append(got, s.LastActivity)
		}
		return got
	}

	r := oneSession(hubNow.Add(3*time.Hour), "idle") // the machine's clock is 3 hours fast
	future, unreadable := r.Sessions[0], r.Sessions[0]
	future.Key, future.LastActivity = "future", envelope.FormatTime(hubNow.Add(9*time.Hour))
	unreadable.Key, unreadable.LastActivity = "unreadable", "yesterday"
	r.Sessions = append(r.Sessions, future, unreadable)
	want := []string{envelope.FormatTime(hubNow.Add(-5 * time.Minute)), envelope.FormatTime(hubNow), ""}
	if got := activity(r); !slices.Equal(got, want) {
		t.Fatalf("fast clock: %q, want %q", got, want)
	}
	if got := activity(r); !slices.Equal(got, want) {
		t.Fatalf("the same report again: %q, want %q", got, want)
	}

	slow := oneSession(hubNow.Add(-3*time.Hour), "idle")
	if got := activity(slow); !slices.Equal(got, want[:1]) {
		t.Fatalf("slow clock: %q, want %q", got, want[:1])
	}
	slow.Now = "noon" // nothing to shift by
	if got, want := activity(slow), envelope.FormatTime(hubNow.Add(-3*time.Hour-5*time.Minute)); !slices.Equal(got, []string{want}) {
		t.Fatalf("unreadable now: %q, want %q", got, want)
	}
}

func TestHostActivityOnlyOnChange(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	id, _ := newHost(t, env, "workstation")
	sub := env.Hub.Activity.Subscribe(t.Context())
	want := func(step string, n int) {
		t.Helper()
		if len(sub.C) != n {
			t.Fatalf("%s: %d events, want %d", step, len(sub.C), n)
		}
		for range n {
			ev := <-sub.C
			raw, err := json.Marshal(ev)
			must(t, err)
			at := envelope.FormatTime(env.Now.Now())
			if ev.Type != "host" || string(raw) != `{"host_id":"`+id+`","at":"`+at+`"}` {
				t.Fatalf("%s: %s %s", step, ev.Type, raw)
			}
		}
	}
	report := func(state string) {
		t.Helper()
		must(t, env.Hub.ReportHost(ctx, id, oneSession(env.Now.Now(), state)))
	}
	report("idle")
	want("first report", 1)
	env.Now.Advance(30 * time.Second)
	report("idle")
	want("times only", 0)
	report("working")
	want("state", 1)
	env.Now.Advance(90 * time.Second)
	env.Hub.Tick(ctx, false)
	env.Hub.Tick(ctx, false)
	want("offline, once", 1)
	report("working")
	want("back online", 1)
	env.Now.Advance(90 * time.Second)
	report("working")
	want("back online before a sweep", 1)

	// The machine sorts by last activity, so new times alone also reorder.
	two := oneSession(env.Now.Now(), "working")
	second := two.Sessions[0]
	second.Key = "peer_b"
	two.Sessions = append(two.Sessions, second)
	must(t, env.Hub.ReportHost(ctx, id, two))
	want("another session", 1)
	slices.Reverse(two.Sessions)
	must(t, env.Hub.ReportHost(ctx, id, two))
	want("order only", 0)

	must(t, env.Hub.RevokeHost(ctx, id))
	want("revoke", 1)
	apiErr(t, env.Hub.RevokeHost(ctx, id), 404, "unknown_host", "")
	want("nothing revoked", 0)
}

// Everything but a time counts as a change, and an equal parent behind another
// pointer does not.
func TestHostChangeOfEachField(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	id, _ := newHost(t, env, "workstation")
	parent := func(key string) *string { return &key }
	base := func() opapi.HostReport {
		r := oneSession(env.Now.Now(), "idle")
		r.Sessions[0].Parent = parent("peer_p")
		return r
	}
	sub := env.Hub.Activity.Subscribe(t.Context())
	report := func(r opapi.HostReport) (events int) {
		t.Helper()
		must(t, env.Hub.ReportHost(ctx, id, r))
		for events = 0; len(sub.C) > 0; events++ {
			<-sub.C
		}
		return events
	}
	report(base())
	for name, tc := range map[string]struct {
		edit func(r *opapi.HostReport, s *opapi.HostSession)
		want int
	}{
		"version":          {func(r *opapi.HostReport, _ *opapi.HostSession) { r.Version = "0.4.1" }, 1},
		"label":            {func(r *opapi.HostReport, _ *opapi.HostSession) { r.Label = "renamed" }, 1},
		"total":            {func(r *opapi.HostReport, _ *opapi.HostSession) { r.Total = 300 }, 1},
		"no session":       {func(r *opapi.HostReport, _ *opapi.HostSession) { r.Sessions, r.Total = nil, 0 }, 1},
		"key":              {func(_ *opapi.HostReport, s *opapi.HostSession) { s.Key = "peer_z" }, 1},
		"client":           {func(_ *opapi.HostReport, s *opapi.HostSession) { s.Client = "other" }, 1},
		"id":               {func(_ *opapi.HostReport, s *opapi.HostSession) { s.ID = "other" }, 1},
		"name":             {func(_ *opapi.HostReport, s *opapi.HostSession) { s.Name = "other" }, 1},
		"unnamed":          {func(_ *opapi.HostReport, s *opapi.HostSession) { s.Unnamed = true }, 1},
		"title":            {func(_ *opapi.HostReport, s *opapi.HostSession) { s.Title = "other" }, 1},
		"cwd":              {func(_ *opapi.HostReport, s *opapi.HostSession) { s.Cwd = "/other" }, 1},
		"model":            {func(_ *opapi.HostReport, s *opapi.HostSession) { s.Model = "other" }, 1},
		"another parent":   {func(_ *opapi.HostReport, s *opapi.HostSession) { s.Parent = parent("peer_q") }, 1},
		"no parent":        {func(_ *opapi.HostReport, s *opapi.HostSession) { s.Parent = nil }, 1},
		"last activity":    {func(_ *opapi.HostReport, s *opapi.HostSession) { s.LastActivity = "" }, 0},
		"an equal parent":  {func(_ *opapi.HostReport, s *opapi.HostSession) { s.Parent = parent("peer_p") }, 0},
		"no label, so old": {func(r *opapi.HostReport, _ *opapi.HostSession) { r.Label = "" }, 0},
	} {
		r := base()
		tc.edit(&r, &r.Sessions[:1][0])
		if got := report(r); got != tc.want {
			t.Errorf("%s: %d events, want %d", name, got, tc.want)
		}
		if got := report(base()); got != tc.want {
			t.Errorf("%s, and back: %d events, want %d", name, got, tc.want)
		}
	}
}

// A machine whose clock or times are far off still gives a time of four-digit
// year, which every reader can parse and compare.
func TestHostTimesStayReadable(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	id, _ := newHost(t, env, "workstation")
	hubNow := env.Now.Now()
	for _, now := range []string{envelope.FormatTime(hubNow.Add(400 * 24 * time.Hour)), "0001-01-01T00:00:00.000Z", "9999-12-31T23:59:59.999Z", "noon"} {
		for _, at := range []string{"0001-01-01T00:00:00.000Z", "9999-12-31T23:59:59.999Z"} {
			r := oneSession(hubNow, "idle")
			r.Now, r.Sessions[0].LastActivity = now, at
			must(t, env.Hub.ReportHost(ctx, id, r))
			h, err := env.Hub.HostByID(ctx, id)
			must(t, err)
			got := h.Sessions[0].LastActivity
			if _, err := envelope.ParseTime(got); err != nil || len(got) != len(envelope.FormatTime(hubNow)) || got > envelope.FormatTime(hubNow) {
				t.Errorf("now %s, last activity %s: %q, %v", now, at, got, err)
			}
		}
	}
}

// What a machine's connection, the operator or another hub process does while a
// report is saved.
func TestHostRowBesideTheSave(t *testing.T) {
	env := testhub.Start(t)
	id, _ := newHost(t, env, "workstation")
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	must(t, env.Hub.ReportHost(gone, id, oneSession(env.Now.Now(), "idle")))
	first := envelope.FormatTime(env.Now.Now())
	if seen := lastSeenColumn(t, env, id); seen != first {
		t.Fatalf("after a machine that hung up: last_seen = %q, want %q", seen, first)
	}

	later := envelope.FormatTime(env.Now.Now().Add(10 * time.Second))
	_, err := env.Hub.DB.Exec(`UPDATE hosts SET last_seen = ? WHERE host_id = ?`, later, id)
	must(t, err)
	if h, err := env.Hub.HostByID(context.Background(), id); err != nil || h.LastSeen == nil || *h.LastSeen != later {
		t.Fatalf("a row later than the snapshot: %+v, %v", h, err)
	}

	_, err = env.Hub.DB.Exec(`UPDATE hosts SET revoked_at = ? WHERE host_id = ?`, later, id)
	must(t, err)
	env.Now.Advance(2 * time.Minute)
	must(t, env.Hub.ReportHost(context.Background(), id, oneSession(env.Now.Now(), "idle")))
	if seen := lastSeenColumn(t, env, id); seen != later {
		t.Fatalf("a revoked row was written: last_seen = %q, want %q", seen, later)
	}
}

func TestHostDatabaseRow(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	id, _ := newHost(t, env, "workstation")
	start := env.Now.Now()
	for _, tc := range []struct{ after, saved time.Duration }{{0, 0}, {59 * time.Second, 0}, {time.Minute, time.Minute}} {
		env.Now.Advance(start.Add(tc.after).Sub(env.Now.Now()))
		must(t, env.Hub.ReportHost(ctx, id, oneSession(env.Now.Now(), "idle")))
		if seen := lastSeenColumn(t, env, id); seen != envelope.FormatTime(start.Add(tc.saved)) {
			t.Fatalf("after %s: last_seen = %s", tc.after, seen)
		}
		// What is not saved yet is still what the operator reads.
		if h, err := env.Hub.HostByID(ctx, id); err != nil || h.LastSeen == nil || *h.LastSeen != envelope.FormatTime(env.Now.Now()) {
			t.Fatalf("after %s: %+v, %v", tc.after, h, err)
		}
	}
	raw := vacuumedCopy(t, env)
	if len(raw) == 0 || bytes.Contains(raw, []byte("SECRET-TITLE")) || bytes.Contains(raw, []byte("/secret/path")) {
		t.Fatal("a title or a path reached the database")
	}

	// A hub that restarts has only the row.
	h, err := env.CloneDB(t).Hub.HostByID(ctx, id)
	must(t, err)
	if h.Online || h.Label != "workstation" || len(h.Sessions) != 0 || h.ReceivedAt != nil || h.LastSeen == nil || *h.LastSeen != envelope.FormatTime(start.Add(time.Minute)) {
		t.Fatalf("after a restart: %+v", h)
	}
}

func TestHostReportRate(t *testing.T) {
	env := testhub.Start(t)
	a, _ := newHost(t, env, "a")
	b, _ := newHost(t, env, "b")
	must(t, env.Hub.TakeHostReport(a))
	must(t, env.Hub.TakeHostReport(b)) // each host has its own second
	env.Now.Advance(999 * time.Millisecond)
	err := env.Hub.TakeHostReport(a)
	apiErr(t, err, 429, "rate_limited", "")
	if details := err.(*hub.APIError).Details; details["retry_after_seconds"] != 1 {
		t.Fatalf("details = %v", details)
	}
	env.Now.Advance(time.Millisecond) // a refused report does not start a new second
	must(t, env.Hub.TakeHostReport(a))
}

func TestHostReportSessionLimit(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	id, _ := newHost(t, env, "workstation")
	r := oneSession(env.Now.Now(), "idle")
	r.Sessions = slices.Repeat(r.Sessions, opapi.MaxHostSessions)
	must(t, env.Hub.ReportHost(ctx, id, r))
	r.Sessions = append(r.Sessions, r.Sessions[0])
	apiErr(t, env.Hub.ReportHost(ctx, id, r), 422, "invalid_value", "sessions")
	if h, err := env.Hub.HostByID(ctx, id); err != nil || len(h.Sessions) != opapi.MaxHostSessions {
		t.Fatalf("a refused report changed the snapshot: %d sessions, %v", len(h.Sessions), err)
	}
}

func TestHostReportLabel(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	id, secret := newHost(t, env, "enrolled")
	for _, tc := range []struct{ step, reported, want string }{
		{"empty", "", "enrolled"},
		{"renamed", " renamed\n", "renamed"},
		{"blank", " ", "renamed"},
		{"credential", secret, "vn_host_[redacted]"},
		// Cut first, the label would keep three characters of the secret.
		{"credential at the cut", strings.Repeat("x", 88) + " " + secret, strings.Repeat("x", 88) + " vn_host_[re"},
		{"long", strings.Repeat("é", 101), strings.Repeat("é", 100)},
	} {
		env.Now.Advance(time.Minute) // due to be saved
		r := oneSession(env.Now.Now(), "idle")
		r.Label = tc.reported
		must(t, env.Hub.ReportHost(ctx, id, r))
		if h, err := env.Hub.HostByID(ctx, id); err != nil || h.Label != tc.want {
			t.Fatalf("%s: label = %q, %v; want %q", tc.step, h.Label, err, tc.want)
		}
		if n := count(t, env, `SELECT count(*) FROM hosts WHERE host_id = ? AND label = ?`, id, tc.want); n != 1 {
			t.Fatalf("%s: the stored label is not %q", tc.step, tc.want)
		}
	}

	// A new name shows before it is saved, also when the next report has none
	// and when the host goes offline.
	r := oneSession(env.Now.Now(), "idle")
	for _, label := range []string{"latest", ""} {
		r.Label = label
		must(t, env.Hub.ReportHost(ctx, id, r))
	}
	for range 2 {
		if h, err := env.Hub.HostByID(ctx, id); err != nil || h.Label != "latest" {
			t.Fatalf("label = %q, %v", h.Label, err)
		}
		env.Now.Advance(90 * time.Second)
		env.Hub.Tick(ctx, false)
	}
}

func TestHostsOrderAndUnknown(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	if all, err := env.Hub.Hosts(ctx); err != nil || all == nil || len(all) != 0 {
		t.Fatalf("no hosts: %#v, %v", all, err)
	}
	last, _ := newHost(t, env, "m")
	twin, _ := newHost(t, env, "b")
	other, _ := newHost(t, env, "b")
	gone, _ := newHost(t, env, "a")
	must(t, env.Hub.RevokeHost(ctx, gone))
	order := func() (got []string) {
		t.Helper()
		all, err := env.Hub.Hosts(ctx)
		must(t, err)
		for _, h := range all {
			got = append(got, h.HostID)
		}
		return got
	}
	want := []string{twin, other}
	slices.Sort(want)
	if got := order(); !slices.Equal(got, append(slices.Clone(want), last)) {
		t.Fatalf("order = %v", got)
	}
	// The order follows the label that is shown, saved or not.
	r := oneSession(env.Now.Now(), "idle")
	must(t, env.Hub.ReportHost(ctx, last, r))
	r.Label = "a"
	must(t, env.Hub.ReportHost(ctx, last, r))
	if got := order(); !slices.Equal(got, append([]string{last}, want...)) {
		t.Fatalf("order after a rename = %v", got)
	}

	for _, id := range []string{gone, ids.New(ids.Host), ""} {
		_, err := env.Hub.HostByID(ctx, id)
		apiErr(t, err, 404, "unknown_host", "")
	}
}

// A report that passed the credential check just before the revoke must not
// bring the machine's sessions back.
func TestHostReportAfterRevoke(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	id, _ := newHost(t, env, "workstation")
	must(t, env.Hub.ReportHost(ctx, id, oneSession(env.Now.Now(), "idle")))
	must(t, env.Hub.RevokeHost(ctx, id))
	sub := env.Hub.Activity.Subscribe(t.Context())
	if err := env.Hub.ReportHost(ctx, id, oneSession(env.Now.Now(), "idle")); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("report after revoke: %v", err)
	}
	env.Now.Advance(90 * time.Second)
	env.Hub.Tick(ctx, false)
	noActivity(t, sub)
}

// A failed save costs a stale row for a minute, not the report.
func TestHostSaveFailureIsLogged(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	id, _ := newHost(t, env, "workstation")
	_, err := env.Hub.DB.Exec(`CREATE TRIGGER reject_save BEFORE UPDATE ON hosts BEGIN SELECT RAISE(ABORT, 'test save failure'); END`)
	must(t, err)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	for range 2 {
		must(t, env.Hub.ReportHost(ctx, id, oneSession(env.Now.Now(), "idle")))
	}
	if h, err := env.Hub.HostByID(ctx, id); err != nil || !h.Online || h.LastSeen == nil {
		t.Fatalf("host = %+v, %v", h, err)
	}
	got := logs.String()
	if strings.Count(got, "test save failure") != 1 || !strings.Contains(got, id) || strings.Contains(got, "SECRET-TITLE") || strings.Contains(got, "/secret/path") {
		t.Fatalf("log = %s", got)
	}
}

// A save that waits for the store's write lock must not hold up a reader.
func TestHostSaveHoldsNoLock(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	id, _ := newHost(t, env, "workstation")
	sub := env.Hub.Activity.Subscribe(t.Context())
	tx, err := env.Hub.DB.BeginTx(ctx, nil) // takes the write lock
	must(t, err)
	defer tx.Rollback()
	done := make(chan error, 1)
	go func() { done <- env.Hub.ReportHost(ctx, id, oneSession(env.Now.Now(), "idle")) }()
	nextActivity(t, sub)
	if h, err := env.Hub.HostByID(ctx, id); err != nil || !h.Online {
		t.Fatalf("host = %+v, %v", h, err)
	}
	must(t, tx.Rollback())
	must(t, <-done)
	// A save that kept the reader waiting would have given up on the write lock.
	if seen := lastSeenColumn(t, env, id); seen != envelope.FormatTime(env.Now.Now()) {
		t.Fatalf("last_seen = %q", seen)
	}
}

// While one save waits for the store's write lock, the other reports neither take
// the connections that everyone needs nor wait: a stop would have to wait as well.
func TestHostSavesLeaveConnections(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	var ids []string
	for range env.Hub.DB.Stats().MaxOpenConnections {
		id, _ := newHost(t, env, "workstation")
		ids = append(ids, id)
	}
	sub := env.Hub.Activity.Subscribe(t.Context())
	tx, err := env.Hub.DB.BeginTx(ctx, nil) // takes the write lock
	must(t, err)
	defer tx.Rollback()
	first := make(chan error, 1)
	go func() { first <- env.Hub.ReportHost(ctx, ids[0], oneSession(env.Now.Now(), "idle")) }()
	nextActivity(t, sub)
	rest := make(chan error, len(ids))
	for _, id := range ids[1:] {
		go func() { rest <- env.Hub.ReportHost(ctx, id, oneSession(env.Now.Now(), "idle")) }()
		nextActivity(t, sub)
	}
	for range ids[1:] {
		select {
		case err := <-rest:
			must(t, err)
		case <-time.After(2 * time.Second): // a save gives up after 5 s
			t.Fatal("a report waits for another host's save")
		}
	}
	for range 20 { // over about 200 ms, so that every save has begun to wait
		within, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := env.Hub.HostByID(within, ids[0])
		cancel()
		if err != nil {
			t.Fatalf("a read beside waiting saves: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	must(t, tx.Rollback())
	must(t, <-first)
	for _, id := range ids[1:] { // the next report writes the row, not one a minute later
		must(t, env.Hub.ReportHost(ctx, id, oneSession(env.Now.Now(), "idle")))
	}
	for _, id := range ids {
		if seen := lastSeenColumn(t, env, id); seen != envelope.FormatTime(env.Now.Now()) {
			t.Errorf("last_seen of %s = %q", id, seen)
		}
	}
}

// Reports, reads and sweeps run at once; the race detector checks the table.
func TestHostTableConcurrentUse(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	id, _ := newHost(t, env, "workstation")
	var wg sync.WaitGroup
	for _, use := range []func() error{
		func() error { return env.Hub.ReportHost(ctx, id, oneSession(env.Now.Now(), "idle")) },
		func() error { return env.Hub.ReportHost(ctx, id, oneSession(env.Now.Now(), "working")) },
		func() error { _ = env.Hub.TakeHostReport(id); return nil }, // mostly refused
		func() error { env.Now.Advance(45 * time.Second); env.Hub.Tick(ctx, false); return nil },
		func() error {
			all, err := env.Hub.Hosts(ctx)
			if err == nil {
				_, err = json.Marshal(all)
			}
			return err
		},
	} {
		wg.Go(func() {
			for range 20 {
				if err := use(); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
}
