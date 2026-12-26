package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/XertroV/vecnet/internal/envelope"
)

// moreHub holds n deliveries and pages them as the hub does. An old one, from
// before v0.3.0, ignores the limit. The events at or before the cursor purged
// are gone. It returns the limits that it was asked for.
func moreHub(t *testing.T, n, purged int, old bool) (string, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/events":
			mu.Lock()
			asked = append(asked, r.URL.Query().Get("limit"))
			mu.Unlock()
			limit := hookPageLimit
			if s := r.URL.Query().Get("limit"); s != "" && !old {
				var err error
				if limit, err = strconv.Atoi(s); err != nil || limit < 1 || limit > hookPageLimit {
					w.WriteHeader(http.StatusUnprocessableEntity)
					fmt.Fprint(w, `{"error":{"code":"invalid_value","message":"limit must be a number from 1 to 500","details":{"field":"limit"}}}`)
					return
				}
			}
			after := 0
			if s := r.URL.Query().Get("after"); s != "" {
				after, _ = strconv.Atoi(strings.TrimPrefix(s, "e1."))
			}
			if after < purged {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprintf(w, `{"error":{"code":"cursor_purged","message":"gone","details":{"oldest_cursor":"e1.%d"}}}`, purged)
				return
			}
			evs := []envelope.Event{}
			for i := after + 1; i <= n && len(evs) < limit; i++ {
				evs = append(evs, hookEvent(i, "text"))
			}
			hookPage(w, evs, fmt.Sprintf("e1.%d", after+len(evs)))
		case "/v1/ack":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			asked = append(asked, "ack "+string(body))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/v1/peers/me":
			_ = json.NewEncoder(w).Encode(map[string]string{"kind": "peer", "peer_id": "peer_me"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(asked) }
}

// A page that ends before the backlog does says so on stderr, with the
// command that reads on; stdout keeps its shape.
func TestInboxSaysThatMoreEventsWait(t *testing.T) {
	const as = "peer_00000000000000000000000002"
	more := func(cursor string) string {
		return "more: vecnet --net 'p' inbox --since '" + cursor + "'\n"
	}
	maybe := func(cursor string) string {
		return "there may be more: vecnet --net 'p' inbox --since '" + cursor + "'\n"
	}
	for _, tc := range []struct {
		name   string
		events int
		args   []string
		lines  int
		hint   string
	}{
		{"empty", 0, nil, 0, ""},
		{"short page", 499, nil, 499, ""},
		{"full page", 500, nil, 500, maybe("e1.500")},
		{"cut by the hub", 510, nil, 500, maybe("e1.500")},
		{"the rest", 510, []string{"--since", "e1.500"}, 10, ""},
		{"cut by --limit", 510, []string{"--limit", "5"}, 5, more("e1.5")},
		{"--limit of the whole page", 5, []string{"--limit", "5"}, 5, ""},
		{"--limit of a full page", 510, []string{"--limit", "500"}, 500, maybe("e1.500")},
		{"acked", 510, []string{"--limit", "5", "--ack"}, 5, "acked e1.5\n" + more("e1.5")},
		{"machine read", 510, []string{"--limit", "5", "--no-display-proof"}, 5, more("e1.5")},
		{"as a peer", 7, []string{"--limit", "5", "--as", as}, 5, "more: vecnet --net 'p' --as '" + as + "' inbox --since 'e1.5'\n"},
	} {
		for _, asJSON := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s json=%v", tc.name, asJSON), func(t *testing.T) {
				hub, _ := moreHub(t, tc.events, 0, false)
				_, env := pinTestEnv(t, "[profiles.p]\nhub=\""+hub+"\"\nsecret=\"vn_peer_synthetic\"\nhub_pubkey=\"ed25519:test\"\n")
				args := append([]string{"inbox"}, tc.args...)
				if asJSON {
					args = append(args, "--json")
				}
				code, out, errs := pinRun(env, args...)
				if code != 0 || errs != tc.hint {
					t.Fatalf("exit %d, stderr %q, want %q", code, errs, tc.hint)
				}
				if !asJSON {
					if n := strings.Count(out, "\n"); n != tc.lines+1 {
						t.Fatalf("%d lines, want the header and %d", n, tc.lines)
					}
					return
				}
				var body map[string]json.RawMessage
				var evs []envelope.Event
				if err := json.Unmarshal([]byte(out), &body); err != nil || json.Unmarshal(body["events"], &evs) != nil {
					t.Fatalf("output %.200q: %v", out, err)
				}
				if len(body) != 2 || body["next_cursor"] == nil || len(evs) != tc.lines {
					t.Fatalf("%d events in an object of %d members", len(evs), len(body))
				}
			})
		}
	}
}

// The hub sends one event more than --limit prints, which tells whether there
// are more, and never the rest of the page. The cursor is that of the last event
// printed. A hub from before the limit gives the same output.
func TestInboxAsksTheHubForItsLimit(t *testing.T) {
	const purgedNote = "vecnet: warning: acked cursor is no longer valid; reading from e1.100 (re-sync threads with `vecnet thread`)\n"
	for _, tc := range []struct {
		name   string
		purged int
		args   []string
		asked  []string
		first  int
		lines  int
		stderr string
	}{
		{"no limit", 0, nil, []string{""}, 1, 500, "there may be more: vecnet --net 'p' inbox --since 'e1.500'\n"},
		{"cut", 0, []string{"--limit", "5"}, []string{"6"}, 1, 5, "more: vecnet --net 'p' inbox --since 'e1.5'\n"},
		{"exactly the rest", 0, []string{"--limit", "5", "--since", "e1.505"}, []string{"6"}, 506, 5, ""},
		{"fewer", 0, []string{"--limit", "5", "--since", "e1.508"}, []string{"6"}, 509, 2, ""},
		{"none", 0, []string{"--limit", "5", "--since", "e1.510"}, []string{"6"}, 511, 0, ""},
		{"acked", 0, []string{"--limit", "5", "--ack"}, []string{"6", `ack {"cursor":"e1.5"}`}, 1, 5, "acked e1.5\nmore: vecnet --net 'p' inbox --since 'e1.5'\n"},
		{"sender chain", 0, []string{"--limit", "1", "--include-sender-chain"}, []string{"2"}, 1, 1, "more: vecnet --net 'p' inbox --since 'e1.1'\n"},
		{"one below the hub's most", 0, []string{"--limit", "499"}, []string{"500"}, 1, 499, "more: vecnet --net 'p' inbox --since 'e1.499'\n"},
		{"the hub's most", 0, []string{"--limit", "500"}, []string{"500"}, 1, 500, "there may be more: vecnet --net 'p' inbox --since 'e1.500'\n"},
		{"above the hub's most", 0, []string{"--limit", "501"}, []string{"500"}, 1, 500, "there may be more: vecnet --net 'p' inbox --since 'e1.500'\n"},
		{"far above it", 0, []string{"--limit", "1000000"}, []string{"500"}, 1, 500, "there may be more: vecnet --net 'p' inbox --since 'e1.500'\n"},
		{"the largest number", 0, []string{"--limit", strconv.Itoa(math.MaxInt)}, []string{"500"}, 1, 500, "there may be more: vecnet --net 'p' inbox --since 'e1.500'\n"},
		{"purged", 100, []string{"--limit", "5"}, []string{"6", "6"}, 101, 5, purgedNote + "more: vecnet --net 'p' inbox --since 'e1.105'\n"},
	} {
		for _, old := range []bool{false, true} {
			for _, asJSON := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s old=%v json=%v", tc.name, old, asJSON), func(t *testing.T) {
					hub, asked := moreHub(t, 510, tc.purged, old)
					_, env := pinTestEnv(t, "[profiles.p]\nhub=\""+hub+"\"\nsecret=\"vn_peer_synthetic\"\nhub_pubkey=\"ed25519:test\"\n")
					args := append([]string{"--json", "inbox"}, tc.args...)
					if !asJSON {
						args = args[1:]
					}
					code, out, errs := pinRun(env, args...)
					if code != 0 || errs != tc.stderr {
						t.Fatalf("exit %d, stderr %q, want %q", code, errs, tc.stderr)
					}
					if got := asked(); !slices.Equal(got, tc.asked) {
						t.Errorf("asked the hub for %q, want %q", got, tc.asked)
					}
					if !asJSON {
						if n := strings.Count(out, "\n"); n != tc.lines+1 {
							t.Errorf("%d lines, want the header and %d", n, tc.lines)
						}
						return
					}
					var page pollBody
					if err := json.Unmarshal([]byte(out), &page); err != nil {
						t.Fatal(err)
					}
					if len(page.Events) != tc.lines || page.NextCursor != fmt.Sprintf("e1.%d", tc.first+tc.lines-1) {
						t.Errorf("%d events up to %s, want %d from %d", len(page.Events), page.NextCursor, tc.lines, tc.first)
					}
					if len(page.Events) > 0 && page.Events[0].Cursor != fmt.Sprintf("e1.%d", tc.first) {
						t.Errorf("the first event is %s, want %d", page.Events[0].Cursor, tc.first)
					}
				})
			}
		}
	}
}
