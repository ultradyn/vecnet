package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/localruntime"
)

// launcherUpgradeFixture is a launcher of 0.2.8 that 0.3.0 may upgrade by itself.
func launcherUpgradeFixture(t *testing.T, active bool) (launcherFixture, *app, string, localArtifact, string) {
	t.Helper()
	localPolicyVersion(t, "0.2.8")
	f, a, project, art, state := launcherRepairFixture(t, active)
	localVersion = "0.3.0"
	return f, a, project, art, state
}

// launcherTestStatus changes what the running launcher says.
func launcherTestStatus(t *testing.T, f launcherFixture, change func(*launcherSessions)) {
	t.Helper()
	path := filepath.Join(f.paths.State, launcherStatusFile)
	var s launcherSessions
	if err := json.Unmarshal(launcherTestRead(t, path), &s); err != nil {
		t.Fatal(err)
	}
	change(&s)
	if err := os.WriteFile(path, launcherManagedJSON(s), 0o600); err != nil {
		t.Fatal(err)
	}
}
func launcherTestCommands(t *testing.T, state string) string {
	t.Helper()
	return string(launcherTestRead(t, filepath.Join(state, "commands")))
}

// Only the user may end a session. Whatever automatic repair cannot be sure of
// waits, and leaves no trace in what is installed.
func TestLauncherAutomaticRepairWaitsForSessions(t *testing.T) {
	changed := func(change func(*launcherSessions)) func(*testing.T, launcherFixture) {
		return func(t *testing.T, f launcherFixture) { launcherTestStatus(t, f, change) }
	}
	for name, tc := range map[string]struct {
		prepare func(*testing.T, launcherFixture)
		want    string
	}{
		"two sessions": {func(t *testing.T, f launcherFixture) { launcherTestSessions(t, f, 2) }, "pending: 2 active sessions"},
		"one session":  {func(t *testing.T, f launcherFixture) { launcherTestSessions(t, f, 1) }, "pending: 1 active session,"},
		"no file": {func(t *testing.T, f launcherFixture) {
			if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
				t.Fatal(err)
			}
		}, "does not say"},
		"stale file":                {changed(func(s *launcherSessions) { s.WrittenAt -= 2 * time.Minute.Milliseconds() }), "does not say"},
		"stale file with a session": {changed(func(s *launcherSessions) { s.WrittenAt -= 2 * time.Minute.Milliseconds(); s.Sessions = 1 }), "does not say"},
		"file of a dead process":    {changed(func(s *launcherSessions) { s.PID = 1 << 30 }), "does not say"},
		"file of another start":     {changed(func(s *launcherSessions) { s.ProcessStart = "1" }), "does not say"},
		"damaged file": {func(t *testing.T, f launcherFixture) {
			if err := os.WriteFile(filepath.Join(f.paths.State, launcherStatusFile), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "is damaged"},
	} {
		t.Run(name, func(t *testing.T) {
			f, a, project, art, state := launcherUpgradeFixture(t, true)
			tc.prepare(t, f)
			before := [][]byte{launcherTestRead(t, f.paths.Unit), launcherTestRead(t, f.paths.Manifest), launcherTestRead(t, art.Path)}
			_, err := a.repairLauncherArtifactFor(project, art, true)
			var deferred *launcherDeferredError
			if !errors.As(err, &deferred) || !strings.HasPrefix(err.Error(), "pending: ") || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "vecnet repair") {
				t.Fatalf("not deferred: %v", err)
			}
			for i, path := range []string{f.paths.Unit, f.paths.Manifest, art.Path} {
				if !bytes.Equal(before[i], launcherTestRead(t, path)) {
					t.Errorf("the deferral published %s", path)
				}
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(art.Path), "repair-pending.json")); !os.IsNotExist(err) {
				t.Errorf("the deferral left an intent: %v", err)
			}
			if _, err := os.Stat(filepath.Join(f.paths.State, launcherDrainFile)); !os.IsNotExist(err) {
				t.Errorf("the launcher still takes no job: %v", err)
			}
			if log := launcherTestCommands(t, state); strings.Contains(log, "restart") || strings.Contains(log, "daemon-reload") {
				t.Fatalf("the deferral went to the service manager: %s", log)
			}
			// Other passes within the next minutes do not ask again, a later one does.
			launcherTestSessions(t, f, 0)
			if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
				t.Fatalf("asked again at once: %v", err)
			}
			launcherTestDeferralOver(t, art)
			if _, err := a.repairLauncherArtifactFor(project, art, true); err != nil {
				t.Fatalf("after ten minutes: %v", err)
			}
			if !strings.Contains(launcherTestCommands(t, state), "--user restart ") {
				t.Fatal("not restarted")
			}
		})
	}
}

// The same holds when an earlier repair stopped before its restart.
func TestLauncherAutomaticRepairWaitsForSessionsOnResume(t *testing.T) {
	f, a, project, art, state := launcherUpgradeFixture(t, true)
	failure := filepath.Join(state, "fail-reload")
	if err := os.WriteFile(failure, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.repairLauncherArtifactFor(project, art, true); err == nil {
		t.Fatal("a failed service manager counted as done")
	}
	if err := os.Remove(failure); err != nil {
		t.Fatal(err)
	}
	launcherTestSessions(t, f, 1)
	// It had not published anything yet, and nothing is published now.
	var intent launcherRepairIntent
	if err := json.Unmarshal(launcherTestRead(t, filepath.Join(filepath.Dir(art.Path), "repair-pending.json")), &intent); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{f.paths.Unit: intent.OldUnit, f.paths.Manifest: intent.OldManifest}
	for path, raw := range files {
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var deferred *launcherDeferredError
	if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
		t.Fatalf("not deferred: %v", err)
	}
	for path, raw := range files {
		if !bytes.Equal(raw, launcherTestRead(t, path)) {
			t.Errorf("the deferral published %s", path)
		}
	}
	if strings.Contains(launcherTestCommands(t, state), "restart") {
		t.Fatal("restarted a launcher with a session")
	}
}

// A job can still arrive after the first check, for example in a launcher that knows
// no requests. The last check finds it when the files are published already. They
// stay as they are then, and the next pass goes on from there.
func TestLauncherAutomaticRepairWaitsForALateSession(t *testing.T) {
	f, a, project, art, state := launcherUpgradeFixture(t, true)
	status := filepath.Join(f.paths.State, launcherStatusFile)
	launcherTestSessions(t, f, 1)
	one := launcherTestRead(t, status)
	launcherTestSessions(t, f, 0)
	if err := os.WriteFile(filepath.Join(state, "one"), one, 0o600); err != nil {
		t.Fatal(err)
	}
	launcherTestOnRestart(t, state, "on-reload", `/bin/cp -p "$state/one" "$status"`)
	record := launcherTestRead(t, art.Path)
	var deferred *launcherDeferredError
	if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) || deferred.sessions != 1 {
		t.Fatalf("not deferred: %v", err)
	}
	pending := filepath.Join(filepath.Dir(art.Path), "repair-pending.json")
	var intent launcherRepairIntent
	if err := json.Unmarshal(launcherTestRead(t, pending), &intent); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(record, launcherTestRead(t, art.Path)) || !bytes.Equal(intent.NewUnit, launcherTestRead(t, f.paths.Unit)) || !bytes.Equal(intent.NewManifest, launcherTestRead(t, f.paths.Manifest)) || !intent.WasActive {
		t.Fatal("the files are not those of an upgrade that waits for its restart")
	}
	if strings.Contains(launcherTestCommands(t, state), "restart") {
		t.Fatal("restarted a launcher with a session")
	}
	if _, err := os.Stat(filepath.Join(f.paths.State, launcherDrainFile)); !os.IsNotExist(err) {
		t.Fatalf("the launcher still takes no job: %v", err)
	}
	if err := os.Remove(filepath.Join(state, "on-reload")); err != nil {
		t.Fatal(err)
	}
	launcherTestSessions(t, f, 0)
	launcherTestDeferralOver(t, art)
	done, err := a.repairLauncherArtifactFor(project, art, true)
	if err != nil || done.Version != "0.3.0" || strings.Count(launcherTestCommands(t, state), "--user restart ") != 1 {
		t.Fatalf("not finished: %+v %v", done, err)
	}
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Fatalf("still pending: %v", err)
	}
}

// The service manager starts a launcher that ended again after 10 s, also while a
// repair is at work. It takes jobs then, and is asked like any other.
func TestLauncherRepairAsksALauncherThatComesUpMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		down    string
		pending bool // an earlier restart failed
	}{{"activating", false}, {"failed", false}, {"activating", true}, {"failed", true}, {"inactive", true}} {
		for _, when := range []string{"on-show", "on-reload"} {
			for _, sessions := range []int{1, 0} {
				if sessions == 0 && tc.down != "activating" {
					continue
				}
				t.Run(fmt.Sprintf("%s pending=%t %s sessions=%d", tc.down, tc.pending, when, sessions), func(t *testing.T) {
					f, a, project, art, state := launcherUpgradeFixture(t, true)
					if tc.pending {
						launcherTestOnRestart(t, state, "fail-restart", "")
						if _, err := a.repairLauncherArtifactFor(project, art, true); err == nil {
							t.Fatal("a failed service manager counted as done")
						}
						os.Remove(filepath.Join(state, "fail-restart"))
					}
					if err := os.WriteFile(filepath.Join(state, "active"), []byte(tc.down), 0o600); err != nil {
						t.Fatal(err)
					}
					launcherTestSessions(t, f, sessions)
					if err := os.WriteFile(filepath.Join(state, "commands"), nil, 0o600); err != nil {
						t.Fatal(err)
					}
					launcherTestOnRestart(t, state, when, `printf active > "$state/active"`)
					done, err := a.repairLauncherArtifactFor(project, art, true)
					log := launcherTestCommands(t, state)
					restarts := strings.Count(log, "--user restart ")
					if sessions == 0 {
						if err != nil || done.Version != "0.3.0" || restarts != 1 {
							t.Fatalf("%d restarts, %+v %v", restarts, done, err)
						}
						return
					}
					var deferred *launcherDeferredError
					if !errors.As(err, &deferred) || deferred.sessions != 1 || restarts != 0 {
						t.Fatalf("%d restarts, %v", restarts, err)
					}
					if when == "on-show" && strings.Contains(log, "daemon-reload") {
						t.Fatalf("published before it asked: %s", log)
					}
					if _, err := os.Stat(filepath.Join(f.paths.State, launcherDrainFile)); !os.IsNotExist(err) {
						t.Fatalf("the launcher still takes no job: %v", err)
					}
					// The next pass finds it running, and waits for its session as well.
					launcherTestDeferralOver(t, art)
					if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
						t.Fatalf("the next pass: %v", err)
					}
				})
			}
		}
	}
}

// An upgrade does not wait for ever for a number that never comes, whatever the
// reason, and also not when other versions come out meanwhile. A session that the
// launcher does name is waited for.
func TestLauncherAutomaticRepairDoesNotWaitForever(t *testing.T) {
	status := func(f launcherFixture) string { return filepath.Join(f.paths.State, launcherStatusFile) }
	for name, tc := range map[string]struct {
		prepare func(*testing.T, launcherFixture)
		waits   bool
	}{
		"no file": {func(t *testing.T, f launcherFixture) { os.Remove(status(f)) }, false},
		"hangs": {func(t *testing.T, f launcherFixture) {
			launcherTestStatus(t, f, func(s *launcherSessions) { s.WrittenAt -= 25 * time.Hour.Milliseconds(); s.Sessions = 1 })
		}, false},
		"damaged":         {func(t *testing.T, f launcherFixture) { os.WriteFile(status(f), []byte("{"), 0o600) }, false},
		"readable by all": {func(t *testing.T, f launcherFixture) { os.Chmod(status(f), 0o644) }, false},
		"takes no request": {func(t *testing.T, f launcherFixture) {
			os.Mkdir(filepath.Join(f.paths.State, launcherDrainFile), 0o700)
		}, false},
		"names one session": {func(t *testing.T, f launcherFixture) { launcherTestSessions(t, f, 1) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			f, a, project, art, state := launcherUpgradeFixture(t, true)
			launcherTestSpeaks(t, 100*time.Millisecond, nil)
			var notes []string
			a.repairUnasked = func(u launcherUnasked) { notes = append(notes, u.Reason) }
			tc.prepare(t, f)
			var deferred *launcherDeferredError
			if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) || !strings.Contains(err.Error(), "tries again after about 10 minutes") {
				t.Fatalf("not deferred: %v", err)
			}
			path := filepath.Join(filepath.Dir(art.Path), launcherDeferredFile)
			since := func(age time.Duration) {
				var d launcherDeferred
				if err := json.Unmarshal(launcherTestRead(t, path), &d); err != nil {
					t.Fatal(err)
				}
				if d.Since.IsZero() != tc.waits {
					t.Fatalf("%+v", d)
				}
				d.At = time.Now().Add(-10 * time.Minute)
				if !tc.waits {
					d.Since = time.Now().Add(-age)
				}
				if err := os.WriteFile(path, launcherManagedJSON(d), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			since(23 * time.Hour)
			if tc.waits {
				launcherTestSessions(t, f, 1)
			}
			if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) || len(notes) != 0 {
				t.Fatalf("23 hours: %v %v", err, notes)
			}
			since(25 * time.Hour)
			localVersion = "0.3.1"
			done, err := a.repairLauncherArtifactFor(project, art, true)
			if tc.waits {
				if !errors.As(err, &deferred) || deferred.sessions != 1 {
					t.Fatalf("did not wait for a session: %v", err)
				}
				return
			}
			if err != nil || done.Version != "0.3.1" || !strings.Contains(launcherTestCommands(t, state), "--user restart ") {
				t.Fatalf("25 hours: %+v %v", done, err)
			}
			if len(notes) == 0 || !strings.Contains(notes[0], "had not said for 24 hours how many it has") {
				t.Fatalf("nothing said about it: %q", notes)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("the deferral is left: %v", err)
			}
		})
	}
}

// launcherTestSpeaks has a repair wait this long for a launcher to say its number,
// and calls during, if there is one, once it waits.
func launcherTestSpeaks(t *testing.T, limit time.Duration, during func()) {
	t.Helper()
	oldLimit, oldPause := launcherSpeakLimit, launcherSpeakPause
	launcherSpeakLimit = limit
	launcherSpeakPause = func(ctx context.Context) bool {
		if during != nil {
			during()
			during = nil
		}
		return sleepCtx(ctx, 20*time.Millisecond)
	}
	t.Cleanup(func() { launcherSpeakLimit, launcherSpeakPause = oldLimit, oldPause })
}

// launcherTestDeferredFor has the number not be known for this long, and the last
// look be over for long enough that the next pass looks again.
func launcherTestDeferredFor(t *testing.T, art localArtifact, age time.Duration) {
	t.Helper()
	path := filepath.Join(filepath.Dir(art.Path), launcherDeferredFile)
	var d launcherDeferred
	if err := json.Unmarshal(launcherTestRead(t, path), &d); err != nil {
		t.Fatal(err)
	}
	if d.Since.IsZero() {
		t.Fatalf("the number was known: %+v", d)
	}
	d.At, d.Since = d.At.Add(-age), d.Since.Add(-age)
	if !d.FirstSince.IsZero() {
		d.FirstSince = d.FirstSince.Add(-age)
	}
	if err := os.WriteFile(path, launcherManagedJSON(d), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A computer that slept: the number of a healthy launcher is stale until its next
// write. Two such looks a day apart are no day of silence.
func TestLauncherAutomaticRepairDoesNotAddUpSilence(t *testing.T) {
	f, a, project, art, state := launcherUpgradeFixture(t, true)
	launcherTestSpeaks(t, 100*time.Millisecond, nil)
	stale := func(sessions int) {
		launcherTestSessions(t, f, sessions)
		launcherTestStatus(t, f, func(s *launcherSessions) { s.WrittenAt -= 100 * time.Second.Milliseconds() })
	}
	for _, sessions := range []int{2, 0} {
		for look := range 2 {
			stale(sessions)
			var deferred *launcherDeferredError
			if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
				t.Fatalf("look %d at %d sessions named 100 s ago: %v", look, sessions, err)
			}
			launcherTestDeferredFor(t, art, 25*time.Hour)
		}
	}
	if strings.Contains(launcherTestCommands(t, state), "restart") {
		t.Fatal("restarted")
	}
}

// After a longer sleep the number really is older than the limit. The launcher gets
// the time that it needs to write again; only one that stays silent is restarted.
func TestLauncherAutomaticRepairLetsALauncherSpeak(t *testing.T) {
	for name, tc := range map[string]struct {
		dead     bool // the number is from the process before this one, as after a reboot
		sessions int  // that it says after a while; -1 when it says nothing
		restarts bool
	}{
		"one session":                 {false, 1, false},
		"no session":                  {false, 0, true},
		"silent":                      {false, -1, true},
		"one session after a reboot":  {true, 1, false},
		"silent since the reboot":     {true, -1, true},
		"no session after the reboot": {true, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			f, a, project, art, state := launcherUpgradeFixture(t, true)
			waited := false
			if tc.sessions < 0 {
				launcherTestSpeaks(t, 100*time.Millisecond, func() { waited = true })
			} else {
				launcherTestSpeaks(t, time.Minute, func() { waited = true; launcherTestSessions(t, f, tc.sessions) })
			}
			var notes []string
			a.repairUnasked = func(u launcherUnasked) { notes = append(notes, u.Reason) }
			launcherTestStatus(t, f, func(s *launcherSessions) {
				s.Sessions, s.WrittenAt = 1, s.WrittenAt-60*time.Hour.Milliseconds()
				if tc.dead {
					s.PID = 1 << 30
				}
			})
			var deferred *launcherDeferredError
			if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
				t.Fatalf("not deferred: %v", err)
			}
			launcherTestDeferredFor(t, art, 60*time.Hour)
			_, err := a.repairLauncherArtifactFor(project, art, true)
			if !waited {
				t.Errorf("the launcher had no time to say its number")
			}
			if restarted := strings.Contains(launcherTestCommands(t, state), "--user restart "); restarted != tc.restarts || (err == nil) != tc.restarts {
				t.Fatalf("restarted: %t, %v", restarted, err)
			}
			if silent := len(notes) > 0; silent != (tc.sessions < 0) {
				t.Fatalf("notes: %q", notes)
			}
			if tc.restarts {
				return
			}
			if !errors.As(err, &deferred) || deferred.sessions != 1 {
				t.Fatalf("not deferred for the session: %v", err)
			}
			var d launcherDeferred
			if err := json.Unmarshal(launcherTestRead(t, filepath.Join(filepath.Dir(art.Path), launcherDeferredFile)), &d); err != nil || !d.Since.IsZero() {
				t.Fatalf("the silence still counts: %+v %v", d, err)
			}
		})
	}
}

// A clock that was set forward and back again, and one that was set back, make no
// silence of times that have not come yet.
func TestLauncherAutomaticRepairIgnoresTimesToCome(t *testing.T) {
	for name, tc := range map[string]struct {
		written, since time.Duration // from now
		sessions       int
	}{
		"both to come":            {25 * time.Hour, 25 * time.Hour, 1},
		"the number to come":      {25 * time.Hour, -time.Hour, 1},
		"the deferral to come":    {-2 * time.Minute, 25 * time.Hour, 1},
		"set forward for a while": {-2 * time.Minute, -25 * time.Hour, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f, a, project, art, state := launcherUpgradeFixture(t, true)
			launcherTestSpeaks(t, 100*time.Millisecond, nil)
			says := func() {
				launcherTestStatus(t, f, func(s *launcherSessions) {
					s.Sessions, s.WrittenAt = tc.sessions, time.Now().Add(tc.written).UnixMilli()
				})
			}
			says()
			var deferred *launcherDeferredError
			if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
				t.Fatalf("not deferred: %v", err)
			}
			launcherTestDeferredFor(t, art, -tc.since)
			path := filepath.Join(filepath.Dir(art.Path), launcherDeferredFile)
			var d launcherDeferred
			if err := json.Unmarshal(launcherTestRead(t, path), &d); err != nil {
				t.Fatal(err)
			}
			d.At = d.At.Add(-time.Hour)
			if err := os.WriteFile(path, launcherManagedJSON(d), 0o600); err != nil {
				t.Fatal(err)
			}
			says()
			_, err := a.repairLauncherArtifactFor(project, art, true)
			if !errors.As(err, &deferred) || strings.Contains(launcherTestCommands(t, state), "--user restart ") {
				t.Fatalf("not deferred: %v", err)
			}
			if err := json.Unmarshal(launcherTestRead(t, path), &d); err != nil || d.Since.After(time.Now()) || time.Since(d.Since) > 23*time.Hour {
				t.Fatalf("silent since %v: %v", d.Since, err)
			}
		})
	}
}

// Whoever misses a session looks days later. The report says until then that the
// launcher was restarted unasked, but not once a later version has replaced it.
func TestLauncherRepairSaysForDaysThatItRestartedUnasked(t *testing.T) {
	localPolicyBudget(t)
	f, a, project, art, _ := launcherUpgradeFixture(t, true)
	launcherTestSpeaks(t, 100*time.Millisecond, nil)
	silent := func() { launcherTestStatus(t, f, func(s *launcherSessions) { s.PID = 1 << 30; s.WrittenAt = 1 }) }
	repair := func() string {
		t.Helper()
		var out, errs bytes.Buffer
		if code := RunContext(t.Context(), []string{"repair", "--background"}, strings.NewReader(""), &out, &errs, func(k string) string { return f.env[k] }); code != 0 {
			t.Fatalf("exit %d: %s", code, &errs)
		}
		if code := RunContext(t.Context(), []string{"repair", "--status"}, strings.NewReader(""), &out, &errs, func(k string) string { return f.env[k] }); code != 0 {
			t.Fatalf("exit %d: %s", code, &errs)
		}
		return out.String()
	}
	older := func(age time.Duration) {
		t.Helper()
		report, err := a.lastLocalRepair()
		if err != nil || len(report.Unasked) != 1 {
			t.Fatalf("%+v %v", report, err)
		}
		report.Unasked[0].At = time.Now().Add(-age)
		if err := a.writeLocalState("repair-status.json", mustLocalJSON(report)); err != nil {
			t.Fatal(err)
		}
	}
	silent()
	var deferred *launcherDeferredError
	if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
		t.Fatalf("not deferred: %v", err)
	}
	launcherTestDeferredFor(t, art, 25*time.Hour)
	const said = "had not said for 24 hours how many it has"
	for pass := range 3 {
		if got := repair(); strings.Count(got, said) != 1 || !strings.Contains(got, "ready") {
			t.Fatalf("pass %d: %s", pass, got)
		}
	}
	older(6 * 24 * time.Hour)
	if got := repair(); !strings.Contains(got, said) {
		t.Fatalf("after six days: %s", got)
	}
	older(8 * 24 * time.Hour)
	if got := repair(); strings.Contains(got, said) {
		t.Fatalf("after eight days: %s", got)
	}

	silentAgain := func(version string) {
		t.Helper()
		localVersion = version
		launcherTestBinary(t, []byte("the program of "+version))
		silent()
		projects, err := a.localProjects()
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range projects {
			for _, v := range p.Artifacts {
				if v.Path == art.Path {
					art = v
				}
			}
		}
		if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
			t.Fatalf("not deferred: %v", err)
		}
		launcherTestDeferredFor(t, art, 25*time.Hour)
	}
	silentAgain("0.3.1")
	if got := repair(); strings.Count(got, said) != 1 || !strings.Contains(got, "to 0.3.1") {
		t.Fatalf("0.3.1: %s", got)
	}
	launcherTestSessions(t, f, 0)
	localVersion = "0.3.2"
	launcherTestBinary(t, []byte("the program of 0.3.2"))
	if got := repair(); strings.Contains(got, said) {
		t.Fatalf("after the next upgrade: %s", got)
	}
}

// The entry of a restart is saved at once and comes again with the report of its pass,
// also when that pass restarts another launcher after it.
func TestLauncherUnaskedRestartIsNamedOnce(t *testing.T) {
	home, now := t.TempDir(), time.Now().UTC()
	a := &app{ctx: context.Background(), getenv: func(k string) string { return map[string]string{"HOME": home}[k] }}
	one, two := launcherUnasked{Launcher: "/a/managed.json", Version: "0.3.0", At: now}, launcherUnasked{Launcher: "/b/managed.json", Version: "0.3.0", At: now}
	again := one
	again.At = now.Add(time.Second)
	if got := a.unaskedStill([]launcherUnasked{one, two, one, two, again}); !slices.Equal(got, []launcherUnasked{one, two, again}) {
		t.Fatalf("%+v", got)
	}
}

// repair --status (text and --json) and reportKeptRuntime drop expired and
// superseded unasked-restart notices even when no new repair has run since.
func TestLauncherRepairStatusFiltersExpiredUnasked(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home, "USERPROFILE": home, "VECNET_LOCAL_MAINTENANCE": "0"}
	a := &app{ctx: context.Background(), getenv: func(k string) string { return env[k] }, stdout: io.Discard, stderr: io.Discard}
	// Register a project whose launcher is already at version 0.3.2 so an unasked
	// restart notice for 0.3.1 is superseded.
	proj := t.TempDir()
	a.localProjectRoot = proj
	supersededPath := filepath.Join(home, "superseded", "managed.json")
	if err := os.MkdirAll(filepath.Dir(supersededPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(supersededPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.registerLocalArtifact(supersededPath, "launcher-profile", "0.3.2", time.Now()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	expired := launcherUnasked{Launcher: filepath.Join(home, "old", "managed.json"), Version: "0.3.0", At: now.Add(-10 * 24 * time.Hour), Reason: "expired unasked notice"}
	superseded := launcherUnasked{Launcher: supersededPath, Version: "0.3.1", At: now.Add(-time.Hour), Reason: "superseded unasked notice"}
	active := launcherUnasked{Launcher: filepath.Join(home, "live", "managed.json"), Version: "0.3.1", At: now.Add(-2 * time.Hour), Reason: "active unasked notice"}
	seed := localRepairReport{
		localSetupResult: localSetupResult{State: "ready"},
		Version:          localSoftwareVersion(),
		AttemptedAt:      now,
		Unasked:          []launcherUnasked{expired, superseded, active, active},
	}
	if err := a.writeLocalState("repair-status.json", mustLocalJSON(seed)); err != nil {
		t.Fatal(err)
	}

	// Text --status must filter without needing a new repair run.
	var out, errs bytes.Buffer
	if code := RunContext(t.Context(), []string{"repair", "--status"}, strings.NewReader(""), &out, &errs, func(k string) string { return env[k] }); code != 0 {
		t.Fatalf("--status exit %d: %s", code, &errs)
	}
	if strings.Contains(out.String(), expired.Reason) || strings.Contains(out.String(), superseded.Reason) || strings.Count(out.String(), active.Reason) != 1 {
		t.Fatalf("text --status did not filter Unasked:\n%s", &out)
	}

	// JSON --status must also filter Unasked.
	out.Reset()
	errs.Reset()
	if code := RunContext(t.Context(), []string{"repair", "--status", "--json"}, strings.NewReader(""), &out, &errs, func(k string) string { return env[k] }); code != 0 {
		t.Fatalf("--status --json exit %d: %s", code, &errs)
	}
	var got localRepairReport
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode --status --json: %v\n%s", err, &out)
	}
	if len(got.Unasked) != 1 || got.Unasked[0].Reason != active.Reason {
		t.Fatalf("json --status Unasked = %+v, want only %q", got.Unasked, active.Reason)
	}

	// reportKeptRuntime must also filter last.Unasked instead of copying expired entries verbatim.
	kept := &localruntime.KeptError{Installed: localruntime.Result{Version: "9.9.9"}, Active: true}
	if err := a.reportKeptRuntime(kept); err != nil {
		t.Fatalf("reportKeptRuntime: %v", err)
	}
	after, err := a.lastLocalRepair()
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Unasked) != 1 || after.Unasked[0].Reason != active.Reason {
		t.Fatalf("reportKeptRuntime Unasked = %+v, want only %q", after.Unasked, active.Reason)
	}
}

// A launcher that says its number after all at the last check is not restarted
// without one, and the report does not say that it was.
func TestLauncherRepairSaysNothingOfARestartWithANumber(t *testing.T) {
	for _, sessions := range []int{1, 0} {
		t.Run(fmt.Sprintf("sessions=%d", sessions), func(t *testing.T) {
			f, a, project, art, state := launcherUpgradeFixture(t, true)
			launcherTestSpeaks(t, 100*time.Millisecond, nil)
			a.repairUnasked = func(u launcherUnasked) { t.Errorf("said: %s", u.Reason) }
			launcherTestSessions(t, f, sessions)
			status := filepath.Join(f.paths.State, launcherStatusFile)
			if err := os.Rename(status, filepath.Join(state, "said")); err != nil {
				t.Fatal(err)
			}
			var deferred *launcherDeferredError
			if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
				t.Fatalf("not deferred: %v", err)
			}
			launcherTestDeferredFor(t, art, 25*time.Hour)
			launcherTestOnRestart(t, state, "on-reload", `/bin/cp -p "$state/said" "$status"`)
			_, err := a.repairLauncherArtifactFor(project, art, true)
			if restarted := strings.Contains(launcherTestCommands(t, state), "--user restart "); restarted != (sessions == 0) || (err == nil) != restarted {
				t.Fatalf("restarted: %t, %v", restarted, err)
			}
			if err != nil && (!errors.As(err, &deferred) || deferred.sessions != sessions) {
				t.Fatalf("not deferred for the session: %v", err)
			}
		})
	}
}

// launcherTestDeferralOver has the last deferral be ten minutes old.
func launcherTestDeferralOver(t *testing.T, art localArtifact) {
	t.Helper()
	path := filepath.Join(filepath.Dir(art.Path), launcherDeferredFile)
	var d launcherDeferred
	if err := json.Unmarshal(launcherTestRead(t, path), &d); err != nil {
		t.Fatal(err)
	}
	d.At = d.At.Add(-10 * time.Minute)
	if err := os.WriteFile(path, launcherManagedJSON(d), 0o600); err != nil {
		t.Fatal(err)
	}
}

// An explicit installation settles what a deferral waited for, and a later one
// does not count from the time of that deferral.
func TestLauncherInstallEndsADeferral(t *testing.T) {
	f, a, _, _, state := launcherUpgradeFixture(t, true)
	t.Chdir(t.TempDir())
	// Installed without options, so that the same command makes the record that the
	// upgrade is to make.
	install := func(version string, args ...string) (project string, art localArtifact) {
		t.Helper()
		localVersion = version
		if code, _, errs := f.run(t, append([]string{"install", "--write"}, args...)...); code != 0 {
			t.Fatal(errs)
		}
		projects, err := a.localProjects()
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range projects {
			for _, v := range p.Artifacts {
				if v.Kind == "launcher-profile" {
					project, art = p.Root, v
				}
			}
		}
		return project, art
	}
	project, art := install("0.2.8")
	localVersion = "0.3.0"
	silent := func() {
		t.Helper()
		launcherTestStatus(t, f, func(s *launcherSessions) { s.PID = 1 << 30 })
	}
	silent()
	var deferred *launcherDeferredError
	if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
		t.Fatalf("not deferred: %v", err)
	}
	path := filepath.Join(filepath.Dir(art.Path), launcherDeferredFile)
	var d launcherDeferred
	if err := json.Unmarshal(launcherTestRead(t, path), &d); err != nil {
		t.Fatal(err)
	}
	d.Since = d.Since.Add(-30 * 24 * time.Hour)
	if err := os.WriteFile(path, launcherManagedJSON(d), 0o600); err != nil {
		t.Fatal(err)
	}
	project, art = install("0.3.0", "--start")
	if launcherHash(launcherTestRead(t, art.Path)) != d.Target {
		t.Fatal("the installation made another record than the upgrade")
	}
	if _, err := a.repairLauncherArtifactFor(project, art, true); err != nil {
		t.Fatalf("after the installation: %v", err)
	}
	restarts := strings.Count(launcherTestCommands(t, state), "--user restart ")
	localVersion = "0.3.1"
	silent()
	if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
		t.Fatalf("the next version is not deferred: %v", err)
	}
	if strings.Count(launcherTestCommands(t, state), "--user restart ") != restarts {
		t.Fatal("restarted a launcher that does not say how many sessions it has")
	}
}

// Two configuration files can name the same profile.
func TestLauncherEndsSessionsAsksForEachLauncher(t *testing.T) {
	var errs bytes.Buffer
	a := &app{ctx: context.Background(), stdin: strings.NewReader(""), stdout: io.Discard, stderr: &errs}
	ends := a.launcherEndsSessions(true)
	one, two := launcherManaged{Profile: "launcher", ConfigPath: "/a/config.toml"}, launcherManaged{Profile: "launcher", ConfigPath: "/b/config.toml"}
	for _, step := range []struct {
		meta     launcherManaged
		sessions int
		says     int // how often a warning has been written by then
	}{{one, 2, 1}, {one, 2, 1}, {two, 1, 2}, {one, 3, 3}} {
		if err := ends(step.meta, launcherSays{sessions: step.sessions}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(errs.String(), "which ends"); got != step.says {
			t.Fatalf("%d sessions of %s: %d warnings, want %d\n%s", step.sessions, step.meta.ConfigPath, got, step.says, &errs)
		}
	}
	ends = a.launcherEndsSessions(false)
	if ends(one, launcherSays{sessions: 1}) == nil || ends(two, launcherSays{}) != nil {
		t.Fatal("the refusal of one launcher counts for the other")
	}
}

// Silent 0 and known counts do not cover a later unknown count or a new reason.
func TestLauncherEndsSessionsDoesNotCoverWorseLook(t *testing.T) {
	meta := launcherManaged{Profile: "p1", ConfigPath: "/a/config.json"}
	var errs bytes.Buffer
	a := &app{ctx: context.Background(), stdin: strings.NewReader(""), stdout: io.Discard, stderr: &errs}
	ends := a.launcherEndsSessions(true)
	if err := ends(meta, launcherSays{sessions: 0}); err != nil || errs.Len() != 0 {
		t.Fatalf("silent 0: err=%v stderr=%q", err, &errs)
	}
	if err := ends(meta, launcherSays{sessions: -1, why: "this version does not say how many"}); err != nil {
		t.Fatalf("0 -> -1 with --yes: %v", err)
	}
	if got := strings.Count(errs.String(), "if it has any"); got != 1 {
		t.Fatalf("0 -> -1 with --yes: warnings=%d stderr=%q", got, &errs)
	}
	// Repeating unknown does not warn again.
	if err := ends(meta, launcherSays{sessions: -1, why: "it last said how many 2m ago"}); err != nil {
		t.Fatalf("-1 -> -1 with --yes: %v", err)
	}
	if got := strings.Count(errs.String(), "if it has any"); got != 1 {
		t.Fatalf("-1 -> -1 with --yes: warnings=%d stderr=%q", got, &errs)
	}

	// Non-TTY without --yes: unknown warns and allows, then known > 0 refuses.
	errs.Reset()
	ends = a.launcherEndsSessions(false)
	if err := ends(meta, launcherSays{sessions: 0}); err != nil {
		t.Fatalf("silent 0: %v", err)
	}
	if err := ends(meta, launcherSays{sessions: -1, why: "this version does not say how many"}); err != nil {
		t.Fatalf("0 -> -1 non-TTY: %v", err)
	}
	if got := strings.Count(errs.String(), "if it has any"); got != 1 {
		t.Fatalf("0 -> -1 non-TTY: warnings=%d stderr=%q", got, &errs)
	}
	if err := ends(meta, launcherSays{sessions: 2}); err == nil || !strings.Contains(err.Error(), "vecnet repair --yes") {
		t.Fatalf("-1 -> 2 non-TTY: got err=%v", err)
	}

	// Silent 0 then drain failure warns.
	errs.Reset()
	ends = a.launcherEndsSessions(false)
	if err := ends(meta, launcherSays{sessions: 0}); err != nil {
		t.Fatalf("silent 0: %v", err)
	}
	if err := ends(meta, launcherSays{sessions: 0, why: "it could not be asked to take no new job: full"}); err != nil {
		t.Fatalf("0 -> 0+why non-TTY: %v", err)
	}
	if !strings.Contains(errs.String(), "a job that starts before that ends with it") {
		t.Fatalf("0 -> 0+why non-TTY: stderr=%q", &errs)
	}
}

// A stopped launcher has no sessions, whatever its last file says.
func TestLauncherAutomaticRepairOfAStoppedLauncherAsksNothing(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		t.Run(fmt.Sprintf("deferred=%t", deferred), func(t *testing.T) {
			f, a, project, art, state := launcherUpgradeFixture(t, deferred)
			launcherTestSessions(t, f, 3)
			if deferred {
				var pending *launcherDeferredError
				if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &pending) {
					t.Fatalf("not deferred: %v", err)
				}
				if err := os.WriteFile(filepath.Join(state, "active"), []byte("inactive"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := a.repairLauncherArtifactFor(project, art, true); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Whoever adds --yes to a script finds in the help what that agrees to.
func TestLauncherHelpSaysWhatYesEnds(t *testing.T) {
	var out bytes.Buffer
	if code := RunContext(t.Context(), []string{"help"}, strings.NewReader(""), &out, io.Discard, func(string) string { return "" }); code != 0 {
		t.Fatalf("exit %d", code)
	}
	_, text, _ := strings.Cut(out.String(), "\n  repair [--status] [--yes] [--json]\n")
	text, _, _ = strings.Cut(text, "\n  hook rebind ")
	if !strings.Contains(text, "--yes") || !strings.Contains(text, "ends active launcher sessions") {
		t.Fatalf("the help of repair: %s", text)
	}
}

func TestLauncherExplicitRepairSaysWhatItEnds(t *testing.T) {
	for _, tc := range []struct {
		sessions    int
		stale, full bool // full: no drain file can be written, as on a full disk
		yes, ok     bool
		says        string
	}{
		{0, false, false, false, true, ""},
		{2, false, false, false, false, "ends 2 active sessions"},
		{2, false, false, true, true, "ends 2 active sessions"},
		// What was read counts, also when it is not certain any more.
		{1, true, false, false, false, "ends at least 1 active session; it last said how many 2m"},
		{1, true, false, true, true, "ends at least 1 active session; it last said how many 2m"},
		{0, true, false, false, true, "if it has any; it last said how many 2m"},
		{2, false, true, false, false, "ends 2 active sessions; it could not be asked to take no new job"},
		{0, false, true, false, true, "a job that starts before that ends with it; it could not be asked"},
	} {
		t.Run(fmt.Sprintf("sessions=%d stale=%t full=%t yes=%t", tc.sessions, tc.stale, tc.full, tc.yes), func(t *testing.T) {
			f, _, _, art, state := launcherUpgradeFixture(t, true)
			launcherTestSessions(t, f, tc.sessions)
			if tc.stale {
				launcherTestStatus(t, f, func(s *launcherSessions) { s.WrittenAt -= 2 * time.Minute.Milliseconds() })
			}
			if tc.full {
				if err := os.Mkdir(filepath.Join(f.paths.State, launcherDrainFile), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			before := launcherTestRead(t, art.Path)
			args := []string{"repair"}
			if tc.yes {
				args = append(args, "--yes")
			}
			var out, errs bytes.Buffer
			code := RunContext(t.Context(), args, strings.NewReader("y\n"), &out, &errs, func(k string) string { return f.env[k] })
			restarted := strings.Contains(launcherTestCommands(t, state), "--user restart ")
			if (code == 0) != tc.ok || restarted != tc.ok || bytes.Equal(before, launcherTestRead(t, art.Path)) == tc.ok {
				t.Fatalf("exit %d, restarted %t\n%s\n%s", code, restarted, &out, &errs)
			}
			if !strings.Contains(errs.String(), tc.says) || !tc.ok && !strings.Contains(out.String()+errs.String(), "vecnet repair --yes") {
				t.Fatalf("%s\n%s", &out, &errs)
			}
		})
	}
}

// A launcher of an earlier version cannot say what a restart ends. The user is
// told so, and is not kept from the upgrade that brings the answer.
func TestLauncherExplicitRepairGoesOnWithoutAStatus(t *testing.T) {
	f, _, _, _, state := launcherUpgradeFixture(t, true)
	if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	code := RunContext(t.Context(), []string{"repair"}, strings.NewReader(""), &out, &errs, func(k string) string { return f.env[k] })
	if code != 0 || !strings.Contains(launcherTestCommands(t, state), "--user restart ") || !strings.Contains(errs.String(), "does not say how many") {
		t.Fatalf("exit %d\n%s\n%s", code, &out, &errs)
	}
}

// The 24-hour unknown-session deferral belongs to one launcher process: restarting
// the launcher starts a fresh 24-hour window, while an older record without process
// identity still counts as before.
func TestLauncherDeferralBelongsToAProcess(t *testing.T) {
	spawnSleeper := func(t *testing.T) int {
		t.Helper()
		cmd := exec.Command("/bin/sleep", "60")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		return cmd.Process.Pid
	}

	t.Run("new PID resets 24h limit", func(t *testing.T) {
		f, a, project, art, state := launcherUpgradeFixture(t, true)
		launcherTestSpeaks(t, 100*time.Millisecond, nil)
		if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
			t.Fatal(err)
		}
		var deferred *launcherDeferredError
		if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
			t.Fatalf("pass 1 not deferred: %v", err)
		}
		path := filepath.Join(filepath.Dir(art.Path), launcherDeferredFile)
		var d launcherDeferred
		if err := json.Unmarshal(launcherTestRead(t, path), &d); err != nil {
			t.Fatal(err)
		}
		if d.PID != os.Getpid() || d.ProcessStart == "" || d.ProcessStart != procStart(os.Getpid()) {
			t.Fatalf("deferral did not record process identity: %+v", d)
		}

		launcherTestDeferredFor(t, art, 25*time.Hour)
		child := spawnSleeper(t)
		if err := os.WriteFile(filepath.Join(state, "pid"), []byte(strconv.Itoa(child)), 0o600); err != nil {
			t.Fatal(err)
		}

		before := time.Now()
		if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
			t.Fatalf("new process was not deferred: %v", err)
		}
		if strings.Contains(launcherTestCommands(t, state), "--user restart ") {
			t.Fatal("restarted a new launcher process using an old process's deferral")
		}
		if deferred.until.Before(before.Add(launcherUnknownLimit - time.Minute)) {
			t.Fatalf("new process did not get a fresh 24h deadline: until=%v", deferred.until)
		}
		var d2 launcherDeferred
		if err := json.Unmarshal(launcherTestRead(t, path), &d2); err != nil {
			t.Fatal(err)
		}
		if d2.PID != child || d2.ProcessStart != procStart(child) {
			t.Fatalf("deferral did not update to new process: %+v", d2)
		}
	})

	t.Run("same PID with different start time resets 24h limit", func(t *testing.T) {
		f, a, project, art, state := launcherUpgradeFixture(t, true)
		launcherTestSpeaks(t, 100*time.Millisecond, nil)
		if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
			t.Fatal(err)
		}
		var deferred *launcherDeferredError
		if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
			t.Fatalf("pass 1 not deferred: %v", err)
		}
		path := filepath.Join(filepath.Dir(art.Path), launcherDeferredFile)
		var d launcherDeferred
		if err := json.Unmarshal(launcherTestRead(t, path), &d); err != nil {
			t.Fatal(err)
		}
		d.At = time.Now().Add(-25 * time.Hour)
		d.Since = time.Now().Add(-25 * time.Hour)
		d.ProcessStart = "reused-pid-old-start"
		if err := os.WriteFile(path, launcherManagedJSON(d), 0o600); err != nil {
			t.Fatal(err)
		}

		before := time.Now()
		if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
			t.Fatalf("reused PID was not deferred: %v", err)
		}
		if strings.Contains(launcherTestCommands(t, state), "--user restart ") {
			t.Fatal("restarted after PID reuse")
		}
		if deferred.until.Before(before.Add(launcherUnknownLimit - time.Minute)) {
			t.Fatalf("reused PID did not get fresh 24h deadline: until=%v", deferred.until)
		}
	})

	t.Run("legacy record without PID still counts", func(t *testing.T) {
		f, a, project, art, state := launcherUpgradeFixture(t, true)
		launcherTestSpeaks(t, 100*time.Millisecond, nil)
		if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(filepath.Dir(art.Path), launcherDeferredFile)
		// Legacy 23h-old record without pid/process_start keeps its Since deadline.
		since23 := time.Now().UTC().Add(-23 * time.Hour)
		legacy := fmt.Sprintf(`{"schema":1,"at":%q,"target":"old","sessions":-1,"why":"this version does not say how many","since":%q}`+"\n",
			time.Now().UTC().Add(-10*time.Minute).Format(time.RFC3339Nano), since23.Format(time.RFC3339Nano))
		if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
			t.Fatal(err)
		}
		var deferred *launcherDeferredError
		if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
			t.Fatalf("23h legacy record not deferred: %v", err)
		}
		if deferred.until.After(since23.Add(launcherUnknownLimit + time.Minute)) {
			t.Fatalf("23h legacy record reset deadline instead of keeping it: until=%v", deferred.until)
		}
		// Legacy 25h-old record without pid/process_start is overdue and restarts.
		since25 := time.Now().UTC().Add(-25 * time.Hour)
		legacyOverdue := fmt.Sprintf(`{"schema":1,"at":%q,"target":"old","sessions":-1,"why":"this version does not say how many","since":%q}`+"\n",
			time.Now().UTC().Add(-10*time.Minute).Format(time.RFC3339Nano), since25.Format(time.RFC3339Nano))
		if err := os.WriteFile(path, []byte(legacyOverdue), 0o600); err != nil {
			t.Fatal(err)
		}
		done, err := a.repairLauncherArtifactFor(project, art, true)
		if err != nil || done.Version != "0.3.0" || !strings.Contains(launcherTestCommands(t, state), "--user restart ") {
			t.Fatalf("25h legacy record did not restart: %+v %v", done, err)
		}
	})

	t.Run("new PID within 9m window is not held back", func(t *testing.T) {
		f, a, project, art, state := launcherUpgradeFixture(t, true)
		launcherTestSessions(t, f, 1)
		var deferred *launcherDeferredError
		if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
			t.Fatalf("pass 1 not deferred: %v", err)
		}
		child := spawnSleeper(t)
		if err := os.WriteFile(filepath.Join(state, "pid"), []byte(strconv.Itoa(child)), 0o600); err != nil {
			t.Fatal(err)
		}
		launcherTestStatus(t, f, func(s *launcherSessions) {
			s.PID = child
			s.ProcessStart = procStart(child)
			s.Sessions = 0
		})
		done, err := a.repairLauncherArtifactFor(project, art, true)
		if err != nil || done.Version != "0.3.0" {
			t.Fatalf("new process with 0 sessions stayed deferred: %+v %v", done, err)
		}
	})

	t.Run("72h cap upgrades silent launcher across restarts", func(t *testing.T) {
		f, a, project, art, state := launcherUpgradeFixture(t, true)
		launcherTestSpeaks(t, 100*time.Millisecond, nil)
		if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
			t.Fatal(err)
		}
		var notes []string
		a.repairUnasked = func(u launcherUnasked) { notes = append(notes, u.Reason) }

		var deferred *launcherDeferredError
		if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
			t.Fatalf("pass 1 not deferred: %v", err)
		}
		path := filepath.Join(filepath.Dir(art.Path), launcherDeferredFile)
		var raw1 map[string]any
		if err := json.Unmarshal(launcherTestRead(t, path), &raw1); err != nil {
			t.Fatal(err)
		}
		if _, ok := raw1["first_since"]; !ok {
			t.Fatalf("pass 1 did not store first_since beside since: %v", raw1)
		}

		// 60 hours after first wait, launcher restarted (new PID): stays deferred,
		// but deadline is capped at 72h from first_since (~12h left, not 24h).
		first60 := time.Now().UTC().Add(-60 * time.Hour)
		raw1["at"] = time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339Nano)
		raw1["since"] = time.Now().UTC().Add(-25 * time.Hour).Format(time.RFC3339Nano)
		raw1["first_since"] = first60.Format(time.RFC3339Nano)
		if err := os.WriteFile(path, launcherManagedJSON(raw1), 0o600); err != nil {
			t.Fatal(err)
		}
		child1 := spawnSleeper(t)
		if err := os.WriteFile(filepath.Join(state, "pid"), []byte(strconv.Itoa(child1)), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
			t.Fatalf("at 60h with new PID was not deferred: %v", err)
		}
		if strings.Contains(launcherTestCommands(t, state), "--user restart ") {
			t.Fatal("restarted at 60h before 72h cap")
		}
		wantCap := first60.Add(72 * time.Hour)
		if deferred.until.Before(wantCap.Add(-time.Minute)) || deferred.until.After(wantCap.Add(time.Minute)) {
			t.Fatalf("60h deadline = %v, want ~%v (72h cap)", deferred.until, wantCap)
		}

		// 73 hours after first wait, another fresh PID (< 24h old): upgraded at the cap.
		var raw2 map[string]any
		if err := json.Unmarshal(launcherTestRead(t, path), &raw2); err != nil {
			t.Fatal(err)
		}
		raw2["at"] = time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339Nano)
		raw2["since"] = time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339Nano)
		raw2["first_since"] = time.Now().UTC().Add(-73 * time.Hour).Format(time.RFC3339Nano)
		if err := os.WriteFile(path, launcherManagedJSON(raw2), 0o600); err != nil {
			t.Fatal(err)
		}
		child2 := spawnSleeper(t)
		if err := os.WriteFile(filepath.Join(state, "pid"), []byte(strconv.Itoa(child2)), 0o600); err != nil {
			t.Fatal(err)
		}
		done, err := a.repairLauncherArtifactFor(project, art, true)
		if err != nil || done.Version != "0.3.0" || !strings.Contains(launcherTestCommands(t, state), "--user restart ") {
			t.Fatalf("73h cap did not upgrade fresh silent process: %+v %v", done, err)
		}
		if len(notes) != 1 {
			t.Fatalf("expected 1 unasked notice at 72h cap, got %d: %q", len(notes), notes)
		}
	})

	t.Run("record without first_since counts 72h from its own since", func(t *testing.T) {
		f, a, project, art, state := launcherUpgradeFixture(t, true)
		launcherTestSpeaks(t, 100*time.Millisecond, nil)
		if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(filepath.Dir(art.Path), launcherDeferredFile)
		// 60h old record for an earlier process, without first_since: ~12h left for new process.
		since60 := time.Now().UTC().Add(-60 * time.Hour)
		rec60 := fmt.Sprintf(`{"schema":1,"at":%q,"target":"old","sessions":-1,"why":"this version does not say how many","since":%q,"pid":%d,"process_start":%q}`+"\n",
			time.Now().UTC().Add(-10*time.Minute).Format(time.RFC3339Nano), since60.Format(time.RFC3339Nano), os.Getpid(), procStart(os.Getpid()))
		if err := os.WriteFile(path, []byte(rec60), 0o600); err != nil {
			t.Fatal(err)
		}
		child1 := spawnSleeper(t)
		if err := os.WriteFile(filepath.Join(state, "pid"), []byte(strconv.Itoa(child1)), 0o600); err != nil {
			t.Fatal(err)
		}
		var deferred *launcherDeferredError
		if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
			t.Fatalf("60h record without first_since not deferred: %v", err)
		}
		wantCap := since60.Add(72 * time.Hour)
		if deferred.until.Before(wantCap.Add(-time.Minute)) || deferred.until.After(wantCap.Add(time.Minute)) {
			t.Fatalf("60h record without first_since deadline = %v, want ~%v", deferred.until, wantCap)
		}

		// 73h old record for an earlier process, without first_since: overdue and upgraded.
		since73 := time.Now().UTC().Add(-73 * time.Hour)
		rec73 := fmt.Sprintf(`{"schema":1,"at":%q,"target":"old","sessions":-1,"why":"this version does not say how many","since":%q,"pid":%d,"process_start":%q}`+"\n",
			time.Now().UTC().Add(-10*time.Minute).Format(time.RFC3339Nano), since73.Format(time.RFC3339Nano), os.Getpid(), procStart(os.Getpid()))
		if err := os.WriteFile(path, []byte(rec73), 0o600); err != nil {
			t.Fatal(err)
		}
		child2 := spawnSleeper(t)
		if err := os.WriteFile(filepath.Join(state, "pid"), []byte(strconv.Itoa(child2)), 0o600); err != nil {
			t.Fatal(err)
		}
		done, err := a.repairLauncherArtifactFor(project, art, true)
		if err != nil || done.Version != "0.3.0" || !strings.Contains(launcherTestCommands(t, state), "--user restart ") {
			t.Fatalf("73h record without first_since did not upgrade: %+v %v", done, err)
		}
	})

	t.Run("clock set back never makes wait longer than 72h from now", func(t *testing.T) {
		f, a, project, art, state := launcherUpgradeFixture(t, true)
		launcherTestSpeaks(t, 100*time.Millisecond, nil)
		if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(filepath.Dir(art.Path), launcherDeferredFile)
		future := time.Now().UTC().Add(100 * time.Hour)
		// Future at/since/first_since (clock stepped back by 100h).
		rec := fmt.Sprintf(`{"schema":1,"at":%q,"target":"old","sessions":-1,"why":"this version does not say how many","since":%q,"first_since":%q,"pid":%d,"process_start":%q}`+"\n",
			future.Format(time.RFC3339Nano), future.Format(time.RFC3339Nano), future.Format(time.RFC3339Nano), os.Getpid(), procStart(os.Getpid()))
		if err := os.WriteFile(path, []byte(rec), 0o600); err != nil {
			t.Fatal(err)
		}
		child := spawnSleeper(t)
		if err := os.WriteFile(filepath.Join(state, "pid"), []byte(strconv.Itoa(child)), 0o600); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		var deferred *launcherDeferredError
		if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
			t.Fatalf("clock-back record not deferred: %v", err)
		}
		if deferred.until.After(now.Add(launcherUnknownLimit + time.Minute)) {
			t.Fatalf("deadline exceeded 24h after clock set back: %v", deferred.until)
		}
		var saved map[string]any
		if err := json.Unmarshal(launcherTestRead(t, path), &saved); err != nil {
			t.Fatal(err)
		}
		fsRaw, ok := saved["first_since"].(string)
		if !ok {
			t.Fatalf("first_since missing after clock set back: %v", saved)
		}
		fsTime, err := time.Parse(time.RFC3339Nano, fsRaw)
		if err != nil {
			t.Fatalf("parse first_since %q: %v", fsRaw, err)
		}
		if fsTime.After(time.Now().UTC().Add(time.Minute)) {
			t.Fatalf("first_since stayed in the future (%v), making 72h wait longer than 72h from now", fsTime)
		}
	})
}

// When a launcher stops or fails during the 40 s speak wait behind an overdue
// deferral, repair must not start it or emit an unasked restart notice.
func TestLauncherRepairDoesNotStartLauncherStoppedDuringSpeakWait(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pending  bool // come up during daemon-reload so wait happens right before restart
		toActive string
		toResult string
		toEnable string
	}{
		{"stopped behind reload wait", true, "inactive", "success", "enabled"},
		{"failed behind reload wait", true, "failed", "timeout", "enabled"},
		{"disabled and stopped behind reload wait", true, "inactive", "success", "disabled"},
		{"stopped behind initial wait", false, "inactive", "success", "enabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a, project, art, state := launcherUpgradeFixture(t, true)
			write := func(name, val string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(state, name), []byte(val), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write("enabled", "enabled")
			if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
				t.Fatal(err)
			}

			if tc.pending {
				// Leave a pending repair while the launcher is in auto-restart (activating),
				// then let it come up active during daemon-reload so mayRestart runs right
				// before restart with waited=false.
				write("active", "activating")
				launcherTestOnRestart(t, state, "fail-reload", "")
				if _, err := a.repairLauncherArtifactFor(project, art, true); err == nil {
					t.Fatal("fail-reload unexpectedly succeeded")
				}
				if err := os.Remove(filepath.Join(state, "fail-reload")); err != nil {
					t.Fatal(err)
				}
				launcherTestOnRestart(t, state, "on-reload", `printf active > "$state/active"`)
			}

			// Seed an overdue legacy deferral so automatic repair enters drain.wait.
			oldDefer := launcherDeferred{
				Schema:   1,
				At:       time.Now().UTC().Add(-launcherDeferral - time.Minute),
				Target:   "old",
				Sessions: -1,
				Why:      "this version does not say how many",
				Since:    time.Now().UTC().Add(-launcherUnknownLimit - time.Hour),
			}
			if err := os.WriteFile(filepath.Join(filepath.Dir(art.Path), launcherDeferredFile), launcherManagedJSON(oldDefer), 0o600); err != nil {
				t.Fatal(err)
			}

			waited := false
			launcherTestSpeaks(t, 100*time.Millisecond, func() {
				waited = true
				write("active", tc.toActive)
				write("result", tc.toResult)
				write("enabled", tc.toEnable)
				if tc.toResult == "timeout" {
					write("exec_code", "2")
					write("exec_status", "9")
				}
			})

			var unasked []launcherUnasked
			a.repairUnasked = func(u launcherUnasked) { unasked = append(unasked, u) }

			done, err := a.repairLauncherArtifactFor(project, art, true)
			if err != nil || done.Version != "0.3.0" {
				t.Fatalf("repair failed: %+v %v", done, err)
			}
			if !waited {
				t.Fatal("test did not enter drain.wait")
			}
			if strings.Contains(launcherTestCommands(t, state), "--user restart ") {
				t.Fatalf("started launcher that stopped during speak wait:\n%s", launcherTestCommands(t, state))
			}
			if got := string(launcherTestRead(t, filepath.Join(state, "active"))); got != "inactive" {
				t.Fatalf("launcher left %s, want inactive", got)
			}
			if len(unasked) != 0 {
				t.Fatalf("emitted unasked notice for stopped launcher: %+v", unasked)
			}
		})
	}
}
