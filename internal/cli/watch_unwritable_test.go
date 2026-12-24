package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hubid"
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
		deny func(*testing.T, *displayFixture)
	}{
		// The lock opens here, so only the state write would fail.
		{"state directory", func(t *testing.T, f *displayFixture) { readOnlyDir(t, filepath.Dir(f.path)) }},
		{"no state directory", func(t *testing.T, f *displayFixture) {
			if err := os.RemoveAll(filepath.Dir(f.path)); err != nil {
				t.Fatal(err)
			}
			readOnlyDir(t, filepath.Dir(f.env["VECNET_CONFIG"]))
		}},
		{"lock file", func(t *testing.T, f *displayFixture) { readOnlyDir(t, f.path+".lock") }},
		{"another peer's state", func(t *testing.T, f *displayFixture) {
			seedState(t, f.path, hookState{Hub: f.hub, Caller: "peer_other", Displayed: []string{"dly_1", "dly_2"}})
			readOnlyDir(t, filepath.Dir(f.path))
		}},
		// As left by a run under another account.
		{"closed state directory", func(t *testing.T, f *displayFixture) {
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
			if strings.Count(errs.String(), "\n") != 1 || !strings.Contains(errs.String(), "not writable") || !strings.Contains(errs.String(), "shown again") {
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
			if out.String() != "" {
				t.Fatalf("output = %q", out.String())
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

func TestUnwritableErrors(t *testing.T) {
	for err, want := range map[error]bool{
		&os.PathError{Op: "open", Path: "x", Err: syscall.EACCES}: true,
		&os.PathError{Op: "open", Path: "x", Err: syscall.EROFS}:  true,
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
	end     chan struct{}
}

func newPinHub(t *testing.T, key hubid.Key, previous *envelope.HubKeyPrevious) *pinHub {
	t.Helper()
	h := &pinHub{end: make(chan struct{})}
	h.serve(key, previous)
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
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

func (h *pinHub) serve(key hubid.Key, previous *envelope.HubKeyPrevious) {
	h.signer.Store(&key)
	h.key.Store(&envelope.HubIdentity{Pubkey: key.Pubkey(), Previous: previous})
}

// A watch that cannot save the key it proved keeps it for the whole run: it
// delivers, reconnects to the same key, and refuses any other.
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
