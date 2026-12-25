package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
)

// movingHubs is a hub that announces its move to a second one, which has the
// same key. Both answer with empty pages and streams.
type movingHubs struct {
	from, to string
	notice   envelope.HubNotice
	moved    atomic.Bool      // the first hub answers 410
	streams  atomic.Int32     // event streams opened on the first hub
	verify   func(first bool) // runs when a client asks a hub for its identity
	path     string
	env      func(string) string
}

func newMovingHubs(t *testing.T) *movingHubs {
	t.Helper()
	key := testIdentityKey(t, "1")
	h := &movingHubs{verify: func(bool) {}}
	serve := func(first bool) string {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/v1/hub/identity":
				h.verify(first)
				sig, err := key.SignChallenge(srv.URL, r.URL.Query().Get("challenge"))
				if err != nil {
					t.Error(err)
				}
				json.NewEncoder(w).Encode(envelope.HubIdentity{Pubkey: key.Pubkey(), PublicURL: srv.URL, ChallengeSig: sig})
			case first && h.moved.Load():
				w.WriteHeader(http.StatusGone)
				json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "hub_moved", "message": "moved", "details": map[string]any{"notice": h.notice}}})
			case first && r.URL.Path == "/v1/hub/notices":
				json.NewEncoder(w).Encode(map[string]any{"notices": []envelope.HubNotice{h.notice}})
			case r.Header.Get("Accept") == "text/event-stream":
				w.Header().Set("Content-Type", "text/event-stream")
				if first {
					h.streams.Add(1)
				}
			default:
				fmt.Fprint(w, `{"peers":[],"events":[],"notices":[]}`)
			}
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	h.from, h.to = serve(true), serve(false)
	now := time.Now()
	h.notice = envelope.HubNotice{NoticeID: "ntc_01ARZ3NDEKTSV4RRFFQ69G5FAV", Kind: "moving", Hub: h.from, NewURL: h.to, Message: "move",
		At: envelope.FormatTime(now), IssuedAt: envelope.FormatTime(now), ExpiresAt: envelope.FormatTime(now.Add(time.Hour))}
	if err := key.SignNotice(&h.notice); err != nil {
		t.Fatal(err)
	}
	h.path, h.env = pinTestEnv(t, fmt.Sprintf("[profiles.p]\nhub = %q\nhub_pubkey = %q\nsecret = \"secret\"\n", h.from, key.Pubkey()))
	return h
}

func (h *movingHubs) pins(t *testing.T) string {
	t.Helper()
	path, err := pinsPath(h.env)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func (h *movingHubs) hub(t *testing.T) string {
	t.Helper()
	cfg, err := loadConfig(h.path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Profiles["p"].Hub
}

// followed checks that both files have the move.
func (h *movingHubs) followed(t *testing.T) {
	t.Helper()
	if hub := h.hub(t); hub != h.to {
		t.Fatalf("not followed: %s", hub)
	}
	records, err := readPins(h.pins(t))
	if err != nil {
		t.Fatal(err)
	}
	if m := records["p"].LastMove; m == nil || m.To != h.to {
		t.Fatalf("move not recorded: %+v", m)
	}
}

// survives runs a watch that meets the move while its files cannot be saved,
// and calls release once the watch has said so.
func (h *movingHubs) survives(t *testing.T, release func()) {
	t.Helper()
	h.moved.Store(true)
	out, errs, stop := runNoticeWatch(t, h.env)
	awaitNotice(t, func() bool { return strings.Contains(out.String(), "the move was not saved") }, 20*time.Second)
	if hub := h.hub(t); hub != h.from {
		t.Fatalf("config changed: %s", hub)
	}
	release()
	awaitNotice(t, func() bool { return strings.Contains(out.String(), "- hub_moved - hub hub:") }, 20*time.Second)
	stop()
	if n := strings.Count(out.String(), "relocation_unverified"); n != 1 {
		t.Fatalf("told %d times: %q %q", n, out.String(), errs.String())
	}
	h.followed(t)
}

// A follow that cannot save the new address is not a refused move. The watch
// says so once, goes on, and follows when the files can be written again.
func TestWatchFollowRetriesUnsavedMove(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory this user cannot write; follow_busy_windows_test.go covers a busy file")
	}
	fastWatchBackoff(t)
	h := newMovingHubs(t)
	// The pins directory and both lock files exist, so only the save fails.
	if err := (&app{getenv: h.env}).updatePins(func(map[string]pinRecord) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.path+".lock", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(h.path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	h.survives(t, func() {
		time.Sleep(200 * time.Millisecond) // more attempts, which say nothing
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	})
}

// The config and the pins are two files. When a follow saved only the config,
// the watch completes it from the signed notice, with every check of a follow.
func TestWatchCompletesHalfSavedMove(t *testing.T) {
	saved := moveJitter
	moveJitter = func() time.Duration { return time.Hour }
	t.Cleanup(func() { moveJitter = saved })
	fastWatchBackoff(t)
	h := newMovingHubs(t)
	out, _, stop := runNoticeWatch(t, h.env)
	awaitNotice(t, func() bool { return h.streams.Load() > 0 }, 20*time.Second)
	body := bytes.ReplaceAll(pinRead(t, h.path), []byte(h.from), []byte(h.to))
	if err := writeFileAtomic(h.path, body); err != nil {
		t.Fatal(err)
	}
	awaitNotice(t, func() bool { return strings.Contains(out.String(), "- hub_moved - hub hub:") }, 20*time.Second)
	stop()
	h.followed(t)
	if !bytes.Equal(body, pinRead(t, h.path)) {
		t.Fatal("the config was rewritten")
	}
}

// Only a file that could not be read leaves the question open. A profile that
// was really changed still ends the watch.
func TestAdoptFollowedTellsUnreadFromUnmoved(t *testing.T) {
	_, env := pinTestEnv(t, "[profiles.p]\nhub = \"http://127.0.0.1:2\"\nsecret = \"s\"\n")
	watch := func(ctx context.Context) error {
		w := &watcher{a: &app{ctx: ctx, getenv: env, stderr: new(bytes.Buffer)}, c: newClient("http://127.0.0.1:1", "s"), name: "p"}
		return w.verifyConnection()
	}
	var re *relocationError
	if err := watch(context.Background()); !errors.As(err, &re) || re.Code != "profile_changed" {
		t.Fatalf("changed profile: %v", err)
	}
	pins, err := pinsPath(env)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := lockPath(context.Background(), pins+".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	// The lock wait ends with the watch's context, which stands in for its 2 s.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := watch(ctx); err == nil || errors.As(err, &re) {
		t.Fatalf("busy pins ended the watch: %v", err)
	}
}

// Another process that saves between the checks and the save does not end a
// watch: the next attempt checks everything again.
func TestFollowRacedByAnotherSaveCanBeRetried(t *testing.T) {
	h := newMovingHubs(t)
	a := &app{ctx: context.Background(), getenv: h.env, stderr: new(bytes.Buffer)}
	cfg, err := loadConfig(h.path)
	if err != nil {
		t.Fatal(err)
	}
	// The follow has read the pins by the time it asks for the new identity.
	saves := 0
	h.verify = func(first bool) {
		if first {
			return
		}
		if saves++; saves == 1 {
			if err := a.updatePins(func(records map[string]pinRecord) error {
				records["other"] = pinRecord{Hub: "http://elsewhere"}
				return nil
			}); err != nil {
				t.Error(err)
			}
		}
	}
	_, err = a.follow(a.ctx, "p", cfg.Profiles["p"], h.notice)
	if !errors.Is(err, errMoveUnsaved) || !strings.HasSuffix(err.Error(), "pins changed while verifying; retry the command") {
		t.Fatalf("raced follow: %v", err)
	}
	if hub := h.hub(t); hub != h.from {
		t.Fatalf("config changed: %s", hub)
	}
	if _, err := a.follow(a.ctx, "p", cfg.Profiles["p"], h.notice); err != nil {
		t.Fatalf("second follow: %v", err)
	}
	h.followed(t)
}

// A follow that found no pin fetches the old hub's key. That key must not
// replace one that another process stored meanwhile.
func TestFollowKeepsPinFoundLater(t *testing.T) {
	h := newMovingHubs(t)
	a := &app{ctx: context.Background(), getenv: h.env, stderr: new(bytes.Buffer)}
	cfg, err := loadConfig(h.path)
	if err != nil {
		t.Fatal(err)
	}
	unpinned := cfg.Profiles["p"]
	unpinned.HubPubkey = ""
	if err := writeFileAtomic(h.path, []byte(fmt.Sprintf("[profiles.p]\nhub = %q\nsecret = \"secret\"\n", h.from))); err != nil {
		t.Fatal(err)
	}
	// The follow asks for the old identity only when it found no pin.
	h.verify = func(first bool) {
		if !first {
			return
		}
		if err := a.updatePins(func(records map[string]pinRecord) error {
			records["p"] = pinRecord{Hub: h.from, Pubkey: testIdentityKey(t, "2").Pubkey(), How: "tofu"}
			return nil
		}); err != nil {
			t.Error(err)
		}
	}
	if _, err := a.follow(a.ctx, "p", unpinned, h.notice); !errors.Is(err, errMoveUnsaved) {
		t.Fatalf("a key that is not the stored pin: %v", err)
	}
	if hub := h.hub(t); hub != h.from {
		t.Fatalf("config changed: %s", hub)
	}
}

// A refusal that no other process can explain ends the watch even when the pins
// cannot be read: retrying would hide a bad signature.
func TestWatchRefusalStandsWhenPinsAreBusy(t *testing.T) {
	h := newMovingHubs(t)
	bad := h.notice
	bad.Message = "changed after signing"
	good := h.notice
	pins := h.pins(t)
	saved := pinsLockWait
	pinsLockWait = 20 * time.Millisecond
	t.Cleanup(func() { pinsLockWait = saved })
	if err := cliFixtureMkdirAll(filepath.Dir(pins), 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockPath(t.Context(), pins+".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	follow := func(n envelope.HubNotice) error {
		cfg, err := loadConfig(h.path)
		if err != nil {
			t.Fatal(err)
		}
		w := &watcher{a: &app{ctx: context.Background(), getenv: h.env, stdout: new(bytes.Buffer), stderr: new(bytes.Buffer)}, c: newClient(h.from, "secret"), name: "p", profile: cfg.Profiles["p"]}
		return w.followNotice(n, false)
	}
	var re *relocationError
	if err := follow(bad); !errors.As(err, &re) || re.Reason != "invalid moving notice signature" {
		t.Errorf("bad signature: %v", err)
	}
	if err := follow(good); !errors.Is(err, errMoveUnsaved) {
		t.Errorf("busy pins: %v", err)
	}
	// Another process followed this notice, which only the pins can tell.
	if err := writePins(pins, map[string]pinRecord{"p": {Hub: h.to, LastMove: &moveRecord{From: h.from, To: h.to, NoticeID: good.NoticeID, IssuedAt: good.IssuedAt}}}); err != nil {
		t.Fatal(err)
	}
	if err := follow(good); !errors.Is(err, errMoveUnsaved) {
		t.Errorf("overtaken with busy pins: %v", err)
	}
}
