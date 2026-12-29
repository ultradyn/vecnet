//go:build linux

package localhub_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localhub"
	"github.com/XertroV/vecnet/internal/selfupdate"
	"github.com/XertroV/vecnet/internal/selfupdate/selfupdatetest"
	"github.com/XertroV/vecnet/internal/testhub"
)

// npmTag answers the question for the latest version, without a socket.
type npmTag struct {
	version atomic.Pointer[string]
	asked   atomic.Int32
	down    atomic.Bool
}

func tagged(version string) *npmTag {
	n := new(npmTag)
	n.version.Store(&version)
	return n
}

func (n *npmTag) RoundTrip(r *http.Request) (*http.Response, error) {
	n.asked.Add(1)
	if n.down.Load() {
		return nil, errors.New("proxyconnect tcp: dial tcp 192.0.2.7:3128: private")
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader(`{"latest":"` + *n.version.Load() + `"}`))}, nil
}

// updatingHub is a hub at version, with an update service on a fake host. It has not
// begun with its updates yet.
func updatingHub(t *testing.T, version string, h *selfupdatetest.Host, npm *npmTag, change ...func(*localhub.Options)) *testhub.LocalEnv {
	t.Helper()
	return testhub.StartLocal(t, append([]func(*localhub.Options){func(o *localhub.Options) {
		s := selfupdate.NewService(&selfupdate.Checker{
			Client: &http.Client{Transport: npm}, Current: version, Interval: selfupdate.DefaultInterval, InitialDelay: time.Millisecond,
		}, h.System())
		s.Log, s.Install, s.Rollback, s.Restart = slog.New(slog.DiscardHandler), h.Install, true, func() {}
		o.Version, o.Update = version, s
		o.Run = func(context.Context, string, ...string) ([]byte, error) { return nil, nil }
	}}, change...)...)
}

// updates runs the hub's updates in the background until the end of the test.
func updates(t *testing.T, e *testhub.LocalEnv) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); e.Service.RunUpdates(ctx) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

func put(t *testing.T, path, text string) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(text), 0o600)); err != nil {
		t.Fatal(err)
	}
}

func status(t *testing.T, e *testhub.LocalEnv) localapi.Status {
	t.Helper()
	st, err := e.Service.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// saved is update.json, by key.
func saved(t *testing.T, e *testhub.LocalEnv) map[string]string {
	t.Helper()
	all := map[string]string{}
	raw, err := os.ReadFile(e.Paths.Update)
	if err == nil {
		err = json.Unmarshal(raw, &all)
	}
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func TestAutoSwitchIsReadLive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, npm := selfupdatetest.New("0.3.0"), tagged("0.3.0")
		e := updatingHub(t, "0.3.0", h, npm)
		defer updates(t, e)()
		sleep := func(d time.Duration) { time.Sleep(d); synctest.Wait() }
		wait := func(d time.Duration, asked int32, state, says string) {
			t.Helper()
			sleep(d)
			st := status(t, e)
			if n := npm.asked.Load(); n != asked || st.Updates.State != state || st.Updates.Auto != (state != "off") || !strings.Contains(st.ConfigError, says) || says == "" && st.ConfigError != "" {
				t.Fatalf("npm was asked %d times, want %d; %+v, config error %q", n, asked, st.Updates, st.ConfigError)
			}
		}
		wait(24*time.Hour, 0, "off", "")
		put(t, e.Paths.Config, "[updates]\nauto = true\n")
		wait(3*time.Second, 1, "current", "")
		if u := status(t, e).Updates; u.Latest != "0.3.0" || !strings.HasSuffix(u.CheckedAt, "Z") || len(u.CheckedAt) != len("2026-12-24T09:01:00.000Z") {
			t.Errorf("%+v", u)
		}
		put(t, e.Paths.Config, "[updates]\nauto = false\n")
		npm.version.Store(new("0.3.1"))
		wait(24*time.Hour, 1, "off", "")
		put(t, e.Paths.Config, "[updates]\nauto = true\nauto = ") // counts as off
		wait(24*time.Hour, 1, "off", "local.toml")
		if err := os.Remove(e.Paths.Config); err != nil {
			t.Fatal(err)
		}
		wait(24*time.Hour, 1, "off", "")
		if n := len(h.Installs()) + len(h.Downloads()); n != 0 {
			t.Errorf("npm ran %d times", n)
		}
	})
}

// The hub's first look at npm is not its last one.
func TestLooksAgainAtNPM(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := selfupdatetest.New("0.3.0")
		var looks atomic.Int32
		e := updatingHub(t, "0.3.0", h, tagged("0.3.1"), func(o *localhub.Options) {
			run := o.Update.Sys.Run
			o.Update.Sys.Run = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				if strings.Join(args, " ") == "prefix -g" && looks.Add(1) <= 2 {
					return nil, context.DeadlineExceeded
				}
				return run(ctx, name, args, env)
			}
		})
		defer updates(t, e)()
		sleep := func(d time.Duration) { time.Sleep(d); synctest.Wait() }
		sleep(24 * time.Hour)
		if u := status(t, e).Updates; looks.Load() != 1 || u.State != "off" || u.Reason != "" {
			t.Fatalf("while off: looked %d times, %+v", looks.Load(), u)
		}
		put(t, e.Paths.Config, "[updates]\nauto = true\n")
		sleep(time.Minute)
		if u := status(t, e).Updates; looks.Load() != 2 || u.State != "unavailable" || u.Reason != selfupdate.ReasonNoNPM {
			t.Fatalf("looked %d times, %+v", looks.Load(), u)
		}
		sleep(7 * time.Hour)
		if u := status(t, e).Updates; len(h.Installs()) != 1 || u.State == "unavailable" {
			t.Errorf("%d installs, %+v", len(h.Installs()), u)
		}
	})
}

// Nobody watches this hub, so its status has to say that npm does not answer.
func TestStatusSaysThatNPMDoesNotAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		npm := tagged("0.3.0")
		npm.down.Store(true)
		e := updatingHub(t, "0.3.0", selfupdatetest.New("0.3.0"), npm, func(o *localhub.Options) {
			o.Update.Checker.Rand = func() float64 { return 0.5 } // every 6 hours
			put(t, o.Paths.Config, "[updates]\nauto = true\n")
		})
		defer updates(t, e)()
		check := func(wait time.Duration, state, since, more string) {
			t.Helper()
			time.Sleep(wait)
			e.Clock.Advance(wait)
			synctest.Wait()
			reason := ""
			if since != "" {
				reason = "npm could not be asked for the latest release since 2000-01-0" + since + " (registry unreachable)" + more
			}
			if u := status(t, e).Updates; u.State != state || u.Reason != reason {
				t.Fatalf("%+v\nwant %s, %q", u, state, reason)
			}
		}
		const again = ". The hub tries again every 6 hours"
		const start = "1T00:00:00.001Z"
		check(time.Minute, "current", start, again)
		check(23*time.Hour+58*time.Minute, "current", start, again)
		check(time.Minute, "failed", start, again) // 24 hours after the start
		put(t, e.Paths.Config, "")
		check(time.Minute, "off", start, "")
		put(t, e.Paths.Config, "[updates]\nauto = true\n")
		npm.down.Store(false)
		check(time.Minute, "current", "", "") // the answer is of 24:01
		npm.down.Store(true)
		check(6*time.Hour, "current", "2T06:01:00.001Z", again)
		check(17*time.Hour+59*time.Minute, "current", "2T06:01:00.001Z", again)
		check(time.Minute, "failed", "2T06:01:00.001Z", again) // 24 hours after the last answer
		npm.down.Store(false)
		check(7*time.Hour, "current", "", "")
	})
}

// A newer package that someone installed, and that the hub does not start.
func TestStatusSaysWhyAPackageIsNotStarted(t *testing.T) {
	const broken = "vecnet 0.4.0 is installed, but the hub cannot start it: "
	const byHand = ". Reinstall it with: npm install -g vecnet@0.4.0. To go back to the version that runs: npm install -g vecnet@0.3.0"
	const again = ". The hub looks again every 10 minutes"
	for name, c := range map[string]struct {
		change        func(h *selfupdatetest.Host, sys *selfupdate.System, wrong *atomic.Bool)
		state, reason string
	}{
		"does not run": {func(_ *selfupdatetest.Host, sys *selfupdate.System, wrong *atomic.Bool) {
			run := sys.Run
			sys.RunStdout = func(ctx context.Context, name string, args, env []string) ([]byte, []byte, error) {
				if wrong.Load() {
					return nil, []byte("private: /home/someone/lib.so"), errors.New("exit status 127")
				}
				out, err := run(ctx, name, args, env)
				return out, nil, err
			}
		}, "failed", broken + "installed vecnet-hub binary did not run" + byHand + again},
		"incomplete": {func(h *selfupdatetest.Host, _ *selfupdate.System, _ *atomic.Bool) {
			_ = h.System().RemoveAll(selfupdatetest.Root + "/connectors/launcher/src/main.ts")
		}, "failed", broken + "installed package is incomplete: main.ts is missing or damaged" + byHand + again},
		"no package.json": {func(h *selfupdatetest.Host, _ *selfupdate.System, _ *atomic.Bool) {
			_ = h.System().RemoveAll(selfupdatetest.Root + "/package.json")
		}, "failed", "the installed package is damaged: installed package.json is unreadable. Reinstall with: npm install -g vecnet@0.3.0" + again},
		"unreadable": {func(_ *selfupdatetest.Host, sys *selfupdate.System, wrong *atomic.Bool) {
			read := sys.ReadHead
			sys.ReadHead = func(path string, n int) ([]byte, error) {
				if wrong.Load() {
					return nil, errors.New("input/output error")
				}
				return read(path, n)
			}
		}, "current", "the installed package could not be checked" + again},
		"busy": {func(_ *selfupdatetest.Host, sys *selfupdate.System, wrong *atomic.Bool) {
			lock := sys.LockDir
			sys.LockDir = func(path string) (func(), bool, error) {
				if wrong.Load() {
					return nil, true, nil
				}
				return lock(path)
			}
		}, "current", "another vecnet hub is updating the installed package" + again},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := selfupdatetest.New("0.3.0")
				var wrong atomic.Bool
				wrong.Store(true)
				e := updatingHub(t, "0.3.0", h, tagged("0.3.0"), func(o *localhub.Options) {
					h.Replace("0.4.0")
					o.Update.SetDetected(selfupdatetest.Install(), "")
					c.change(h, &o.Update.Sys, &wrong)
					put(t, o.Paths.Config, "[updates]\nauto = true\n")
				})
				defer updates(t, e)()
				time.Sleep(time.Minute)
				synctest.Wait()
				if u := status(t, e).Updates; u.State != c.state || u.Reason != c.reason {
					t.Errorf("%+v\nwant %s, %q", u, c.state, c.reason)
				}
				h.Replace("0.3.0")
				wrong.Store(false)
				time.Sleep(10 * time.Minute)
				synctest.Wait()
				if u := status(t, e).Updates; u.State != "current" || u.Reason != "" {
					t.Errorf("after the next look: %+v", u)
				}
			})
		})
	}
}

// sibling is a stand-in for the vecnet beside the hub. It writes its arguments and the
// names of its variables to log, and does what script says for them.
func sibling(t *testing.T, script string) (path, log string) {
	t.Helper()
	dir := t.TempDir()
	path, log = filepath.Join(dir, "vecnet"), filepath.Join(dir, "log")
	text := "#!/bin/sh\necho \"run $*\" >>'" + log + "'\n/usr/bin/env | /usr/bin/sed 's/=.*//; s/^/var /' >>'" + log + "'\necho private; echo private >&2\n" + script + "\n"
	if err := os.WriteFile(path, []byte(text), 0o700); err != nil {
		t.Fatal(err)
	}
	return path, log
}

// logged are the lines of a sibling's log that begin with what.
func logged(t *testing.T, log, what string) (lines []string) {
	t.Helper()
	raw, err := os.ReadFile(log)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(raw)) {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), what+" "); ok {
			lines = append(lines, rest)
		}
	}
	return lines
}

func eventually(t *testing.T, done func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not within 20 s")
		}
	}
}

func TestRepairAfterUpdate(t *testing.T) {
	both := []string{"repair --background --wait", "local refresh"}
	const at0 = `{"last_version":"0.3.0","repaired_version":"0.3.0","failed_version":"","failed_at":"","failed_reason":""}`
	for name, c := range map[string]struct {
		before   string // update.json
		script   string // of the sibling
		runs     []string
		repaired string
		says     []string
	}{
		"first start":          {repaired: "0.3.1"},
		"same version":         {before: strings.ReplaceAll(at0, "0.3.0", "0.3.1"), repaired: "0.3.1"},
		"update":               {before: at0, runs: both, repaired: "0.3.1"},
		"an older one now":     {before: strings.ReplaceAll(at0, "0.3.0", "0.4.0"), repaired: "0.3.1"},
		"damaged":              {before: "{", repaired: "0.3.1"},
		"repair failed before": {before: strings.Replace(at0, "0.3.0", "0.3.1", 1), runs: both, repaired: "0.3.1"},
		"repair fails": {before: at0, script: `[ "$1" = local ] || exit 3`, runs: both, repaired: "0.3.0",
			says: []string{"vecnet repair --background", "exit code 3", "every 30 minutes", "To do it now, run: vecnet repair. To clear this message at once after that: systemctl --user restart vecnet-local.service"}},
		"refresh fails": {before: at0, script: `[ "$1" = repair ] || exit 2`, runs: both, repaired: "0.3.0",
			says: []string{"vecnet local refresh", "exit code 2", "every 30 minutes", "To do it now, run: vecnet local enable --write. To clear this message at once after that: systemctl --user restart vecnet-local.service"}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, name := range []string{"VECNET_NODE", "VECNET_CONFIG", "VECNET_PROFILE", "VECNET_SECRET", "NODE_OPTIONS", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
				t.Setenv(name, "/nonexistent")
			}
			t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
			vecnet, log := sibling(t, c.script)
			e := updatingHub(t, "0.3.1", selfupdatetest.New("0.3.1"), tagged("0.3.1"), func(o *localhub.Options) {
				o.Sibling, o.Run = vecnet, nil
				if c.before != "" {
					put(t, o.Paths.Update, c.before)
				}
			})
			updates(t, e)
			eventually(t, func() bool {
				raw, _ := os.ReadFile(e.Paths.Update)
				return len(logged(t, log, "run")) >= len(c.runs) && (len(c.says) == 0) == (status(t, e).Updates.Reason == "") &&
					strings.Contains(string(raw), `"last_version":"0.3.1","repaired_version":"`+c.repaired+`"`)
			})
			if got := logged(t, log, "run"); !slices.Equal(got, c.runs) {
				t.Errorf("runs %q, want %q", got, c.runs)
			}
			for _, name := range logged(t, log, "var") {
				if !slices.Contains([]string{"HOME", "PATH", "USER", "LOGNAME", "LANG", "LC_ALL", "TMPDIR", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "XDG_CONFIG_HOME",
					"XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "VECNET_LOCAL_MAINTENANCE", "PWD", "SHLVL", "_"}, name) {
					t.Errorf("the sibling has the variable %s", name)
				}
			}
			if f := saved(t, e); f["last_version"] != "0.3.1" || f["repaired_version"] != c.repaired {
				t.Errorf("update.json: %v", f)
			}
			reason := status(t, e).Updates.Reason
			for _, want := range c.says {
				if !strings.Contains(reason, want) {
					t.Errorf("the reason lacks %q: %s", want, reason)
				}
			}
			if len(c.says) == 0 && reason != "" || strings.Contains(reason, "private") {
				t.Errorf("reason %q", reason)
			}
			if st, err := os.Stat(e.Paths.Update); err != nil || st.Mode() != 0o600 {
				t.Errorf("update.json: %v, %v", st, err)
			}
		})
	}
}

// A hub that stops ends the commands with it, and the next start runs them again. No
// update begins while they run: npm would replace the program under them.
func TestRepairEndsWithTheHub(t *testing.T) {
	vecnet, log := sibling(t, `trap 'echo "run ended" >>"${0%/*}/log"; exit 1' TERM; echo "ready now" >>"${0%/*}/log"; while :; do /bin/sleep 0.05; done`)
	h, npm := selfupdatetest.New("0.3.1"), tagged("0.3.2")
	e := updatingHub(t, "0.3.1", h, npm, func(o *localhub.Options) {
		o.Sibling, o.Run = vecnet, nil
		put(t, o.Paths.Update, `{"last_version":"0.3.0","repaired_version":"0.3.0"}`)
		put(t, o.Paths.Config, "[updates]\nauto = true\n")
	})
	stop := updates(t, e)
	eventually(t, func() bool { return len(logged(t, log, "ready")) > 0 })
	stop()
	if got := logged(t, log, "run"); !slices.Equal(got, []string{"repair --background --wait", "ended"}) || npm.asked.Load() != 0 {
		t.Errorf("runs %q, npm was asked %d times", got, npm.asked.Load())
	}
	if f := saved(t, e); f["last_version"] != "0.3.1" || f["repaired_version"] != "0.3.0" || status(t, e).Updates.Reason != "" {
		t.Errorf("update.json: %v; %+v", f, status(t, e).Updates)
	}
}

// Each command has 3 minutes. One that does not end holds up neither the other one nor
// the updates for longer.
func TestRepairHasALimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		npm := tagged("0.3.1")
		var runs []string
		begun := time.Now()
		e := updatingHub(t, "0.3.1", selfupdatetest.New("0.3.1"), npm, func(o *localhub.Options) {
			o.Run = func(ctx context.Context, _ string, args ...string) ([]byte, error) {
				runs = append(runs, strings.Join(args, " ")+" after "+time.Since(begun).String())
				<-ctx.Done()
				return nil, ctx.Err()
			}
			put(t, o.Paths.Update, `{"last_version":"0.3.0","repaired_version":"0.3.0"}`)
			put(t, o.Paths.Config, "[updates]\nauto = true\n")
		})
		defer updates(t, e)()
		time.Sleep(6*time.Minute + 3*time.Second)
		synctest.Wait()
		if want := []string{"repair --background --wait after 0s", "local refresh after 3m0s"}; !slices.Equal(runs, want) || npm.asked.Load() != 1 {
			t.Errorf("runs %q, want %q; npm was asked %d times", runs, want, npm.asked.Load())
		}
		if u := status(t, e).Updates; u.State != "failed" || strings.Count(u.Reason, "did not end within 3 minutes") != 2 {
			t.Errorf("%+v", u)
		}
	})
}

// A command that failed after an update is tried again while the hub runs, also with updates
// off, and its message goes once it has worked. The one that had worked is not run again: a
// person can have changed since what it does. The commands of another version are not run.
func TestRepairIsTriedAgain(t *testing.T) {
	for _, auto := range []bool{true, false} {
		for _, broken := range []string{"repair", "local"} {
			t.Run(fmt.Sprintf("auto %t, %s fails", auto, broken), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var mu sync.Mutex
					answer, answerErr, fails := "vecnet 0.3.1\n", error(nil), true
					var runs []string
					begun := time.Now()
					e := updatingHub(t, "0.3.1", selfupdatetest.New("0.3.1"), tagged("0.3.1"), func(o *localhub.Options) {
						o.Run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
							mu.Lock()
							defer mu.Unlock()
							if args[0] == "--version" {
								return []byte(answer), answerErr
							}
							runs = append(runs, args[0]+" "+time.Since(begun).Truncate(time.Minute).String())
							if fails && args[0] == broken {
								return nil, errors.New("private")
							}
							return nil, nil
						}
						put(t, o.Paths.Update, `{"last_version":"0.3.0","repaired_version":"0.3.0"}`)
						put(t, o.Paths.Config, fmt.Sprintf("[updates]\nauto = %t\n", auto))
					})
					defer updates(t, e)()
					check := func(after time.Duration, failed bool, repaired string, want ...string) {
						t.Helper()
						time.Sleep(after - time.Since(begun))
						synctest.Wait()
						mu.Lock()
						defer mu.Unlock()
						if !slices.Equal(runs, want) {
							t.Errorf("after %s: runs %q, want %q", after, runs, want)
						}
						if u := status(t, e).Updates; (u.Reason != "") != failed || (u.State == "failed") != (failed && auto) || saved(t, e)["repaired_version"] != repaired {
							t.Errorf("after %s: %+v, %v", after, u, saved(t, e))
						}
					}
					check(29*time.Minute, true, "0.3.0", "repair 0s", "local 0s")
					all := []string{"repair 0s", "local 0s", broken + " 30m0s"}
					check(35*time.Minute, true, "0.3.0", all...)
					mu.Lock()
					fails = false
					mu.Unlock()
					for i, other := range []struct {
						says string
						err  error
					}{{"vecnet 0.3.2\n", nil}, {"vecnet 0.3.10\n", nil}, {"vecnet 0.3.1\n", errors.New("private")}} {
						mu.Lock()
						answer, answerErr = other.says, other.err
						mu.Unlock()
						check(time.Duration(65+30*i)*time.Minute, true, "0.3.0", all...)
					}
					mu.Lock()
					answer, answerErr = "vecnet 0.3.1\n", nil
					mu.Unlock()
					all = append(all, broken+" 2h30m0s")
					check(155*time.Minute, false, "0.3.1", all...)
					check(24*time.Hour, false, "0.3.1", all...)
				})
			})
		}
	}
}

// Another version of vecnet that is installed while the first command is tried again gets
// neither command of this hub.
func TestRepairStopsForAnotherVersion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		version := "0.3.1"
		var runs []string
		e := updatingHub(t, "0.3.1", selfupdatetest.New("0.3.1"), tagged("0.3.1"), func(o *localhub.Options) {
			o.Run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if args[0] == "--version" {
					return []byte("vecnet " + version + "\n"), nil
				}
				if runs = append(runs, args[0]); len(runs) < 3 {
					return nil, errors.New("private")
				}
				version = "0.3.2"
				return nil, nil
			}
			put(t, o.Paths.Update, `{"last_version":"0.3.0","repaired_version":"0.3.0"}`)
		})
		defer updates(t, e)()
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if want := []string{"repair", "local", "repair"}; !slices.Equal(runs, want) {
			t.Errorf("runs %q, want %q", runs, want)
		}
		if why := status(t, e).Updates.Reason; strings.Contains(why, "vecnet repair --background") || !strings.Contains(why, "vecnet local refresh") || saved(t, e)["repaired_version"] != "0.3.0" {
			t.Errorf("%s; %v", why, saved(t, e))
		}
	})
}

func TestStatusSaysRolledBack(t *testing.T) {
	const why = "installed vecnet-hub binary did not run; the hub keeps running 0.3.0"
	var file string
	synctest.Test(t, func(t *testing.T) {
		h, npm := selfupdatetest.New("0.3.0"), tagged("0.3.1")
		h.Break("0.3.1")
		h.FailInstall("0.3.0") // going back works only later
		var full atomic.Bool
		full.Store(true)
		e := updatingHub(t, "0.3.0", h, npm, func(o *localhub.Options) {
			put(t, o.Paths.Config, "[updates]\nauto = true\n")
			o.Update.Install = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				if args[len(args)-1] == "vecnet@0.3.0" && !full.Load() {
					h.Replace("0.3.0")
					return nil, nil
				}
				return h.Install(ctx, name, args, env)
			}
		})
		stop := updates(t, e)
		check := func(want string) {
			t.Helper()
			var st localapi.Status
			if code := e.Post(1, localapi.CallerNone, "/v1/local/status", nil, &st); code != http.StatusOK {
				t.Fatalf("HTTP %d", code)
			}
			u := st.Updates
			if st.Version != "0.3.0" || u.State != "failed" || u.FailedVersion != "0.3.1" || u.Latest != "0.3.1" || !strings.HasPrefix(u.FailedReason, want) || u.Reason != u.FailedReason {
				t.Fatalf("%+v, want %q", u, want)
			}
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		check(why + ", but its next start may fail: ")
		if f := saved(t, e); f["failed_version"] != "0.3.1" || f["failed_at"] == "" || !strings.HasPrefix(f["failed_reason"], why) {
			t.Errorf("update.json: %v", f)
		}
		full.Store(false)
		time.Sleep(time.Hour)
		synctest.Wait()
		check(why + ", which is installed again")
		stop()
		raw, err := os.ReadFile(e.Paths.Update)
		if err != nil {
			t.Fatal(err)
		}
		file = string(raw)
	})
	for version, failed := range map[string]string{"0.3.0": "0.3.1", "0.3.1": "", "0.3.2": ""} {
		t.Run("next start as "+version, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := selfupdatetest.New(version)
				e := updatingHub(t, version, h, tagged("0.3.1"), func(o *localhub.Options) {
					put(t, o.Paths.Update, file)
					put(t, o.Paths.Config, "[updates]\nauto = true\n")
				})
				defer updates(t, e)()
				time.Sleep(24 * time.Hour)
				synctest.Wait()
				u := status(t, e).Updates
				if u.FailedVersion != failed || (u.State == "failed") != (failed != "") || len(h.Installs()) != 0 {
					t.Errorf("%+v, installs %q", u, h.Installs())
				}
				if failed != "" && u.FailedReason != why+", which is installed again" {
					t.Errorf("reason %q", u.FailedReason)
				}
			})
		})
	}
}

// The hub notes which release it starts before it does, because that one may not come to
// write anything.
func TestNotesTheReleaseThatItStarts(t *testing.T) {
	for name, byHand := range map[string]bool{"installed by the hub": false, "by hand": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := selfupdatetest.New("0.3.0")
				var e *testhub.LocalEnv
				var noted []string
				e = updatingHub(t, "0.3.0", h, tagged("0.3.1"), func(o *localhub.Options) {
					put(t, o.Paths.Config, "[updates]\nauto = true\n")
					o.Update.Restart = func() { noted = append(noted, saved(t, e)["starting_version"]) }
					if byHand {
						h.Replace("0.3.1")
						o.Update.SetDetected(selfupdatetest.Install(), "")
					}
				})
				defer updates(t, e)()
				time.Sleep(time.Minute)
				synctest.Wait()
				if want := []string{"0.3.1"}; !slices.Equal(noted, want) || len(h.Installs()) == 0 != byHand {
					t.Errorf("noted %q before the restart, want %q; installs %q", noted, want, h.Installs())
				}
				if f := saved(t, e); f["last_version"] != "0.3.0" || f["failed_version"] != "" {
					t.Errorf("update.json: %v", f)
				}
			})
		})
	}
}

// The service starts a hub that cannot use its database every 5 seconds, and enable reads
// the reason at any moment, so a new start must not blank it.
func TestStartErrorOutlivesTheNextStart(t *testing.T) {
	home := t.TempDir()
	p := localapi.Paths{Update: filepath.Join(home, "update.json")}
	read := func() localapi.UpdateFile {
		t.Helper()
		f, err := p.ReadUpdate()
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	localhub.Starting(p, "0.3.0")
	localhub.Opened(p, "0.3.0", "the way out")
	localhub.Starting(p, "0.3.0")
	if f := read(); f.StartError != "the way out" || f.StartErrorVersion != "0.3.0" || f.StartingVersion != "0.3.0" {
		t.Errorf("while the hub starts again: %+v", f)
	}
	localhub.Opened(p, "0.3.0", "")
	if f := read(); f.StartError != "" || f.StartErrorVersion != "" || f.StartingVersion != "0.3.0" {
		t.Errorf("with a database that works: %+v", f)
	}

	// Another version can use the database, or fails for a reason of its own.
	for _, other := range []string{"0.2.9", "0.4.1", "dev"} {
		localhub.Opened(p, "0.3.0", "the way out")
		localhub.Starting(p, other)
		if f := read(); f.StartError != "" || f.StartErrorVersion != "" || f.StartingVersion != other {
			t.Errorf("while %s starts: %+v", other, f)
		}
	}
}

func TestStartingNamesTheNewerVersions(t *testing.T) {
	p := localapi.Paths{Update: filepath.Join(t.TempDir(), "update.json")}
	for update, want := range map[string]localhub.NewerHubs{
		`{}`:                       {},
		`{"last_version":"0.3.0"}`: {},
		`{"last_version":"0.2.9","failed_version":"0.2.8","starting_version":"0.2.8"}`: {},
		`{"last_version":"0.4.4"}`:                                                     {Ran: "0.4.4"},
		`{"last_version":"0.4.4","failed_version":"0.4.9"}`:                            {Ran: "0.4.4", Failed: "0.4.9"},
		`{"last_version":"0.4.4","starting_version":"0.4.9"}`:                          {Ran: "0.4.4", Failed: "0.4.9"},
		`{"last_version":"0.4.4","starting_version":"0.4.4"}`:                          {Failed: "0.4.4"}, // it ran, and later did not start
		`{"last_version":"0.3.0","failed_version":"0.5.0","starting_version":"0.4.0"}`: {Failed: "0.5.0"},
	} {
		put(t, p.Update, update)
		for range 2 { // the service starts it again and again
			if got := localhub.Starting(p, "0.3.0"); got != want {
				t.Errorf("%s: %+v, want %+v", update, got, want)
			}
		}
	}
}

// A command that failed after the update does not hide why updates cannot run.
func TestStatusSaysBothProblems(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := updatingHub(t, "0.3.1", selfupdatetest.New("0.3.1"), tagged("0.3.1"), func(o *localhub.Options) {
			o.Run = func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("exit status 1") }
			o.Update.Sys.Writable = func(string) bool { return false }
			put(t, o.Paths.Update, `{"last_version":"0.3.0","repaired_version":"0.3.0"}`)
			put(t, o.Paths.Config, "[updates]\nauto = true\n")
		})
		defer updates(t, e)()
		time.Sleep(time.Minute)
		synctest.Wait()
		if u := status(t, e).Updates; u.State != "unavailable" || !strings.HasPrefix(u.Reason, selfupdate.ReasonNotWritable+"; after the update to 0.3.1, vecnet repair ") {
			t.Errorf("%+v", u)
		}
	})
}

// What a job can end with besides a failed release.
func TestStatusOfUpdates(t *testing.T) {
	const on = "[updates]\nauto = true\n"
	at := func(o *localhub.Options, arg string, do func()) {
		run := o.Update.Sys.Run
		o.Update.Sys.Run = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
			if args[len(args)-1] == arg {
				do()
			}
			return run(ctx, name, args, env)
		}
	}
	for name, c := range map[string]struct {
		version string
		change  func(h *selfupdatetest.Host, o *localhub.Options)
		state   string
		reason  string
	}{
		"current":     {"0.3.1", nil, "current", ""},
		"development": {"dev", nil, "unavailable", selfupdate.ReasonDevelopment},
		"container": {"0.3.0", func(_ *selfupdatetest.Host, o *localhub.Options) {
			o.Update.Sys.Getenv = func(k string) string { return map[string]string{"container": "podman"}[k] }
		}, "unavailable", selfupdate.ReasonContainer},
		"npm fails": {"0.3.0", func(h *selfupdatetest.Host, _ *localhub.Options) { h.FailInstall("0.3.1") }, "failed", "npm install failed; the hub keeps running 0.3.0"},
		"by hand": {"0.3.0", func(h *selfupdatetest.Host, o *localhub.Options) {
			at(o, "vecnet@0.3.1", func() { h.Replace("0.2.9") })
		},
			"failed", "the installed package changed during the download; nothing was installed; the hub keeps running 0.3.0"},
		"turned off": {"0.3.0", func(_ *selfupdatetest.Host, o *localhub.Options) {
			at(o, "vecnet@0.3.1", func() { _ = os.Remove(o.Paths.Config) })
		}, "off", "automatic updates were turned off; nothing was installed; the hub keeps running 0.3.0"},
		"turned off before the restart": {"0.3.0", func(_ *selfupdatetest.Host, o *localhub.Options) {
			at(o, "--version", func() { _ = os.Remove(o.Paths.Config) })
		}, "off", "0.3.1 is installed and starts with the next restart of the hub"},
		"at work": {"0.3.0", func(_ *selfupdatetest.Host, o *localhub.Options) {
			o.Update.Install = func(ctx context.Context, _ string, _, _ []string) ([]byte, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}, "installing", ""},
		"turned off at work": {"0.3.0", func(_ *selfupdatetest.Host, o *localhub.Options) {
			o.Update.Install = func(ctx context.Context, _ string, _, _ []string) ([]byte, error) {
				_ = os.Remove(o.Paths.Config)
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}, "installing", ""},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := selfupdatetest.New("0.3.0")
				if c.version == "0.3.1" {
					h = selfupdatetest.New("0.3.1")
				}
				e := updatingHub(t, c.version, h, tagged("0.3.1"), func(o *localhub.Options) {
					put(t, o.Paths.Config, on)
					if c.change != nil {
						c.change(h, o)
					}
				})
				defer updates(t, e)()
				time.Sleep(time.Minute)
				synctest.Wait()
				if u := status(t, e).Updates; u.State != c.state || u.Reason != c.reason || u.FailedVersion != "" {
					t.Errorf("%+v, want %s, %q", u, c.state, c.reason)
				}
			})
		})
	}
}
