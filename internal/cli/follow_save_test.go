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
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
)

// movingHubs is a hub that announces its move to a second one, which has the
// same key. Both know one peer, a launcher, and answer with empty pages and streams.
type movingHubs struct {
	from, to string
	notice   envelope.HubNotice
	moved    atomic.Bool      // the first hub answers 410
	streams  atomic.Int32     // event streams opened on the first hub
	served   atomic.Int32     // requests other than for the identity at the second hub
	verify   func(first bool) // runs when a client asks a hub for its identity
	gone     func()           // runs before the first hub answers 410
	answered func()           // runs after another answer of the first hub
	path     string
	env      func(string) string
}

func newMovingHubs(t *testing.T) *movingHubs {
	t.Helper()
	key := testIdentityKey(t, "1")
	h := &movingHubs{verify: func(bool) {}, gone: func() {}, answered: func() {}}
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
				h.gone()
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
				if first {
					defer h.answered()
				} else {
					h.served.Add(1)
				}
				fmt.Fprint(w, `{"kind":"peer","peer_id":"peer_A","peers":[{"peer_id":"peer_A","kind":"launcher"}],"events":[],"next_cursor":"e1.0","notices":[]}`)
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
	pinned := pinRecord{Hub: h.from, Pubkey: testIdentityKey(t, "1").Pubkey(), How: "accept"}
	saves := 0
	h.verify = func(first bool) {
		if first {
			return
		}
		if saves++; saves == 1 {
			if err := a.updatePins(func(records map[string]pinRecord) error {
				records["p"] = pinned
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

// follow makes the move as another process would.
func (h *movingHubs) follow(t *testing.T) {
	t.Helper()
	cfg, err := loadConfig(h.path)
	if err != nil {
		t.Error(err)
		return
	}
	a := &app{ctx: context.Background(), getenv: h.env, stderr: new(bytes.Buffer)}
	if _, err := a.follow(a.ctx, "p", cfg.Profiles["p"], h.notice); err != nil {
		t.Errorf("the other follow: %v", err)
	}
}

// Of several commands that meet a move together one follows it. The others find
// the profile moved and run against the new hub as well.
func TestFollowLostRaceRerunsCommand(t *testing.T) {
	t.Run("together", func(t *testing.T) {
		const commands = 4
		h := newMovingHubs(t)
		h.moved.Store(true)
		var arrived sync.WaitGroup
		arrived.Add(commands)
		h.gone = func() { arrived.Done(); arrived.Wait() }
		type result struct {
			code int
			errs string
		}
		results := make(chan result, commands)
		for range commands {
			go func() { code, _, errs := pinRun(h.env, "peers"); results <- result{code, errs} }()
		}
		for range commands {
			if r := <-results; r.code != 0 || strings.Contains(r.errs, "relocation_unverified") {
				t.Errorf("exit %d: %s", r.code, r.errs)
			}
		}
		if n := h.served.Load(); n != commands {
			t.Errorf("%d commands reached the new hub, want %d", n, commands)
		}
		h.followed(t)
	})
	// Each refusal that losing the race can cause.
	t.Run("before the command reads the profile again", func(t *testing.T) {
		h := newMovingHubs(t)
		h.moved.Store(true)
		h.gone = func() { h.follow(t) }
		if code, _, errs := pinRun(h.env, "peers"); code != 0 || errs != "" || h.served.Load() != 1 {
			t.Fatalf("exit %d, %d requests: %s", code, h.served.Load(), errs)
		}
	})
	t.Run("while the command verifies", func(t *testing.T) {
		h := newMovingHubs(t)
		h.moved.Store(true)
		var raced atomic.Bool
		h.verify = func(first bool) {
			if !first && raced.CompareAndSwap(false, true) {
				h.follow(t)
			}
		}
		if code, _, errs := pinRun(h.env, "peers"); code != 0 || errs != "" || h.served.Load() != 1 {
			t.Fatalf("exit %d, %d requests: %s", code, h.served.Load(), errs)
		}
	})
}

// `profile follow` that loses the race has what it was asked for.
func TestProfileFollowLosesRace(t *testing.T) {
	h := newMovingHubs(t)
	var raced atomic.Bool
	h.verify = func(first bool) {
		if !first && raced.CompareAndSwap(false, true) {
			h.follow(t)
		}
	}
	if code, _, errs := pinRun(h.env, "profile", "follow"); code != 0 || errs != "" || !raced.Load() {
		t.Fatalf("exit %d, raced %v: %s", code, raced.Load(), errs)
	}
	h.followed(t)
}

// Only the same move is one that `profile follow` need not make any more.
func TestProfileFollowRefusesAnotherChange(t *testing.T) {
	setProfile := func(t *testing.T, h *movingHubs, fn func(*Profile)) {
		cfg, err := loadConfig(h.path)
		if err != nil {
			t.Error(err)
			return
		}
		p := cfg.Profiles["p"]
		fn(&p)
		cfg.Profiles["p"] = p
		if err := saveConfig(h.path, cfg); err != nil {
			t.Error(err)
		}
	}
	for name, change := range map[string]func(*testing.T, *movingHubs){
		"another credential":  func(t *testing.T, h *movingHubs) { setProfile(t, h, func(p *Profile) { p.Secret = "another" }) },
		"back at the old hub": func(t *testing.T, h *movingHubs) { setProfile(t, h, func(p *Profile) { p.Hub = h.from }) },
		"another notice": func(t *testing.T, h *movingHubs) {
			records, err := readPins(h.pins(t))
			if err != nil || records["p"].LastMove == nil {
				t.Errorf("no record of the move: %v", err)
				return
			}
			records["p"].LastMove.NoticeID = "another"
			if err := writePins(h.pins(t), records); err != nil {
				t.Error(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMovingHubs(t)
			var raced atomic.Bool
			h.verify = func(first bool) {
				if !first && raced.CompareAndSwap(false, true) {
					h.follow(t)
					change(t, h)
				}
			}
			if code, _, errs := pinRun(h.env, "profile", "follow"); code != 1 || errs == "" || !raced.Load() {
				t.Fatalf("exit %d, raced %v: %s", code, raced.Load(), errs)
			}
		})
	}
}

// editWhileFollowing changes the config after every follow that started has read
// it: the first one has the pins lock and waits for the config.
func (h *movingHubs) editWhileFollowing(t *testing.T, start func(), edit func(Config)) {
	t.Helper()
	unlock, err := lockPath(t.Context(), h.path+".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	start()
	pins := h.pins(t)
	awaitNotice(t, func() bool { _, err := os.Stat(pins); return err == nil }, 20*time.Second)
	cfg, err := loadConfig(h.path)
	if err != nil {
		t.Fatal(err)
	}
	edit(cfg)
	if err := saveConfig(h.path, cfg); err != nil {
		t.Fatal(err)
	}
}

// An enrolment holds the config lock while the hub answers it. What it saves then
// is no reason to give up the move of another profile.
func TestFollowGoesOnAfterEnrolmentOfAnotherProfile(t *testing.T) {
	const commands = 4
	h := newMovingHubs(t)
	h.moved.Store(true)
	var arrived sync.WaitGroup
	arrived.Add(commands)
	h.gone = func() { arrived.Done(); arrived.Wait() }
	results := make(chan string, commands)
	h.editWhileFollowing(t, func() {
		for range commands {
			go func() {
				code, _, errs := pinRun(h.env, "peers")
				results <- fmt.Sprintf("exit %d: %s", code, errs)
			}()
		}
	}, func(cfg Config) { cfg.Profiles["other"] = Profile{Hub: h.to, Secret: "enrolled"} })
	for range commands {
		if r := <-results; !strings.HasPrefix(r, "exit 0") || strings.Contains(r, "relocation_unverified") {
			t.Error(r)
		}
	}
	h.followed(t)
	if cfg, err := loadConfig(h.path); err != nil || cfg.Profiles["other"].Secret != "enrolled" {
		t.Fatalf("the enrolment is gone: %v", err)
	}
}

// A credential that is saved into the profile itself in that moment is not moved.
func TestFollowRefusesProfileReplacedWhileSaving(t *testing.T) {
	h := newMovingHubs(t)
	h.moved.Store(true)
	type result struct {
		code int
		errs string
	}
	done := make(chan result, 1)
	replaced := Profile{Hub: h.from, HubPubkey: testIdentityKey(t, "1").Pubkey(), Secret: "another"}
	h.editWhileFollowing(t, func() {
		go func() { code, _, errs := pinRun(h.env, "peers"); done <- result{code, errs} }()
	}, func(cfg Config) { cfg.Profiles["p"] = replaced })
	if r := <-done; r.code != 1 || !strings.Contains(r.errs, "profile changed while verifying; retry the command") || h.served.Load() != 0 {
		t.Fatalf("exit %d, %d requests at the new hub: %s", r.code, h.served.Load(), r.errs)
	}
	if cfg, err := loadConfig(h.path); err != nil || cfg.Profiles["p"] != replaced {
		t.Fatalf("the replaced profile was changed: %v", err)
	}
}

// A follow moves every profile of the hub, but only as it verified them.
func TestFollowLeavesProfilesThatChanged(t *testing.T) {
	key, other := testIdentityKey(t, "1").Pubkey(), testIdentityKey(t, "2").Pubkey()
	for name, change := range map[string]func(*testing.T, *movingHubs) (follow func()){
		"config": func(t *testing.T, h *movingHubs) func() {
			return func() {
				done := make(chan struct{})
				h.editWhileFollowing(t, func() { go func() { defer close(done); h.follow(t) }() }, func(cfg Config) {
					cfg.Profiles["changed"] = Profile{Hub: h.from, HubPubkey: key, Secret: "another"}
				})
				<-done
			}
		},
		"pins": func(t *testing.T, h *movingHubs) func() {
			h.verify = func(first bool) {
				a := &app{ctx: context.Background(), getenv: h.env}
				if err := a.updatePins(func(records map[string]pinRecord) error {
					records["changed"] = pinRecord{Hub: h.from, Pubkey: other, How: "accept"}
					return nil
				}); err != nil {
					t.Error(err)
				}
			}
			return func() { h.follow(t) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMovingHubs(t)
			cfg, err := loadConfig(h.path)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"same", "changed"} {
				cfg.Profiles[name] = Profile{Hub: h.from, HubPubkey: key, Secret: name}
			}
			if err := saveConfig(h.path, cfg); err != nil {
				t.Fatal(err)
			}
			change(t, h)()
			h.followed(t)
			if cfg, err = loadConfig(h.path); err != nil {
				t.Fatal(err)
			}
			records, err := readPins(h.pins(t))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Profiles["same"].Hub != h.to || records["same"].LastMove == nil {
				t.Errorf("an unchanged profile stays on %s", cfg.Profiles["same"].Hub)
			}
			if cfg.Profiles["changed"].Hub != h.from || records["changed"].LastMove != nil {
				t.Errorf("a changed profile was moved to %s", cfg.Profiles["changed"].Hub)
			}
		})
	}
}

// A profile that names the new hub for any other reason than this very move, or
// that has another credential, does not run the command again.
func TestFollowRefusalStandsWithoutTheSameMove(t *testing.T) {
	other := testIdentityKey(t, "2").Pubkey()
	config := func(t *testing.T, h *movingHubs, old, changed string) {
		t.Helper()
		body := string(pinRead(t, h.path))
		if !strings.Contains(body, old) {
			t.Errorf("config without %q", old)
		}
		if err := cliFixtureWriteFile(h.path, []byte(strings.Replace(body, old, changed, 1)), 0600); err != nil {
			t.Error(err)
		}
	}
	record := func(edit func(*pinRecord)) func(*testing.T, *movingHubs) {
		return func(t *testing.T, h *movingHubs) {
			a := &app{ctx: context.Background(), getenv: h.env}
			if err := a.updatePins(func(records map[string]pinRecord) error {
				r := records["p"]
				edit(&r)
				records["p"] = r
				return nil
			}); err != nil {
				t.Error(err)
			}
		}
	}
	replaceKey := func(t *testing.T, h *movingHubs) {
		config(t, h, testIdentityKey(t, "1").Pubkey(), other)
		record(func(r *pinRecord) { r.Pubkey = other })(t, h)
		if err := testIdentityKey(t, "2").SignNotice(&h.notice); err != nil {
			t.Error(err)
		}
	}
	for name, change := range map[string]func(*testing.T, *movingHubs){
		"no move recorded":      record(func(r *pinRecord) { r.LastMove = nil }),
		"another notice":        record(func(r *pinRecord) { r.LastMove.NoticeID = "ntc_01ARZ3NDEKTSV4RRFFQ69G5FAW" }),
		"another source":        record(func(r *pinRecord) { r.LastMove.From = "https://elsewhere.example" }),
		"another destination":   record(func(r *pinRecord) { r.LastMove.To = "https://elsewhere.example" }),
		"a pin for another hub": record(func(r *pinRecord) { r.Hub = "https://elsewhere.example" }),
		"no pin":                record(func(r *pinRecord) { r.Pubkey = "" }),
		"another pin":           record(func(r *pinRecord) { r.Pubkey = other }),
		"another pin, in both": func(t *testing.T, h *movingHubs) {
			config(t, h, testIdentityKey(t, "1").Pubkey(), other)
			record(func(r *pinRecord) { r.Pubkey = other })(t, h)
		},
		"another pin, in config":                                      func(t *testing.T, h *movingHubs) { config(t, h, testIdentityKey(t, "1").Pubkey(), other) },
		"another pin, which signed the notice":                        replaceKey,
		"another pin, which signed the notice, after a first-use pin": replaceKey,
		"another credential":                                          func(t *testing.T, h *movingHubs) { config(t, h, `"secret"`, `"another"`) },
		"another hub":                                                 func(t *testing.T, h *movingHubs) { config(t, h, h.to, "https://elsewhere.example") },
		"a notice nobody signed":                                      func(t *testing.T, h *movingHubs) { h.notice.Message = "altered" },
		"a notice that names the profile's hub only":                  func(t *testing.T, h *movingHubs) { h.notice.Hub = "https://elsewhere.example" },
	} {
		t.Run(name, func(t *testing.T) {
			h := newMovingHubs(t)
			h.moved.Store(true)
			if strings.HasSuffix(name, "first-use pin") {
				config(t, h, fmt.Sprintf("hub_pubkey = %q\n", testIdentityKey(t, "1").Pubkey()), "") // the command saves the key in pins.json
			}
			h.gone = func() { h.follow(t); change(t, h) }
			code, _, errs := pinRun(h.env, "peers")
			if code != 1 || !strings.Contains(errs, "relocation_unverified") || h.served.Load() != 0 {
				t.Fatalf("exit %d, %d requests at the new hub: %s", code, h.served.Load(), errs)
			}
			if strings.Contains(errs, "another\"") || strings.Contains(errs, "secret") {
				t.Fatalf("the config is quoted: %s", errs)
			}
		})
	}
}

// A command that a hub move interrupts must not go on as another peer.
func TestFollowRefusesReplacedCredential(t *testing.T) {
	h := newMovingHubs(t)
	h.moved.Store(true)
	h.gone = func() {
		body := strings.Replace(string(pinRead(t, h.path)), `"secret"`, `"another"`, 1)
		if err := cliFixtureWriteFile(h.path, []byte(body), 0600); err != nil {
			t.Error(err)
		}
	}
	code, _, errs := pinRun(h.env, "peers")
	if code != 1 || !strings.Contains(errs, "retry the command") || h.served.Load() != 0 || h.hub(t) != h.from {
		t.Fatalf("exit %d, %d requests at the new hub, profile on %s: %s", code, h.served.Load(), h.hub(t), errs)
	}
}

// Every command that runs again after a move goes by the same rules, also one that
// makes its own client.
func TestFollowRulesHoldForEveryCommand(t *testing.T) {
	for name, command := range map[string]func(*testing.T) []string{
		"peers": func(*testing.T) []string { return []string{"peers"} },
		"codex bind": func(t *testing.T) []string {
			return []string{"codex", "bind", "--thread", bindT1, "--codex-home", t.TempDir()}
		},
		"codex setup": func(t *testing.T) []string {
			return []string{"codex", "setup", "--thread", bindT1, "--codex-home", t.TempDir(), "--settings", filepath.Join(t.TempDir(), "hooks.json"), "--bin", "vecnet"}
		},
		"launcher setup": func(t *testing.T) []string {
			repo := t.TempDir()
			for _, args := range [][]string{{"init", "-q", repo}, {"-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-qm", "initial"}} {
				if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
					t.Fatalf("git: %v %s", err, out)
				}
			}
			return []string{"launcher", "setup", "--project", "project-one", "--repo", repo, "--base-ref", "HEAD", "--codex-home", t.TempDir()}
		},
	} {
		t.Run(name, func(t *testing.T) {
			args := command(t)
			t.Run("lost race", func(t *testing.T) {
				h := newMovingHubs(t)
				h.moved.Store(true)
				h.gone = func() { h.follow(t) }
				if code, _, errs := pinRun(h.env, args...); code != 0 || strings.Contains(errs, "relocation_unverified") || h.served.Load() == 0 {
					t.Fatalf("exit %d, %d requests at the new hub: %s", code, h.served.Load(), errs)
				}
			})
			// These two ask the hub twice.
			if name == "codex bind" || name == "codex setup" {
				t.Run("moved after the first answer", func(t *testing.T) {
					h := newMovingHubs(t)
					h.answered = func() { h.moved.Store(true) }
					if code, _, errs := pinRun(h.env, args...); code != 0 || h.hub(t) != h.to || h.served.Load() == 0 {
						t.Fatalf("exit %d, %d requests at the new hub, profile on %s: %s", code, h.served.Load(), h.hub(t), errs)
					}
				})
			}
			// The command reads the config anew when it runs again, after every check.
			t.Run("credential replaced before the rerun", func(t *testing.T) {
				h := newMovingHubs(t)
				h.moved.Store(true)
				var errs bytes.Buffer
				followed := writerFunc(func(p []byte) (int, error) {
					if bytes.Contains(p, []byte("now uses")) {
						body := strings.Replace(string(pinRead(t, h.path)), `"secret"`, `"another"`, 1)
						if err := cliFixtureWriteFile(h.path, []byte(body), 0600); err != nil {
							t.Error(err)
						}
					}
					return errs.Write(p)
				})
				code := Run(args, strings.NewReader(""), new(bytes.Buffer), followed, h.env)
				if code != 1 || !strings.Contains(errs.String(), "retry the command") || h.served.Load() != 0 {
					t.Fatalf("exit %d, %d requests at the new hub: %s", code, h.served.Load(), errs.String())
				}
			})
		})
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// follow saves the config before the pins, both under the pins lock. Between the
// two the profile is on the new hub and no move is recorded.
func TestMovedByOtherWaitsForBothSaves(t *testing.T) {
	h := newMovingHubs(t)
	cfg, err := loadConfig(h.path)
	if err != nil {
		t.Fatal(err)
	}
	before := cfg.Profiles["p"]
	a := &app{ctx: context.Background(), getenv: h.env}
	moved := make(chan bool, 1)
	if err := a.updatePins(func(records map[string]pinRecord) error {
		if err := editProfiles(h.path, map[string]map[string]string{"p": {"hub": h.to}}); err != nil {
			return err
		}
		go func() {
			_, ok, err := a.movedByOther("p", before.Secret, before.Hub, before.HubPubkey, &h.notice, func(time.Duration) bool { return false })
			if err != nil {
				t.Error(err)
			}
			moved <- ok
		}()
		select {
		case <-moved:
			t.Error("the files were read between the two saves")
			moved <- false
		case <-time.After(100 * time.Millisecond):
		}
		records["p"] = pinRecord{Hub: h.to, Pubkey: before.HubPubkey, How: "follow",
			LastMove: &moveRecord{From: h.from, To: h.to, NoticeID: h.notice.NoticeID, IssuedAt: h.notice.IssuedAt}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !<-moved {
		t.Fatal("the move of the other process was not seen")
	}
	if _, ok, err := a.movedByOther("p", "another", before.Hub, before.HubPubkey, &h.notice, nil); ok || err != nil {
		t.Fatalf("a profile with another secret counts as moved: %v", err)
	}
}

// A watch that reconnects has no notice to compare with: the record alone has to
// show that this profile moved from the hub the watch uses.
func TestMovedByOtherNeedsRecordOfTheMove(t *testing.T) {
	const from, to, elsewhere = "https://from.example", "https://to.example", "https://elsewhere.example"
	const id = "ntc_01ARZ3NDEKTSV4RRFFQ69G5FAV"
	key := testIdentityKey(t, "1")
	good := pinRecord{Hub: to, Pubkey: key.Pubkey(), How: "follow", LastMove: &moveRecord{From: from, To: to, NoticeID: id}}
	signed := func(hub, next string) *envelope.HubNotice {
		n := &envelope.HubNotice{NoticeID: id, Kind: "moving", Hub: hub, NewURL: next, IssuedAt: envelope.FormatTime(time.Now()), ExpiresAt: envelope.FormatTime(time.Now().Add(time.Hour))}
		if err := key.SignNotice(n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	move := func(from, to string) *moveRecord { return &moveRecord{From: from, To: to, NoticeID: id} }
	for name, tc := range map[string]struct {
		record pinRecord
		pin    string
		notice *envelope.HubNotice
		want   bool
	}{
		"the move":                    {good, key.Pubkey(), nil, true},
		"the move, no pin known":      {good, "", nil, true},
		"the move and its notice":     {good, key.Pubkey(), signed(from, to), true},
		"from another hub":            {pinRecord{Hub: to, Pubkey: key.Pubkey(), LastMove: move(elsewhere, to)}, "", nil, false},
		"to another hub":              {pinRecord{Hub: to, Pubkey: key.Pubkey(), LastMove: move(from, elsewhere)}, "", nil, false},
		"no pin":                      {pinRecord{Hub: to, LastMove: move(from, to)}, "", nil, false},
		"another pin":                 {good, testIdentityKey(t, "2").Pubkey(), nil, false},
		"a notice of another hub":     {good, key.Pubkey(), signed(elsewhere, to), false},
		"a notice to another address": {good, key.Pubkey(), signed(from, elsewhere), false},
	} {
		t.Run(name, func(t *testing.T) {
			_, env := pinTestEnv(t, "[profiles.p]\nhub = \""+to+"\"\nsecret = \"s\"\n")
			a := &app{ctx: context.Background(), getenv: env}
			if err := a.updatePins(func(records map[string]pinRecord) error { records["p"] = tc.record; return nil }); err != nil {
				t.Fatal(err)
			}
			if _, moved, err := a.movedByOther("p", "s", from, tc.pin, tc.notice, nil); moved != tc.want || err != nil {
				t.Fatalf("moved = %v, %v; want %v", moved, err, tc.want)
			}
		})
	}
}

// A command can send several requests, each with the config of that moment. The
// credential of the first one counts.
func TestFollowComparesFirstCredential(t *testing.T) {
	h := newMovingHubs(t)
	a := &app{ctx: context.Background(), getenv: h.env, stdin: strings.NewReader(""), stdout: new(bytes.Buffer), stderr: new(bytes.Buffer)}
	if err := a.call(http.MethodGet, "/v1/peers", nil, nil); err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(string(pinRead(t, h.path)), `"secret"`, `"another"`, 1)
	if err := cliFixtureWriteFile(h.path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	h.moved.Store(true)
	if followed, err := a.followFailure(a.call(http.MethodGet, "/v1/peers", nil, nil)); !followed || !errors.Is(err, errCredentialChanged) {
		t.Fatalf("followed %v: %v", followed, err)
	}
	if hub := h.hub(t); hub != h.from {
		t.Fatalf("config changed: %s", hub)
	}
}
