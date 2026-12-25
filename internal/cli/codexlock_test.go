package cli

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
)

func codexAuthorityTestPath(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "codex", "bindings.json")
	if err := cliFixtureMkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// refusedLock fails when the lock can be taken now.
func refusedLock(t *testing.T, what string, take func(context.Context) (func(), error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	unlock, err := take(ctx)
	if err == nil {
		unlock()
	}
	if !errors.Is(err, errStateBusy) {
		t.Fatalf("%s: %v, want a busy lock", what, err)
	}
}

func TestCodexAuthorityLockModes(t *testing.T) {
	path := codexAuthorityTestPath(t)
	hook := func(ctx context.Context) (func(), error) { return lockCodexAuthority(ctx, path, lockShared) }
	owner := func(ctx context.Context) (func(), error) { return lockCodexAuthority(ctx, path, lockPath) }
	older := func(ctx context.Context) (func(), error) { return lockPath(ctx, path+".lock") }
	take := func(what string, lock func(context.Context) (func(), error)) func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		unlock, err := lock(ctx)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		return unlock
	}
	first := take("a hook", hook)
	second := take("a hook beside another", hook)
	refusedLock(t, "a binding change while hooks run", owner)
	refusedLock(t, "an older vecnet while hooks run", older)
	first()
	refusedLock(t, "a binding change while one hook runs", owner)
	second()
	for what, lock := range map[string]func(context.Context) (func(), error){"a binding change": owner, "an older vecnet": older} {
		unlock := take(what, lock)
		refusedLock(t, "a hook during "+what, hook)
		refusedLock(t, "a binding change during "+what, owner)
		refusedLock(t, "an older vecnet during "+what, older)
		unlock()
	}
	take("a hook at the end", hook)()
}

// Hooks that overlap without a gap would keep a binding change out for ever, so
// one that waits is let in before the hooks that come later.
func TestCodexAuthorityWaiterGoesBeforeLaterHooks(t *testing.T) {
	path := codexAuthorityTestPath(t)
	running, err := lockCodexAuthority(t.Context(), path, lockShared)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	waiting := &codexReportLockContext{Context: ctx, contended: make(chan struct{})}
	type result struct {
		unlock func()
		err    error
	}
	got := make(chan result, 1)
	go func() {
		unlock, err := lockCodexAuthority(waiting, path, lockPath)
		got <- result{unlock, err}
	}()
	<-waiting.contended
	later := func(ctx context.Context) (func(), error) { return lockCodexAuthority(ctx, path, lockShared) }
	refusedLock(t, "a hook that came later", later)
	running()
	r := <-got
	if r.err != nil {
		t.Fatal(r.err)
	}
	refusedLock(t, "a hook during the change", later)
	r.unlock()
	unlock, err := later(ctx)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

// The gate only decides who is first, so a directory that takes no new file
// does not stop the hooks.
func TestCodexAuthorityLockWithoutGate(t *testing.T) {
	path := codexAuthorityTestPath(t)
	if err := cliFixtureWriteFile(path+".lock", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	readOnlyDir(t, filepath.Dir(path))
	unlock, err := lockCodexAuthority(t.Context(), path, lockShared)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	refusedLock(t, "a binding change while a hook runs", func(ctx context.Context) (func(), error) { return lockCodexAuthority(ctx, path, lockPath) })
}

// Every command that uses the bindings lock waits for the gate, for a running
// hook and for an older vecnet that knows no gate.
func TestCodexAuthorityUsersWait(t *testing.T) {
	codex := func(f *bindFixture, input string, args ...string) func(context.Context) {
		return func(ctx context.Context) { _, _ = reportRunContext(ctx, f, input, args) }
	}
	vecnet := func(f *bindFixture, input string, args ...string) func(context.Context) {
		return func(ctx context.Context) {
			var out, errs bytes.Buffer
			RunContext(ctx, args, strings.NewReader(input), &out, &errs, func(k string) string { return f.env[k] })
		}
	}
	users := map[string]func(f *bindFixture, owner []string) func(context.Context){
		"bind": func(f *bindFixture, _ []string) func(context.Context) {
			return codex(f, "", "--net", "q", "bind", "--thread", bindT2)
		},
		"unbind": func(f *bindFixture, _ []string) func(context.Context) { return codex(f, "", "--net", "p", "unbind") },
		"report-status": func(f *bindFixture, owner []string) func(context.Context) {
			return codex(f, validCodexReport, append([]string{"report-status"}, owner...)...)
		},
		"verify": func(f *bindFixture, owner []string) func(context.Context) {
			return codex(f, "", append([]string{"verify"}, owner...)...)
		},
		"guard": func(f *bindFixture, _ []string) func(context.Context) {
			return codex(f, "", append([]string{"guard"}, f.guardFlags("send1")...)...)
		},
		"settle": func(f *bindFixture, _ []string) func(context.Context) {
			return codex(f, "", append([]string{"settle", "--outcome", "accepted"}, f.guardFlags("send1")...)...)
		},
		"enrollment": func(f *bindFixture, _ []string) func(context.Context) {
			return func(ctx context.Context) {
				a := &app{ctx: ctx, getenv: func(k string) string { return f.env[k] }}
				_ = a.checkCodexEnrollmentOptOut(f.env["VECNET_CONFIG"], "p", "")
			}
		},
		"app-server hook": func(f *bindFixture, owner []string) func(context.Context) {
			return vecnet(f, "", append([]string{"hook", "--profile", "p", "--event", "app-server"}, owner...)...)
		},
		"hook rebind": func(f *bindFixture, _ []string) func(context.Context) {
			return vecnet(f, "", "hook", "rebind", "--profile", "q")
		},
		"hook": func(f *bindFixture, _ []string) func(context.Context) {
			return vecnet(f, sessionStdin("S1"), "hook", "--profile", "q", "--event", "user-prompt")
		},
	}
	for holder, hold := range map[string]func(string) (func(), error){
		"gate":            func(path string) (func(), error) { return lockPath(t.Context(), path+".lock.gate") },
		"running hook":    func(path string) (func(), error) { return lockCodexAuthority(t.Context(), path, lockShared) },
		"an older vecnet": func(path string) (func(), error) { return lockPath(t.Context(), path+".lock") },
	} {
		t.Run(holder, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			done := map[string]chan struct{}{}
			var starts, releases []func()
			for name, use := range users {
				if name == "hook" && holder == "running hook" {
					continue // these two run together
				}
				f := newBindFixture(t)
				delete(f.env, "VECNET_PROFILE")
				f.bind("p", bindT1)
				unlock, err := hold(f.path)
				if err != nil {
					t.Fatal(err)
				}
				releases = append(releases, sync.OnceFunc(unlock))
				t.Cleanup(releases[len(releases)-1])
				run := use(f, []string{"--thread", bindT1, "--codex-home", f.home, "--expect-generation", bindValue[string](t, f.entries()[0], "generation"), "--expect-hub", f.hub, "--expect-caller", "peer_A"})
				ended := make(chan struct{})
				done[name] = ended
				starts = append(starts, func() { defer close(ended); run(ctx) })
			}
			began := time.Now()
			for _, start := range starts { // together: some wait for a few seconds only
				go start()
			}
			time.Sleep(500 * time.Millisecond)
			slow := time.Since(began) > 2*time.Second // their own time may be over
			for name, ended := range done {
				select {
				case <-ended:
					if !slow {
						t.Errorf("%s did not wait", name)
					}
				default:
				}
			}
			for _, release := range releases {
				release()
			}
			for name, ended := range done {
				select {
				case <-ended:
				case <-ctx.Done():
					t.Fatalf("%s still waits", name)
				}
			}
		})
	}
}

// Hooks of different profiles are in their network calls at the same time.
func TestHooksOfDifferentProfilesRunTogether(t *testing.T) {
	profiles := []string{"p", "q"}
	var mu sync.Mutex
	polling, all := 0, make(chan struct{})
	env, path := hookFixture(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if polling++; polling == len(profiles) {
			close(all)
		}
		mu.Unlock()
		select {
		case <-all:
		case <-time.After(5 * time.Second):
			t.Error("a hook waited for another profile's")
		}
		hookPage(w, []envelope.Event{hookEvent(1, "for each profile")}, "e1.1")
	})
	delete(env, "VECNET_PROFILE")
	var wg sync.WaitGroup
	for _, profile := range profiles {
		seedHook(t, filepath.Join(filepath.Dir(path), profile+".json"), "e1.0")
		wg.Go(func() {
			var out, errs bytes.Buffer
			code := RunContext(t.Context(), []string{"hook", "--profile", profile, "--event", "user-prompt"}, strings.NewReader(""), &out, &errs, func(k string) string { return env[k] })
			if code != 0 || !strings.Contains(out.String(), "for each profile") {
				t.Errorf("profile %s: exit %d, stdout %q, stderr %q", profile, code, out.String(), errs.String())
			}
		})
	}
	wg.Wait()
	for _, profile := range profiles {
		if s := readHookState(t, filepath.Join(filepath.Dir(path), profile+".json")); s.PollCursor != "e1.1" || len(s.Displayed) != 1 {
			t.Errorf("profile %s: state %+v", profile, s)
		}
	}
}

// Two hooks of one profile overlap as well now; its state lock keeps a message
// from being shown twice.
func TestHooksOfOneProfileShowAMessageOnce(t *testing.T) {
	env, path := hookFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("after") == "e1.0" {
			hookPage(w, []envelope.Event{hookEvent(1, "shown once")}, "e1.1")
			return
		}
		hookPage(w, nil, "e1.1")
	})
	seedHook(t, path, "e1.0")
	const hooks = 4
	outs := make([]bytes.Buffer, hooks)
	var wg sync.WaitGroup
	for i := range hooks {
		wg.Go(func() {
			var errs bytes.Buffer
			RunContext(t.Context(), []string{"hook", "--profile", "p", "--event", "user-prompt"}, strings.NewReader(""), &outs[i], &errs, func(k string) string { return env[k] })
		})
	}
	wg.Wait()
	shown := 0
	for i := range outs {
		shown += strings.Count(outs[i].String(), "shown once")
	}
	if shown != 1 {
		t.Fatalf("the message was shown %d times", shown)
	}
}
