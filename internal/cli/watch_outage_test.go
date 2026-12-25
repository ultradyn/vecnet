package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// clockWatch is a watcher for hub on a clock that only its pauses move. Before
// the n-th pause (from 1) it calls step, which ends the watch by returning false.
func clockWatch(t *testing.T, getenv func(string) string, forMonitor bool, step func(n int) bool) (*watcher, *hookWatchOutput, *hookWatchOutput) {
	t.Helper()
	out, errs := new(hookWatchOutput), new(hookWatchOutput)
	a := &app{ctx: t.Context(), stdin: strings.NewReader(""), stdout: out, stderr: errs, getenv: getenv}
	c, name, ch, err := a.connect()
	if err != nil {
		t.Fatal(err)
	}
	now, pauses := time.Unix(1000, 0), 0
	w := &watcher{a: a, c: c, ch: ch, name: name, forMonitor: forMonitor, seen: newDedupe(dedupeWindow), now: func() time.Time { return now },
		sleep: func(_ context.Context, d time.Duration) bool {
			now = now.Add(d)
			pauses++
			return step(pauses)
		}}
	w.outage = reconnectStatus{out: errs, name: "watch", now: w.now}
	return w, out, errs
}

// While a delivery is held back, a hub that goes away is reported like any
// outage, and so is its return.
func TestWatchReportsOutageWhileADeliveryIsHeldBack(t *testing.T) {
	key := testIdentityKey(t, "1")
	hub := newPinHub(t, key, nil)
	_, getenv := pinHubConfig(t, hub, "hub_pubkey = \""+key.Pubkey()+"\"\n")
	path, err := statePath(getenv, "p", "")
	if err != nil {
		t.Fatal(err)
	}
	id := hookIdentity{Hub: normalizeHub(hub.URL), Caller: "peer_test", Cred: hookCredential("vn_peer_test")}
	if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	seedState(t, path, hookState{Hub: id.Hub, Caller: id.Caller, Cred: id.Cred})
	hub.down.Store(true)
	w, out, errs := clockWatch(t, getenv, true, func(n int) bool {
		if n == 4 { // 15 s after the delivery was held back
			hub.down.Store(false)
		}
		return n < 10
	})
	ev := hookEvent(1, "held back")
	raw, _ := json.Marshal(ev)
	w.shown, w.identity = &stateFile{path}, &id
	w.deferred = &monitorDeferred{kind: ev.Type, data: string(raw), resume: ev.Cursor, hub: id.Hub}
	if err := w.retryDeferred(); err != nil {
		t.Fatalf("retry ended: %v, stderr %q", err, errs.String())
	}
	if strings.Count(out.String(), "held back") != 1 {
		t.Fatalf("stdout = %q", out.String())
	}
	want := "vecnet: watch: hub unreachable for 6s; reconnecting…\nvecnet: watch: reconnected after 14s\n"
	if errs.String() != want {
		t.Fatalf("stderr = %q, want %q", errs.String(), want)
	}
}

// A hub that has proved its key is not unreachable: what keeps the watch
// waiting is the file of saved keys, and stderr names it once.
func TestWatchNamesUnreadablePinsNotAnOutage(t *testing.T) {
	for _, tc := range []struct {
		name string
		away int // the hub answers only after this many pauses
	}{{"damaged", 0}, {"unreadable", 0}, {"damaged after an outage", 6}} {
		t.Run(tc.name, func(t *testing.T) {
			hub := newPinHub(t, testIdentityKey(t, "1"), nil)
			_, getenv := pinHubConfig(t, hub, "")
			pins, _ := pinsPath(getenv)
			if err := cliFixtureMkdirAll(filepath.Dir(pins), 0700); err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureWriteFile(pins, []byte(`{"p":`), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.name == "unreadable" {
				if runtime.GOOS == "windows" || os.Geteuid() == 0 {
					t.Skip("needs a file its owner cannot read")
				}
				if err := os.Chmod(pins, 0); err != nil {
					t.Fatal(err)
				}
			}
			hub.down.Store(tc.away > 0)
			w, _, errs := clockWatch(t, getenv, false, func(n int) bool {
				if n == tc.away {
					hub.down.Store(false)
				}
				return n < tc.away+8
			})
			if err := w.run(); err != nil {
				t.Fatalf("watch ended: %v", err)
			}
			if n := hub.streams.Load(); n != 0 {
				t.Fatalf("%d streams opened past pins that cannot be read", n)
			}
			outages := min(tc.away, 1)
			if got := errs.String(); strings.Count(got, "\n") != 1+2*outages || strings.Count(got, "unreachable") != outages || strings.Count(got, "reconnected") != outages ||
				!strings.Contains(got, "cannot read the saved hub keys") || !strings.Contains(got, "pins.json") {
				t.Fatalf("stderr = %q", got)
			}
		})
	}
}
