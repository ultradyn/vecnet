package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hubid"
	"github.com/XertroV/vecnet/internal/platform"
)

// readOnlyDir makes dir unwritable until the test ends.
func readOnlyDir(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	if err := cliFixtureChmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cliFixtureChmod(dir, 0700) })
}

// A monitor that cannot record what it shows still shows it, and says once
// that a repeat is possible.
func TestWatchPrintsWithoutWritableState(t *testing.T) {
	for _, tc := range []struct {
		name string
		fix  string // the path the warning tells the user to fix, from the state directory
		deny func(*testing.T, *displayFixture)
	}{
		// The lock opens here, so only the state write would fail.
		{"state directory", ".", func(t *testing.T, f *displayFixture) { readOnlyDir(t, filepath.Dir(f.path)) }},
		{"no state directory", "..", func(t *testing.T, f *displayFixture) {
			if err := os.RemoveAll(filepath.Dir(f.path)); err != nil {
				t.Fatal(err)
			}
			readOnlyDir(t, filepath.Dir(f.env["VECNET_CONFIG"]))
		}},
		{"lock file", "p.json.lock", func(t *testing.T, f *displayFixture) { readOnlyDir(t, f.path+".lock") }},
		{"another peer's state", ".", func(t *testing.T, f *displayFixture) {
			seedState(t, f.path, hookState{Hub: f.hub, Caller: "peer_other", Displayed: []string{"dly_1", "dly_2"}})
			readOnlyDir(t, filepath.Dir(f.path))
		}},
		// As left by a run under another account.
		{"closed state directory", ".", func(t *testing.T, f *displayFixture) {
			if runtime.GOOS == "windows" {
				t.Skip("the fixture ACL denies only writes")
			}
			readOnlyDir(t, filepath.Dir(f.path))
			if err := os.Chmod(filepath.Dir(f.path), 0); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDisplayFixture(t)
			f.pin(t)
			replayed := f.delivery()
			tc.deny(t, f)
			before, _ := os.ReadFile(f.path)
			out, errs := new(hookWatchOutput), new(hookWatchOutput)
			stream, stop := f.watchErr(t, out, errs, true)
			stream.frames <- []envelope.Event{replayed, hookEvent(2, "second delivery")}
			for got := f.ack(t); got != "e1.2"; got = f.ack(t) {
			}
			if code := stop(); code != 0 {
				t.Fatalf("watch exit = %d: %s", code, errs.String())
			}
			if strings.Count(out.String(), "live delivery") != 1 || strings.Count(out.String(), "second delivery") != 1 {
				t.Fatalf("output = %q, stderr = %q", out.String(), errs.String())
			}
			if strings.Count(errs.String(), "\n") != 1 || !strings.Contains(errs.String(), "not writable") || !strings.Contains(errs.String(), "shown again") || !strings.Contains(errs.String(), "fix the access to "+filepath.Join(filepath.Dir(f.path), tc.fix)+" to end that") {
				t.Fatalf("want one warning, got %q", errs.String())
			}
			if after, _ := os.ReadFile(f.path); string(after) != string(before) {
				t.Fatalf("state changed: %s -> %s", before, after)
			}
		})
	}
}

// What the state says about a delivery still counts while it can be read.
func TestWatchHonoursReadOnlyState(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		seed       func(*testing.T, *displayFixture)
	}{
		{"claim", "claimed for Codex", func(t *testing.T, f *displayFixture) {
			seedState(t, f.path, hookState{Hub: f.hub, Caller: "peer_test", Claims: []claimRef{{ID: "dly_1", Claim: "nonce"}}})
		}},
		{"claim from the previous hub", "claimed for Codex", func(t *testing.T, f *displayFixture) {
			seedState(t, f.path, hookState{Hub: "http://previous-hub.example", Caller: "peer_test", Claims: []claimRef{{ID: "dly_1", Claim: "nonce"}}})
		}},
		{"corrupt", "cannot be read", func(t *testing.T, f *displayFixture) {
			if err := cliFixtureWriteFile(f.path, []byte(`{"hub":`), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"busy", "another vecnet process", func(t *testing.T, f *displayFixture) {
			unlock, err := lockPath(t.Context(), f.path+".lock")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(unlock)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fastWatchBackoff(t)
			f := newDisplayFixture(t)
			f.pin(t)
			tc.seed(t, f)
			readOnlyDir(t, filepath.Dir(f.path))
			out, errs := new(hookWatchOutput), new(hookWatchOutput)
			stream, stop := f.watchErr(t, out, errs, true)
			stream.frames <- []envelope.Event{f.delivery()}
			waitDisplayBlocked(t, f, stream, out)
			waitHookOutput(t, errs, tc.want)
			stop()
			if out.String() != "" || strings.Contains(errs.String(), "messages are shown") {
				t.Fatalf("output = %q, stderr = %q", out.String(), errs.String())
			}
		})
	}
	t.Run("displayed", func(t *testing.T) {
		f := newDisplayFixture(t)
		f.pin(t)
		seedState(t, f.path, hookState{Hub: f.hub, Caller: "peer_test", Displayed: []string{"dly_1"}})
		readOnlyDir(t, filepath.Dir(f.path))
		out := new(hookWatchOutput)
		stream, stop := f.watch(t, out, true)
		stream.frames <- []envelope.Event{f.delivery()}
		f.ack(t)
		stop()
		if out.String() != "" {
			t.Fatalf("delivery shown twice: %q", out.String())
		}
	})
}

// Making the directory writable ends the unrecorded printing, as the warning
// says, while the same stream stays open.
func TestWatchRecordsAgainOnceStateIsWritable(t *testing.T) {
	for _, tc := range []struct {
		name string
		deny func(*testing.T, *displayFixture) string // returns the directory to open again
	}{
		{"state directory", func(t *testing.T, f *displayFixture) string {
			readOnlyDir(t, filepath.Dir(f.path))
			return filepath.Dir(f.path)
		}},
		{"no state directory", func(t *testing.T, f *displayFixture) string {
			if err := os.RemoveAll(filepath.Dir(f.path)); err != nil {
				t.Fatal(err)
			}
			readOnlyDir(t, filepath.Dir(f.env["VECNET_CONFIG"]))
			return filepath.Dir(f.env["VECNET_CONFIG"])
		}},
		{"closed state directory", func(t *testing.T, f *displayFixture) string {
			if runtime.GOOS == "windows" {
				t.Skip("the fixture ACL denies only writes")
			}
			readOnlyDir(t, filepath.Dir(f.path))
			if err := os.Chmod(filepath.Dir(f.path), 0); err != nil {
				t.Fatal(err)
			}
			return filepath.Dir(f.path)
		}},
		{"closed state directory without a state", func(t *testing.T, f *displayFixture) string {
			if runtime.GOOS == "windows" {
				t.Skip("the fixture ACL denies only writes")
			}
			if err := os.Remove(f.path); err != nil {
				t.Fatal(err)
			}
			readOnlyDir(t, filepath.Dir(f.path))
			if err := os.Chmod(filepath.Dir(f.path), 0); err != nil {
				t.Fatal(err)
			}
			return filepath.Dir(f.path)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := stateReprobe
			stateReprobe = 0
			t.Cleanup(func() { stateReprobe = saved })
			f := newDisplayFixture(t)
			f.pin(t)
			first := f.delivery()
			dir := tc.deny(t, f)
			out, errs := new(hookWatchOutput), new(hookWatchOutput)
			stream, stop := f.watchErr(t, out, errs, true)
			stream.frames <- []envelope.Event{first}
			waitHookOutput(t, errs, "not writable")
			if err := cliFixtureChmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			stream.frames <- []envelope.Event{hookEvent(2, "second delivery")}
			for got := f.ack(t); got != "e1.2"; got = f.ack(t) {
			}
			select {
			case <-stream.closed:
				t.Fatalf("the delivery was held back: %q", errs.String())
			default:
			}
			if code := stop(); code != 0 {
				t.Fatalf("watch exit = %d: %s", code, errs.String())
			}
			if strings.Count(out.String(), "live delivery") != 1 || strings.Count(out.String(), "second delivery") != 1 || strings.Count(errs.String(), "\n") != 1 {
				t.Fatalf("output = %q, stderr = %q", out.String(), errs.String())
			}
			if s := readHookState(t, f.path); !slices.Equal(s.Displayed, []string{"dly_2"}) {
				t.Fatalf("recorded deliveries = %q, want only the second", s.Displayed)
			}
		})
	}
}

// Read-only state that a hub has not confirmed the caller for, or that cannot
// vouch for this caller, holds a delivery back as writable state does.
func TestReadOnlyStateHoldsBack(t *testing.T) {
	id := hookIdentity{Hub: "http://hub.example", Caller: "peer_test", Cred: hookCredential("test")}
	for _, tc := range []struct {
		name  string
		id    hookIdentity
		state hookState
		want  error
	}{
		{"unverified", hookIdentity{Hub: id.Hub, Cred: id.Cred}, hookState{Hub: id.Hub, Caller: id.Caller}, errStateUnverified},
		{"unnamed", id, hookState{Displayed: []string{"dly_1"}}, errStateUnnamed},
		{"credential", id, hookState{Hub: id.Hub, Caller: id.Caller, Cred: "not a fingerprint"}, errStateDamaged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state", "p.json")
			if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			seedState(t, path, tc.state)
			readOnlyDir(t, filepath.Dir(path))
			err := stateFile{path}.displayUnrecorded(t.Context(), &tc.id, "dly_1", false, func() error {
				t.Error("the delivery was printed")
				return nil
			})
			if !errors.Is(err, errDisplayDeferred) || !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

// A monitor still connected to the old address after a repoint must not take
// back the state that a hook has moved to the new one: the next hook would
// drop its claims and display records.
func TestWatchLeavesStateMovedToAnotherHub(t *testing.T) {
	saved := stateReprobe
	stateReprobe = 0
	t.Cleanup(func() { stateReprobe = saved })
	fastWatchBackoff(t)
	f := newDisplayFixture(t)
	f.pin(t)
	readOnlyDir(t, filepath.Dir(f.path))
	out, errs := new(hookWatchOutput), new(hookWatchOutput)
	stream, stop := f.watchErr(t, out, errs, false)
	if err := cliFixtureChmod(filepath.Dir(f.path), 0700); err != nil {
		t.Fatal(err)
	}
	conf, err := os.ReadFile(f.env["VECNET_CONFIG"])
	if err != nil {
		t.Fatal(err)
	}
	newHub := strings.Replace(f.hub, "127.0.0.1", "localhost", 1)
	if err := cliFixtureWriteFile(f.env["VECNET_CONFIG"], []byte(strings.Replace(string(conf), f.hub, newHub, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	next := hookIdentity{Hub: newHub, Caller: "peer_test", Cred: hookCredential("vn_peer_test")}
	if err := (stateFile{f.path}).prepareDisplay(t.Context(), &next, false); err != nil {
		t.Fatal(err)
	}
	if err := (stateFile{f.path}).update(t.Context(), func(s *hookState) error {
		s.Claims = []claimRef{{ID: "dly_9", Claim: "nonce"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stream.frames <- []envelope.Event{f.delivery()}
	waitHookOutput(t, out, "live delivery")
	stop()
	if s := readHookState(t, f.path); s.Hub != newHub || len(s.Claims) != 1 {
		t.Fatalf("state = %+v, want hub %s and its claim; stderr %q", s, newHub, errs.String())
	}
}

// The check costs a file, so a burst of deliveries does not repeat it.
func TestWatchProbesUnwritableStateNowAndThen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "p.json")
	id := hookIdentity{Hub: "http://hub.example", Caller: "peer_test", Cred: hookCredential("test")}
	if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	seedState(t, path, hookState{Hub: id.Hub, Caller: id.Caller, Cred: id.Cred})
	readOnlyDir(t, filepath.Dir(path))
	now := time.Unix(1000, 0)
	w := &watcher{identityOff: true, a: &app{ctx: t.Context(), stderr: io.Discard}, forMonitor: true, shown: &stateFile{path}, identity: &id, now: func() time.Time { return now }}
	w.probeState()
	if err := cliFixtureChmod(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		after    time.Duration
		recorded bool
	}{{0, false}, {stateReprobe - time.Millisecond, false}, {time.Millisecond, true}} {
		now = now.Add(step.after)
		if err := w.displayShared("dly_1", true, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		if got := len(readHookState(t, path).Displayed) == 1; got != step.recorded {
			t.Fatalf("after %s: recorded = %t, want %t", now.Sub(time.Unix(1000, 0)), got, step.recorded)
		}
	}
}

// Output whose record fails stops the watch, and the error names the cause and
// the next step.
func TestDisplayCommitFailureNamesItsCause(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "p.json")
	id := hookIdentity{Hub: "http://hub.example", Caller: "peer_test", Cred: hookCredential("test")}
	f := stateFile{path}
	if err := f.prepareDisplay(t.Context(), &id, true); err != nil {
		t.Fatal(err)
	}
	err := f.displayFor(t.Context(), &id, "dly_1", false, func() error {
		readOnlyDir(t, filepath.Dir(path))
		return nil
	}, platform.Replace)
	if !errors.Is(err, errWatchOutput) || errors.Is(err, errDisplayDeferred) {
		t.Fatalf("error = %v", err)
	}
	for _, want := range []string{"denied", "fix the access to " + filepath.Dir(path), "start the watch again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want %q in it", err, want)
		}
	}
}

func TestUnwritableErrors(t *testing.T) {
	readOnlyVolume := error(syscall.EROFS)
	if runtime.GOOS == "windows" {
		readOnlyVolume = syscall.Errno(19) // ERROR_WRITE_PROTECT
	}
	for err, want := range map[error]bool{
		&os.PathError{Op: "open", Path: "x", Err: syscall.EACCES}: true,
		&os.PathError{Op: "open", Path: "x", Err: readOnlyVolume}: true,
		&os.PathError{Op: "open", Path: "x", Err: syscall.ENOSPC}: false,
		errStateBusy:   false,
		os.ErrNotExist: false,
	} {
		if got := unwritable(fmt.Errorf("%w: %w", errDisplayDeferred, err)); got != want {
			t.Errorf("unwritable(%v) = %t", err, got)
		}
	}
}

// pinHub is a hub whose identity key the test can change. Every stream it
// serves delivers one event and stays open until the test closes it.
type pinHub struct {
	*httptest.Server
	key     atomic.Pointer[envelope.HubIdentity] // Pubkey and Previous only
	signer  atomic.Pointer[hubid.Key]
	streams atomic.Int32
	notice  atomic.Pointer[envelope.HubNotice] // the active notice, if any
	events  atomic.Pointer[http.HandlerFunc]   // answers event requests instead, if set
	down    atomic.Bool                        // every request is answered 503
	legacy  atomic.Bool                        // the identity route answers 404
	bearers atomic.Int32                       // requests that carried a credential
	end     chan struct{}
}

func newPinHub(t *testing.T, key hubid.Key, previous *envelope.HubKeyPrevious) *pinHub {
	t.Helper()
	h := &pinHub{end: make(chan struct{})}
	h.serve(key, previous)
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		events := h.events.Load()
		if r.Header.Get("Authorization") != "" {
			h.bearers.Add(1)
		}
		switch {
		case h.down.Load():
			http.Error(w, "away", http.StatusServiceUnavailable)
		case r.URL.Path == "/v1/hub/identity" && h.legacy.Load():
			http.NotFound(w, r)
		case r.URL.Path == "/v1/events" && events != nil:
			(*events)(w, r)
		case r.URL.Path == "/v1/hub/identity":
			sig, err := h.signer.Load().SignChallenge(h.URL, r.URL.Query().Get("challenge"))
			if err != nil {
				t.Error(err)
			}
			doc := *h.key.Load()
			doc.PublicURL, doc.ChallengeSig = h.URL, sig
			_ = json.NewEncoder(w).Encode(doc)
		case r.URL.Path == "/v1/peers/me":
			fmt.Fprint(w, `{"kind":"peer","peer_id":"peer_test"}`)
		case r.URL.Path == "/v1/peers":
			fmt.Fprint(w, `{"peers":[]}`)
		case r.URL.Path == "/v1/hub/notices":
			notices := []envelope.HubNotice{}
			if n := h.notice.Load(); n != nil {
				notices = append(notices, *n)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"notices": notices})
		case r.URL.Path == "/v1/events" && r.Header.Get("Accept") == "text/event-stream":
			n := h.streams.Add(1)
			ev := hookEvent(int(n), fmt.Sprintf("delivery %d", n))
			raw, _ := json.Marshal(ev)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "id: %s\nevent: delivery\ndata: %s\n\n", ev.Cursor, raw)
			w.(http.Flusher).Flush()
			select {
			case <-h.end:
			case <-r.Context().Done():
			}
		case r.URL.Path == "/v1/events":
			hookPage(w, nil, "e1.0")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(h.Close)
	return h
}

// endStreamsUntil ends every stream until condition holds. A delivery that was
// held back has ended its own stream, so there may be none to end.
func (h *pinHub) endStreamsUntil(t *testing.T, condition func() bool) {
	t.Helper()
	timeout := time.After(20 * time.Second)
	for !condition() {
		select {
		case h.end <- struct{}{}:
		case <-time.After(10 * time.Millisecond):
		case <-timeout:
			t.Fatal("timed out ending streams")
		}
	}
}

func (h *pinHub) serve(key hubid.Key, previous *envelope.HubKeyPrevious) {
	h.signer.Store(&key)
	h.key.Store(&envelope.HubIdentity{Pubkey: key.Pubkey(), Previous: previous})
}

// pinHubConfig writes profile p for hub, with extra lines, and returns the
// config path and the environment that names it.
func pinHubConfig(t *testing.T, hub *pinHub, extra string) (string, func(string) string) {
	t.Helper()
	env := hookTestEnv(t)
	conf := env["VECNET_CONFIG"]
	if err := cliFixtureMkdirAll(filepath.Dir(conf), 0700); err != nil {
		t.Fatal(err)
	}
	hub.writeConfig(t, conf, extra)
	return conf, func(k string) string { return env[k] }
}

func (h *pinHub) writeConfig(t *testing.T, conf, extra string) {
	t.Helper()
	if err := cliFixtureWriteFile(conf, []byte(fmt.Sprintf("[profiles.p]\nhub = %q\nsecret = \"vn_peer_test\"\n", h.URL)+extra), 0600); err != nil {
		t.Fatal(err)
	}
}

// A watch that cannot save the key it proved keeps it until a pin is stored:
// it delivers, reconnects to the same key, and refuses any other.
func TestWatchKeepsProvedKeyWhenPinsAreReadOnly(t *testing.T) {
	first, second, other := testIdentityKey(t, "1"), testIdentityKey(t, "2"), testIdentityKey(t, "3")
	at := envelope.FormatTime(time.Now())
	rotation := &envelope.HubKeyPrevious{Pubkey: first.Pubkey(), RotatedAt: at, Endorsement: first.Endorse(second.Pubkey(), at)}
	for _, tc := range []struct {
		name     string
		pinned   bool // the profile pins first, and the hub has rotated to second
		reject   hubid.Key
		previous *envelope.HubKeyPrevious
	}{
		{name: "first use", reject: other},
		// The pin in the config is still the old key; it must not be accepted again.
		{name: "rotation", pinned: true, reject: first},
	} {
		for _, args := range [][]string{{"watch"}, {"watch", "--for-monitor"}} {
			t.Run(tc.name+"/"+strings.Join(args, " "), func(t *testing.T) {
				fastWatchBackoff(t)
				proved, body := first, ""
				hub := newPinHub(t, first, nil)
				if tc.pinned {
					proved, body = second, fmt.Sprintf("hub_pubkey = %q\n", first.Pubkey())
					hub.serve(second, rotation)
				}
				env := hookTestEnv(t)
				conf := env["VECNET_CONFIG"]
				if err := cliFixtureMkdirAll(filepath.Dir(conf), 0700); err != nil {
					t.Fatal(err)
				}
				if err := cliFixtureWriteFile(conf, []byte(fmt.Sprintf("[profiles.p]\nhub = %q\nsecret = \"vn_peer_test\"\n", hub.URL)+body), 0600); err != nil {
					t.Fatal(err)
				}
				readOnlyDir(t, filepath.Dir(conf))
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				out, errs := new(hookWatchOutput), new(hookWatchOutput)
				done := make(chan int, 1)
				go func() {
					done <- RunContext(ctx, args, strings.NewReader(""), out, errs, func(k string) string { return env[k] })
				}()
				waitHookOutput(t, out, "delivery 1")
				hub.end <- struct{}{}
				waitHookOutput(t, out, "delivery 2") // the same key again
				if hub.key.Load().Pubkey != proved.Pubkey() {
					t.Fatal("fixture serves the wrong key")
				}
				hub.serve(tc.reject, nil)
				hub.end <- struct{}{}
				select {
				case code := <-done:
					if code != 1 || !strings.Contains(errs.String(), "hub_identity_changed") {
						t.Fatalf("exit = %d, stderr = %q", code, errs.String())
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("watch accepted a changed key: %q", out.String())
				}
				if n := hub.streams.Load(); n != 2 {
					t.Fatalf("%d streams opened, want 2", n)
				}
				if n := strings.Count(errs.String(), "cannot save the hub's key"); n != 1 || strings.Contains(errs.String(), "unreachable") {
					t.Fatalf("want one warning about the key, got %q", errs.String())
				}
			})
		}
	}
}

// A stored key that cannot be read is not the same as no stored key.
func TestWatchDoesNotTrustAnewWhenPinsAreUnreadable(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a file its owner cannot read")
	}
	fastWatchBackoff(t)
	hub := newPinHub(t, testIdentityKey(t, "1"), nil)
	env := hookTestEnv(t)
	getenv := func(k string) string { return env[k] }
	conf := env["VECNET_CONFIG"]
	pins, _ := pinsPath(getenv)
	if err := cliFixtureMkdirAll(filepath.Dir(pins), 0700); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		conf: fmt.Sprintf("[profiles.p]\nhub = %q\nsecret = \"vn_peer_test\"\n", hub.URL),
		pins: fmt.Sprintf(`{"p":{"Hub":%q,"Pubkey":%q,"How":"tofu"}}`, hub.URL, testIdentityKey(t, "2").Pubkey()),
	} {
		if err := cliFixtureWriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(pins, 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var out, errs hookWatchOutput
	done := make(chan int, 1)
	go func() {
		done <- RunContext(ctx, []string{"watch"}, strings.NewReader(""), &out, &errs, getenv)
	}()
	waitHookOutput(t, &errs, "cannot read the saved hub keys")
	time.Sleep(300 * time.Millisecond) // more attempts
	cancel()
	<-done
	if n := hub.streams.Load(); n != 0 {
		t.Fatalf("watch sent its credential past an unreadable pin: %d streams, stderr %q", n, errs.String())
	}
}

// A follow rewrites the config, so a watch that could not save the hub's key
// cannot follow either. It says that, and not that the hub or notice is bad.
func TestWatchMovingNoticeWithUnsavedKey(t *testing.T) {
	first, second := testIdentityKey(t, "1"), testIdentityKey(t, "2")
	at := envelope.FormatTime(time.Now())
	rotation := &envelope.HubKeyPrevious{Pubkey: first.Pubkey(), RotatedAt: at, Endorsement: first.Endorse(second.Pubkey(), at)}
	for _, rotated := range []bool{false, true} {
		t.Run(fmt.Sprintf("rotated=%t", rotated), func(t *testing.T) {
			noMoveJitter(t)
			key, body := first, ""
			hub := newPinHub(t, first, nil)
			if rotated {
				key, body = second, fmt.Sprintf("hub_pubkey = %q\n", first.Pubkey())
				hub.serve(second, rotation)
			}
			n := envelope.HubNotice{NoticeID: "ntc_01ARZ3NDEKTSV4RRFFQ69G5FAV", Kind: "moving", Hub: hub.URL, NewURL: "http://127.0.0.1:9", Message: "move",
				At: at, IssuedAt: at, ExpiresAt: envelope.FormatTime(time.Now().Add(time.Hour))}
			if err := key.SignNotice(&n); err != nil {
				t.Fatal(err)
			}
			hub.notice.Store(&n)
			env := hookTestEnv(t)
			conf := env["VECNET_CONFIG"]
			if err := cliFixtureMkdirAll(filepath.Dir(conf), 0700); err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureWriteFile(conf, []byte(fmt.Sprintf("[profiles.p]\nhub = %q\nsecret = \"vn_peer_test\"\n", hub.URL)+body), 0600); err != nil {
				t.Fatal(err)
			}
			readOnlyDir(t, filepath.Dir(conf))
			out, _, stop := runNoticeWatch(t, func(k string) string { return env[k] })
			awaitNotice(t, func() bool { return strings.Contains(out.String(), "delivery 1") }, 10*time.Second)
			stop()
			if strings.Count(out.String(), "relocation_unverified") != 1 || !strings.Contains(out.String(), "the config directory is not writable") {
				t.Fatalf("stdout = %q", out.String())
			}
		})
	}
}

// Once another command has saved the key this watch only held, the watch is
// back to the ordinary rules and saves the next rotation.
func TestWatchSavesRotationAfterTheHeldKeyWasStored(t *testing.T) {
	fastWatchBackoff(t)
	first, second := testIdentityKey(t, "1"), testIdentityKey(t, "2")
	at := envelope.FormatTime(time.Now())
	hub := newPinHub(t, first, nil)
	env := hookTestEnv(t)
	getenv := func(k string) string { return env[k] }
	conf := env["VECNET_CONFIG"]
	if err := cliFixtureMkdirAll(filepath.Dir(conf), 0700); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(conf, []byte(fmt.Sprintf("[profiles.p]\nhub = %q\nsecret = \"vn_peer_test\"\n", hub.URL)), 0600); err != nil {
		t.Fatal(err)
	}
	readOnlyDir(t, filepath.Dir(conf))
	out, errs, stop := runNoticeWatch(t, getenv)
	awaitNotice(t, func() bool { return strings.Contains(out.String(), "delivery 1") }, 10*time.Second)
	if !strings.Contains(errs.String(), "cannot save the hub's key") {
		t.Fatalf("stderr = %q", errs.String())
	}
	if err := cliFixtureChmod(filepath.Dir(conf), 0700); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := pinRun(getenv, "peers"); code != 0 {
		t.Fatalf("peers: exit %d: %s", code, errs)
	}
	hub.end <- struct{}{}
	awaitNotice(t, func() bool { return strings.Contains(out.String(), "delivery 2") }, 10*time.Second)
	hub.serve(second, &envelope.HubKeyPrevious{Pubkey: first.Pubkey(), RotatedAt: at, Endorsement: first.Endorse(second.Pubkey(), at)})
	hub.end <- struct{}{}
	awaitNotice(t, func() bool { return strings.Contains(out.String(), "delivery 3") }, 10*time.Second)
	stop()
	if cfg, err := loadConfig(conf); err != nil || cfg.Profiles["p"].HubPubkey != second.Pubkey() {
		t.Fatalf("rotation was not saved: %+v, %v", cfg.Profiles["p"], err)
	}
}

// The key a watch holds in memory stands in for a pin that cannot be saved. A
// pin stored later wins over it, and without one there is no second first use.
func TestWatchStoredPinReplacesTheHeldKey(t *testing.T) {
	first, second, other := testIdentityKey(t, "1"), testIdentityKey(t, "2"), testIdentityKey(t, "3")
	at := envelope.FormatTime(time.Now())
	rotation := &envelope.HubKeyPrevious{Pubkey: first.Pubkey(), RotatedAt: at, Endorsement: first.Endorse(second.Pubkey(), at)}
	pin := func(k hubid.Key) string { return fmt.Sprintf("hub_pubkey = %q\n", k.Pubkey()) }
	peers := func(t *testing.T, getenv func(string) string) {
		if code, _, errs := pinRun(getenv, "peers"); code != 0 {
			t.Fatalf("peers: exit %d: %s", code, errs)
		}
	}
	for _, tc := range []struct {
		name   string
		pinned bool // the profile pins first, and the hub has rotated to second
		// change runs with the directory writable, while the first stream is open.
		change  func(*testing.T, *pinHub, string, func(string) string)
		refused bool
		saved   string // the config pin afterwards, when not refused
	}{
		{name: "another key, after another command stored the held one", refused: true,
			change: func(t *testing.T, hub *pinHub, conf string, getenv func(string) string) {
				peers(t, getenv)
				hub.writeConfig(t, conf, pin(other))
			}},
		{name: "another key, while the key was only held", refused: true,
			change: func(t *testing.T, hub *pinHub, conf string, _ func(string) string) {
				hub.writeConfig(t, conf, pin(other))
			}},
		{name: "pin removed and another key served", pinned: true, refused: true,
			change: func(t *testing.T, hub *pinHub, conf string, _ func(string) string) {
				hub.writeConfig(t, conf, "")
				hub.serve(other, nil)
			}},
		{name: "same key, then a rotation", saved: second.Pubkey(),
			change: func(t *testing.T, hub *pinHub, _ string, getenv func(string) string) {
				peers(t, getenv)
				hub.serve(second, rotation)
			}},
	} {
		for _, stillReadOnly := range []bool{false, true} {
			if stillReadOnly && !tc.refused {
				continue // nothing can be saved then
			}
			t.Run(fmt.Sprintf("%s/readonly=%t", tc.name, stillReadOnly), func(t *testing.T) {
				fastWatchBackoff(t)
				hub, extra := newPinHub(t, first, nil), ""
				if tc.pinned {
					hub.serve(second, rotation)
					extra = pin(first)
				}
				conf, getenv := pinHubConfig(t, hub, extra)
				readOnlyDir(t, filepath.Dir(conf))
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				out, errs := new(hookWatchOutput), new(hookWatchOutput)
				done := make(chan int, 1)
				go func() { done <- RunContext(ctx, []string{"watch"}, strings.NewReader(""), out, errs, getenv) }()
				waitHookOutput(t, out, "delivery 1")
				waitHookOutput(t, errs, "cannot save the hub's key")
				if err := cliFixtureChmod(filepath.Dir(conf), 0700); err != nil {
					t.Fatal(err)
				}
				tc.change(t, hub, conf, getenv)
				if stillReadOnly {
					if err := cliFixtureChmod(filepath.Dir(conf), 0500); err != nil {
						t.Fatal(err)
					}
				}
				hub.end <- struct{}{}
				if !tc.refused {
					waitHookOutput(t, out, "delivery 2")
					cancel()
					<-done
					if cfg, err := loadConfig(conf); err != nil || cfg.Profiles["p"].HubPubkey != tc.saved {
						t.Fatalf("saved pin = %+v, %v; want %s", cfg.Profiles["p"], err, tc.saved)
					}
					return
				}
				select {
				case code := <-done:
					if code != 1 || !strings.Contains(errs.String(), "hub_identity_changed") {
						t.Fatalf("exit = %d, stderr = %q", code, errs.String())
					}
				case <-time.After(10 * time.Second):
					t.Errorf("watch went on past the stored pin: %q", out.String())
				}
				if n := hub.streams.Load(); n != 1 {
					t.Fatalf("%d streams opened, want 1: the credential went to a refused hub", n)
				}
			})
		}
	}
}

// Once this watch itself saved a rotation of a key it only held, the held key
// is gone: pinning the first key again refuses the hub.
func TestWatchDropsTheHeldKeyItSaved(t *testing.T) {
	first, second, third := testIdentityKey(t, "1"), testIdentityKey(t, "2"), testIdentityKey(t, "3")
	at := envelope.FormatTime(time.Now())
	rotated := func(from, to hubid.Key) *envelope.HubKeyPrevious {
		return &envelope.HubKeyPrevious{Pubkey: from.Pubkey(), RotatedAt: at, Endorsement: from.Endorse(to.Pubkey(), at)}
	}
	pin := fmt.Sprintf("hub_pubkey = %q\n", first.Pubkey())
	fastWatchBackoff(t)
	hub := newPinHub(t, first, nil)
	hub.serve(second, rotated(first, second))
	conf, getenv := pinHubConfig(t, hub, pin)
	readOnlyDir(t, filepath.Dir(conf))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	out, errs := new(hookWatchOutput), new(hookWatchOutput)
	done := make(chan int, 1)
	go func() { done <- RunContext(ctx, []string{"watch"}, strings.NewReader(""), out, errs, getenv) }()
	waitHookOutput(t, out, "delivery 1")
	waitHookOutput(t, errs, "cannot save the hub's key")
	if err := cliFixtureChmod(filepath.Dir(conf), 0700); err != nil {
		t.Fatal(err)
	}
	hub.serve(third, rotated(second, third))
	hub.end <- struct{}{}
	waitHookOutput(t, out, "delivery 2")
	if cfg, err := loadConfig(conf); err != nil || cfg.Profiles["p"].HubPubkey != third.Pubkey() {
		t.Fatalf("saved pin = %+v, %v; want %s", cfg.Profiles["p"], err, third.Pubkey())
	}
	hub.writeConfig(t, conf, pin)
	hub.end <- struct{}{}
	select {
	case code := <-done:
		if code != 1 || !strings.Contains(errs.String(), "hub_identity_changed") {
			t.Fatalf("exit = %d, stderr = %q", code, errs.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("watch went on past the pin: %q", out.String())
	}
}

// A state directory that cannot be used at all ends the watch with its path
// and the next step.
func TestWatchNamesUnusableStatePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports a path below a file as missing")
	}
	f := newDisplayFixture(t)
	dir := filepath.Join(filepath.Dir(f.env["VECNET_CONFIG"]), "state")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(dir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	code, _, errs := pinRun(func(k string) string { return f.env[k] }, "watch", "--for-monitor")
	if code != 1 || !strings.Contains(errs, dir) || !strings.Contains(errs, "start the watch again") {
		t.Fatalf("exit = %d, stderr = %q", code, errs)
	}
}

// A 410 names the next hub with a notice signed by a key the watch has not
// proved, and the old address answers with that key by then. A follow without a
// stored pin would trust it as a first use.
func TestWatchFollowNeedsTheHeldKey(t *testing.T) {
	fastWatchBackoff(t)
	first, other := testIdentityKey(t, "1"), testIdentityKey(t, "3")
	hub := newPinHub(t, first, nil)
	target, calls := identityStub(t, other, nil)
	conf, getenv := pinHubConfig(t, hub, "")
	before := pinRead(t, conf)
	readOnlyDir(t, filepath.Dir(conf))
	n := envelope.HubNotice{NoticeID: "ntc_01ARZ3NDEKTSV4RRFFQ69G5FAV", Kind: "moving", Hub: hub.URL, NewURL: target.URL, Message: "move",
		IssuedAt: envelope.FormatTime(time.Now().Add(-time.Second)), ExpiresAt: envelope.FormatTime(time.Now().Add(time.Hour))}
	if err := other.SignNotice(&n); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	out, errs := new(hookWatchOutput), new(hookWatchOutput)
	done := make(chan int, 1)
	go func() { done <- RunContext(ctx, []string{"watch"}, strings.NewReader(""), out, errs, getenv) }()
	waitHookOutput(t, out, "delivery 1")
	moved := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Writable by now, so that only the check of the key stops the follow.
		if err := cliFixtureChmod(filepath.Dir(conf), 0700); err != nil {
			t.Error(err)
		}
		hub.serve(other, nil)
		w.WriteHeader(http.StatusGone)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "hub_moved", "message": "moved", "details": map[string]any{"notice": n}}})
	})
	hub.events.Store(&moved)
	hub.end <- struct{}{}
	select {
	case code := <-done:
		if code != 1 || !strings.Contains(errs.String(), "invalid moving notice signature") {
			t.Errorf("exit = %d, stderr = %q", code, errs.String())
		}
	case <-time.After(10 * time.Second):
		t.Errorf("watch followed a notice signed by another key: %q", out.String())
	}
	if after := pinRead(t, conf); string(after) != string(before) || calls.Load() != 0 {
		t.Fatalf("new address contacted %d times, config = %s", calls.Load(), after)
	}
}
