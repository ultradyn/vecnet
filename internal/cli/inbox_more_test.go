package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/envelope"
)

// moreHub holds n deliveries and pages them as the hub does.
func moreHub(t *testing.T, n int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/events":
			after := 0
			if s := r.URL.Query().Get("after"); s != "" {
				after, _ = strconv.Atoi(strings.TrimPrefix(s, "e1."))
			}
			evs := []envelope.Event{}
			for i := after + 1; i <= n && len(evs) < hookPageLimit; i++ {
				evs = append(evs, hookEvent(i, "text"))
			}
			hookPage(w, evs, fmt.Sprintf("e1.%d", after+len(evs)))
		case "/v1/ack":
			w.WriteHeader(http.StatusNoContent)
		case "/v1/peers/me":
			_ = json.NewEncoder(w).Encode(map[string]string{"kind": "peer", "peer_id": "peer_me"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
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
				_, env := pinTestEnv(t, "[profiles.p]\nhub=\""+moreHub(t, tc.events)+"\"\nsecret=\"vn_peer_synthetic\"\nhub_pubkey=\"ed25519:test\"\n")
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
