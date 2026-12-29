package selfupdate_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/XertroV/vecnet/internal/selfupdate"
	"github.com/XertroV/vecnet/internal/selfupdate/selfupdatetest"
)

// stubRegistry answers the version check without a socket, so that a test can
// run on synctest's clock.
type stubRegistry struct {
	mu     sync.Mutex
	latest string
	hits   int
}

func (r *stubRegistry) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hits++
	body := io.NopCloser(strings.NewReader(`{"latest":"` + r.latest + `"}`))
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body, Request: req}, nil
}

func (r *stubRegistry) publish(version string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.latest = version
}

func (r *stubRegistry) requests() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hits
}

// autoHub is a hub at 0.3.0 with the options its RunAuto gets.
type autoHub struct {
	*selfupdate.Service
	npm  *stubRegistry
	opts selfupdate.AutoOptions
}

type autoLog struct {
	failed, reason string
	restarts       int
}

func autoService(t *testing.T, h *selfupdatetest.Host, latest string) (*autoHub, *autoLog) {
	t.Helper()
	npm, log := &stubRegistry{latest: latest}, &autoLog{}
	s := selfupdate.NewService(&selfupdate.Checker{
		Client: &http.Client{Transport: npm}, Current: "0.3.0", Interval: selfupdate.DefaultInterval,
		InitialDelay: time.Millisecond, Rand: func() float64 { return 0.5 },
	}, h.System())
	s.Log = slog.New(slog.DiscardHandler)
	s.Install, s.Rollback = h.Install, true
	s.Restart = func() { log.restarts++ }
	s.Detect(context.Background())
	return &autoHub{s, npm, selfupdate.AutoOptions{
		Enabled:   func() bool { return true },
		Failed:    func() string { return log.failed },
		SetFailed: func(version, reason string) { log.failed, log.reason = version, reason },
	}}, log
}

// runAuto runs the hub's RunAuto for d on a clock that does not wait.
func runAuto(t *testing.T, s *autoHub, d time.Duration) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), d)
		defer cancel()
		s.RunAuto(ctx, s.opts)
	})
}

// installed is the version at the package's root, "" when there is none.
func installed(h *selfupdatetest.Host) string {
	raw, _ := h.System().ReadFile(selfupdatetest.Root + "/package.json")
	var p struct{ Version string }
	_ = json.Unmarshal(raw, &p)
	return p.Version
}

func lastArgs(argvs [][]string) []string {
	var last []string
	for _, argv := range argvs {
		last = append(last, argv[len(argv)-1])
	}
	return last
}

// atCommand calls do before npm or the installed program runs with arg, and hands
// the command on.
func atCommand(s *autoHub, arg string, do func()) {
	run := s.Sys.Run
	s.Sys.Run = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
		if args[len(args)-1] == arg {
			do()
		}
		return run(ctx, name, args, env)
	}
}

// spoilOld makes the old package that a killed npm leaves behind incomplete.
func spoilOld(s *autoHub) {
	install := s.Install
	s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
		defer s.Sys.RemoveAll(selfupdatetest.Retired + "/native")
		return install(ctx, name, args, env)
	}
}

// damages are ways in which a package can pass VerifyInstalled and not be whole.
var damages = map[string]func(files map[string]string){
	"connector missing":             func(f map[string]string) { delete(f, "connectors/launcher/src/main.ts") },
	"other platform missing":        func(f map[string]string) { delete(f, "native/win32-arm64/vecnet.exe") },
	"program cut off":               func(f map[string]string) { f["native/linux-x64/vecnet"] = f["native/linux-x64/vecnet"][:20] },
	"only package.json and the hub": func(f map[string]string) { onlyHub(f) },
}

// onlyHub leaves what VerifyInstalled reads.
func onlyHub(files map[string]string) {
	maps.DeleteFunc(files, func(p, _ string) bool { return p != "package.json" && p != "native/linux-x64/vecnet-hub" })
}

// damaged is the package of version after damage.
func damaged(version string, damage func(map[string]string)) map[string]string {
	files := selfupdatetest.Package(version)
	damage(files)
	return files
}

// place puts a package at root in place of what is there.
func place(h *selfupdatetest.Host, root string, files map[string]string) {
	_ = h.System().RemoveAll(root)
	for p, content := range files {
		h.Write(root+"/"+p, content)
	}
}

// isWhole fails the test unless the root holds every file of version.
func isWhole(t *testing.T, h *selfupdatetest.Host, version string) {
	t.Helper()
	for p, want := range selfupdatetest.Package(version) {
		if got, err := h.System().ReadFile(selfupdatetest.Root + "/" + p); err != nil || string(got) != want {
			t.Errorf("%s is not that of %s (%v)", p, version, err)
		}
	}
}

// modules lists the folder that holds the package.
func modules(t *testing.T, h *selfupdatetest.Host) []string {
	t.Helper()
	names, err := h.System().ReadDir(selfupdatetest.Modules)
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func TestAutoInstalls(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	s, log := autoService(t, h, "0.3.1")
	runAuto(t, s, 24*time.Hour)
	want := []string{"/bin/sh", "-c", `umask 022; exec "$@"`, "sh", selfupdatetest.NPM,
		"install", "--global", "--prefix", selfupdatetest.Prefix, "--registry=" + selfupdate.Registry, "--strict-ssl=true",
		"--ignore-scripts", "--no-audit", "--no-fund", "--loglevel=error", "vecnet@0.3.1"}
	if got := h.Installs(); len(got) != 1 || !slices.Equal(got[0], want) {
		t.Fatalf("installs %q, want one %q", got, want)
	}
	if log.restarts != 1 || log.failed != "" {
		t.Fatalf("%+v", log)
	}
	// The way back must not need the registry, so both versions are in npm's cache.
	if got, want := h.Downloads(), []string{"vecnet@0.3.0", "vecnet@0.3.1"}; !slices.Equal(got, want) {
		t.Fatalf("downloads %q, want %q", got, want)
	}
}

func TestFailedCheckReinstallsThePrevious(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	h.Break("0.3.1")
	s, log := autoService(t, h, "0.3.1") // Rollback true; log records SetFailed and Restart
	runAuto(t, s, time.Second)
	if got := installed(h); got != "0.3.0" {
		t.Fatal(got)
	}
	if want := []string{"vecnet@0.3.1", "vecnet@0.3.0"}; !slices.Equal(lastArgs(h.Installs()), want) {
		t.Fatal(h.Installs())
	}
	if log.failed != "0.3.1" || log.reason == "" || log.restarts != 0 {
		t.Fatal(log)
	}
	runAuto(t, s, time.Second) // the same release again
	if len(h.Installs()) != 2 {
		t.Fatal("a failed version must be skipped until a newer one appears")
	}
}

func TestNewerReleaseAfterRollback(t *testing.T) {
	for name, reinstallFails := range map[string]bool{"rolled back": false, "reinstall failed": true} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			h.Break("0.3.1")
			onDisk, want := "0.3.0", []string{"vecnet@0.3.2"}
			if reinstallFails {
				h.FailInstall("0.3.0")
				onDisk = "0.3.1"
			}
			s, log := autoService(t, h, "0.3.1")
			runAuto(t, s, time.Second)
			if got := installed(h); got != onDisk || log.failed != "0.3.1" {
				t.Fatalf("%s on disk, want %s; %+v", got, onDisk, log)
			}
			if said := strings.Contains(log.reason, "npm install -g vecnet@0.3.0"); said != reinstallFails {
				t.Fatalf("reason: %s", log.reason)
			}
			before := len(h.Installs())
			s.npm.publish("0.3.2")
			runAuto(t, s, 24*time.Hour)
			if got := lastArgs(h.Installs()[before:]); !slices.Equal(got, want) || log.restarts != 1 {
				t.Fatalf("installs %q, want %q; %+v", got, want, log)
			}
		})
	}
}

func TestAutoOff(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	s, log := autoService(t, h, "0.3.0")
	var on atomic.Bool
	s.opts.Enabled = on.Load
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.RunAuto(ctx, s.opts) }()
		sleep := func(d time.Duration) { time.Sleep(d); synctest.Wait() }

		sleep(24 * time.Hour)
		if n := s.npm.requests(); n != 0 {
			t.Errorf("%d registry requests while off", n)
		}
		on.Store(true) // no restart: the delay counts from the start of the hub
		sleep(3 * time.Second)
		if n := s.npm.requests(); n != 1 {
			t.Errorf("%d registry requests 3 s after it was turned on, want 1", n)
		}
		sleep(24 * time.Hour)
		if n := s.npm.requests(); n != 5 {
			t.Errorf("%d registry requests in a day, want one every 6 hours", n)
		}
		on.Store(false)
		s.npm.publish("0.3.1")
		h.Replace("0.3.1")
		sleep(24 * time.Hour)
		if n := s.npm.requests(); n != 5 {
			t.Errorf("%d registry requests after it was turned off", n)
		}
		cancel()
		<-done
	})
	if got := h.Installs(); len(got) != 0 || log.restarts != 0 {
		t.Fatalf("installs %q, %+v", got, log)
	}
}

// Two downloads can take minutes, in which the setting and the package may change.
func TestAutoAsksAgainBeforeInstalling(t *testing.T) {
	for name, tc := range map[string]struct {
		during string // the download
		change func(h *selfupdatetest.Host, on *atomic.Bool)
		onDisk string
	}{
		"turned off, first download":  {"vecnet@0.3.0", func(_ *selfupdatetest.Host, on *atomic.Bool) { on.Store(false) }, "0.3.0"},
		"turned off, second download": {"vecnet@0.3.1", func(_ *selfupdatetest.Host, on *atomic.Bool) { on.Store(false) }, "0.3.0"},
		"newer by hand":               {"vecnet@0.3.0", func(h *selfupdatetest.Host, _ *atomic.Bool) { h.Replace("0.4.0") }, "0.4.0"},
		"older by hand":               {"vecnet@0.3.1", func(h *selfupdatetest.Host, _ *atomic.Bool) { h.Replace("0.2.9") }, "0.2.9"},
		"same by hand":                {"vecnet@0.3.1", func(h *selfupdatetest.Host, _ *atomic.Bool) { h.Replace("0.3.1") }, "0.3.1"},
		"another npm at work": {"vecnet@0.3.1", func(h *selfupdatetest.Host, _ *atomic.Bool) {
			_ = h.System().Rename(selfupdatetest.Root, selfupdatetest.Retired)
		}, ""},
		"newer by hand before the downloads": {"-g", func(h *selfupdatetest.Host, _ *atomic.Bool) { h.Replace("0.4.0") }, "0.4.0"},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, log := autoService(t, h, "0.3.1")
			var on atomic.Bool
			on.Store(true)
			s.opts.Enabled = on.Load
			atCommand(s, tc.during, func() { tc.change(h, &on) })
			runAuto(t, s, time.Second)
			if got := installed(h); got != tc.onDisk || len(h.Installs()) != 0 || log.restarts != 0 || log.failed != "" {
				t.Fatalf("%q on disk, want %q; installs %q, %+v", got, tc.onDisk, h.Installs(), log)
			}
			if j := s.Status().Job; j == nil || j.State != selfupdate.StateFailed || !strings.Contains(j.Error, "nothing was installed") {
				t.Fatalf("job = %+v", j)
			}
		})
	}
}

// What keeps the hub from updating itself at its start can pass: npm was slow, or a
// person has made the prefix writable since. A main hub keeps its first answer.
func TestDetectsAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		main     bool
		writable time.Duration // from when on it is
		onDisk   string
		reason   string // after a minute
		looks    int    // in a day
	}{
		"npm failed once": {onDisk: "0.3.1", looks: 2}, // the job looks too
		"made writable":   {writable: 2 * time.Minute, onDisk: "0.3.1", reason: selfupdate.ReasonNotWritable, looks: 3},
		"never writable":  {writable: 48 * time.Hour, onDisk: "0.3.0", reason: selfupdate.ReasonNotWritable, looks: 4},
		"main hub":        {main: true, onDisk: "0.3.0", reason: selfupdate.ReasonNoNPM},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, log := autoService(t, h, "0.3.1")
			s.SetDetected(nil, selfupdate.ReasonNoNPM)
			s.Rollback = !tc.main
			var on, writable atomic.Bool
			s.opts.Enabled = on.Load
			s.Sys.Writable = func(string) bool { return writable.Load() }
			looks := 0
			atCommand(s, "-g", func() { looks++ })
			during(t, s, func(t *testing.T, sleep func(time.Duration)) {
				sleep(24 * time.Hour)
				if looks != 0 || s.Unavailable() != selfupdate.ReasonNoNPM {
					t.Errorf("while off: looked %d times, reason %q", looks, s.Unavailable())
				}
				time.AfterFunc(tc.writable, func() { writable.Store(true) })
				on.Store(true)
				sleep(time.Minute)
				if got := s.Unavailable(); got != tc.reason {
					t.Errorf("reason %q, want %q", got, tc.reason)
				}
				sleep(23*time.Hour + 30*time.Minute)
			})
			if got := installed(h); got != tc.onDisk || looks != tc.looks || log.restarts != len(h.Installs()) {
				t.Errorf("%s on disk, want %s; looked %d times, want %d; %+v", got, tc.onDisk, looks, tc.looks, log)
			}
		})
	}
}

// The look at the installation can take 20 s. Turned off during it, the check that would
// follow is made only once updates are on again.
func TestOffWhileItDetects(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	s, _ := autoService(t, h, "0.3.1")
	s.SetDetected(nil, selfupdate.ReasonNoNPM)
	var on atomic.Bool
	on.Store(true)
	s.opts.Enabled = on.Load
	var once sync.Once
	atCommand(s, "-g", func() { once.Do(func() { on.Store(false) }) })
	during(t, s, func(t *testing.T, sleep func(time.Duration)) {
		sleep(24 * time.Hour)
		if n := s.npm.requests(); on.Load() || n != 0 {
			t.Errorf("on %v, %d registry requests", on.Load(), n)
		}
		on.Store(true)
		sleep(3 * time.Second)
		if n := s.npm.requests(); n != 2 || installed(h) != "0.3.1" { // the job asks too
			t.Errorf("turned on again: %d registry requests, %s on disk", n, installed(h))
		}
	})
}

// Once updates are off, the job begins no other request to npm or its registry.
func TestAutoOffEndsTheRequests(t *testing.T) {
	for name, tc := range map[string]struct {
		during    string // the command, "" for the start of the job
		requests  int
		downloads []string
	}{
		"before the check":       {"", 1, nil},
		"before the downloads":   {"-g", 2, nil},
		"in the first download":  {"vecnet@0.3.0", 2, []string{"vecnet@0.3.0"}},
		"in the second download": {"vecnet@0.3.1", 2, []string{"vecnet@0.3.0", "vecnet@0.3.1"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, log := autoService(t, h, "0.3.1")
			var on atomic.Bool
			on.Store(true)
			s.opts.Enabled = on.Load
			if tc.during == "" {
				s.Audit = func(string, string) error { on.Store(false); return nil }
			} else {
				atCommand(s, tc.during, func() { on.Store(false) })
			}
			runAuto(t, s, time.Hour)
			if got := h.Downloads(); s.npm.requests() != tc.requests || !slices.Equal(got, tc.downloads) || len(h.Installs()) != 0 {
				t.Errorf("%d registry requests, want %d; downloads %q, want %q; installs %q", s.npm.requests(), tc.requests, got, tc.downloads, h.Installs())
			}
			const want = "automatic updates were turned off; nothing was installed; the hub keeps running 0.3.0"
			if j := s.Status().Job; j == nil || j.State != selfupdate.StateFailed || j.Error != want || log.failed != "" {
				t.Errorf("job %+v, %+v", j, log)
			}
		})
	}
}

func TestAutoTurnedOffDuringTheCheck(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	s, _ := autoService(t, h, "0.3.1")
	s.opts.Enabled = func() bool { return s.npm.requests() == 0 }
	runAuto(t, s, time.Second)
	if j := s.Status().Job; s.npm.requests() != 1 || j != nil {
		t.Fatalf("%d registry requests, job = %+v", s.npm.requests(), j)
	}
}

// Turned off while the new version is checked: it stays installed, and starts once
// updates are on again.
func TestAutoTurnedOffBeforeTheRestart(t *testing.T) {
	for name, byHand := range map[string]bool{"installed by the hub": false, "installed by hand": true} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, log := autoService(t, h, "0.3.1")
			if byHand {
				h.Replace("0.3.1")
			}
			var on atomic.Bool
			on.Store(true)
			s.opts.Enabled = on.Load
			var once sync.Once
			atCommand(s, "--version", func() { once.Do(func() { on.Store(false) }) })
			runAuto(t, s, time.Hour)
			if got := installed(h); got != "0.3.1" || log.restarts != 0 || log.failed != "" {
				t.Fatalf("%s on disk, %+v", got, log)
			}
			if j := s.Status().Job; !byHand && (j == nil || j.State != selfupdate.StateInstalled) {
				t.Fatalf("job = %+v", j)
			}
			on.Store(true)
			runAuto(t, s, time.Second)
			if log.restarts != 1 {
				t.Fatalf("not started after it was turned on: %+v", log)
			}
		})
	}
}

// A hub that is stopped during Between begins nothing more. Between is called with updates
// off too, and an update waits for it.
func TestAutoBetween(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	s, log := autoService(t, h, "0.3.1")
	h.Replace("0.3.1")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := 0
		s.opts.Between = func(context.Context) { calls++; cancel() }
		s.RunAuto(ctx, s.opts)
		if calls != 1 || s.npm.requests() != 0 || log.restarts != 0 {
			t.Errorf("%d calls, %d registry requests, %+v", calls, s.npm.requests(), log)
		}
	})
	s.opts.Enabled = func() bool { return false }
	calls := 0
	s.opts.Between = func(context.Context) { calls++ }
	runAuto(t, s, time.Minute)
	if calls < 25 || s.npm.requests() != 0 || log.restarts != 0 {
		t.Errorf("updates off: %d calls, %d registry requests, %+v", calls, s.npm.requests(), log)
	}
	s.opts.Enabled = func() bool { return true }
	s.opts.Between = func(context.Context) {
		if time.Sleep(time.Minute); log.restarts != 0 {
			t.Error("restarted during Between")
		}
	}
	runAuto(t, s, 2*time.Minute)
	if log.restarts != 1 {
		t.Errorf("not started afterwards: %+v", log)
	}
}

func TestRestartIfNewer(t *testing.T) {
	for name, tc := range map[string]struct {
		change   func(h *selfupdatetest.Host)
		restarts int
	}{
		"unchanged": {func(*selfupdatetest.Host) {}, 0},
		"newer":     {func(h *selfupdatetest.Host) { h.Replace("0.4.0") }, 1},
		"older":     {func(h *selfupdatetest.Host) { h.Replace("0.2.9") }, 0},
		"broken":    {func(h *selfupdatetest.Host) { h.Break("0.4.0"); h.Replace("0.4.0") }, 0},
		"half there": {func(h *selfupdatetest.Host) {
			h.Replace("0.4.0")
			_ = h.System().RemoveAll(selfupdatetest.Exe)
		}, 0},
		"file missing": {func(h *selfupdatetest.Host) {
			place(h, selfupdatetest.Root, damaged("0.4.0", damages["connector missing"]))
		}, 0},
		"another hub installs it": {func(h *selfupdatetest.Host) {
			h.Replace("0.4.0")
			_, _, _ = h.System().LockDir(selfupdatetest.Modules)
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, log := autoService(t, h, "0.3.0")
			tc.change(h)
			restarting, err := s.RestartIfNewer(context.Background())
			if restarting != (tc.restarts == 1) || log.restarts != tc.restarts {
				t.Fatalf("restarting %v, %d restarts, want %d (%v)", restarting, log.restarts, tc.restarts, err)
			}
			if len(h.Installs()) != 0 || len(h.Downloads()) != 0 {
				t.Fatal("npm ran")
			}
		})
	}
}

// A package replaced by hand is found without a request to npm in between.
func TestAutoLooksAtThePackage(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	s, log := autoService(t, h, "0.3.0")
	synctest.Test(t, func(t *testing.T) {
		done := make(chan struct{})
		go func() { defer close(done); s.RunAuto(t.Context(), s.opts) }()
		time.Sleep(time.Minute)
		h.Replace("0.4.0")
		time.Sleep(8 * time.Minute)
		synctest.Wait()
		select {
		case <-done:
			t.Error("looked again before 10 minutes were over")
		default:
		}
		time.Sleep(2 * time.Minute)
		<-done // it has nothing more to do once the hub restarts
	})
	if log.restarts != 1 || s.npm.requests() != 1 || len(h.Installs()) != 0 {
		t.Fatalf("%+v, %d registry requests, installs %q", log, s.npm.requests(), h.Installs())
	}
}

// An npm that was killed can leave a package that passes the check, although parts
// of it are missing.
func TestFailedVersionIsNotStarted(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	hub, err := h.System().ReadFile(selfupdatetest.Exe)
	if err != nil {
		t.Fatal(err)
	}
	h.KillInstall("0.3.1", map[string]string{
		"package.json": halfWritten["package.json"], strings.TrimPrefix(selfupdatetest.Exe, selfupdatetest.Root+"/"): string(hub),
	})
	h.FailInstall("0.3.0")
	s, log := autoService(t, h, "0.3.1")
	spoilOld(s)
	runAuto(t, s, time.Hour)
	if got := installed(h); got != "0.3.1" || log.failed != "0.3.1" || log.restarts != 0 {
		t.Fatalf("%s on disk, %+v", got, log)
	}
	h.Replace("0.3.2")
	runAuto(t, s, time.Second)
	if log.restarts != 1 {
		t.Fatalf("a newer package was not started: %+v", log)
	}
}

// Someone can run npm at the same time. What that installed is not replaced, does
// not count against the release, and starts at the next look if it is newer.
func TestRollbackKeepsAnInstallByHand(t *testing.T) {
	npmFails := func(s *autoHub, h *selfupdatetest.Host, version string) {
		s.Install = func(context.Context, string, []string, []string) ([]byte, error) {
			h.Replace(version)
			return nil, errors.New("exit status 1")
		}
	}
	for name, tc := range map[string]struct {
		prepare  func(s *autoHub, h *selfupdatetest.Host)
		onDisk   string
		restarts int
	}{
		"npm fails, same release":  {func(s *autoHub, h *selfupdatetest.Host) { npmFails(s, h, "0.3.1") }, "0.3.1", 1},
		"npm fails, newer release": {func(s *autoHub, h *selfupdatetest.Host) { npmFails(s, h, "0.4.0") }, "0.4.0", 1},
		"npm fails, older release": {func(s *autoHub, h *selfupdatetest.Host) { npmFails(s, h, "0.2.9") }, "0.2.9", 0},
		"npm succeeds, newer release": {func(s *autoHub, h *selfupdatetest.Host) {
			s.Install = func(context.Context, string, []string, []string) ([]byte, error) { h.Replace("0.4.0"); return nil, nil }
		}, "0.4.0", 1},
		"during the self-check": {func(s *autoHub, h *selfupdatetest.Host) {
			h.Break("0.3.1")
			run, once := s.Sys.Run, sync.Once{}
			s.Sys.Run = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				out, err := run(ctx, name, args, env)
				if name == selfupdatetest.Exe {
					once.Do(func() { h.Replace("0.4.0") })
				}
				return out, err
			}
		}, "0.4.0", 1},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, log := autoService(t, h, "0.3.1")
			tc.prepare(s, h)
			runAuto(t, s, time.Second)
			if got := installed(h); got != tc.onDisk || log.failed != "" || log.restarts != 0 {
				t.Fatalf("%q on disk, want %q; %+v", got, tc.onDisk, log)
			}
			if j := s.Status().Job; j == nil || j.State != selfupdate.StateFailed || !strings.Contains(j.Error, tc.onDisk) {
				t.Fatalf("job = %+v", j)
			}
			runAuto(t, s, time.Hour)
			if got := installed(h); got != tc.onDisk || log.restarts != tc.restarts {
				t.Fatalf("%q on disk, want %q; %+v", got, tc.onDisk, log)
			}
		})
	}
}

// The same for a release that failed in an earlier job, and for one whose half
// installed package the job found.
func TestRollbackKeepsAnEarlierVersionByHand(t *testing.T) {
	for name, tc := range map[string]struct {
		version string
		prepare func(h *selfupdatetest.Host, log *autoLog)
	}{
		"failed before": {"0.3.1", func(_ *selfupdatetest.Host, log *autoLog) { log.failed = "0.3.1" }},
		"damaged before": {"0.2.9", func(h *selfupdatetest.Host, _ *autoLog) {
			place(h, selfupdatetest.Root, damaged("0.2.9", damages["connector missing"]))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, log := autoService(t, h, "0.3.2")
			tc.prepare(h, log)
			failed := log.failed
			s.Install = func(context.Context, string, []string, []string) ([]byte, error) {
				h.Replace(tc.version)
				return nil, errors.New("exit status 1")
			}
			runAuto(t, s, time.Second)
			isWhole(t, h, tc.version)
			if j := s.Status().Job; log.failed != failed || j == nil || !strings.Contains(j.Error, "left as it is") {
				t.Fatalf("%+v, job %+v", log, j)
			}
		})
	}
}

// The release itself is replaced when it does not run, whoever installed it.
func TestRollbackReplacesABrokenRelease(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	h.Break("0.3.1")
	s, log := autoService(t, h, "0.3.1")
	install := s.Install
	s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
		if args[len(args)-1] == "vecnet@0.3.1" {
			h.Replace("0.3.1")
			return nil, errors.New("exit status 1")
		}
		return install(ctx, name, args, env)
	}
	runAuto(t, s, time.Second)
	if got := installed(h); got != "0.3.0" || log.failed != "0.3.1" || log.restarts != 0 {
		t.Fatalf("%q on disk, %+v", got, log)
	}
}

// The old package is put back with a rename, which needs no network, no space and
// no second npm.
func TestInterruptedInstall(t *testing.T) {
	hub, err := selfupdatetest.New("0.3.0").System().ReadFile(selfupdatetest.Exe)
	if err != nil {
		t.Fatal(err)
	}
	for name, partial := range map[string]map[string]string{
		"root missing":    nil,
		"root empty":      {"": ""},
		"no package.json": {"README.md": ""},
		"no programs":     halfWritten,
		"passes the check": {"package.json": halfWritten["package.json"],
			strings.TrimPrefix(selfupdatetest.Exe, selfupdatetest.Root+"/"): string(hub)},
		"whole release": selfupdatetest.Package("0.3.1"),
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			h.KillInstall("0.3.1", partial)
			h.FailInstall("0.3.0")
			bin := selfupdatetest.Prefix + "/bin"
			h.Write(bin+"/vecnet-hub", "hub") // npm moves the commands aside too
			h.Write(bin+"/vecnet", "cli")
			s, log := autoService(t, h, "0.3.1")
			runAuto(t, s, time.Second)
			if got := installed(h); got != "0.3.0" || !slices.Equal(modules(t, h), []string{"vecnet"}) {
				t.Fatalf("%q at the root, folder %q", got, modules(t, h))
			}
			if got := lastArgs(h.Installs()); !slices.Equal(got, []string{"vecnet@0.3.1"}) {
				t.Fatalf("installs %q", got)
			}
			for name, want := range map[string]string{"vecnet-hub": "hub", "vecnet": "cli"} {
				if got, err := h.System().ReadFile(bin + "/" + name); err != nil || string(got) != want {
					t.Errorf("%s = %q, %v", name, got, err)
				}
			}
			if log.failed != "0.3.1" || log.restarts != 0 {
				t.Fatalf("%+v", log)
			}
		})
	}
}

// An npm that is killed before it is done can leave a package that starts and lacks
// files. That is no installation by hand, also when nothing lies beside it.
func TestKilledInstallIsNotKept(t *testing.T) {
	for name, damage := range damages {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			h.KillInstall("0.3.1", damaged("0.3.1", damage))
			s, log := autoService(t, h, "0.3.1")
			_ = s.Sys.RemoveAll(selfupdatetest.Root) // so npm has nothing to move aside
			runAuto(t, s, time.Second)
			if got := lastArgs(h.Installs()); !slices.Equal(got, []string{"vecnet@0.3.1", "vecnet@0.3.0"}) {
				t.Fatalf("installs %q; %+v", got, s.Status().Job)
			}
			isWhole(t, h, "0.3.0")
			if log.failed != "0.3.1" || log.restarts != 0 {
				t.Fatalf("%+v", log)
			}
		})
	}
}

// The same when npm reports success.
func TestIncompleteReleaseIsNotStarted(t *testing.T) {
	for name, damage := range damages {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, log := autoService(t, h, "0.3.1")
			install := s.Install
			s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				out, err := install(ctx, name, args, env)
				if args[len(args)-1] == "vecnet@0.3.1" {
					place(h, selfupdatetest.Root, damaged("0.3.1", damage))
				}
				return out, err
			}
			runAuto(t, s, time.Second)
			isWhole(t, h, "0.3.0")
			if log.failed != "0.3.1" || log.restarts != 0 {
				t.Fatalf("%+v", log)
			}
		})
	}
}

// An npm that is killed near its end leaves the whole new package beside what it had
// not yet deleted of the old one.
func TestDamagedCopyIsNotUsed(t *testing.T) {
	for name, damage := range damages {
		for where, cached := range map[string]bool{"cached": true, "not cached": false} {
			t.Run(name+", "+where, func(t *testing.T) {
				h := selfupdatetest.New("0.3.0")
				h.KillInstall("0.3.1", selfupdatetest.Package("0.3.1"))
				s, log := autoService(t, h, "0.3.1")
				if !cached {
					atCommand(s, "vecnet@0.3.0", func() { h.SetOffline(true) })
					atCommand(s, "vecnet@0.3.1", func() { h.SetOffline(false) })
				}
				install := s.Install
				s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
					out, err := install(ctx, name, args, env)
					if args[len(args)-1] == "vecnet@0.3.1" {
						place(h, selfupdatetest.Retired, damaged("0.3.0", damage))
					}
					return out, err
				}
				runAuto(t, s, time.Second)
				if cached {
					isWhole(t, h, "0.3.0")
				} else {
					isWhole(t, h, "0.3.1") // nothing to go back to
				}
				if log.failed != "0.3.1" || log.restarts != 0 {
					t.Fatalf("%+v", log)
				}
			})
		}
	}
}

// A whole copy replaces a damaged package before the next update.
func TestDamagedPackageIsRepaired(t *testing.T) {
	for name, damage := range damages {
		for _, version := range []string{"0.3.0", "0.4.0"} { // of the hub, or of an npm run by hand
			t.Run(name+", "+version, func(t *testing.T) {
				h := selfupdatetest.New("0.3.0")
				h.FailInstall("0.5.0")
				h.FailInstall("0.3.0") // or that would hide the loss
				s, log := autoService(t, h, "0.5.0")
				place(h, selfupdatetest.Retired, selfupdatetest.Package("0.3.0"))
				place(h, selfupdatetest.Root, damaged(version, damage))
				runAuto(t, s, time.Second)
				isWhole(t, h, "0.3.0")
				if got := modules(t, h); !slices.Equal(got, []string{"vecnet"}) || log.restarts != 0 {
					t.Fatalf("folder %q, %+v", got, log)
				}
			})
		}
	}
}

// What another npm left when it was killed says nothing about the release, and does
// not keep it from being installed.
func TestDamagedPackageOfAnotherVersion(t *testing.T) {
	for name, damage := range damages {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, log := autoService(t, h, "0.3.1")
			install := s.Install
			s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				if args[len(args)-1] == "vecnet@0.3.1" {
					place(h, selfupdatetest.Root, damaged("0.4.0", damage))
					return nil, errors.New("exit status 190")
				}
				return install(ctx, name, args, env)
			}
			runAuto(t, s, time.Second)
			isWhole(t, h, "0.3.0")
			if log.failed != "" || log.restarts != 0 {
				t.Fatalf("%+v", log)
			}
			place(h, selfupdatetest.Root, damaged("0.4.0", damage))
			s.Install = install
			runAuto(t, s, time.Second)
			isWhole(t, h, "0.3.1")
			if log.restarts != 1 {
				t.Fatalf("%+v; job %+v", log, s.Status().Job)
			}
		})
	}
}

// npm puts the old package back itself when it gets SIGTERM, here at the time limit.
func TestStoppedNPMPutsThePackageBack(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	s, log := autoService(t, h, "0.3.1")
	install, runs := s.Install, 0
	s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
		if runs++; runs > 1 {
			return install(ctx, name, args, env)
		}
		_ = s.Sys.Rename(selfupdatetest.Root, selfupdatetest.Retired)
		place(h, selfupdatetest.Root, halfWritten)
		<-ctx.Done()
		return nil, errors.Join(ctx.Err(), s.Sys.RemoveAll(selfupdatetest.Root), s.Sys.Rename(selfupdatetest.Retired, selfupdatetest.Root))
	}
	runAuto(t, s, time.Hour)
	isWhole(t, h, "0.3.0")
	if j := s.Status().Job; runs != 1 || log.failed != "" || j == nil || j.Error != "npm install timed out; the hub keeps running 0.3.0" {
		t.Fatalf("npm ran %d times, %+v, job %+v", runs, log, j)
	}
	runAuto(t, s, time.Second) // the release is not to blame
	if isWhole(t, h, "0.3.1"); log.restarts != 1 {
		t.Fatalf("%+v", log)
	}
}

// A damaged package of the running version is installed again, also when the update
// itself changed nothing.
func TestDamagedPackageIsReinstalled(t *testing.T) {
	for name, damage := range damages {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			h.FailInstall("0.3.1")
			s, log := autoService(t, h, "0.3.1")
			place(h, selfupdatetest.Root, damaged("0.3.0", damage))
			runAuto(t, s, time.Second)
			isWhole(t, h, "0.3.0")
			if log.failed != "" {
				t.Fatalf("%+v", log)
			}
		})
	}
}

// Someone whose npm was killed runs it again while the hub downloads.
func TestRepairByHandIsKept(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	s, _ := autoService(t, h, "0.3.1")
	place(h, selfupdatetest.Root, damaged("0.2.9", damages["connector missing"]))
	atCommand(s, "vecnet@0.3.1", func() { h.Replace("0.2.9") })
	runAuto(t, s, time.Second)
	isWhole(t, h, "0.2.9")
	if j := s.Status().Job; len(h.Installs()) != 0 || j == nil || !strings.Contains(j.Error, "nothing was installed") {
		t.Fatalf("installs %q, job %+v", h.Installs(), j)
	}
}

// slowFile takes each for one byte.
type slowFile struct {
	io.Reader
	each time.Duration
}

func (f slowFile) Read(p []byte) (int, error) { time.Sleep(f.each); return f.Reader.Read(p[:1]) }
func (slowFile) Close() error                 { return nil }

// A disk that hardly answers does not hold up a hub that stops. What could not be
// checked is neither used, nor replaced, nor deleted. Only a root that cannot start
// anyway gives way to a copy that probably can.
func TestStoppingHubDoesNotWaitForTheCheck(t *testing.T) {
	startable := damaged("0.3.1", damages["only package.json and the hub"])
	for name, tc := range map[string]struct {
		quick   bool              // a second for each file, not for each byte
		partial map[string]string // what npm had written
		slow    string            // the folder on it
		byHand  string            // installed when the hub stops
		onDisk  string
		folder  []string
		says    string
	}{
		"old copy, checked in time": {true, halfWritten, selfupdatetest.Retired, "", "0.3.0", []string{"vecnet"},
			"0.3.0, which is installed again"},
		"old copy": {false, halfWritten, selfupdatetest.Retired, "", "0.3.0", []string{"vecnet"},
			"0.3.0 was put back without a full check"},
		"old copy, root can start": {false, startable, selfupdatetest.Retired, "", "0.3.1", []string{".vecnet-x", "vecnet"},
			"0.3.0 could not be put back"},
		"version by hand": {false, halfWritten, selfupdatetest.Root, "0.4.0", "0.4.0", []string{".vecnet-x", "vecnet"},
			"the check of the installed files did not finish, so the installed package was left as it is"},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			h.KillInstall("0.3.1", tc.partial)
			s, log := autoService(t, h, "0.3.1")
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var stopped time.Time
				install, open := s.Install, s.Sys.Open
				s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
					s.Sys.Open = func(p string) (io.ReadCloser, error) {
						f, err := open(p)
						if tc.quick {
							time.Sleep(time.Second)
						} else if strings.HasPrefix(p, tc.slow+"/") {
							return slowFile{f, 1100 * time.Millisecond}, err // no read ends just when the time is over
						}
						return f, err
					}
					cancel()
					stopped = time.Now()
					out, err := install(ctx, name, args, env)
					if tc.byHand != "" {
						h.Replace(tc.byHand)
					}
					return out, err
				}
				s.RunAuto(ctx, s.opts)
				if took := time.Since(stopped); took < 10*time.Second || took > 21*time.Second {
					t.Errorf("the hub went on for %v", took)
				}
			})
			if got := modules(t, h); !slices.Equal(got, tc.folder) || installed(h) != tc.onDisk || log.failed != "" {
				t.Fatalf("folder %q, %q at the root, %+v", got, installed(h), log)
			}
			if j := s.Status().Job; !strings.Contains(j.Error, tc.says) || strings.Contains(j.Error, "later") {
				t.Fatalf("job %+v, want %q", j, tc.says)
			}
		})
	}
}

// unreadable makes reading the files below dir fail while on is set, say because the
// hub has too many open files.
func unreadable(s *autoHub, dir string) (on *atomic.Bool) {
	on = new(atomic.Bool)
	open := s.Sys.Open
	s.Sys.Open = func(p string) (io.ReadCloser, error) {
		if on.Load() && strings.HasPrefix(p, dir+"/") {
			return nil, syscall.EMFILE
		}
		return open(p)
	}
	return on
}

// A file that cannot be read for a while does not cost the only whole copy.
func TestUnreadableCopyStays(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	h.KillInstall("0.3.1", halfWritten)
	h.FailInstall("0.3.0")
	s, log := autoService(t, h, "0.3.1")
	busy := unreadable(s, selfupdatetest.Retired)
	busy.Store(true)
	during(t, s, func(t *testing.T, sleep func(time.Duration)) {
		sleep(time.Minute)
		for p, want := range selfupdatetest.Package("0.3.0") {
			if got, err := h.System().ReadFile(selfupdatetest.Retired + "/" + p); err != nil || string(got) != want {
				t.Fatalf("the whole copy lacks %s: folder %q", p, modules(t, h))
			}
		}
		j := s.Status().Job
		for _, want := range []string{"its next start may fail", "could not be read", ".vecnet-x", "so it stays", "tries again later"} {
			if !strings.Contains(j.Error, want) {
				t.Errorf("the job lacks %q: %s", want, j.Error)
			}
		}
		if len(j.Error) > 300 { // the UI shows no more
			t.Errorf("%d characters: %s", len(j.Error), j.Error)
		}
		if got := lastArgs(h.Installs()); !slices.Equal(got, []string{"vecnet@0.3.1"}) || log.failed != "0.3.1" {
			t.Fatalf("installs %q, %+v", got, log)
		}
		busy.Store(false)
		sleep(10 * time.Minute)
		isWhole(t, h, "0.3.0")
		if j := s.Status().Job; !strings.HasSuffix(j.Error, "0.3.0, which is installed again") {
			t.Fatalf("job %+v", j)
		}
	})
}

// A hub that stops between two tries leaves a root behind that can start, if a copy
// beside it can.
func TestStopBetweenTwoTries(t *testing.T) {
	startable := damaged("0.3.1", damages["only package.json and the hub"])
	for name, tc := range map[string]struct {
		partial map[string]string // what npm had written
		after   time.Duration     // the stop, counted from the update
		stop    func(h *selfupdatetest.Host, s *autoHub)
		onDisk  string
	}{
		"in the first pause": {halfWritten, 5 * time.Minute, nil, "0.3.0"},
		"in a long pause":    {halfWritten, 9 * time.Hour, nil, "0.3.0"},
		"root missing":       {nil, 5 * time.Minute, nil, "0.3.0"},
		"root can start":     {startable, 5 * time.Minute, nil, "0.3.1"},
		"another hub at work": {halfWritten, 5 * time.Minute, func(h *selfupdatetest.Host, _ *autoHub) {
			_, _, _ = h.System().LockDir(selfupdatetest.Modules)
		}, "0.3.1"},
		"root not known": {halfWritten, 5 * time.Minute, func(_ *selfupdatetest.Host, s *autoHub) {
			s.Sys.ReadFile = func(string) ([]byte, error) { return nil, syscall.EIO }
		}, "0.3.1"},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			h.KillInstall("0.3.1", tc.partial)
			h.FailInstall("0.3.0")
			s, _ := autoService(t, h, "0.3.1")
			busy := unreadable(s, selfupdatetest.Retired)
			busy.Store(true)
			before := 0
			during(t, s, func(t *testing.T, sleep func(time.Duration)) {
				sleep(tc.after)
				if got := modules(t, h); !slices.Contains(got, ".vecnet-x") || installed(h) == "0.3.0" {
					t.Fatalf("folder %q, %q at the root before the stop", got, installed(h))
				}
				before = len(h.Installs())
				busy.Store(false)
				if tc.stop != nil {
					tc.stop(h, s)
				}
			})
			if got := installed(h); got != tc.onDisk {
				t.Fatalf("%q at the root, want %q; folder %q", got, tc.onDisk, modules(t, h))
			}
			if tc.onDisk == "0.3.0" {
				isWhole(t, h, "0.3.0")
			}
			if n := len(h.Installs()) - before; n != 0 {
				t.Fatalf("npm ran %d times at the stop", n)
			}
		})
	}
}

// A stop during the job has its one chance to rename there: another one would take the
// time for the checks again.
func TestStoppingHubRenamesOnce(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	h.KillInstall("0.3.1", halfWritten)
	s, _ := autoService(t, h, "0.3.1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	install, renames := s.Install, 0
	s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
		cancel()
		return install(ctx, name, args, env)
	}
	s.Sys.Rename = func(string, string) error { renames++; return errors.New("input/output error") }
	s.RunAuto(ctx, s.opts)
	if renames != 1 {
		t.Fatalf("%d renames, want 1", renames)
	}
}

// Nor does it cost a package that a person may have installed, or the running version.
func TestUnreadablePackageIsNotReplaced(t *testing.T) {
	noVersion := func(s *autoHub, on *atomic.Bool) {
		read := s.Sys.ReadFile
		s.Sys.ReadFile = func(p string) ([]byte, error) {
			if on.Load() && p == selfupdatetest.Root+"/package.json" {
				return nil, syscall.EIO
			}
			return read(p)
		}
	}
	for name, tc := range map[string]struct {
		version  string // at the root
		when     string // the files become unreadable, "" for before the update
		prepare  func(s *autoHub, on *atomic.Bool)
		installs []string
	}{
		"by hand, before the update":        {version: "0.2.9"},
		"by hand, after the download":       {version: "0.2.9", when: "vecnet@0.3.1"},
		"version unread before the update":  {version: "0.2.9", prepare: noVersion},
		"version unread after the download": {version: "0.3.0", when: "vecnet@0.3.1", prepare: noVersion},
		"running version, npm fails":        {version: "0.3.0", installs: []string{"vecnet@0.3.1"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			h.FailInstall("0.3.1")
			s, log := autoService(t, h, "0.3.1")
			on := unreadable(s, selfupdatetest.Root)
			if tc.prepare != nil {
				tc.prepare(s, on)
			}
			if tc.when == "" {
				h.Replace(tc.version)
				on.Store(true)
			}
			atCommand(s, "vecnet@0.3.1", func() {
				if tc.when != "" {
					h.Replace(tc.version)
					on.Store(true)
				}
			})
			place(h, selfupdatetest.Retired, selfupdatetest.Package("0.3.0"))
			rename, remove := s.Sys.Rename, s.Sys.RemoveAll
			s.Sys.Rename = func(from, to string) error { t.Errorf("renamed %s to %s", from, to); return rename(from, to) }
			s.Sys.RemoveAll = func(p string) error {
				if p == selfupdatetest.Root {
					t.Errorf("deleted %s", p)
				}
				return remove(p)
			}
			runAuto(t, s, time.Second)
			isWhole(t, h, tc.version)
			if got := lastArgs(h.Installs()); !slices.Equal(got, tc.installs) || log.failed != "" || log.restarts != 0 {
				t.Fatalf("installs %q, %+v", got, log)
			}
			if j := s.Status().Job; j == nil || !strings.Contains(j.Error, "could not be read") {
				t.Fatalf("job %+v", j)
			}
		})
	}
}

// npm was good, and then the new package could not be read. The answer comes later.
func TestUnreadableReleaseIsCheckedAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		broken   bool // what the later look finds
		full     bool // the disk is, by then
		byHand   string
		onDisk   string
		failed   string
		restarts int
		says     string
	}{
		"whole":  {false, false, "", "0.3.1", "", 1, "is checked again later"},
		"broken": {true, false, "", "0.3.0", "0.3.1", 0, "installed vecnet-hub binary did not run; the hub keeps running 0.3.0, which is installed again"},
		"broken, disk full": {true, true, "", "0.3.1", "0.3.1", 0, "installed vecnet-hub binary did not run; the hub keeps running 0.3.0, " +
			"but its next start may fail: npm could not install 0.3.0 again"},
		"running version by hand": {false, false, "0.3.0", "0.3.0", "", 0, "npm installed 0.3.1; the hub keeps running 0.3.0"},
		"replaced by hand": {false, false, "0.2.9", "0.2.9", "", 0,
			"npm installed 0.3.1; the hub keeps running 0.3.0. The installed package is now 0.2.9, which was left as it is"},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, log := autoService(t, h, "0.3.1")
			setFailed, calls := s.opts.SetFailed, 0
			s.opts.SetFailed = func(version, reason string) { calls++; setFailed(version, reason) }
			busy := unreadable(s, selfupdatetest.Root)
			install := s.Install
			s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				busy.Store(args[len(args)-1] == "vecnet@0.3.1")
				return install(ctx, name, args, env)
			}
			during(t, s, func(t *testing.T, sleep func(time.Duration)) {
				// A leftover does not show that this npm was killed.
				sleep(time.Minute)
				h.Write(selfupdatetest.Retired+"/README.md", "")
				sleep(29 * time.Minute)
				isWhole(t, h, "0.3.1")
				if got := lastArgs(h.Installs()); !slices.Equal(got, []string{"vecnet@0.3.1"}) || log.failed != "" || log.restarts != 0 {
					t.Fatalf("installs %q, %+v", got, log)
				}
				const want = "npm installed 0.3.1; the hub keeps running 0.3.0, but connectors/hub-client/package.json could not be read, " +
					"so the installed package was left as it is and is checked again later. " +
					"If the hub no longer starts, reinstall with: npm install -g vecnet@0.3.0"
				if j := s.Status().Job; j.State != selfupdate.StateFailed || j.Error != want {
					t.Fatalf("job %+v\nwant %s", j, want)
				}
				if tc.broken {
					h.Break("0.3.1")
				}
				if tc.full {
					h.FailInstall("0.3.0")
				}
				if tc.byHand != "" {
					h.Replace(tc.byHand)
				}
				busy.Store(false)
				sleep(time.Hour)
				if tc.full { // a blamed release is not blamed again
					busy.Store(true)
					sleep(24 * time.Hour)
					busy.Store(false)
					sleep(24 * time.Hour)
				}
			})
			isWhole(t, h, tc.onDisk)
			if log.failed != tc.failed || log.restarts != tc.restarts || calls > 1 {
				t.Fatalf("%+v, SetFailed %d times, want %q as the failed version and %d restarts", log, calls, tc.failed, tc.restarts)
			}
			if j := s.Status().Job; !strings.Contains(j.Error, tc.says) {
				t.Fatalf("job %+v, want %q", j, tc.says)
			}
		})
	}
}

// unreadVersion makes the reads of the root's package.json fail that are from the
// first to the last one after arm.
func unreadVersion(s *autoHub, first, last int32) (arm func()) {
	var on atomic.Bool
	var n atomic.Int32
	read := s.Sys.ReadFile
	s.Sys.ReadFile = func(p string) ([]byte, error) {
		if on.Load() && p == selfupdatetest.Root+"/package.json" {
			if k := n.Add(1); first <= k && k <= last {
				return nil, syscall.EIO
			}
		}
		return read(p)
	}
	return func() { on.Store(true) }
}

// A version that cannot be read for a moment is not taken for a missing one: the way
// back would run over a good release.
func TestUnreadVersionIsNotReplaced(t *testing.T) {
	for n := range int32(12) {
		t.Run(fmt.Sprintf("by hand after a failed rollback, read %d", n+1), func(t *testing.T) {
			h, s, log, full, tries := failedRollback(t)
			var repaired atomic.Bool
			run := s.Sys.Run
			s.Sys.Run = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				if repaired.Load() && name == selfupdatetest.Exe && installed(h) == "0.3.1" {
					return []byte("vecnet-hub 0.3.1\n"), nil
				}
				return run(ctx, name, args, env)
			}
			arm := unreadVersion(s, n+1, n+1)
			during(t, s, func(t *testing.T, sleep func(time.Duration)) {
				sleep(time.Minute)
				full.Store(false)
				h.Replace("0.3.1")
				repaired.Store(true)
				arm()
				sleep(2 * time.Hour)
			})
			isWhole(t, h, "0.3.1")
			j := s.Status().Job
			_, now, _ := strings.Cut(j.Error, "The installed package is now ")
			said := now == "0.3.1, which was left as it is" || now == "another version, which was left as it is"
			if tries.Load() != 1 || log.failed != "0.3.1" || !said {
				t.Fatalf("%d tries, %+v, job %+v", tries.Load(), log, j)
			}
		})
		t.Run(fmt.Sprintf("after a good npm, %d reads", n+1), func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, log := autoService(t, h, "0.3.1")
			arm := unreadVersion(s, 1, n+1)
			install := s.Install
			s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				arm()
				return install(ctx, name, args, env)
			}
			during(t, s, func(_ *testing.T, sleep func(time.Duration)) { sleep(24 * time.Hour) })
			isWhole(t, h, "0.3.1")
			if got := lastArgs(h.Installs()); !slices.Equal(got, []string{"vecnet@0.3.1"}) || log.failed != "" || log.restarts != 1 {
				t.Fatalf("installs %q, %+v; job %+v", got, log, s.Status().Job)
			}
		})
	}
}

// An npm that changed nothing says nothing about the release, also when the version at
// the root could not be read for a moment.
func TestUnreadVersionIsNotBlamed(t *testing.T) {
	const reads = 14 // of package.json, from the start of the job
	for first := range int32(reads) {
		for second := first; second < reads; second++ {
			h := selfupdatetest.New("0.3.0")
			h.FailInstall("0.3.1")
			s, log := autoService(t, h, "0.3.1")
			read, n := s.Sys.ReadFile, int32(0)
			s.Sys.ReadFile = func(p string) ([]byte, error) {
				if p == selfupdatetest.Root+"/package.json" {
					if n++; n == first+1 || n == second+1 {
						return nil, syscall.EIO
					}
				}
				return read(p)
			}
			runAuto(t, s, time.Hour)
			isWhole(t, h, "0.3.0")
			if log.failed != "" || slices.Contains(lastArgs(h.Installs()), "vecnet@0.3.0") {
				t.Errorf("reads %d and %d failed: %+v, installs %q", first+1, second+1, log, h.Installs())
			}
		}
	}
}

// npm was killed when the new package was whole and its commands were not there yet.
// Whatever cannot be read for a moment then, the hub ends with a whole package and with
// both commands.
func TestUnreadFolderAfterAKilledNPM(t *testing.T) {
	bin := selfupdatetest.Prefix + "/bin/"
	for what, fails := range map[string]func(s *autoHub, fail func() bool){
		"folder": func(s *autoHub, fail func() bool) {
			read := s.Sys.ReadDir
			s.Sys.ReadDir = func(p string) ([]string, error) {
				if fail() {
					return nil, syscall.EIO
				}
				return read(p)
			}
		},
		"package.json": func(s *autoHub, fail func() bool) {
			read := s.Sys.ReadFile
			s.Sys.ReadFile = func(p string) ([]byte, error) {
				if p == selfupdatetest.Root+"/package.json" && fail() {
					return nil, syscall.EIO
				}
				return read(p)
			}
		},
	} {
		for k := range 36 {
			first, last := k/3+1, k/3+1+k%3
			t.Run(fmt.Sprintf("%s, reads %d to %d", what, first, last), func(t *testing.T) {
				h := selfupdatetest.New("0.3.0")
				h.KillInstall("0.3.1", selfupdatetest.Package("0.3.1"))
				s, log := autoService(t, h, "0.3.1")
				killed, n := false, 0
				install := s.Install
				s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
					killed = true
					return install(ctx, name, args, env)
				}
				fails(s, func() bool {
					if killed {
						n++
					}
					return first <= n && n <= last
				})
				during(t, s, func(t *testing.T, sleep func(time.Duration)) {
					sleep(time.Minute)
					if j := s.Status().Job; strings.Contains(j.Error, "so it was not deleted") {
						t.Errorf("the job advises to delete a whole copy: %s", j.Error)
					} else if what == "folder" && first == 1 && !strings.Contains(j.Error, "the folder node_modules could not be read, so the installed package was left as it is") {
						t.Errorf("job %+v", j)
					}
					sleep(7 * time.Hour)
				})
				want := "0.3.0"
				if log.restarts == 1 {
					want = "0.3.1"
				}
				isWhole(t, h, want)
				for _, command := range []string{"vecnet", "vecnet-hub"} {
					if _, err := h.System().ReadFile(bin + command); err != nil {
						t.Errorf("%s: %v; %+v, job %+v", command, err, log, s.Status().Job)
					}
				}
				if got := lastArgs(h.Installs()); !slices.Equal(got, []string{"vecnet@0.3.1"}) {
					t.Errorf("installs %q", got)
				}
			})
		}
	}
}

// A folder that is missing is known to have nothing in it, so npm may run.
func TestReinstallWithoutTheFolder(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	h.KillInstall("0.3.1", nil)
	s, _ := autoService(t, h, "0.3.1")
	install := s.Install
	s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
		defer s.Sys.RemoveAll(selfupdatetest.Retired)
		return install(ctx, name, args, env)
	}
	runAuto(t, s, time.Second)
	isWhole(t, h, "0.3.0")
}

// The commands come back before the hub starts a newer package, and the old package
// beside it stays: it can be the only whole copy of the running version.
func TestRestartBringsTheCommandsBack(t *testing.T) {
	bin := selfupdatetest.Prefix + "/bin/"
	for name, readErr := range map[string]error{"known": nil, "not known": syscall.EIO} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, log := autoService(t, h, "0.3.0")
			_ = s.Sys.Rename(selfupdatetest.Root, selfupdatetest.Retired)
			place(h, selfupdatetest.Root, selfupdatetest.Package("0.3.1"))
			for _, command := range []string{"vecnet", "vecnet-hub"} {
				_ = s.Sys.Rename(bin+command, bin+"."+command+"-x")
			}
			read := s.Sys.ReadDir
			s.Sys.ReadDir = func(p string) ([]string, error) {
				if readErr != nil {
					return nil, readErr
				}
				return read(p)
			}
			restarting, err := s.RestartIfNewer(context.Background())
			if known := readErr == nil; restarting != known || known != (err == nil) || known != (log.restarts == 1) {
				t.Fatalf("restarting %v, %v, %+v", restarting, err, log)
			}
			for _, command := range []string{"vecnet", "vecnet-hub"} {
				if _, err := h.System().ReadFile(bin + command); (err == nil) != (readErr == nil) {
					t.Errorf("%s: %v", command, err)
				}
			}
			if got := modules(t, h); !slices.Equal(got, []string{".vecnet-x", "vecnet"}) {
				t.Errorf("folder %q", got)
			}
		})
	}
}

// What is wrong with an earlier version is not said of the release.
func TestUnreadableReleaseReplacedByAnEarlierOne(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	s, log := autoService(t, h, "0.3.2")
	h.Replace("0.3.1")
	h.Break("0.3.1")
	log.failed = "0.3.1"
	busy := unreadable(s, selfupdatetest.Root)
	install := s.Install
	s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
		busy.Store(args[len(args)-1] == "vecnet@0.3.2")
		return install(ctx, name, args, env)
	}
	during(t, s, func(t *testing.T, sleep func(time.Duration)) {
		sleep(time.Minute)
		h.Replace("0.3.1")
		busy.Store(false)
		sleep(10 * time.Minute)
	})
	isWhole(t, h, "0.3.0")
	const want = "npm installed 0.3.2; the hub keeps running 0.3.0, which is installed again"
	if j := s.Status().Job; j.Error != want || log.failed != "0.3.1" {
		t.Fatalf("job %+v\nwant %s; %+v", j, want, log)
	}
}

// The running version was put back, and then it could not be read. npm does not run
// because of that.
func TestUnreadableAfterGoingBack(t *testing.T) {
	for name, tc := range map[string]struct {
		renamed  bool // back, or npm installed it
		installs []string
	}{
		"renamed":   {true, []string{"vecnet@0.3.1"}},
		"installed": {false, []string{"vecnet@0.3.1", "vecnet@0.3.0"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			h.KillInstall("0.3.1", halfWritten)
			s, log := autoService(t, h, "0.3.1")
			busy := unreadable(s, selfupdatetest.Root)
			rename, install := s.Sys.Rename, s.Install
			s.Sys.Rename = func(from, to string) error { busy.Store(true); return rename(from, to) }
			s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				busy.Store(args[len(args)-1] == "vecnet@0.3.0")
				return install(ctx, name, args, env)
			}
			if !tc.renamed {
				spoilOld(s)
			}
			during(t, s, func(t *testing.T, sleep func(time.Duration)) {
				sleep(time.Minute)
				if j := s.Status().Job; !strings.Contains(j.Error, "could not be read, so the installed package was left as it is. The hub tries again later") {
					t.Fatalf("job %+v", j)
				}
				sleep(14 * time.Minute)
				isWhole(t, h, "0.3.0")
				j := s.Status().Job
				if got := lastArgs(h.Installs()); !slices.Equal(got, tc.installs) || log.failed != "0.3.1" ||
					!strings.Contains(j.Error, "so the installed package was left as it is and is checked again later") {
					t.Fatalf("installs %q, %+v, job %+v", got, log, j)
				}
				busy.Store(false)
				sleep(20 * time.Minute)
				if j := s.Status().Job; len(h.Installs()) != len(tc.installs) || !strings.HasSuffix(j.Error, "0.3.0, which is installed again") {
					t.Fatalf("installs %q, job %+v", h.Installs(), j)
				}
			})
		})
	}
}

// A stop that ends the self-check of the new release says nothing about it.
func TestStopDuringTheSelfCheck(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	s, log := autoService(t, h, "0.3.1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := s.Sys.Run
	s.Sys.Run = func(c context.Context, name string, args, env []string) ([]byte, error) {
		if name == selfupdatetest.Exe {
			cancel()
			return nil, c.Err()
		}
		return run(c, name, args, env)
	}
	s.RunAuto(ctx, s.opts)
	isWhole(t, h, "0.3.1")
	const want = "npm installed 0.3.1; the hub keeps running 0.3.0, but the check of the installed files did not finish, " +
		"so the installed package was left as it is. If the hub no longer starts, reinstall with: npm install -g vecnet@0.3.0"
	if j := s.Status().Job; j.Error != want || log.failed != "" || log.restarts != 0 {
		t.Fatalf("job %+v\nwant %s; %+v", j, want, log)
	}
}

// On a very busy machine a good release can need more than the 15 s of one self-check.
func TestSlowSelfCheckIsTriedAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		slow   int // so many self-checks of 0.3.1 do not end in time
		broken bool
		checks int
		failed string
	}{
		"slow once":       {1, false, 2, ""},
		"slow twice":      {2, false, 2, "0.3.1"},
		"slow and broken": {1, true, 2, "0.3.1"},
		"broken":          {0, true, 1, "0.3.1"},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			if tc.broken {
				h.Break("0.3.1")
			}
			s, log := autoService(t, h, "0.3.1")
			run, checks := s.Sys.Run, 0
			s.Sys.Run = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				if name == selfupdatetest.Exe && installed(h) == "0.3.1" {
					if checks++; checks <= tc.slow {
						<-ctx.Done()
						return nil, ctx.Err()
					}
				}
				return run(ctx, name, args, env)
			}
			runAuto(t, s, 5*time.Minute)
			onDisk, restarts := "0.3.1", 1
			if tc.failed != "" {
				onDisk, restarts = "0.3.0", 0
			}
			if got := installed(h); got != onDisk || checks != tc.checks || log.failed != tc.failed || log.restarts != restarts {
				t.Fatalf("%s on disk after %d self-checks, %+v; job %+v", got, checks, log, s.Status().Job)
			}
			if tc.failed != "" && !strings.HasPrefix(log.reason, "installed vecnet-hub binary did not run") {
				t.Errorf("reason %q", log.reason)
			}
		})
	}
}

// A hub that stops puts a copy back unchecked only if both answers of VerifyInstalled
// are known.
func TestStoppingHubNeedsStartFiles(t *testing.T) {
	startable := damaged("0.3.1", damages["only package.json and the hub"])
	exe := strings.TrimPrefix(selfupdatetest.Exe, selfupdatetest.Root)
	for name, tc := range map[string]struct {
		partial    map[string]string // what npm had written
		unreadable string            // besides what the full check of the copy reads
		onDisk     string
	}{
		"both known":            {halfWritten, "", "0.3.0"},
		"program of the copy":   {halfWritten, selfupdatetest.Retired + exe, "0.3.1"},
		"program at the root":   {startable, selfupdatetest.Root + exe, "0.3.1"},
		"root is startable too": {startable, "", "0.3.1"},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			h.KillInstall("0.3.1", tc.partial)
			s, _ := autoService(t, h, "0.3.1")
			unreadable(s, selfupdatetest.Retired).Store(true)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			install, head := s.Install, s.Sys.ReadHead
			s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				cancel()
				return install(ctx, name, args, env)
			}
			s.Sys.ReadHead = func(p string, n int) ([]byte, error) {
				if p == tc.unreadable {
					return nil, syscall.EIO
				}
				return head(p, n)
			}
			s.RunAuto(ctx, s.opts)
			if got := installed(h); got != tc.onDisk {
				t.Fatalf("%q at the root, want %q; job %+v", got, tc.onDisk, s.Status().Job)
			}
		})
	}
}

// npm can end just before the job's limit. The check of what it installed has its own
// time, and when that is over too, the release is not to blame.
func TestCheckAfterNPMHasItsOwnTime(t *testing.T) {
	size := len(selfupdatetest.Package("0.3.1")[strings.TrimPrefix(selfupdatetest.Exe, selfupdatetest.Root+"/")])
	for name, tc := range map[string]struct {
		check time.Duration
		inJob bool // it is done in the job
	}{
		"5 s":        {5 * time.Second, true},
		"10 minutes": {10 * time.Minute, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, log := autoService(t, h, "0.3.1")
			var slow atomic.Bool
			open, install := s.Sys.Open, s.Install
			s.Sys.Open = func(p string) (io.ReadCloser, error) {
				f, err := open(p)
				if slow.Load() && p == selfupdatetest.Exe {
					return slowFile{f, tc.check / time.Duration(size)}, err
				}
				return f, err
			}
			s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				time.Sleep(selfupdate.InstallTimeout - 3*time.Second)
				slow.Store(true)
				return install(ctx, name, args, env)
			}
			job := func() selfupdate.Job { return *s.Status().Job }
			during(t, s, func(t *testing.T, sleep func(time.Duration)) {
				sleep(selfupdate.InstallTimeout + 5*time.Second)
				if tc.inJob {
					return
				}
				sleep(6 * time.Minute) // 5, and what is left of a slow read
				if j := job(); j.State != selfupdate.StateFailed || !strings.HasPrefix(j.Error,
					"npm installed 0.3.1; the hub keeps running 0.3.0, but the check of the installed files did not finish, ") {
					t.Fatalf("job %+v", j)
				}
				sleep(30 * time.Minute) // the look at the package takes its time
			})
			isWhole(t, h, "0.3.1")
			if got := lastArgs(h.Installs()); !slices.Equal(got, []string{"vecnet@0.3.1"}) || log.failed != "" || log.restarts != 1 {
				t.Fatalf("installs %q, %+v; job %+v", got, log, job())
			}
			if j := job(); tc.inJob != (j.State == selfupdate.StateRestarting) {
				t.Fatalf("job %+v", j)
			}
		})
	}
}

// Someone else can have installed the release whose npm failed.
func TestUnreadableReleaseAfterAFailedNPM(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	s, log := autoService(t, h, "0.3.1")
	busy := unreadable(s, selfupdatetest.Root)
	s.Install = func(context.Context, string, []string, []string) ([]byte, error) {
		h.Replace("0.3.1")
		busy.Store(true)
		return nil, errors.New("exit status 1")
	}
	during(t, s, func(t *testing.T, sleep func(time.Duration)) {
		sleep(time.Minute)
		isWhole(t, h, "0.3.1")
		if j := s.Status().Job; log.failed != "" || !strings.Contains(j.Error, "npm install failed") || !strings.Contains(j.Error, "is checked again later") {
			t.Fatalf("%+v, job %+v", log, j)
		}
		busy.Store(false)
		sleep(10 * time.Minute)
	})
	if isWhole(t, h, "0.3.1"); log.restarts != 1 || log.failed != "" {
		t.Fatalf("%+v", log)
	}
}

// The same when npm could not download the old version.
func TestRenameBackNeedsNoCache(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	h.KillInstall("0.3.1", halfWritten)
	s, log := autoService(t, h, "0.3.1")
	atCommand(s, "vecnet@0.3.0", func() { h.SetOffline(true) })
	atCommand(s, "vecnet@0.3.1", func() { h.SetOffline(false) })
	runAuto(t, s, time.Second)
	if got := installed(h); got != "0.3.0" || !slices.Equal(modules(t, h), []string{"vecnet"}) || len(h.Installs()) != 1 {
		t.Fatalf("%q at the root, folder %q, installs %q; %s", got, modules(t, h), h.Installs(), log.reason)
	}
	if log.failed != "0.3.1" || strings.Contains(log.reason, "may fail") {
		t.Fatalf("%+v", log)
	}
}

// An earlier npm was killed. Its leftover is put back before the next one starts,
// which can fail as well.
func TestInterruptedBeforeTheUpdate(t *testing.T) {
	for name, partial := range map[string]map[string]string{
		"root missing":           nil,
		"no package.json":        {"README.md": ""},
		"half the same version":  {"package.json": `{"name":"vecnet","version":"0.3.0"}`},
		"half the failed update": halfWritten,
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, log := autoService(t, h, "0.3.1")
			if err := s.Sys.Rename(selfupdatetest.Root, selfupdatetest.Retired); err != nil {
				t.Fatal(err)
			}
			for p, content := range partial {
				h.Write(selfupdatetest.Root+"/"+p, content)
			}
			bin := selfupdatetest.Prefix + "/bin/"
			for _, command := range []string{"vecnet", "vecnet-hub"} {
				if err := s.Sys.Rename(bin+command, bin+"."+command+"-x"); err != nil {
					t.Fatal(err)
				}
			}
			log.failed = "0.3.1"
			s.npm.publish("0.3.2")
			h.FailInstall("0.3.2") // say the disk is full
			h.FailInstall("0.3.0")
			install := s.Install
			s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				if got := installed(h); got != "0.3.0" {
					t.Errorf("%q at the root when npm starts", got)
				}
				for _, command := range []string{"vecnet", "vecnet-hub"} {
					if _, err := s.Sys.Stat(bin + command); err != nil {
						t.Errorf("%s when npm starts: %v", command, err)
					}
				}
				return install(ctx, name, args, env)
			}
			runAuto(t, s, time.Second)
			if got := installed(h); got != "0.3.0" || !slices.Equal(modules(t, h), []string{"vecnet"}) {
				t.Fatalf("%q at the root, folder %q", got, modules(t, h))
			}
			// This npm changed nothing, so the release is tried again.
			if got := lastArgs(h.Installs()); !slices.Equal(got, []string{"vecnet@0.3.2"}) || log.failed != "0.3.1" {
				t.Fatalf("installs %q, %+v", got, log)
			}
		})
	}
}

// A whole package at the root stays there, also beside a copy of it.
func TestWholePackageIsNotRenamedOver(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	h.FailInstall("0.3.1")
	h.FailInstall("0.3.0") // or that would hide the loss
	s, _ := autoService(t, h, "0.3.1")
	if err := s.Sys.Rename(selfupdatetest.Root, selfupdatetest.Retired); err != nil {
		t.Fatal(err)
	}
	h.Replace("0.3.0")
	s.Sys.Rename = func(string, string) error { return errors.New("input/output error") }
	runAuto(t, s, time.Second)
	isWhole(t, h, "0.3.0")
}

// What a failed rollback left is not an installation by hand: the next failed update
// goes back from it.
func TestRollbackFromAnEarlierFailure(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	h.Replace("0.3.1")
	h.FailInstall("0.3.2")
	s, log := autoService(t, h, "0.3.2")
	s.SetDetected(selfupdatetest.Install(), "")
	log.failed = "0.3.1"
	runAuto(t, s, time.Second)
	if got := installed(h); got != "0.3.0" || log.failed != "0.3.1" {
		t.Fatalf("%q on disk, %+v; job %+v", got, log, s.Status().Job)
	}
}

// What npm wrote before it was killed: a package without its programs.
var halfWritten = map[string]string{"package.json": `{"name":"vecnet","version":"0.3.1"}`}

// Going back must work while the network is away.
func TestRollbackWithoutNetwork(t *testing.T) {
	for name, prepare := range map[string]func(h *selfupdatetest.Host){
		"broken release":      func(h *selfupdatetest.Host) { h.Break("0.3.1") },
		"leftover in the way": func(h *selfupdatetest.Host) { h.KillInstall("0.3.1", halfWritten) },
		"no package.json":     func(h *selfupdatetest.Host) { h.KillInstall("0.3.1", map[string]string{"README.md": ""}) },
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			prepare(h)
			s, log := autoService(t, h, "0.3.1")
			spoilOld(s) // or it is renamed back
			install := s.Install
			s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				defer h.SetOffline(true) // from the end of the first installation on
				return install(ctx, name, args, env)
			}
			runAuto(t, s, time.Second)
			if got := installed(h); got != "0.3.0" || !slices.Equal(modules(t, h), []string{"vecnet"}) {
				t.Fatalf("%q at the root, folder %q; %s", got, modules(t, h), log.reason)
			}
			if got := lastArgs(h.Installs()); !slices.Equal(got, []string{"vecnet@0.3.1", "vecnet@0.3.0"}) {
				t.Fatalf("installs %q", got)
			}
		})
	}
}

// The version that was put back is checked as well, and the reason says when it
// does not run either.
func TestRollbackIsChecked(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	h.Break("0.3.1")
	h.Break("0.3.0")
	s, log := autoService(t, h, "0.3.1")
	runAuto(t, s, time.Second)
	for _, want := range []string{"its next start may fail", "npm install -g vecnet@0.3.0"} {
		if !strings.Contains(log.reason, want) {
			t.Errorf("the reason lacks %q: %s", want, log.reason)
		}
	}
}

// An installation that used up its time leaves the rollback its own.
func TestRollbackHasItsOwnTime(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	h.KillInstall("0.3.1", halfWritten)
	s, log := autoService(t, h, "0.3.1")
	spoilOld(s)
	var took []time.Duration
	install := s.Install
	s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
		start := time.Now()
		<-ctx.Done()
		took = append(took, time.Since(start))
		if len(took) > 1 {
			return nil, ctx.Err()
		}
		return install(ctx, name, args, env)
	}
	runAuto(t, s, 15*time.Minute+time.Second) // until just before the next look
	if want := []time.Duration{selfupdate.InstallTimeout, 5 * time.Minute}; !slices.Equal(took, want) {
		t.Fatalf("npm had %v, want %v", took, want)
	}
	if !strings.Contains(log.reason, "timed out") || !strings.Contains(log.reason, "could not install 0.3.0 again") {
		t.Fatalf("reason: %s", log.reason)
	}
}

// failedRollback is a hub at 0.3.0 whose update to a broken 0.3.1 cannot be undone while
// full is set, say because the disk is. tries counts the attempts to install 0.3.0.
func failedRollback(t *testing.T) (h *selfupdatetest.Host, s *autoHub, log *autoLog, full *atomic.Bool, tries *atomic.Int32) {
	t.Helper()
	h = selfupdatetest.New("0.3.0")
	h.Break("0.3.1")
	s, log = autoService(t, h, "0.3.1")
	full, tries = new(atomic.Bool), new(atomic.Int32)
	full.Store(true)
	install := s.Install
	s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
		if args[len(args)-1] == "vecnet@0.3.0" {
			tries.Add(1)
			if full.Load() {
				return []byte("npm error code ENOSPC"), errors.New("exit status 228")
			}
		}
		return install(ctx, name, args, env)
	}
	return h, s, log, full, tries
}

// during runs RunAuto in the background while steps moves the clock on.
func during(t *testing.T, s *autoHub, steps func(t *testing.T, sleep func(time.Duration))) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.RunAuto(ctx, s.opts) }()
		defer func() { cancel(); <-done }()
		steps(t, func(d time.Duration) { time.Sleep(d); synctest.Wait() })
	})
}

// A rollback that failed is tried again, with longer and longer pauses, until it works.
func TestFailedRollbackIsTriedAgain(t *testing.T) {
	h, s, log, full, tries := failedRollback(t)
	setFailed, calls := s.opts.SetFailed, 0
	s.opts.SetFailed = func(version, reason string) { calls++; setFailed(version, reason) }
	during(t, s, func(t *testing.T, sleep func(time.Duration)) {
		sleep(time.Minute)
		if j := s.Status().Job; tries.Load() != 1 || !strings.Contains(j.Error, "its next start may fail") {
			t.Fatalf("%d tries, job %+v", tries.Load(), j)
		}
		sleep(70 * time.Minute)
		if j := s.Status().Job; tries.Load() != 4 || !strings.Contains(j.Error, "its next start may fail") {
			t.Fatalf("%d tries after 10, 30 and 70 minutes, job %+v", tries.Load(), j)
		}
		full.Store(false)
		sleep(80 * time.Minute)
		isWhole(t, h, "0.3.0")
		const want = "installed vecnet-hub binary did not run; the hub keeps running 0.3.0, which is installed again"
		if j := s.Status().Job; j.State != selfupdate.StateFailed || j.Version != "0.3.1" || j.Error != want {
			t.Fatalf("job %+v, want %q", j, want)
		}
		// It is over then: what others do to the package later is not undone.
		place(h, selfupdatetest.Root, damaged("0.3.1", damages["connector missing"]))
		sleep(24 * time.Hour)
	})
	if tries.Load() != 5 || calls != 1 || log.failed != "0.3.1" || log.restarts != 0 {
		t.Fatalf("%d tries, SetFailed %d times, %+v", tries.Load(), calls, log)
	}
}

// An npm that never answers, say because the network swallows its packets, does not
// keep other hubs from the prefix: a try has one limit for all it does, and each
// failed one makes the pause longer.
func TestHangingNPMLeavesThePrefixFree(t *testing.T) {
	for name, download := range map[string]bool{"installation": false, "download and installation": true} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, log := autoService(t, h, "0.3.1")
			if download { // a damaged leftover beside a missing root, and nothing in npm's cache
				h.KillInstall("0.3.1", nil)
				spoilOld(s)
				h.SetOffline(true)
				atCommand(s, "vecnet@0.3.1", func() { h.SetOffline(false) })
			} else {
				h.Break("0.3.1")
			}
			var begin, locked time.Time // of the first npm that hangs, of the lock
			var held time.Duration
			var starts []time.Duration
			hang := func(ctx context.Context) ([]byte, error) {
				if begin.IsZero() {
					begin = time.Now()
				}
				if ctx.Err() == nil { // or it does not start at all
					starts = append(starts, time.Since(begin).Round(time.Minute))
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			install, run, lock := s.Install, s.Sys.Run, s.Sys.LockDir
			s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				if args[len(args)-1] == "vecnet@0.3.0" {
					return hang(ctx)
				}
				return install(ctx, name, args, env)
			}
			s.Sys.Run = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				if len(h.Installs()) > 0 && args[len(args)-1] == "vecnet@0.3.0" {
					return hang(ctx)
				}
				return run(ctx, name, args, env)
			}
			s.Sys.LockDir = func(p string) (func(), bool, error) {
				unlock, busy, err := lock(p)
				locked = time.Now()
				return func() { held += time.Since(locked); unlock() }, busy, err
			}
			during(t, s, func(_ *testing.T, sleep func(time.Duration)) { sleep(24 * time.Hour) })
			// 5 minutes each, then a pause of 10, 20, 40, 80 and 160 minutes and of 6 hours.
			var want []time.Duration
			for _, m := range []int{0, 15, 40, 85, 170, 335, 700, 1065, 1430} {
				want = append(want, time.Duration(m)*time.Minute)
			}
			if !slices.Equal(starts, want) || held > 46*time.Minute {
				t.Fatalf("npm started at %v, want %v; the prefix was locked for %v", starts, want, held)
			}
			if j := s.Status().Job; log.failed != "0.3.1" || !strings.Contains(j.Error, "npm could not install 0.3.0 again") {
				t.Fatalf("%+v, job %+v", log, j)
			}
		})
	}
}

// What ends the longer pauses, and what does not.
func TestPausesStartAnew(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(h *selfupdatetest.Host) // for the update to 0.3.2
		again   bool                         // the next try comes after 10 minutes
	}{
		"after an update that installed something": {func(h *selfupdatetest.Host) { h.Break("0.3.2") }, true},
		"not after one that did not":               {func(h *selfupdatetest.Host) { h.FailInstall("0.3.2") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			h, s, _, _, tries := failedRollback(t)
			during(t, s, func(t *testing.T, sleep func(time.Duration)) {
				sleep(5 * time.Hour) // that of the job, and those after 10, 30, 70 and 150 minutes
				if tries.Load() != 5 {
					t.Fatalf("%d tries", tries.Load())
				}
				s.npm.publish("0.3.2")
				tc.prepare(h)
				sleep(time.Hour + 5*time.Minute) // the one after 310 minutes, and that of the update after 6 hours
				before := tries.Load()
				if before != 7 {
					t.Fatalf("%d tries after the update", before)
				}
				sleep(30 * time.Minute)
				if again := tries.Load() > before; again != tc.again {
					t.Fatalf("%d more tries in the next half hour", tries.Load()-before)
				}
			})
		})
	}
}

// Neither a lock that is held nor a file that cannot be read makes the hub ask at every
// poll.
func TestTriesThatCannotStartPause(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(h *selfupdatetest.Host, busy *atomic.Bool)
		most    int32 // locks taken or asked for in 5 hours
	}{
		// Two for each look at the package: for a newer version and for the try.
		"another hub at work": {func(h *selfupdatetest.Host, _ *atomic.Bool) { _, _, _ = h.System().LockDir(selfupdatetest.Modules) }, 60},
		// One for each look, and one for each of the tries after 10, 30, 70, 150 and 310 minutes.
		"not known": {func(_ *selfupdatetest.Host, busy *atomic.Bool) { busy.Store(true) }, 40},
	} {
		t.Run(name, func(t *testing.T) {
			h, s, _, _, tries := failedRollback(t)
			busy := unreadable(s, selfupdatetest.Root)
			var locks atomic.Int32
			lock := s.Sys.LockDir
			s.Sys.LockDir = func(p string) (func(), bool, error) { locks.Add(1); return lock(p) }
			during(t, s, func(t *testing.T, sleep func(time.Duration)) {
				sleep(time.Minute)
				tc.prepare(h, busy)
				before := locks.Load()
				sleep(5 * time.Hour)
				if n := locks.Load() - before; n < 30 || n > tc.most || tries.Load() != 1 {
					t.Errorf("%d locks, want at most %d; %d tries", n, tc.most, tries.Load())
				}
			})
		})
	}
}

// Waiting for another hub does not count as a try, so the pauses do not grow.
func TestHeldLockIsNotATry(t *testing.T) {
	h, s, _, _, tries := failedRollback(t)
	during(t, s, func(t *testing.T, sleep func(time.Duration)) {
		sleep(time.Minute)
		unlock, _, _ := h.System().LockDir(selfupdatetest.Modules)
		sleep(2 * time.Hour)
		unlock()
		sleep(35 * time.Minute) // at most 10 until the next try, and 20 to the one after it
		if n := tries.Load(); n != 3 {
			t.Fatalf("%d tries, want 3", n)
		}
	})
}

// The update that ended just before a try got the lock can have failed too. Its own
// rollback was the first try then, and the next one is due after a pause.
func TestFailedUpdateBeforeATryGetsTheLock(t *testing.T) {
	h, s, _, _, tries := failedRollback(t)
	h.Break("0.3.2")
	s.Go = func(job func()) { job() }
	var locks atomic.Int32
	locks.Store(-1000)
	lock := s.Sys.LockDir
	s.Sys.LockDir = func(p string) (func(), bool, error) {
		if locks.Add(1) == 2 { // the first is for the look at the package
			s.npm.publish("0.3.2")
			if _, err := s.Checker.Check(context.Background()); err != nil {
				t.Error(err)
			}
			if _, _, err := s.Start(); err != nil {
				t.Error(err)
			}
		}
		return lock(p)
	}
	during(t, s, func(t *testing.T, sleep func(time.Duration)) {
		sleep(time.Minute)
		locks.Store(0)
		sleep(10 * time.Minute)
		if n := tries.Load(); n != 2 {
			t.Fatalf("0.3.0 was installed %d times, want by the two jobs only", n)
		}
	})
}

// An update that someone starts can end just before a try gets the lock. There is
// nothing to undo then.
func TestUpdateBeforeATryGetsTheLock(t *testing.T) {
	h, s, log, full, tries := failedRollback(t)
	s.Go = func(job func()) { job() }
	var locks atomic.Int32
	locks.Store(-1000)
	lock := s.Sys.LockDir
	s.Sys.LockDir = func(p string) (func(), bool, error) {
		if locks.Add(1) == 2 { // the first is for the look at the package
			s.npm.publish("0.3.2")
			if _, err := s.Checker.Check(context.Background()); err != nil {
				t.Error(err)
			}
			if _, _, err := s.Start(); err != nil {
				t.Error(err)
			}
		}
		return lock(p)
	}
	during(t, s, func(t *testing.T, sleep func(time.Duration)) {
		sleep(time.Minute)
		full.Store(false)
		locks.Store(0)
		sleep(10 * time.Minute)
	})
	if isWhole(t, h, "0.3.2"); tries.Load() != 1 || log.restarts == 0 {
		t.Fatalf("0.3.0 was installed %d times, %+v; job %+v", tries.Load(), log, s.Status().Job)
	}
}

// The network can have been away when the job wanted the running version in npm's cache.
func TestFailedRollbackIsTriedAgainWithTheNetworkBack(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	h.KillInstall("0.3.1", halfWritten)
	s, log := autoService(t, h, "0.3.1")
	spoilOld(s)
	atCommand(s, "vecnet@0.3.1", func() { h.SetOffline(false) })
	var away atomic.Bool
	away.Store(true)
	atCommand(s, "vecnet@0.3.0", func() { h.SetOffline(away.Load()) })
	install := s.Install
	var full atomic.Bool
	full.Store(true)
	s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
		if args[len(args)-1] == "vecnet@0.3.0" {
			h.Write(selfupdatetest.Retired+"/README.md", "") // another npm was killed
			if full.Load() {
				return nil, errors.New("exit status 228")
			}
			_ = s.Sys.RemoveAll(selfupdatetest.Retired)
		}
		return install(ctx, name, args, env)
	}
	during(t, s, func(t *testing.T, sleep func(time.Duration)) {
		sleep(15 * time.Minute)
		if got := modules(t, h); !slices.Equal(got, []string{".vecnet-x", "vecnet"}) || installed(h) != "0.3.1" {
			t.Fatalf("folder %q, %q at the root", got, installed(h))
		}
		away.Store(false)
		sleep(30 * time.Minute)
		full.Store(false)
		sleep(30 * time.Minute)
	})
	isWhole(t, h, "0.3.0")
	// By the job, by the try without a network and by the first one with it.
	if got := h.Downloads(); !slices.Equal(got, []string{"vecnet@0.3.0", "vecnet@0.3.1", "vecnet@0.3.0", "vecnet@0.3.0"}) {
		t.Fatalf("downloads %q", got)
	}
	if got := modules(t, h); !slices.Equal(got, []string{"vecnet"}) || log.failed != "0.3.1" {
		t.Fatalf("folder %q, %+v", got, log)
	}
}

// With nothing in npm's way, the installation downloads what it needs itself.
func TestFailedRollbackDownloadsOnce(t *testing.T) {
	h, s, _, full, tries := failedRollback(t)
	atCommand(s, "vecnet@0.3.0", func() { h.SetOffline(true) })
	atCommand(s, "vecnet@0.3.1", func() { h.SetOffline(false) })
	during(t, s, func(t *testing.T, sleep func(time.Duration)) {
		sleep(15 * time.Minute)
		full.Store(false)
		sleep(20 * time.Minute)
	})
	isWhole(t, h, "0.3.0")
	if got := h.Downloads(); tries.Load() != 3 || !slices.Equal(got, []string{"vecnet@0.3.0", "vecnet@0.3.1"}) {
		t.Fatalf("%d tries, downloads %q", tries.Load(), got)
	}
}

func TestFailedRollbackWaits(t *testing.T) {
	for name, tc := range map[string]struct {
		pause func(h *selfupdatetest.Host, on *atomic.Bool) (resume func())
	}{
		"updates turned off": {func(_ *selfupdatetest.Host, on *atomic.Bool) func() {
			on.Store(false)
			return func() { on.Store(true) }
		}},
		"another hub at work": {func(h *selfupdatetest.Host, _ *atomic.Bool) func() {
			unlock, _, _ := h.System().LockDir(selfupdatetest.Modules)
			return unlock
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h, s, _, full, tries := failedRollback(t)
			var on atomic.Bool
			on.Store(true)
			s.opts.Enabled = on.Load
			during(t, s, func(t *testing.T, sleep func(time.Duration)) {
				sleep(time.Minute)
				full.Store(false)
				resume := tc.pause(h, &on)
				sleep(time.Hour)
				if tries.Load() != 1 || installed(h) != "0.3.1" {
					t.Fatalf("%d tries, %s on disk", tries.Load(), installed(h))
				}
				resume()
				sleep(10 * time.Minute)
				isWhole(t, h, "0.3.0")
			})
		})
	}
}

// Turned off, or installed by hand, while the running version is downloaded again.
func TestFailedRollbackAsksAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(h *selfupdatetest.Host, on *atomic.Bool)
		onDisk string
	}{
		"turned off": {func(_ *selfupdatetest.Host, on *atomic.Bool) { on.Store(false) }, "0.3.1"},
		"by hand":    {func(h *selfupdatetest.Host, _ *atomic.Bool) { h.Replace("0.2.9") }, "0.2.9"},
	} {
		t.Run(name, func(t *testing.T) {
			h, s, _, _, tries := failedRollback(t)
			h.KillInstall("0.3.1", halfWritten)
			spoilOld(s) // so that the running version has to be downloaded again
			var on atomic.Bool
			on.Store(true)
			s.opts.Enabled = on.Load
			downloads := 0
			atCommand(s, "vecnet@0.3.0", func() {
				downloads++
				h.SetOffline(downloads == 1)
				if downloads == 2 {
					tc.change(h, &on)
				}
			})
			atCommand(s, "vecnet@0.3.1", func() { h.SetOffline(false) })
			runAuto(t, s, time.Hour)
			if downloads != 2 || tries.Load() != 0 || installed(h) != tc.onDisk {
				t.Fatalf("%d downloads, %d tries, %s on disk", downloads, tries.Load(), installed(h))
			}
		})
	}
}

// Turned off when a later try to go back has just begun: it downloads nothing.
func TestFailedRollbackOffDownloadsNothing(t *testing.T) {
	h, s, _, _, tries := failedRollback(t)
	h.KillInstall("0.3.1", halfWritten)
	spoilOld(s) // so that the running version has to be downloaded again
	var on, later atomic.Bool
	on.Store(true)
	s.opts.Enabled = on.Load
	atCommand(s, "vecnet@0.3.0", func() { h.SetOffline(true) })
	atCommand(s, "vecnet@0.3.1", func() { h.SetOffline(false) })
	lock := s.Sys.LockDir
	s.Sys.LockDir = func(dir string) (func(), bool, error) {
		if later.Load() {
			on.Store(false)
		}
		return lock(dir)
	}
	during(t, s, func(t *testing.T, sleep func(time.Duration)) {
		sleep(time.Minute)
		before := len(h.Downloads())
		later.Store(true)
		sleep(time.Hour)
		if n := len(h.Downloads()); on.Load() || n != before || tries.Load() != 0 {
			t.Errorf("on %v, %d downloads after the job, %d tries", on.Load(), n-before, tries.Load())
		}
	})
}

// Someone runs npm while the version that was put back is checked, in the job or in a
// later try. The hub's own npm does not run over that.
func TestRollbackLooksAgainBeforeNPM(t *testing.T) {
	const kept = ", which was left as it is"
	for name, tc := range map[string]struct {
		version string
		unread  bool
		says    string
	}{
		"newer":     {"0.4.0", false, "The installed package is now 0.4.0" + kept},
		"older":     {"0.2.9", false, "The installed package is now 0.2.9" + kept},
		"not known": {"0.2.9", true, "could not be read, so the installed package was left as it is. The hub tries again later"},
	} {
		for _, later := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, later try %v", name, later), func(t *testing.T) {
				h := selfupdatetest.New("0.3.0")
				h.KillInstall("0.3.1", halfWritten)
				s, log := autoService(t, h, "0.3.1")
				busy := unreadable(s, selfupdatetest.Root)
				var stuck atomic.Bool
				installs := []string{"vecnet@0.3.1"}
				if later { // nothing works in the job
					stuck.Store(true)
					h.FailInstall("0.3.0")
					installs = append(installs, "vecnet@0.3.0")
				}
				rename := s.Sys.Rename
				s.Sys.Rename = func(from, to string) error {
					if stuck.Load() {
						return syscall.EIO
					}
					return rename(from, to)
				}
				var once sync.Once
				atCommand(s, "--version", func() {
					once.Do(func() { h.Replace(tc.version); busy.Store(tc.unread) })
				})
				during(t, s, func(t *testing.T, sleep func(time.Duration)) {
					sleep(time.Minute)
					if later {
						stuck.Store(false)
						sleep(10 * time.Minute)
					}
					isWhole(t, h, tc.version)
					if j := s.Status().Job; !strings.Contains(j.Error, tc.says) {
						t.Fatalf("job %+v, want %q", j, tc.says)
					}
				})
				if got := lastArgs(h.Installs()); !slices.Equal(got, installs) || log.restarts != 0 {
					t.Fatalf("installs %q, %+v", got, log)
				}
				if blamed := log.failed != ""; blamed != (later || tc.unread) {
					t.Fatalf("%+v", log)
				}
			})
		}
	}
}

// Turned off during the self-check of a later try. That of the job goes back anyway,
// because the job brought the release.
func TestRollbackAfterUpdatesWereTurnedOff(t *testing.T) {
	for name, later := range map[string]bool{"in the job": false, "in a later try": true} {
		t.Run(name, func(t *testing.T) {
			h, s, _, full, tries := failedRollback(t)
			full.Store(later)
			var on, turnOff atomic.Bool
			on.Store(true)
			turnOff.Store(!later)
			s.opts.Enabled = on.Load
			atCommand(s, "--version", func() {
				if turnOff.CompareAndSwap(true, false) {
					on.Store(false)
				}
			})
			during(t, s, func(t *testing.T, sleep func(time.Duration)) {
				sleep(time.Minute)
				if later {
					full.Store(false)
					turnOff.Store(true)
					sleep(time.Hour)
					if j := s.Status().Job; tries.Load() != 1 || installed(h) != "0.3.1" || on.Load() ||
						!strings.Contains(j.Error, "its next start may fail: automatic updates were turned off. Reinstall with: npm install -g vecnet@0.3.0") {
						t.Fatalf("%d tries, %s on disk, job %+v", tries.Load(), installed(h), j)
					}
					on.Store(true)
					sleep(10 * time.Minute)
				}
			})
			isWhole(t, h, "0.3.0")
		})
	}
}

// What a person installs after a failed rollback stays, and the job says so.
func TestFailedRollbackKeepsAnInstallByHand(t *testing.T) {
	for name, tc := range map[string]struct {
		version  string
		repaired bool // the release runs now
		restarts int
		says     string
	}{
		"newer":           {"0.4.0", false, 1, "its next start may fail"}, // the restart comes first
		"older":           {"0.2.9", false, 0, "The installed package is now 0.2.9, which was left as it is"},
		"running version": {"0.3.0", false, 0, "0.3.0, which is installed again"},
		"failed version":  {"0.3.1", true, 0, "The installed package is now 0.3.1, which was left as it is"},
	} {
		t.Run(name, func(t *testing.T) {
			h, s, log, full, tries := failedRollback(t)
			runs := s.Sys.Run
			var repaired atomic.Bool
			s.Sys.Run = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				if repaired.Load() && name == selfupdatetest.Exe && installed(h) == "0.3.1" {
					return []byte("vecnet-hub 0.3.1\n"), nil
				}
				return runs(ctx, name, args, env)
			}
			during(t, s, func(t *testing.T, sleep func(time.Duration)) {
				sleep(time.Minute)
				full.Store(false)
				h.Replace(tc.version)
				repaired.Store(tc.repaired)
				sleep(24 * time.Hour)
				if tc.restarts == 0 { // it is over then
					h.Replace("0.3.1")
					repaired.Store(false)
					sleep(24 * time.Hour)
					if got := installed(h); got != "0.3.1" {
						t.Errorf("a later 0.3.1 was replaced by %s", got)
					}
					h.Replace(tc.version)
				}
			})
			isWhole(t, h, tc.version)
			if tries.Load() != 1 || log.restarts != tc.restarts || log.failed != "0.3.1" {
				t.Fatalf("%d tries, %+v", tries.Load(), log)
			}
			j := s.Status().Job
			if !strings.Contains(j.Error, tc.says) || tc.restarts == 0 && strings.Contains(j.Error, "may fail") {
				t.Fatalf("job %+v, want %q", j, tc.says)
			}
		})
	}
}

// After a second update that failed as well, a try finds the version of the first one
// at the root. Someone can have installed that again.
func TestFailedRollbackOfTwoUpdates(t *testing.T) {
	for name, tc := range map[string]struct {
		runs         bool // 0.3.1, by then
		onDisk, says string
	}{
		"runs":   {true, "0.3.1", "The installed package is now 0.3.1, which was left as it is"},
		"broken": {false, "0.3.0", "0.3.0, which is installed again"},
	} {
		t.Run(name, func(t *testing.T) {
			h, s, log, full, tries := failedRollback(t)
			h.FailInstall("0.3.2")
			var repaired atomic.Bool
			run := s.Sys.Run
			s.Sys.Run = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				if repaired.Load() && name == selfupdatetest.Exe && installed(h) == "0.3.1" {
					return []byte("vecnet-hub 0.3.1\n"), nil
				}
				return run(ctx, name, args, env)
			}
			during(t, s, func(t *testing.T, sleep func(time.Duration)) {
				sleep(time.Minute)
				s.npm.publish("0.3.2")
				sleep(7 * time.Hour)
				if j := s.Status().Job; j.Version != "0.3.2" || !strings.Contains(j.Error, "its next start may fail") {
					t.Fatalf("job %+v", j)
				}
				s.npm.publish("0.3.1") // so that no third update comes first
				before := tries.Load()
				h.Replace("0.3.1")
				repaired.Store(tc.runs)
				full.Store(false)
				sleep(8 * time.Hour)
				if n := tries.Load() - before; tc.runs != (n == 0) {
					t.Errorf("0.3.0 was installed %d times", n)
				}
			})
			isWhole(t, h, tc.onDisk)
			if j := s.Status().Job; !strings.HasSuffix(j.Error, tc.says) || log.failed != "0.3.1" || log.restarts != 0 {
				t.Fatalf("job %+v, want %q; %+v", j, tc.says, log)
			}
		})
	}
}

// The npm of a rollback can be killed when the package is whole and its commands are
// not there yet.
func TestFailedRollbackBringsTheCommandsBack(t *testing.T) {
	bin := selfupdatetest.Prefix + "/bin/"
	for name, tc := range map[string]struct {
		lost []string // of the commands that npm moved aside
		busy bool     // the machine is, so the self-check fails at first
		want string
	}{
		"both aside":      {nil, false, "0.3.0, which is installed again"},
		"self-check late": {nil, true, "0.3.0, which is installed again"},
		"one lost": {[]string{".vecnet-hub-x"}, false, "0.3.0, which is installed again, but without its command vecnet-hub. " +
			"Reinstall with: npm install -g vecnet@0.3.0"},
		"both lost": {[]string{".vecnet-hub-x", ".vecnet-x"}, false, "0.3.0, which is installed again, but without its commands vecnet and vecnet-hub. " +
			"Reinstall with: npm install -g vecnet@0.3.0"},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			h.Break("0.3.1")
			h.KillInstall("0.3.0", selfupdatetest.Package("0.3.0"))
			s, log := autoService(t, h, "0.3.1")
			var busy atomic.Bool
			run := s.Sys.Run
			s.Sys.Run = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				if busy.Load() && name == selfupdatetest.Exe {
					return nil, context.DeadlineExceeded
				}
				return run(ctx, name, args, env)
			}
			check := func() {
				t.Helper()
				for _, command := range []string{"vecnet", "vecnet-hub"} {
					_, err := h.System().ReadFile(bin + command)
					if lost := strings.Contains(strings.Join(tc.lost, " "), "."+command+"-x"); lost != (err != nil) {
						t.Errorf("%s: %v", command, err)
					}
				}
				if got := modules(t, h); !slices.Equal(got, []string{"vecnet"}) {
					t.Errorf("folder %q", got)
				}
			}
			during(t, s, func(t *testing.T, sleep func(time.Duration)) {
				sleep(time.Minute)
				for _, link := range tc.lost {
					_ = s.Sys.RemoveAll(bin + link)
				}
				busy.Store(tc.busy)
				sleep(10 * time.Minute)
				if check(); tc.busy {
					busy.Store(false)
					sleep(time.Hour)
				}
			})
			check()
			isWhole(t, h, "0.3.0")
			if j := s.Status().Job; !strings.HasSuffix(j.Error, tc.want) || len(h.Installs()) != 2 || log.failed != "0.3.1" {
				t.Fatalf("job %+v, want %q; installs %q", j, tc.want, h.Installs())
			}
		})
	}
}

// An update that installs nothing ends the tries to go back, because the running version
// is whole at the root. Its commands can still be missing from an earlier npm.
func TestUpdateWithoutEffectBringsTheCommandsBack(t *testing.T) {
	bin := selfupdatetest.Prefix + "/bin/"
	aside := func(s *autoHub) {
		for _, command := range []string{"vecnet", "vecnet-hub"} {
			_ = s.Sys.Rename(bin+command, bin+"."+command+"-x")
		}
	}
	for name, tc := range map[string]struct {
		prepare func(h *selfupdatetest.Host, s *autoHub)
		release string // the update that installs nothing
		want    string
		there   bool
	}{
		"after a killed reinstall": {func(h *selfupdatetest.Host, s *autoHub) {
			h.Break("0.3.1")
			h.KillInstall("0.3.0", selfupdatetest.Package("0.3.0"))
			h.FailInstall("0.3.2")
			// The next release comes after 15 minutes. Another hub is at work when the
			// first try is due, after 10, so that one comes later.
			s.opts.SetFailed = func(string, string) {
				s.npm.publish("0.3.2")
				time.AfterFunc(time.Minute, func() {
					unlock, _, _ := h.System().LockDir(selfupdatetest.Modules)
					time.AfterFunc(12*time.Minute, unlock)
				})
			}
			s.Checker.Interval = selfupdate.MinInterval
		}, "0.3.2", "npm install failed; the hub keeps running 0.3.0", true},
		"npm put the package back": {func(_ *selfupdatetest.Host, s *autoHub) {
			s.Install = func(context.Context, string, []string, []string) ([]byte, error) {
				aside(s)
				return nil, errors.New("signal: killed")
			}
		}, "0.3.1", "npm install failed; the hub keeps running 0.3.0", true},
		"lost": {func(h *selfupdatetest.Host, s *autoHub) {
			h.FailInstall("0.3.1")
			_ = s.Sys.RemoveAll(bin + "vecnet-hub")
		}, "0.3.1", "npm install failed; the hub keeps running 0.3.0, but without its command vecnet-hub. Reinstall with: npm install -g vecnet@0.3.0", false},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, _ := autoService(t, h, "0.3.1")
			tc.prepare(h, s)
			text := ""
			during(t, s, func(_ *testing.T, sleep func(time.Duration)) {
				for range 24 * 60 {
					sleep(time.Minute)
					if j := s.Status().Job; j != nil && j.Version == tc.release && text == "" {
						text = j.Error
					}
				}
			})
			for _, command := range []string{"vecnet", "vecnet-hub"} {
				if _, err := h.System().ReadFile(bin + command); (err == nil) != (tc.there || command == "vecnet") {
					t.Errorf("%s: %v", command, err)
				}
			}
			if isWhole(t, h, "0.3.0"); text != tc.want {
				t.Errorf("job %q, want %q", text, tc.want)
			}
		})
	}
}

// The web UI shows 300 characters of a job's error, and what to do is at its end.
func TestJobTextFits(t *testing.T) {
	const uiShows = 300
	leftover := selfupdatetest.Modules + "/.vecnet-Ab12Cd34" // as long as npm's own
	longest, texts := "", map[string]bool{}
	pick := func(k *int, of int) int { v := *k % of; *k /= of; return v }
	for k := range 6 * 3 * 3 * 2 * 2 * 2 {
		n := k
		update, reinstall, unread, stop := pick(&n, 6), pick(&n, 3), pick(&n, 3), pick(&n, 2) == 1
		spoiled, offline := pick(&n, 2) == 1, pick(&n, 2) == 1
		h := selfupdatetest.New("0.3.0")
		s, _ := autoService(t, h, "0.3.1")
		switch update {
		case 0:
			h.Break("0.3.1")
		case 1:
			h.FailInstall("0.3.1")
		case 2:
			h.KillInstall("0.3.1", halfWritten)
		case 3:
			h.KillInstall("0.3.1", nil)
		}
		switch reinstall {
		case 1:
			h.FailInstall("0.3.0")
		case 2:
			h.Break("0.3.0")
		}
		run := s.Sys.Run
		s.Sys.RunStdout = func(ctx context.Context, name string, args, env []string) ([]byte, []byte, error) {
			out, err := run(ctx, name, args, env)
			return out, []byte(strings.Repeat("error while loading shared libraries ", 9)), err
		}
		if offline {
			atCommand(s, "vecnet@0.3.0", func() { h.SetOffline(true) })
			atCommand(s, "vecnet@0.3.1", func() { h.SetOffline(false) })
		}
		var busy atomic.Bool
		open := s.Sys.Open
		s.Sys.Open = func(p string) (io.ReadCloser, error) {
			below := selfupdatetest.Root + "/"
			if unread == 2 {
				below = leftover + "/"
			}
			if busy.Load() && unread > 0 && p == below+selfupdatetest.LongPath {
				return nil, syscall.EMFILE
			}
			return open(p)
		}
		var cancel context.CancelFunc
		install := s.Install
		s.Install = func(c context.Context, name string, args, env []string) ([]byte, error) {
			if stop {
				cancel()
			}
			out, err := install(c, name, args, env)
			busy.Store(true)
			if args[len(args)-1] == "vecnet@0.3.1" {
				switch update {
				case 4:
					_ = s.Sys.RemoveAll(selfupdatetest.Root + "/" + selfupdatetest.LongPath)
				case 5:
					<-c.Done() // npm gets its time limit
					err = c.Err()
				}
			}
			if s.Sys.Rename(selfupdatetest.Retired, leftover) == nil && spoiled {
				_ = s.Sys.RemoveAll(leftover + "/native")
			}
			return out, err
		}
		synctest.Test(t, func(t *testing.T) {
			var ctx context.Context
			ctx, cancel = context.WithTimeout(t.Context(), 2*time.Hour)
			defer cancel()
			done := make(chan struct{})
			go func() { defer close(done); s.RunAuto(ctx, s.opts) }()
			for {
				if j := s.Status().Job; j != nil && j.Error != "" {
					texts[j.Error] = true
				}
				select {
				case <-done:
					return
				case <-time.After(5 * time.Minute):
				}
			}
		})
	}
	for text := range texts {
		if n := utf8.RuneCountInString(text); n > uiShows {
			t.Errorf("%d characters: %s", n, text)
		}
		if utf8.RuneCountInString(text) > utf8.RuneCountInString(longest) {
			longest = text
		}
		if strings.Contains(text, "may fail") && !strings.Contains(text, "npm install -g vecnet@0.3.0") {
			t.Errorf("no way to reinstall: %s", text)
		}
	}
	if len(texts) < 20 {
		t.Errorf("only %d texts", len(texts))
	}
	t.Logf("%d texts, the longest has %d characters: %s", len(texts), utf8.RuneCountInString(longest), longest)
}

// A command that is there, or that could not be looked at, is not renamed over.
func TestCommandsAreNotRenamedOver(t *testing.T) {
	bin := selfupdatetest.Prefix + "/bin/"
	for name, statErr := range map[string]error{"there": nil, "not known": syscall.EIO} {
		t.Run(name, func(t *testing.T) {
			h, s, _, full, _ := failedRollback(t)
			stat, rename := s.Sys.Stat, s.Sys.Rename
			s.Sys.Stat = func(p string) (fs.FileInfo, error) {
				if statErr != nil && strings.HasPrefix(p, bin+"vecnet") {
					return nil, statErr
				}
				return stat(p)
			}
			s.Sys.Rename = func(from, to string) error {
				if strings.HasPrefix(to, bin) {
					t.Errorf("renamed %s to %s", from, to)
				}
				return rename(from, to)
			}
			h.Write(bin+".vecnet-y", "an older one")
			during(t, s, func(t *testing.T, sleep func(time.Duration)) {
				sleep(time.Minute)
				full.Store(false)
				h.Replace("0.3.0")
				sleep(10 * time.Minute)
			})
			if j := s.Status().Job; !strings.HasSuffix(j.Error, "0.3.0, which is installed again") {
				t.Fatalf("job %+v", j)
			}
		})
	}
}

// Installing the running version again does not help when it is whole and does not
// run. It can do so later, say once the machine is less busy.
func TestFailedRollbackOfAWholePackage(t *testing.T) {
	h, s, _, full, tries := failedRollback(t)
	full.Store(false)
	var busy atomic.Bool
	busy.Store(true)
	run := s.Sys.Run
	s.Sys.Run = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
		if busy.Load() && name == selfupdatetest.Exe {
			return nil, context.DeadlineExceeded
		}
		return run(ctx, name, args, env)
	}
	during(t, s, func(t *testing.T, sleep func(time.Duration)) {
		sleep(time.Hour)
		const want = "its next start may fail: installed vecnet-hub binary did not run. Reinstall with: npm install -g vecnet@0.3.0"
		if j := s.Status().Job; tries.Load() != 1 || !strings.HasSuffix(j.Error, want) {
			t.Fatalf("%d tries, job %+v, want %q", tries.Load(), j, want)
		}
		busy.Store(false)
		sleep(20 * time.Minute)
		if j := s.Status().Job; tries.Load() != 1 || !strings.HasSuffix(j.Error, "0.3.0, which is installed again") {
			t.Fatalf("%d tries, job %+v", tries.Load(), j)
		}
	})
	isWhole(t, h, "0.3.0")
}

// The job of a later update that installed nothing keeps its own text.
func TestFailedRollbackOfAnEarlierJob(t *testing.T) {
	h, s, _, full, _ := failedRollback(t)
	during(t, s, func(t *testing.T, sleep func(time.Duration)) {
		sleep(time.Minute)
		s.npm.publish("0.3.2")
		unlock, _, _ := h.System().LockDir(selfupdatetest.Modules)
		sleep(7 * time.Hour)
		unlock()
		full.Store(false)
		sleep(10 * time.Minute)
	})
	isWhole(t, h, "0.3.0")
	if j := s.Status().Job; j.Version != "0.3.2" || !strings.Contains(j.Error, "busy") || strings.Contains(j.Error, "again") {
		t.Fatalf("job %+v", j)
	}
}

// A later update ends it, also one that is not started because updates are off.
func TestUpdateEndsAFailedRollback(t *testing.T) {
	h, s, _, full, tries := failedRollback(t)
	var on atomic.Bool
	on.Store(true)
	s.opts.Enabled = on.Load
	atCommand(s, "--version", func() {
		if installed(h) == "0.3.2" {
			on.Store(false)
		}
	})
	during(t, s, func(t *testing.T, sleep func(time.Duration)) {
		sleep(time.Minute)
		s.npm.publish("0.3.2")
		sleep(7 * time.Hour)
		if j := s.Status().Job; j.State != selfupdate.StateInstalled || installed(h) != "0.3.2" {
			t.Fatalf("job %+v, %s on disk", j, installed(h))
		}
		full.Store(false)
		before := tries.Load()
		h.Break("0.3.2") // so that the hub does not restart into it
		on.Store(true)
		sleep(time.Hour)
		if tries.Load() != before || installed(h) != "0.3.2" {
			t.Fatalf("%d tries, %s on disk", tries.Load()-before, installed(h))
		}
	})
}

// What is left of the running version is not deleted while npm cannot replace it,
// and the reason says so.
func TestOnlyCopyStays(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	h.KillInstall("0.3.1", halfWritten)
	s, log := autoService(t, h, "0.3.1")
	spoilOld(s)
	run := s.Sys.Run
	s.Sys.Run = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
		h.SetOffline(args[len(args)-1] == "vecnet@0.3.0") // only this download fails
		return run(ctx, name, args, env)
	}
	runAuto(t, s, time.Second)
	raw, err := h.System().ReadFile(selfupdatetest.Retired + "/package.json")
	if err != nil || !strings.Contains(string(raw), "0.3.0") {
		t.Fatalf("the only copy of 0.3.0 is gone: %q, %v", raw, err)
	}
	for _, want := range []string{".vecnet-x", "left of 0.3.0", "not deleted", "`npm root -g`", "npm install -g vecnet@0.3.0"} {
		if !strings.Contains(log.reason, want) {
			t.Errorf("the reason lacks %q: %s", want, log.reason)
		}
	}
	if got := lastArgs(h.Installs()); !slices.Equal(got, []string{"vecnet@0.3.1"}) || log.failed != "0.3.1" || log.restarts != 0 {
		t.Fatalf("installs %q, %+v", got, log)
	}
	// With the network back, it does not stand in the way of the next release.
	s.Sys.Run = run
	h.SetOffline(false)
	s.npm.publish("0.3.2")
	runAuto(t, s, time.Second)
	if got := installed(h); got != "0.3.2" || !slices.Equal(modules(t, h), []string{"vecnet"}) || log.restarts != 1 {
		t.Fatalf("%q at the root, folder %q, %+v", got, modules(t, h), log)
	}
}

// Such a leftover is not in npm's way when there is nothing at the root.
func TestReinstallBesideALeftover(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	h.KillInstall("0.3.1", nil)
	s, log := autoService(t, h, "0.3.1")
	spoilOld(s)
	atCommand(s, "vecnet@0.3.0", func() { h.SetOffline(true) })
	atCommand(s, "vecnet@0.3.1", func() { h.SetOffline(false) })
	runAuto(t, s, time.Second)
	if got := installed(h); got != "0.3.0" || !slices.Equal(modules(t, h), []string{"vecnet"}) {
		t.Fatalf("%q at the root, folder %q; %s", got, modules(t, h), log.reason)
	}
}

// A complete copy that could not be renamed is worth more than npm's cache.
func TestCompleteCopyOutlivesAFailedRename(t *testing.T) {
	for name, tc := range map[string]struct {
		atRoot map[string]string // before the update, beside the copy
		stop   bool              // the hub, before the leftovers are cleared
	}{
		"npm killed":            {},
		"damaged package":       {damaged("0.3.0", damages["connector missing"]), false},
		"damaged, hub stopping": {damaged("0.3.0", damages["connector missing"]), true},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			h.FailInstall("0.3.0")
			s, _ := autoService(t, h, "0.3.1")
			if tc.atRoot == nil {
				h.KillInstall("0.3.1", halfWritten)
			} else {
				h.FailInstall("0.3.1")
				place(h, selfupdatetest.Retired, selfupdatetest.Package("0.3.0"))
				place(h, selfupdatetest.Root, tc.atRoot)
				remove := s.Sys.RemoveAll
				s.Sys.RemoveAll = func(p string) error {
					if p == selfupdatetest.Root {
						return errors.New("input/output error")
					}
					return remove(p)
				}
			}
			s.Sys.Rename = func(string, string) error { return errors.New("input/output error") }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			atCommand(s, "vecnet@0.3.0", func() {
				if tc.stop {
					cancel()
				}
			})
			if tc.stop {
				s.RunAuto(ctx, s.opts)
			} else {
				runAuto(t, s, time.Second)
			}
			for p, want := range selfupdatetest.Package("0.3.0") {
				if got, err := h.System().ReadFile(selfupdatetest.Retired + "/" + p); err != nil || string(got) != want {
					t.Fatalf("the complete copy lacks %s: folder %q", p, modules(t, h))
				}
			}
			if j := s.Status().Job; !tc.stop && (j == nil || !strings.Contains(j.Error, ".vecnet-x")) {
				t.Fatalf("the reason does not name it: %+v", j)
			}
		})
	}
}

// An npm that changed nothing says nothing about the release, which is therefore
// tried again. What failed before stays the version that may be replaced.
func TestFailedDownloadIsTriedAgain(t *testing.T) {
	for name, earlier := range map[string]bool{"first update": false, "after a failed rollback": true} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			s, log := autoService(t, h, "0.3.1")
			failed := ""
			if earlier {
				h.Break("0.3.1")
				h.FailInstall("0.3.0")
				runAuto(t, s, time.Second)
				s.npm.publish("0.3.2")
				failed = "0.3.1"
			}
			h.SetOffline(true)
			runAuto(t, s, time.Second)
			if log.failed != failed || log.restarts != 0 {
				t.Fatalf("%+v, want %q as the failed version", log, failed)
			}
			h.SetOffline(false)
			runAuto(t, s, time.Second)
			if got := installed(h); got != s.npm.latest || log.restarts != 1 {
				t.Fatalf("%s on disk, %+v", got, log)
			}
		})
	}
}

// An npm that reports success and installs nothing is the version's fault.
func TestInstallWithoutEffectCounts(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	s, log := autoService(t, h, "0.3.1")
	runs := 0
	s.Install = func(context.Context, string, []string, []string) ([]byte, error) { runs++; return nil, nil }
	runAuto(t, s, 24*time.Hour)
	if runs != 1 || log.failed != "0.3.1" || log.restarts != 0 {
		t.Fatalf("npm ran %d times, %+v", runs, log)
	}
}

// What an earlier run left behind would make every later npm install fail.
func TestLeftoverDoesNotBlockUpdates(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	h.Write(selfupdatetest.Retired+"/README.md", "")
	other := selfupdatetest.Modules + "/.vecnet-tools-y"
	h.Write(other+"/package.json", `{"name":"vecnet-tools"}`)
	s, log := autoService(t, h, "0.3.1")
	runAuto(t, s, time.Second)
	if got := installed(h); got != "0.3.1" || log.restarts != 1 {
		t.Fatalf("%s on disk, %+v", got, log)
	}
	if got, want := modules(t, h), []string{path.Base(other), "vecnet"}; !slices.Equal(got, want) {
		t.Fatalf("folder %q, want %q", got, want)
	}
}

// A version that someone installed by hand is not replaced, and the hub does
// not forget its own installation over it.
func TestAutoKeepsAnInstallByHand(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	s, log := autoService(t, h, "0.3.1")
	place(h, selfupdatetest.Retired, selfupdatetest.Package("0.3.0"))
	h.Replace("0.2.9")
	log.failed = "0.2.9" // it failed once, before the running version
	runAuto(t, s, time.Second)
	if got := installed(h); got != "0.2.9" || len(h.Installs()) != 0 || log.failed != "0.2.9" {
		t.Fatalf("%s on disk, installs %q, %+v", got, h.Installs(), log)
	}
	h.Replace("0.3.0")
	runAuto(t, s, time.Second)
	if got := installed(h); got != "0.3.1" || log.restarts != 1 {
		t.Fatalf("%s on disk, %+v", got, log)
	}
}

// A stop is not the fault of the version, and leaves no time for a second npm. It
// does for a rename.
func TestStoppingHubDoesNotReinstall(t *testing.T) {
	for name, complete := range map[string]bool{"complete copy": true, "incomplete copy": false} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			h.KillInstall("0.3.1", halfWritten)
			s, log := autoService(t, h, "0.3.1")
			onDisk, want := "0.3.0", "0.3.0, which is installed again"
			if !complete {
				spoilOld(s)
				onDisk, want = "0.3.1", "ENOTEMPTY"
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			install := s.Install
			s.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				cancel()
				return install(ctx, name, args, env)
			}
			s.RunAuto(ctx, s.opts)
			if got := lastArgs(h.Installs()); !slices.Equal(got, []string{"vecnet@0.3.1"}) || log.failed != "" {
				t.Fatalf("installs %q, %+v", got, log)
			}
			if got := installed(h); got != onDisk {
				t.Fatalf("%q on disk, want %q", got, onDisk)
			}
			if j := s.Status().Job; j == nil || !strings.Contains(j.Error, "shutting down") || !strings.Contains(j.Error, want) {
				t.Fatalf("job = %+v", j)
			}
		})
	}
}

// A stop that cuts the check of the old version short does not make it a bad one.
func TestStopDuringTheRollback(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	h.KillInstall("0.3.1", halfWritten)
	s, log := autoService(t, h, "0.3.1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := s.Sys.Run
	s.Sys.Run = func(c context.Context, name string, args, env []string) ([]byte, error) {
		if name == selfupdatetest.Exe {
			cancel()
			return nil, c.Err()
		}
		return run(c, name, args, env)
	}
	s.RunAuto(ctx, s.opts)
	if got := installed(h); got != "0.3.0" || log.failed != "0.3.1" || strings.Contains(log.reason, "may fail") {
		t.Fatalf("%q on disk, %+v", got, log)
	}
}

func TestPrefixLock(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	s, log := autoService(t, h, "0.3.1")
	unlock, busy, err := h.System().LockDir(selfupdatetest.Prefix + "/lib/node_modules")
	if busy || err != nil {
		t.Fatal(busy, err)
	}
	runAuto(t, s, time.Second)
	if j := s.Status().Job; j == nil || j.State != selfupdate.StateFailed || !strings.Contains(j.Error, "busy") {
		t.Fatalf("job = %+v", j)
	}
	if len(h.Installs()) != 0 || len(h.Downloads()) != 0 || log.failed != "" {
		t.Fatalf("installs %q, %+v", h.Installs(), log)
	}
	unlock()
	runAuto(t, s, time.Second)
	if got := installed(h); got != "0.3.1" {
		t.Fatalf("%s on disk after the lock was free", got)
	}
	if _, busy, _ := h.System().LockDir(selfupdatetest.Modules); busy {
		t.Fatal("the update kept its lock")
	}
}

// A file system without locks does not stop updates.
func TestPrefixWithoutLocks(t *testing.T) {
	h := selfupdatetest.New("0.3.0")
	s, log := autoService(t, h, "0.3.1")
	s.Sys.LockDir = func(string) (func(), bool, error) { return nil, false, errors.ErrUnsupported }
	runAuto(t, s, time.Second)
	if got := installed(h); got != "0.3.1" || log.restarts != 1 {
		t.Fatalf("%s on disk, %+v", got, log)
	}
}

func TestMainHubDoesNotRollBack(t *testing.T) {
	const keeps = "; the hub keeps running 0.3.0"
	for name, tc := range map[string]struct {
		prepare        func(h *selfupdatetest.Host)
		onDisk, reason string
	}{
		"broken release": {func(h *selfupdatetest.Host) { h.Break("0.3.1") }, "0.3.1",
			"installed vecnet-hub binary did not run; not restarting" + keeps +
				", but the next start may fail. Reinstall with: npm install -g vecnet@0.3.1"},
		"npm fails": {func(h *selfupdatetest.Host) { h.KillInstall("0.3.1", nil) }, "",
			"npm install failed" + keeps + ". If vecnet-hub no longer starts, reinstall with: npm install -g vecnet@0.3.1" +
				" (if npm reports ENOTEMPTY, first delete .vecnet-* from the folder `npm root -g` prints)"},
	} {
		t.Run(name, func(t *testing.T) {
			h := selfupdatetest.New("0.3.0")
			tc.prepare(h)
			s, log := autoService(t, h, "0.3.1")
			s.Rollback, s.Sys.LockDir = false, nil
			if _, err := s.Checker.Check(context.Background()); err != nil {
				t.Fatal(err)
			}
			var job sync.WaitGroup
			s.Go = job.Go
			if _, _, err := s.Start(); err != nil {
				t.Fatal(err)
			}
			job.Wait()
			if j := s.Status().Job; j.State != selfupdate.StateFailed || j.Error != tc.reason {
				t.Fatalf("job = %+v\nwant %s", j, tc.reason)
			}
			want := []string{selfupdatetest.NPM, "install", "--global", "--prefix", selfupdatetest.Prefix,
				"--registry=" + selfupdate.Registry, "--strict-ssl=true",
				"--ignore-scripts", "--no-audit", "--no-fund", "--loglevel=error", "vecnet@0.3.1"}
			if got := h.Installs(); len(got) != 1 || !slices.Equal(got[0], want) {
				t.Fatalf("installs %q, want one %q", got, want)
			}
			if got := h.Downloads(); !slices.Equal(got, []string{"vecnet@0.3.1"}) {
				t.Fatalf("downloads %q", got)
			}
			if got := installed(h); got != tc.onDisk || log.restarts != 0 {
				t.Fatalf("%q on disk, %+v", got, log)
			}
		})
	}
}

// The real functions behind the lock and the search for leftovers.
func TestSystemDirectories(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a hub does not update itself on Windows")
	}
	sys, dir := selfupdate.DefaultSystem(), t.TempDir()
	unlock, busy, err := sys.LockDir(dir)
	if busy || err != nil {
		t.Fatal(busy, err)
	}
	if _, busy, err := sys.LockDir(dir); !busy || err != nil {
		t.Fatalf("second lock: busy %v, %v", busy, err)
	}
	unlock()
	if unlock, busy, err = sys.LockDir(dir); busy || err != nil {
		t.Fatalf("after unlock: busy %v, %v", busy, err)
	}
	unlock()
	if names, err := sys.ReadDir(dir); len(names) != 0 || err != nil {
		t.Fatalf("the lock left %q, %v", names, err)
	}
	if _, busy, err := sys.LockDir(filepath.Join(dir, "none")); busy || err == nil {
		t.Fatalf("a missing directory: busy %v, %v", busy, err)
	}
}
