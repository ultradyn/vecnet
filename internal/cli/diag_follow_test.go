package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/mcpdiag"
)

// diagHub answers GET /v1/diag/mcp from a ring that a test can replace, as a
// restart does. A set answer comes first.
type diagHub struct {
	ring   *mcpdiag.Buffer
	old    bool // an older hub, which does not name its ring
	answer func() (*http.Response, error)
	polls  int
}

func diagAnswer(status int, body string) func() (*http.Response, error) {
	return func() (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
}

func diagRefused() (*http.Response, error) {
	return nil, &net.OpError{Op: "dial", Err: errors.New("connection refused")}
}

func (h *diagHub) RoundTrip(r *http.Request) (*http.Response, error) {
	h.polls++
	if h.answer != nil {
		return h.answer()
	}
	q := r.URL.Query()
	after, _ := strconv.ParseUint(q.Get("after"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	page := map[string]any{"records": h.ring.Snapshot(mcpdiag.Filter{Peer: q.Get("peer"), Limit: limit, After: after, AfterSet: q.Has("after")})}
	if !h.old {
		page["ring"], page["next"] = h.ring.Position()
	}
	raw, _ := json.Marshal(page)
	return diagAnswer(200, string(raw))()
}

func (h *diagHub) restart() { h.ring, h.answer = &mcpdiag.Buffer{}, nil }

func (h *diagHub) emit(n int, label string) {
	for i := range n {
		h.ring.Emit("events.delivery", map[string]any{"peer_id": "peer_1", "event_id": fmt.Sprintf("%s%d", label, i+1)})
	}
}

// runDiag follows h. Each pause of the follower runs the next step, and the
// one after the last step cancels it; the clock moves by the pause.
func runDiag(t *testing.T, h *diagHub, query url.Values, limit int, steps ...func()) (events []string, stderr string, err error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Unix(100, 0)
	c := newClient("http://localhost", "test")
	c.hc.Transport = h
	var out, errs bytes.Buffer
	query.Set("limit", strconv.Itoa(limit))
	d := diagReader{a: &app{ctx: ctx, stdout: &out, stderr: &errs, json: true}, c: c, query: query, limit: limit, follow: true,
		now: func() time.Time { return now },
		sleep: func(_ context.Context, pause time.Duration) bool {
			now = now.Add(pause)
			if len(steps) == 0 {
				cancel()
				return false
			}
			steps[0]()
			steps = steps[1:]
			return true
		}}
	err = d.run()
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var rec mcpdiag.Record
		if line == "" {
			continue
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("stdout line %q: %v", line, err)
		}
		events = append(events, fmt.Sprint(rec.Fields["event_id"]))
	}
	return events, errs.String(), err
}

func diagLabels(n int, label string) (out []string) {
	for i := range n {
		out = append(out, fmt.Sprintf("%s%d", label, i+1))
	}
	return out
}

func TestDiagFollowSurvivesRestart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fresh int // records of the new hub when it is first asked
	}{{"fewer than before", 3}, {"one fewer", 4}, {"as many", 5}, {"more than before", 8}, {"none yet", 0}} {
		for _, old := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s old=%v", tc.name, old), func(t *testing.T) {
				h := &diagHub{ring: &mcpdiag.Buffer{}, old: old}
				h.emit(5, "old")
				events, errs, err := runDiag(t, h, url.Values{}, 4,
					func() { h.restart(); h.emit(tc.fresh, "new") },
					func() { h.emit(1, "late") })
				// The first page is the last --limit records; then nothing is lost.
				want := append(append([]string{"old2", "old3", "old4", "old5"}, diagLabels(tc.fresh, "new")...), "late1")
				if err != nil || errs != "" || fmt.Sprint(events) != fmt.Sprint(want) {
					t.Fatalf("events %v, want %v (stderr %q, err %v)", events, want, errs, err)
				}
			})
		}
	}
}

// Whatever happens between two polls of an older hub, no record is lost or
// printed twice.
func TestDiagFollowOlderHub(t *testing.T) {
	stay := func() {}
	for _, limit := range []int{1, 2, 3, 1000} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			h := &diagHub{ring: &mcpdiag.Buffer{}, old: true}
			h.emit(1, "a")
			events, _, err := runDiag(t, h, url.Values{}, limit,
				func() { h.answer = diagAnswer(502, "") },
				func() { h.answer = nil }, // the hub was there all the time
				func() { h.emit(5, "b") }, stay,
				func() { h.answer = diagRefused },
				func() { h.restart(); h.emit(9, "c") }, stay,
				func() { h.restart(); h.emit(2, "d") })
			want := slices.Concat(diagLabels(1, "a"), diagLabels(5, "b"), diagLabels(9, "c"), diagLabels(2, "d"))
			if err != nil || !slices.Equal(events, want) {
				t.Fatalf("events %v, want %v (err %v)", events, want, err)
			}
			if h.polls > 40 {
				t.Fatalf("%d polls", h.polls)
			}
		})
	}
	t.Run("the last record has left the ring", func(t *testing.T) {
		h := &diagHub{ring: &mcpdiag.Buffer{}, old: true}
		h.emit(3, "a")
		events, _, err := runDiag(t, h, url.Values{}, 100, func() { h.emit(mcpdiag.Capacity, "b") }, stay)
		if want := slices.Concat(diagLabels(3, "a"), diagLabels(mcpdiag.Capacity, "b")); err != nil || !slices.Equal(events, want) {
			t.Fatalf("%d events, want %d (err %v)", len(events), len(want), err)
		}
	})
	t.Run("idle", func(t *testing.T) {
		for _, old := range []bool{false, true} {
			h := &diagHub{ring: &mcpdiag.Buffer{}, old: old}
			h.emit(1, "a")
			// The first page is full, so one poll follows it at once.
			if events, _, err := runDiag(t, h, url.Values{}, 1, stay, stay, stay); err != nil || len(events) != 1 || h.polls != 5 {
				t.Fatalf("old=%v: events %v after %d polls, err %v", old, events, h.polls, err)
			}
		}
	})
}

// A filter that matches nothing leaves the follower's place far behind the
// ring's, which is no restart. Nor is an older hub's silence about its ring.
func TestDiagFollowWithoutRestart(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprintf("old=%v", old), func(t *testing.T) {
			h := &diagHub{ring: &mcpdiag.Buffer{}, old: old}
			h.emit(2, "old")
			quiet := func() { h.ring.Emit("events.delivery", map[string]any{"peer_id": "peer_2", "event_id": "other"}) }
			events, errs, err := runDiag(t, h, url.Values{"peer": {"peer_1"}}, 100, quiet, quiet, func() { h.emit(1, "late") })
			if err != nil || errs != "" || fmt.Sprint(events) != "[old1 old2 late1]" || h.polls != 4 {
				t.Fatalf("events %v after %d polls (stderr %q, err %v)", events, h.polls, errs, err)
			}
		})
	}
}

// The restart in which a hub learns to name its ring is one too.
func TestDiagFollowSurvivesUpgrade(t *testing.T) {
	h := &diagHub{ring: &mcpdiag.Buffer{}, old: true}
	h.emit(5, "old")
	events, _, err := runDiag(t, h, url.Values{}, 100, func() { h.old = false; h.restart(); h.emit(2, "new") })
	if err != nil || fmt.Sprint(events) != "[old1 old2 old3 old4 old5 new1 new2]" {
		t.Fatalf("events %v, err %v", events, err)
	}
}

// A hub that names another ring in every answer costs one extra poll each
// second, not a busy loop.
func TestDiagFollowRingChangesEveryTime(t *testing.T) {
	h := &diagHub{}
	h.answer = func() (*http.Response, error) {
		return diagAnswer(200, fmt.Sprintf(`{"records":[{"sequence":1,"time":"2026-01-01T00:00:00Z","fields":{"event_id":"e"}}],"ring":"r%d","next":2}`, h.polls))()
	}
	events, _, err := runDiag(t, h, url.Values{}, 100, func() {}, func() {})
	if err != nil || len(events) != 3 || h.polls != 5 {
		t.Fatalf("events %v after %d polls, err %v", events, h.polls, err)
	}
}

func TestDiagFollowWaitsOutAnOutage(t *testing.T) {
	for name, down := range map[string]func() (*http.Response, error){
		"refused": diagRefused,
		"502":     diagAnswer(502, "<html>bad gateway</html>"),
		"503":     diagAnswer(503, ""),
		"504":     diagAnswer(504, ""),
	} {
		t.Run(name, func(t *testing.T) {
			h := &diagHub{ring: &mcpdiag.Buffer{}}
			h.emit(2, "old")
			stay := func() {}
			events, errs, err := runDiag(t, h, url.Values{}, 100, func() { h.answer = down }, stay, stay, stay, stay,
				func() { h.restart(); h.emit(3, "new") })
			if err != nil || fmt.Sprint(events) != "[old1 old2 new1 new2 new3]" {
				t.Fatalf("events %v, err %v", events, err)
			}
			lines := strings.Split(strings.TrimSpace(errs), "\n")
			if len(lines) != 2 || !strings.HasPrefix(lines[0], "vecnet: diag mcp: hub unreachable for ") || !strings.HasSuffix(lines[0], "s; reconnecting…") ||
				!strings.HasPrefix(lines[1], "vecnet: diag mcp: reconnected after ") {
				t.Fatalf("stderr %q", errs)
			}
		})
	}
}

func TestDiagEndsOnOtherErrors(t *testing.T) {
	envelope := func(code string) string { return `{"error":{"code":"` + code + `","message":"m","details":{}}}` }
	for _, tc := range []struct {
		name   string
		answer func() (*http.Response, error)
		follow bool
		status int // 0: a network error
	}{
		{"401", diagAnswer(401, envelope("unauthenticated")), true, 401},
		{"403", diagAnswer(403, envelope("forbidden")), true, 403},
		{"410", diagAnswer(410, envelope("hub_moved")), true, 410},
		{"500", diagAnswer(500, envelope("internal")), true, 500},
		{"snapshot refused", diagRefused, false, 0},
		{"snapshot 502", diagAnswer(502, ""), false, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &diagHub{answer: tc.answer}
			c := newClient("http://localhost", "test")
			c.hc.Transport = h
			var errs bytes.Buffer
			d := diagReader{a: &app{ctx: context.Background(), stdout: io.Discard, stderr: &errs}, c: c, query: url.Values{}, limit: 100, follow: tc.follow,
				sleep: func(context.Context, time.Duration) bool { t.Error("waited"); return false }}
			err := d.run()
			var hub *hubError
			var network *netError
			if tc.status == 0 {
				if !errors.As(err, &network) {
					t.Fatalf("err = %v, want a network error", err)
				}
			} else if !errors.As(err, &hub) || hub.Status != tc.status {
				t.Fatalf("err = %v, want status %d", err, tc.status)
			}
			if h.polls != 1 || errs.Len() != 0 {
				t.Fatalf("%d polls, stderr %q", h.polls, errs.String())
			}
		})
	}
}

// Stopping a follower that waits for its hub is a normal end.
func TestDiagFollowStoppedInAnOutage(t *testing.T) {
	h := &diagHub{answer: diagRefused}
	events, errs, err := runDiag(t, h, url.Values{}, 100, func() {})
	if err != nil || errs != "" || len(events) != 0 || h.polls != 2 {
		t.Fatalf("events %v after %d polls (stderr %q, err %v)", events, h.polls, errs, err)
	}
}
