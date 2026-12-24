package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/XertroV/vecnet/internal/envelope"
)

// batchHub serves one page of events, then empty pages; as a stream it sends
// the page and closes. It counts directory requests.
type batchHub struct {
	*httptest.Server
	page    []envelope.Event
	names   atomic.Pointer[string] // the peers array; nil answers 503
	fetches atomic.Int32
}

func newBatchHub(t *testing.T, peers string, page ...envelope.Event) *batchHub {
	t.Helper()
	h := &batchHub{page: page}
	h.names.Store(&peers)
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/peers":
			h.fetches.Add(1)
			names := h.names.Load()
			if names == nil {
				http.Error(w, "directory unavailable", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprintf(w, `{"peers":%s}`, *names)
		case r.Header.Get("Accept") == "text/event-stream":
			w.Header().Set("Content-Type", "text/event-stream")
			for _, ev := range h.page {
				raw, _ := json.Marshal(ev)
				fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", ev.Cursor, ev.Type, raw)
			}
		case r.URL.Query().Get("after") == "":
			hookPage(w, h.page, h.page[len(h.page)-1].Cursor)
		default:
			hookPage(w, nil, r.URL.Query().Get("after"))
		}
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *batchHub) watcher(out, errs *hookWatchOutput) *watcher {
	return &watcher{identityOff: true, a: &app{ctx: context.Background(), stdout: out, stderr: errs}, c: newClient(h.URL, "test"),
		forMonitor: true, seen: newDedupe(dedupeWindow), names: map[string]string{}}
}

func directoryEvent(n int, data string) envelope.Event {
	return envelope.Event{Cursor: fmt.Sprintf("e1.%d", n), Type: "directory_updated", Data: json.RawMessage(data)}
}

func presenceEvent(n int, peer string) envelope.Event {
	return envelope.Event{Cursor: fmt.Sprintf("e1.%d", n), Type: "presence", Data: json.RawMessage(fmt.Sprintf(`{"peer_id":%q,"state":"active"}`, peer))}
}

// batchReaders are the three ways a watch receives events.
var batchReaders = map[string]func(*watcher) error{
	"replay": (*watcher).replay, "long-poll": (*watcher).longPoll, "stream": (*watcher).stream,
}

func TestWatchDirectoryFetchPerPage(t *testing.T) {
	const n = 40
	for _, tc := range []struct {
		name, data string
		want       int32
	}{
		{"runtime status", `{"peer_id":"peer_a","change":"updated","fields":["runtime_status"]}`, 0},
		{"avatar", `{"peer_id":"peer_a","change":"updated","fields":["avatar"]}`, 0},
		{"no fields", `{"peer_id":"peer_a","change":"updated","fields":[]}`, 0},
		{"rename", `{"peer_id":"peer_a","change":"updated","fields":["capabilities","name"]}`, 1},
		{"enrolled", `{"peer_id":"peer_a","change":"enrolled","fields":["name"]}`, 1},
		{"removed", `{"peer_id":"peer_a","change":"removed","fields":[]}`, 1},
		{"unknown change", `{"peer_id":"peer_a"}`, 1},
		{"unknown shape", `[]`, 1},
	} {
		for reader, read := range batchReaders {
			t.Run(tc.name+"/"+reader, func(t *testing.T) {
				var page []envelope.Event
				for i := range n {
					page = append(page, directoryEvent(i+1, tc.data))
				}
				h := newBatchHub(t, `[{"peer_id":"peer_a","name":"Ann"}]`, page...)
				out, errs := new(hookWatchOutput), new(hookWatchOutput)
				w := h.watcher(out, errs)
				if err := read(w); err != nil {
					t.Fatal(err)
				}
				got := h.fetches.Load()
				if reader == "stream" && tc.want > 0 {
					// How many lines wait after each event depends on timing.
					if got < 1 || got > n {
						t.Fatalf("%d directory requests", got)
					}
				} else if got != tc.want {
					t.Fatalf("%d directory requests for %d events, want %d", got, n, tc.want)
				}
				if tc.want > 0 && w.names["peer_a"] != "Ann" {
					t.Fatalf("names = %v", w.names)
				}
				if strings.Count(out.String(), " directory_updated ") != n || errs.String() != "" {
					t.Fatalf("stdout %q stderr %q", out.String(), errs.String())
				}
			})
		}
	}
}

// A peer can enrol and act within one page. Its line carries its name.
func TestWatchNamesPeerEnrolledInTheSamePage(t *testing.T) {
	for reader, read := range batchReaders {
		t.Run(reader, func(t *testing.T) {
			h := newBatchHub(t, `[{"peer_id":"peer_new","name":"New Peer"}]`,
				directoryEvent(1, `{"peer_id":"peer_new","change":"enrolled","fields":["name"]}`), presenceEvent(2, "peer_new"), presenceEvent(3, "peer_new"))
			out := new(hookWatchOutput)
			if err := read(h.watcher(out, new(hookWatchOutput))); err != nil {
				t.Fatal(err)
			}
			if strings.Count(out.String(), "peer_new New_Peer: active") != 2 {
				t.Fatalf("stdout = %q", out.String())
			}
			if reader != "stream" && h.fetches.Load() != 1 {
				t.Fatalf("%d directory requests, want 1", h.fetches.Load())
			}
		})
	}
}

// After a failed fetch any later directory event tries again, even one that
// does not change a name.
func TestWatchRetriesFailedDirectoryFetch(t *testing.T) {
	h := newBatchHub(t, `[]`, directoryEvent(1, `{"peer_id":"peer_a","change":"updated","fields":["avatar"]}`))
	h.names.Store(nil)
	w := h.watcher(new(hookWatchOutput), new(hookWatchOutput))
	w.names["peer_a"] = "Old"
	w.refreshNames()
	if w.names["peer_a"] != "Old" {
		t.Fatalf("failed fetch dropped the names: %v", w.names)
	}
	peers := `[{"peer_id":"peer_a","name":"Ann"}]`
	h.names.Store(&peers)
	if err := w.longPoll(); err != nil {
		t.Fatal(err)
	}
	if h.fetches.Load() != 2 || w.names["peer_a"] != "Ann" {
		t.Fatalf("%d directory requests, names = %v", h.fetches.Load(), w.names)
	}
}
