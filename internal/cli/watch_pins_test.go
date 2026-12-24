package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
)

// provedWatch is a watch on a clock of its own that has proved the hub's key
// and saved it in the pins only: the config does not name it.
func provedWatch(t *testing.T, hub *pinHub, step func(n int) bool) (w *watcher, pins string, out, errs *hookWatchOutput) {
	t.Helper()
	_, getenv := pinHubConfig(t, hub, "")
	w, out, errs = clockWatch(t, getenv, false, step)
	if err := w.verifyConnection(); err != nil || w.pin == "" {
		t.Fatalf("first connection: %v, key %q", err, w.pin)
	}
	pins, err := pinsPath(getenv)
	if err != nil {
		t.Fatal(err)
	}
	hub.bearers.Store(0)
	return w, pins, out, errs
}

// runBounded runs w until its clock ends it. A stream that it must not open
// would stay open, so the run is cut short then.
func runBounded(t *testing.T, w *watcher) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	w.a.ctx = ctx
	if err := w.run(); err != nil {
		t.Fatalf("watch ended: %v", err)
	}
}

// damagePins makes the saved keys unreadable on every system.
func damagePins(t *testing.T, pins string) {
	t.Helper()
	if err := cliFixtureWriteFile(pins, []byte(`{"p":`), 0600); err != nil {
		t.Fatal(err)
	}
}

// Saved keys that cannot be read may hold a pin that the address does not
// prove. The watch waits for them and sends no credential meanwhile.
func TestWatchSendsNoCredentialPastUnreadablePins(t *testing.T) {
	unproved := func(hub *pinHub) { hub.legacy.Store(true) }
	// The address answers with an identity that names another one.
	alias := func(hub *pinHub) {
		serve := hub.Config.Handler
		hub.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/hub/identity" {
				serve.ServeHTTP(w, r)
				return
			}
			key := hub.signer.Load()
			sig, err := key.SignChallenge("http://elsewhere.example", r.URL.Query().Get("challenge"))
			if err != nil {
				t.Error(err)
			}
			_ = json.NewEncoder(w).Encode(envelope.HubIdentity{Pubkey: key.Pubkey(), PublicURL: "http://elsewhere.example", ChallengeSig: sig})
		})
	}
	for _, tc := range []struct {
		name   string
		answer func(*pinHub)
	}{{"no identity", unproved}, {"another address", alias}} {
		t.Run("at the start/"+tc.name, func(t *testing.T) {
			hub := newPinHub(t, testIdentityKey(t, "1"), nil)
			tc.answer(hub)
			_, getenv := pinHubConfig(t, hub, "")
			pins, _ := pinsPath(getenv)
			if err := cliFixtureMkdirAll(filepath.Dir(pins), 0700); err != nil {
				t.Fatal(err)
			}
			damagePins(t, pins)
			w, _, errs := clockWatch(t, getenv, false, func(n int) bool { return n < 8 })
			runBounded(t, w)
			requireWaitsForPins(t, hub, errs)
		})
	}
	t.Run("after a proof", func(t *testing.T) {
		hub := newPinHub(t, testIdentityKey(t, "1"), nil)
		w, pins, _, errs := provedWatch(t, hub, func(n int) bool { return n < 8 })
		damagePins(t, pins)
		unproved(hub)
		runBounded(t, w)
		requireWaitsForPins(t, hub, errs)
	})
}

// requireWaitsForPins checks that no credential was sent, and that stderr
// blames the file once and not the hub.
func requireWaitsForPins(t *testing.T, hub *pinHub, errs *hookWatchOutput) {
	t.Helper()
	if n := hub.bearers.Load(); n != 0 {
		t.Errorf("%d requests with the credential", n)
	}
	if got := errs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "cannot read the saved hub keys") {
		t.Errorf("stderr = %q", got)
	}
}

// The same in a whole watch whose stream ends, and which goes on by itself
// once the keys can be read and the hub proves one of them.
func TestWatchReconnectWaitsForReadablePins(t *testing.T) {
	fastWatchBackoff(t)
	hub := newPinHub(t, testIdentityKey(t, "1"), nil)
	_, getenv := pinHubConfig(t, hub, "")
	pins, _ := pinsPath(getenv)
	out, errs, stop := runNoticeWatch(t, getenv)
	awaitNotice(t, func() bool { return strings.Contains(out.String(), "delivery 1") }, 20*time.Second)
	saved := pinRead(t, pins)
	damagePins(t, pins)
	hub.legacy.Store(true)
	before := hub.bearers.Load()
	hub.end <- struct{}{}
	awaitNotice(t, func() bool { return strings.Contains(errs.String(), "cannot read the saved hub keys") }, 20*time.Second)
	time.Sleep(200 * time.Millisecond) // more attempts
	if n := hub.bearers.Load() - before; n != 0 {
		t.Fatalf("%d requests with the credential", n)
	}
	if err := cliFixtureWriteFile(pins, saved, 0600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // the pin is known again, and the hub still does not prove it
	if n := hub.bearers.Load() - before; n != 0 {
		t.Fatalf("%d requests with the credential to a hub that does not prove the pin", n)
	}
	hub.legacy.Store(false)
	awaitNotice(t, func() bool { return strings.Contains(out.String(), "delivery 2") }, 20*time.Second)
	stop()
	if n := strings.Count(errs.String(), "cannot read the saved hub keys"); n != 1 {
		t.Fatalf("told %d times: %q", n, errs.String())
	}
}

// A move that falls due while the saved keys cannot be read waits, and so does
// the watch: the old address need not be the hub any more.
func TestWatchDueMoveWithUnreadablePins(t *testing.T) {
	t.Run("damaged", func(t *testing.T) {
		dueMoveWithUnreadPins(t, func(pins string) (release func()) {
			saved := pinRead(t, pins)
			damagePins(t, pins)
			return func() {
				if err := cliFixtureWriteFile(pins, saved, 0600); err != nil {
					t.Fatal(err)
				}
			}
		})
	})
	t.Run("unreadable", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs a file its owner cannot read; follow_busy_windows_test.go covers a busy file")
		}
		dueMoveWithUnreadPins(t, func(pins string) (release func()) {
			if err := os.Chmod(pins, 0); err != nil {
				t.Fatal(err)
			}
			return func() {
				if err := os.Chmod(pins, 0600); err != nil {
					t.Fatal(err)
				}
			}
		})
	})
}

// dueMoveWithUnreadPins lets a move fall due between block and its release,
// while the old address has stopped proving its key.
func dueMoveWithUnreadPins(t *testing.T, block func(pins string) (release func())) {
	t.Helper()
	key := testIdentityKey(t, "1")
	hub, target := newPinHub(t, key, nil), newPinHub(t, key, nil)
	now := time.Now()
	n := envelope.HubNotice{NoticeID: "ntc_01ARZ3NDEKTSV4RRFFQ69G5FAV", Kind: "moving", Hub: hub.URL, NewURL: target.URL, Message: "move",
		At: envelope.FormatTime(now), IssuedAt: envelope.FormatTime(now), ExpiresAt: envelope.FormatTime(now.Add(time.Hour))}
	if err := key.SignNotice(&n); err != nil {
		t.Fatal(err)
	}
	var release func()
	var w *watcher
	unread := int32(-1) // requests with the credential while the keys could not be read
	w, pins, out, errs := provedWatch(t, hub, func(pause int) bool {
		if pause == 4 {
			unread = hub.bearers.Load()
			release()
		}
		w.moveDue = now // the clock of the watch does not move this one
		return pause < 20 && target.streams.Load() == 0
	})
	w.move, w.moveDue = &n, now
	release = block(pins)
	hub.legacy.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	w.a.ctx = ctx
	delivered := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		target.streams.Add(1)
		cancel()
	})
	target.events.Store(&delivered)
	if err := w.run(); err != nil {
		t.Fatalf("watch ended: %v; stdout %q, stderr %q", err, out.String(), errs.String())
	}
	if unread != 0 || hub.bearers.Load() != 0 {
		t.Errorf("%d requests with the credential to the old address, %d of them before the keys could be read", hub.bearers.Load(), unread)
	}
	if target.streams.Load() == 0 || strings.Count(out.String(), "relocation_unverified") != 1 {
		t.Errorf("not followed once the keys could be read: stdout %q, stderr %q", out.String(), errs.String())
	}
	if strings.Contains(errs.String(), "unreachable") || strings.Count(errs.String(), "cannot read the saved hub keys") != 1 {
		t.Errorf("stderr = %q", errs.String())
	}
}

// A watch keeps to the key it has proved, also when the saved one is gone.
func TestWatchKeepsToTheKeyItProved(t *testing.T) {
	first, other := testIdentityKey(t, "1"), testIdentityKey(t, "2")
	forget := func(t *testing.T, pins string) {
		if err := os.Remove(pins); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("no identity", func(t *testing.T) {
		hub := newPinHub(t, first, nil)
		w, pins, _, _ := provedWatch(t, hub, nil)
		forget(t, pins)
		hub.legacy.Store(true)
		if err := w.verifyConnection(); err == nil {
			t.Fatal("went on without a proof")
		}
		hub.legacy.Store(false)
		if err := w.verifyConnection(); err != nil {
			t.Fatal(err)
		}
		if records, err := readPins(pins); err != nil || records["p"].Pubkey != first.Pubkey() {
			t.Fatalf("key not saved again: %+v %v", records, err)
		}
	})
	t.Run("another key", func(t *testing.T) {
		hub := newPinHub(t, first, nil)
		w, pins, _, _ := provedWatch(t, hub, nil)
		forget(t, pins)
		hub.serve(other, nil)
		var re *relocationError
		if err := w.verifyConnection(); !errors.As(err, &re) || re.Code != "hub_identity_changed" {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("a notice signed by another key", func(t *testing.T) {
		hub := newPinHub(t, first, nil)
		w, pins, _, _ := provedWatch(t, hub, nil)
		target, calls := identityStub(t, other, nil)
		forget(t, pins)
		hub.serve(other, nil)
		n := envelope.HubNotice{NoticeID: "ntc_01ARZ3NDEKTSV4RRFFQ69G5FAV", Kind: "moving", Hub: hub.URL, NewURL: target.URL, Message: "move",
			IssuedAt: envelope.FormatTime(time.Now()), ExpiresAt: envelope.FormatTime(time.Now().Add(time.Hour))}
		if err := other.SignNotice(&n); err != nil {
			t.Fatal(err)
		}
		var re *relocationError
		if err := w.followNotice(n, false); !errors.As(err, &re) || re.Reason != "invalid moving notice signature" || calls.Load() != 0 {
			t.Fatalf("error = %v, new address contacted %d times", err, calls.Load())
		}
	})
	t.Run("a moving notice", func(t *testing.T) {
		noMoveJitter(t)
		hub := newPinHub(t, first, nil)
		w, pins, out, _ := provedWatch(t, hub, nil)
		damagePins(t, pins)
		at := envelope.FormatTime(time.Now())
		n := envelope.HubNotice{NoticeID: "ntc_01ARZ3NDEKTSV4RRFFQ69G5FAV", Kind: "moving", Hub: hub.URL, NewURL: "http://127.0.0.1:9", Message: "move",
			At: at, IssuedAt: at, ExpiresAt: envelope.FormatTime(time.Now().Add(time.Hour))}
		if err := first.SignNotice(&n); err != nil {
			t.Fatal(err)
		}
		hub.notice.Store(&n)
		w.refreshMoving()
		w.stopMoveTimer()
		if out.String() != "" {
			t.Fatalf("the move was dropped: %q", out.String())
		}
	})
}

// Whether the profile followed a move cannot be told without the saved keys.
// That is no fault of the hub either.
func TestWatchChangedProfileWithUnreadablePins(t *testing.T) {
	hub := newPinHub(t, testIdentityKey(t, "1"), nil)
	w, pins, _, errs := provedWatch(t, hub, func(n int) bool { return n < 8 })
	conf := w.a.getenv("VECNET_CONFIG")
	body := bytes.ReplaceAll(pinRead(t, conf), []byte(hub.URL), []byte("http://127.0.0.1:9"))
	if err := cliFixtureWriteFile(conf, body, 0600); err != nil {
		t.Fatal(err)
	}
	// A directory in the place of the lock file fails every lock at once.
	if err := os.RemoveAll(pins + ".lock"); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureMkdirAll(pins+".lock", 0700); err != nil {
		t.Fatal(err)
	}
	runBounded(t, w)
	if got := errs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "cannot check whether the profile followed a move") {
		t.Fatalf("stderr = %q", got)
	}
}

// Each kind of delay of a move is told once per notice, also when they take turns.
func TestWatchTellsEachDelayOfAMoveOnce(t *testing.T) {
	h := newMovingHubs(t)
	cfg, err := loadConfig(h.path)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	w := &watcher{a: &app{ctx: context.Background(), getenv: h.env, stdout: &out, stderr: new(bytes.Buffer)}, c: newClient(h.from, "secret"), name: "p", profile: cfg.Profiles["p"], forMonitor: true}
	away := h.notice
	away.NewURL = "http://127.0.0.1:1"
	key := testIdentityKey(t, "1")
	if err := key.SignNotice(&away); err != nil {
		t.Fatal(err)
	}
	pins := h.pins(t)
	if err := cliFixtureMkdirAll(pins+".lock", 0700); err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		n, want := h.notice, errMoveUnsaved
		if i%2 == 1 {
			n, want = away, errMoveUnavailable
		}
		if err := w.followNotice(n, false); !errors.Is(err, want) {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	if n := strings.Count(out.String(), "relocation_unverified"); n != 2 {
		t.Fatalf("told %d times: %s", n, out.String())
	}
}
