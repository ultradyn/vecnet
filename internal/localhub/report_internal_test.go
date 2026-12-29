package localhub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/store"
)

func mustReport(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func sessionKeys(t *testing.T, body []byte, idx int) []string {
	t.Helper()
	var parsed struct {
		Sessions []map[string]any `json:"sessions"`
	}
	mustReport(t, json.Unmarshal(body, &parsed))
	if idx >= len(parsed.Sessions) {
		t.Fatalf("sessions[%d] out of range (len=%d)", idx, len(parsed.Sessions))
	}
	var keys []string
	for k := range parsed.Sessions[idx] {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func manySessions(n int, cwd string, now time.Time) []localapi.Session {
	out := make([]localapi.Session, n)
	for i := range n {
		out[i] = localapi.Session{
			Peer:         fmt.Sprintf("peer_%03d", i),
			Client:       localapi.ClientClaude,
			ID:           fmt.Sprintf("sess-%03d", i),
			Name:         fmt.Sprintf("name-%03d", i),
			Unnamed:      true,
			Cwd:          cwd,
			State:        localapi.StateIdle,
			LastActiveAt: envelope.FormatTime(now.Add(time.Duration(i-n) * time.Minute)),
		}
	}
	return out
}

func openMainHubForReport(t *testing.T, now time.Time) (*hub.Hub, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.OpenWithSynchronous(filepath.Join(dir, "hub.db"), "normal")
	mustReport(t, err)
	t.Cleanup(func() { _ = db.Close() })
	cfg := hub.DefaultConfig()
	cfg.DataDir = dir
	cfg.PublicURL = "https://hub.example"
	h, err := hub.New(db, cfg, func() time.Time { return now })
	mustReport(t, err)
	ctx := context.Background()
	inv, err := h.CreateHostInvite(ctx, 0)
	mustReport(t, err)
	hostID, _, err := h.RedeemHostInvite(ctx, inv.Token, "workstation")
	mustReport(t, err)
	return h, hostID
}

// checkHubAccepts validates body the way httpapi.postHostReport and hub.ReportHost do.
func checkHubAccepts(t *testing.T, h *hub.Hub, hostID string, body []byte) opapi.Host {
	t.Helper()
	if len(body) > opapi.MaxHostReport {
		t.Fatalf("body is %d bytes, exceeds MaxHostReport (%d)", len(body), opapi.MaxHostReport)
	}
	if !utf8.Valid(body) {
		t.Fatal("body contains invalid UTF-8")
	}
	var wire *struct {
		opapi.HostReport
		Sessions []json.RawMessage `json:"sessions"`
	}
	if err := json.Unmarshal(body, &wire); err != nil || wire == nil {
		t.Fatalf("postHostReport JSON decode failed: %v", err)
	}
	rep := wire.HostReport
	rep.Sessions = make([]opapi.HostSession, len(wire.Sessions))
	for i := range wire.Sessions {
		if err := json.Unmarshal(wire.Sessions[i], &rep.Sessions[i]); err != nil {
			t.Fatalf("postHostReport session[%d] decode failed: %v", i, err)
		}
	}
	ctx := context.Background()
	mustReport(t, h.ReportHost(ctx, hostID, rep))
	got, err := h.HostByID(ctx, hostID)
	mustReport(t, err)
	if !got.Online {
		t.Fatal("host is not online after ReportHost")
	}
	return got
}

func TestReportHoldsOnlyWhatTheSpecLists(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	parent := localapi.Session{
		Peer: "peer_p", Client: "agy", ID: "p", Name: "alpha-one-a1b2", Unnamed: true,
		LastActiveAt: envelope.FormatTime(now),
	}
	child := localapi.Session{
		Peer: "peer_c", ParentPeer: "peer_p", Client: "claude", ID: "c", Name: "beta-two-c3d4", Unnamed: true,
		State: localapi.StateWaiting, PID: 4242, TmuxPane: "%3", Address: "claude:c", Version: "2.1.357",
		Title: "Fix <script> & stuff", Cwd: "/work/a&b", Model: "m-1",
		LastActiveAt: envelope.FormatTime(now.Add(-time.Second)),
	}
	rep, body, err := buildReport([]localapi.Session{child, parent}, "w", "0.4.0", now)
	mustReport(t, err)
	if rep.Version != "0.4.0" || rep.Label != "w" || rep.Now != envelope.FormatTime(now) || rep.Total != 2 {
		t.Fatalf("unexpected header: %+v", rep)
	}
	if rep.Sessions[0].Key != "peer_p" || rep.Sessions[0].Parent != nil ||
		rep.Sessions[1].Key != "peer_c" || rep.Sessions[1].Parent == nil || *rep.Sessions[1].Parent != "peer_p" ||
		rep.Sessions[1].State != "waiting" {
		t.Fatalf("unexpected sessions: %+v", rep.Sessions)
	}
	want := []string{"client", "cwd", "id", "key", "last_activity", "model", "name", "parent", "state", "title", "unnamed"}
	if got := sessionKeys(t, body, 1); !slices.Equal(got, want) {
		t.Fatalf("session keys = %v, want %v", got, want)
	}
	// SetEscapeHTML(false): <, > and & are kept literal, not \u003c / \u003e / \u0026.
	if !bytes.Contains(body, []byte("Fix <script> & stuff")) || bytes.Contains(body, []byte(`\u003c`)) || bytes.Contains(body, []byte(`\u0026`)) {
		t.Fatalf("HTML characters were escaped in body: %s", body)
	}
	// Sensitive/local-only fields are absent.
	for _, forbidden := range []string{"4242", "%3", "tmux_pane", "2.1.357", "headless", "addressable"} {
		if bytes.Contains(body, []byte(forbidden)) {
			t.Errorf("body contains local-only token %q: %s", forbidden, body)
		}
	}
}

func TestReportIsCutToTheNewest(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	rep, body, err := buildReport(manySessions(240, "/w", now), "w", "v", now)
	mustReport(t, err)
	if rep.Total != 240 || len(rep.Sessions) != 200 || rep.Sessions[0].Key != "peer_239" || rep.Sessions[199].Key != "peer_040" {
		t.Fatalf("240 cut: total=%d len=%d first=%s last=%s", rep.Total, len(rep.Sessions), rep.Sessions[0].Key, rep.Sessions[len(rep.Sessions)-1].Key)
	}
	if len(body) > opapi.MaxHostReport {
		t.Fatalf("240 cut body too large: %d", len(body))
	}

	rep, body, err = buildReport(manySessions(200, strings.Repeat("\x01", 4096), now), "w", "v", now)
	mustReport(t, err)
	if len(body) > opapi.MaxHostReport || rep.Total != 200 || len(rep.Sessions) >= 200 || len(rep.Sessions) < 30 || rep.Sessions[0].Key != "peer_199" {
		t.Fatalf("byte cut: bytes=%d total=%d len=%d first=%s", len(body), rep.Total, len(rep.Sessions), rep.Sessions[0].Key)
	}
}

func TestSameReportIgnoresTimes(t *testing.T) {
	a := opapi.HostReport{Now: "1", Sessions: []opapi.HostSession{{Key: "k", LastActivity: "1", State: "idle"}}}
	b := opapi.HostReport{Now: "2", Sessions: []opapi.HostSession{{Key: "k", LastActivity: "2", State: "idle"}}}
	if !sameReport(a, b) || a.Sessions[0].LastActivity != "1" {
		t.Fatal("times alone are not a change, and comparing must not modify")
	}
	b.Sessions[0].State = "working"
	if sameReport(a, b) {
		t.Fatal("a new state is a change")
	}

	// Reordering caused only by a new last_activity is not a change either.
	p1 := "peer_p"
	p2 := "peer_p"
	r1 := opapi.HostReport{
		Version: "0.4.0", Label: "w", Now: "t1", Total: 2,
		Sessions: []opapi.HostSession{
			{Key: "peer_a", LastActivity: "t1", State: "idle", Parent: &p1},
			{Key: "peer_b", LastActivity: "t0", State: "working"},
		},
	}
	r2 := opapi.HostReport{
		Version: "0.4.0", Label: "w", Now: "t2", Total: 2,
		Sessions: []opapi.HostSession{
			{Key: "peer_b", LastActivity: "t2", State: "working"},
			{Key: "peer_a", LastActivity: "t1", State: "idle", Parent: &p2},
		},
	}
	if !sameReport(r1, r2) {
		t.Fatal("reordered sessions with identical non-time fields must compare equal")
	}
	if r1.Sessions[0].Key != "peer_a" || r2.Sessions[0].Key != "peer_b" {
		t.Fatal("sameReport mutated input slices")
	}

	// Nil parent vs non-nil parent, and different totals/labels/versions, are changes.
	r3 := r2
	r3.Sessions = slices.Clone(r2.Sessions)
	r3.Sessions[1].Parent = nil
	if sameReport(r1, r3) {
		t.Fatal("dropping a parent must be a change")
	}
	r4 := r2
	r4.Total = 3
	if sameReport(r1, r4) {
		t.Fatal("changing total must be a change")
	}
}

func TestReportDropsMissingParents(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("opted out parent", func(t *testing.T) {
		child := localapi.Session{
			Peer: "peer_child", ParentPeer: "peer_opted_out", Client: "claude", ID: "c",
			LastActiveAt: envelope.FormatTime(now),
		}
		rep, body, err := buildReport([]localapi.Session{child}, "w", "v", now)
		mustReport(t, err)
		if rep.Sessions[0].Parent != nil {
			t.Fatalf("parent = %v, want nil", *rep.Sessions[0].Parent)
		}
		if bytes.Contains(body, []byte("peer_opted_out")) {
			t.Fatalf("opted-out parent key leaked into body: %s", body)
		}
	})

	t.Run("parent cut by 200 session limit", func(t *testing.T) {
		list := manySessions(205, "/w", now)
		// Newest session (peer_204) has oldest session (peer_000, which will be cut) as parent.
		list[204].ParentPeer = "peer_000"
		// Second-newest (peer_203) has kept session (peer_202) as parent.
		list[203].ParentPeer = "peer_202"
		rep, body, err := buildReport(list, "w", "v", now)
		mustReport(t, err)
		if rep.Sessions[0].Key != "peer_204" || rep.Sessions[0].Parent != nil {
			t.Fatalf("cut parent kept on peer_204: %+v", rep.Sessions[0])
		}
		if rep.Sessions[1].Key != "peer_203" || rep.Sessions[1].Parent == nil || *rep.Sessions[1].Parent != "peer_202" {
			t.Fatalf("present parent lost on peer_203: %+v", rep.Sessions[1])
		}
		if bytes.Contains(body, []byte("peer_000")) {
			t.Fatalf("cut parent key peer_000 leaked into body")
		}
		// Original input slice must not be mutated.
		if list[204].ParentPeer != "peer_000" {
			t.Fatal("input list was mutated")
		}
	})

	t.Run("parent cut by byte limit", func(t *testing.T) {
		list := manySessions(200, strings.Repeat("\x01", 4096), now)
		list[199].ParentPeer = "peer_000" // oldest, dropped by 256 KiB cap
		list[197].ParentPeer = "peer_198" // newest neighbor, kept
		rep, body, err := buildReport(list, "w", "v", now)
		mustReport(t, err)
		if len(body) > opapi.MaxHostReport {
			t.Fatalf("body too large: %d", len(body))
		}
		if rep.Sessions[0].Key != "peer_199" || rep.Sessions[0].Parent != nil {
			t.Fatalf("byte-cut parent kept on peer_199: %+v", rep.Sessions[0])
		}
		if rep.Sessions[2].Key != "peer_197" || rep.Sessions[2].Parent == nil || *rep.Sessions[2].Parent != "peer_198" {
			t.Fatalf("kept parent lost on peer_197: %+v", rep.Sessions[2])
		}
		if bytes.Contains(body, []byte("peer_000")) {
			t.Fatal("byte-cut parent key peer_000 leaked into body")
		}
	})

	t.Run("one-char cut parent still respects byte limit", func(t *testing.T) {
		// Replacing `"parent":"p"` (12 bytes) with `"parent":null` (13 bytes) grows
		// every child row by 1 byte; the final report must still fit MaxHostReport.
		list := manySessions(60, strings.Repeat("\x01", 4096), now)
		list[0].Peer = "p"
		for i := 1; i < len(list); i++ {
			list[i].ParentPeer = "p"
		}
		rep, body, err := buildReport(list, "w", "v", now)
		mustReport(t, err)
		if len(body) > opapi.MaxHostReport {
			t.Fatalf("body = %d, exceeds MaxHostReport (%d)", len(body), opapi.MaxHostReport)
		}
		for i, s := range rep.Sessions {
			if s.Parent != nil {
				t.Fatalf("session[%d] still names cut parent %q", i, *s.Parent)
			}
		}
	})

	t.Run("self parent", func(t *testing.T) {
		self := localapi.Session{
			Peer: "peer_self", ParentPeer: "peer_self", Client: "claude", ID: "s",
			LastActiveAt: envelope.FormatTime(now),
		}
		rep, _, err := buildReport([]localapi.Session{self}, "w", "v", now)
		mustReport(t, err)
		if rep.Sessions[0].Parent != nil {
			t.Fatalf("self parent was not cleared: %v", *rep.Sessions[0].Parent)
		}
	})
}

func TestReportAcceptedByHubAtLimits(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	h, hostID := openMainHubForReport(t, now)

	t.Run("empty", func(t *testing.T) {
		rep, body, err := buildReport(nil, "", "0.4.0", now)
		mustReport(t, err)
		if rep.Total != 0 || len(rep.Sessions) != 0 || rep.Label != "unnamed" {
			t.Fatalf("empty report: %+v", rep)
		}
		if !bytes.Contains(body, []byte(`"sessions":[]`)) {
			t.Fatalf("empty sessions serialized as null: %s", body)
		}
		got := checkHubAccepts(t, h, hostID, body)
		if got.Total != 0 || len(got.Sessions) != 0 {
			t.Fatalf("hub stored %+v", got)
		}
	})

	t.Run("exact limits multibyte and control chars", func(t *testing.T) {
		// 100 4-byte runes for label; 200 3-byte runes for text; 1024 bytes of 4-byte runes for cwd.
		label := strings.Repeat("😀", opapi.MaxHostLabel)
		version := strings.Repeat("é", 200)
		title := "\x00\x01\t\n" + strings.Repeat("€", 196)
		cwd := strings.Repeat("😀", 256) // 256 * 4 = 1024 bytes exactly
		sess := localapi.Session{
			Peer: "peer_1", Client: "claude", ID: strings.Repeat("a", 200),
			Name: strings.Repeat("é", 200), Unnamed: true, Title: title,
			Cwd: cwd, Model: strings.Repeat("€", 200), State: localapi.StateWorking,
			LastActiveAt: envelope.FormatTime(now),
		}
		rep, body, err := buildReport([]localapi.Session{sess}, label, version, now)
		mustReport(t, err)
		if utf8.RuneCountInString(rep.Label) != opapi.MaxHostLabel || len(rep.Sessions[0].Cwd) != 1024 ||
			utf8.RuneCountInString(rep.Sessions[0].Title) != 200 {
			t.Fatalf("exact limits altered: labelRunes=%d cwdBytes=%d titleRunes=%d",
				utf8.RuneCountInString(rep.Label), len(rep.Sessions[0].Cwd), utf8.RuneCountInString(rep.Sessions[0].Title))
		}
		got := checkHubAccepts(t, h, hostID, body)
		if len(got.Sessions) != 1 || got.Sessions[0].Cwd != cwd || got.Sessions[0].Title != title {
			t.Fatalf("hub altered exact-limit fields: %+v", got.Sessions)
		}
	})

	t.Run("over limits multibyte control chars invalid UTF-8", func(t *testing.T) {
		// Unaligned cwd ("a" + 4-byte emojis -> 1021 bytes max, never splitting a 4-byte rune)
		// plus invalid UTF-8 bytes (\xff, truncated 3-byte \xe2\x82) and control chars.
		bad := "\xff\xfe\x00\x01\x1f\xe2\x82" + strings.Repeat("😀", 300)
		unalignedCwd := "a" + strings.Repeat("😀", 300) + "\xff\xe2\x82"
		list := make([]localapi.Session, 200)
		for i := range list {
			list[i] = localapi.Session{
				Peer: fmt.Sprintf("peer_%03d_%s", i, bad), Client: bad, ID: bad, Name: bad,
				Unnamed: true, Title: bad, Cwd: unalignedCwd, Model: bad, State: localapi.State("bogus"),
				LastActiveAt: envelope.FormatTime(now.Add(time.Duration(i-200) * time.Second)),
			}
		}
		rep, body, err := buildReport(list, bad, bad, now)
		mustReport(t, err)
		if len(body) > opapi.MaxHostReport || rep.Total != 200 || len(rep.Sessions) == 0 {
			t.Fatalf("over-limit report: bytes=%d total=%d len=%d", len(body), rep.Total, len(rep.Sessions))
		}
		if !utf8.ValidString(rep.Label) || utf8.RuneCountInString(rep.Label) > opapi.MaxHostLabel {
			t.Fatalf("bad label after clip: valid=%v runes=%d", utf8.ValidString(rep.Label), utf8.RuneCountInString(rep.Label))
		}
		for i, s := range rep.Sessions {
			for field, val := range map[string]string{
				"key": s.Key, "client": s.Client, "id": s.ID, "name": s.Name,
				"title": s.Title, "cwd": s.Cwd, "model": s.Model, "last_activity": s.LastActivity,
			} {
				if !utf8.ValidString(val) {
					t.Fatalf("session[%d].%s has invalid UTF-8", i, field)
				}
			}
			if len(s.Cwd) > 1024 || len(s.Cwd) != 1021 { // 1 ('a') + 255*4 ('😀') = 1021 bytes
				t.Fatalf("session[%d].cwd = %d bytes, want 1021 (clipped on rune boundary)", i, len(s.Cwd))
			}
			if s.State != "" {
				t.Fatalf("session[%d].state = %q, want empty for unknown state", i, s.State)
			}
		}
		got := checkHubAccepts(t, h, hostID, body)
		if got.Total != 200 || len(got.Sessions) != len(rep.Sessions) {
			t.Fatalf("hub stored total=%d len=%d, want 200 and %d", got.Total, len(got.Sessions), len(rep.Sessions))
		}
	})
}

func TestReportLabelFallback(t *testing.T) {
	if got := reportLabel(func() (string, error) { return "box-1", nil }); got != "box-1" {
		t.Errorf("got %q, want box-1", got)
	}
	if got := reportLabel(func() (string, error) { return "  box-1\n", nil }); got != "box-1" {
		t.Errorf("trimmed got %q, want box-1", got)
	}
	if got := reportLabel(func() (string, error) { return "", errors.New("boom") }); got != "unnamed" {
		t.Errorf("error fallback got %q, want unnamed", got)
	}
	if got := reportLabel(func() (string, error) { return "   ", nil }); got != "unnamed" {
		t.Errorf("blank fallback got %q, want unnamed", got)
	}

	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		in, want string
	}{
		{"  box\n", "box"},
		{strings.Repeat(" ", opapi.MaxHostLabel) + "realhost", "realhost"},
		{" \t\n", "unnamed"},
	} {
		rep, _, err := buildReport(nil, tc.in, "0.4.0", now)
		mustReport(t, err)
		if rep.Label != tc.want {
			t.Errorf("buildReport label %q -> %q, want %q", tc.in, rep.Label, tc.want)
		}
	}
}

func TestReportDigestMatchesSameReport(t *testing.T) {
	p1, p2 := "peer_p", "peer_p"
	base := opapi.HostReport{
		Version: "0.4.0", Label: "box", Now: "2026-12-24T10:00:00.000Z", Total: 2,
		Sessions: []opapi.HostSession{
			{Key: "peer_a", Client: "claude", ID: "a", Name: "n1", Unnamed: true, Title: "t1", Cwd: "/a", Model: "m1", State: "idle", LastActivity: "t1", Parent: &p1},
			{Key: "peer_b", Client: "agy", ID: "b", Name: "n2", Unnamed: false, Title: "t2", Cwd: "/b", Model: "m2", State: "working", LastActivity: "t0"},
		},
	}
	sameOrderDiffTime := opapi.HostReport{
		Version: "0.4.0", Label: "box", Now: "2026-12-24T11:00:00.000Z", Total: 2,
		Sessions: []opapi.HostSession{
			{Key: "peer_b", Client: "agy", ID: "b", Name: "n2", Unnamed: false, Title: "t2", Cwd: "/b", Model: "m2", State: "working", LastActivity: "t9"},
			{Key: "peer_a", Client: "claude", ID: "a", Name: "n1", Unnamed: true, Title: "t1", Cwd: "/a", Model: "m1", State: "idle", LastActivity: "t8", Parent: &p2},
		},
	}
	diffTitle := sameOrderDiffTime
	diffTitle.Sessions = slices.Clone(sameOrderDiffTime.Sessions)
	diffTitle.Sessions[0].Title = "other"

	diffParentNil := sameOrderDiffTime
	diffParentNil.Sessions = slices.Clone(sameOrderDiffTime.Sessions)
	diffParentNil.Sessions[1].Parent = nil

	emptyParent := ""
	diffParentEmpty := sameOrderDiffTime
	diffParentEmpty.Sessions = slices.Clone(sameOrderDiffTime.Sessions)
	diffParentEmpty.Sessions[1].Parent = &emptyParent

	for name, other := range map[string]opapi.HostReport{
		"reordered with different times": sameOrderDiffTime,
		"different title":                diffTitle,
		"nil parent":                     diffParentNil,
		"empty vs nil parent":            diffParentEmpty,
		"empty report":                   {Version: "0.4.0", Label: "box"},
	} {
		want := sameReport(base, other)
		got := reportDigest(base) == reportDigest(other)
		if got != want {
			t.Errorf("%s: digest equal=%v, sameReport=%v", name, got, want)
		}
	}
	// Distinguishes nil parent from pointer to empty string.
	if reportDigest(diffParentNil) == reportDigest(diffParentEmpty) {
		t.Error("digest did not distinguish nil parent from empty parent string")
	}
	if base.Sessions[0].Key != "peer_a" {
		t.Error("reportDigest mutated input slice order")
	}
}

func TestReportTransportConfig(t *testing.T) {
	s := &Service{}
	hc := s.reportHTTPClient()
	tr, ok := hc.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("transport = %T, want *http.Transport", hc.Transport)
	}
	if tr == http.DefaultTransport {
		t.Fatal("reporter mutated http.DefaultTransport instead of cloning it")
	}
	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout != 20*time.Second || tr.HTTP2.PingTimeout != 15*time.Second {
		t.Fatalf("HTTP2 config = %+v, want SendPingTimeout=20s PingTimeout=15s", tr.HTTP2)
	}
	if err := hc.CheckRedirect(nil, nil); err != http.ErrUseLastResponse {
		t.Fatalf("CheckRedirect = %v, want ErrUseLastResponse", err)
	}
}

func TestReportValidErrorCode(t *testing.T) {
	for _, good := range []string{"unauthenticated", "hub_moved", "rate_limited", "a", "code_123"} {
		if got := validErrorCode(good); got != good {
			t.Errorf("validErrorCode(%q) = %q, want %q", good, got, good)
		}
	}
	for _, bad := range []string{
		"", "UPPER", "has space", "line\nbreak", "1starts_digit", "dash-code",
		strings.Repeat("a", 65), "vn_host_secret123", "vat_secret123", "whsec_secret123", "rt_secret123",
	} {
		if got := validErrorCode(bad); got != "" {
			t.Errorf("validErrorCode(%q) = %q, want empty", bad, got)
		}
	}
}

func TestReporterStoresNoTitlesOrPaths(t *testing.T) {
	// Struct-level invariant: reporter holds no opapi.HostReport or opapi.HostSession
	// fields, only a fixed 32-byte digest, so opted-out titles and paths never
	// persist in reporter memory after a request ends.
	rt := reflect.TypeFor[reporter]()
	for i := range rt.NumField() {
		ft := rt.Field(i).Type
		if ft == reflect.TypeFor[opapi.HostReport]() || ft == reflect.TypeFor[*opapi.HostReport]() ||
			ft == reflect.TypeFor[[]opapi.HostSession]() || ft == reflect.TypeFor[opapi.HostSession]() {
			t.Fatalf("reporter field %s has type %v; reporter must not retain session reports", rt.Field(i).Name, ft)
		}
	}
}
