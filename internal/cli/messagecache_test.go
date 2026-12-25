package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/platform"
)

// setMessageCacheWait gives the tests of a busy machine more time for the lock.
func setMessageCacheWait(t *testing.T, d time.Duration) {
	t.Helper()
	before := messageCacheWait
	t.Cleanup(func() { messageCacheWait = before })
	messageCacheWait = d
}

func holdMessageCache(t *testing.T, dir string) (release func()) {
	t.Helper()
	if err := cliFixtureMkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockPath(t.Context(), filepath.Join(dir, "messages.json.lock"))
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(unlock)
	t.Cleanup(release)
	return release
}

const messageCacheChild = "VECNET_TEST_MESSAGE_CACHE"

// TestMessageCacheProcess is one writer of TestRememberMessagesKeepsOtherWriters.
func TestMessageCacheProcess(t *testing.T) {
	dir, writer, ok := strings.Cut(os.Getenv(messageCacheChild), "|")
	if !ok {
		return
	}
	for i := range messageCacheEach {
		pair := map[string]string{fmt.Sprintf("msg_%s_%d", writer, i): "thr_X"}
		// Asked again after a busy lock or file: only a loss after success is an error.
		for (cache{dir: dir}).rememberMessages(t.Context(), pair) != nil {
			time.Sleep(time.Millisecond)
		}
	}
}

const messageCacheEach = 25

// Each vecnet process of a user adds to the same file, and none may drop what
// another one added, also while a reader keeps the file from being replaced.
func TestRememberMessagesKeepsOtherWriters(t *testing.T) {
	ch := cache{dir: filepath.Join(t.TempDir(), "cache")}
	if err := ch.rememberMessages(t.Context(), map[string]string{"msg_first": "thr_X"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	const writers = 4
	var wg sync.WaitGroup
	for w := range writers {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMessageCacheProcess$")
		cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%s|%d", messageCacheChild, ch.dir, w))
		wg.Go(func() {
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("writer %d: %v\n%s", w, err, out)
			}
		})
	}
	stop, reader := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(reader)
		for {
			if f, err := os.Open(filepath.Join(ch.dir, "messages.json")); err == nil {
				time.Sleep(5 * time.Millisecond)
				f.Close()
			}
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	wg.Wait()
	close(stop)
	<-reader
	m, err := ch.readJSON("messages.json")
	if want := writers*messageCacheEach + 1; err != nil || len(m) != want {
		t.Fatalf("%d of %d messages are cached: %v", len(m), want, err)
	}
}

func TestRememberMessagesWithBusyLock(t *testing.T) {
	ch := cache{dir: filepath.Join(t.TempDir(), "cache")}
	if err := ch.rememberMessages(t.Context(), map[string]string{"msg_a": "thr_a"}); err != nil {
		t.Fatal(err)
	}
	release := holdMessageCache(t, ch.dir)
	if err := ch.rememberMessages(t.Context(), map[string]string{"msg_b": "thr_b"}); !errors.Is(err, errCacheBusy) {
		t.Fatalf("a busy cache: %v", err)
	}
	// Longer than the test may take: only what is said below can end these.
	setMessageCacheWait(t, time.Hour)
	if err := ch.rememberMessages(t.Context(), map[string]string{"msg_a": "thr_a"}); err != nil {
		t.Fatalf("a message that is cached already needs no lock: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := ch.rememberMessages(ctx, map[string]string{"msg_b": "thr_b"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the caller's time is over: %v", err)
	}
	if _, ok := ch.threadOf("msg_b"); ok {
		t.Fatal("written without the lock")
	}
	release()
	if err := ch.rememberMessages(t.Context(), map[string]string{"msg_b": "thr_b"}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"msg_a": "thr_a", "msg_b": "thr_b"} {
		if thread, _ := ch.threadOf(id); thread != want {
			t.Errorf("%s: thread %q, want %q", id, thread, want)
		}
	}
}

// Some file systems have no locks at all. A cache there is written without one.
func TestRememberMessagesWhereLocksFail(t *testing.T) {
	calls := 0
	t.Cleanup(func() { tryCacheLock = platform.TryLock })
	tryCacheLock = func(*os.File) (bool, error) { calls++; return false, errors.New("no locks available") }
	setMessageCacheWait(t, time.Hour) // nothing to wait for
	ch := cache{dir: filepath.Join(t.TempDir(), "cache")}
	var errs bytes.Buffer
	a := &app{ctx: t.Context(), stderr: &errs}
	for i, id := range []string{"msg_a", "msg_b"} {
		a.rememberMessages(ch, map[string]string{id: "thr_" + id})
		if thread, _ := ch.threadOf(id); thread != "thr_"+id || errs.Len() != 0 || calls != i+1 {
			t.Fatalf("%s: thread %q after %d lock calls, stderr %q", id, thread, calls, errs.String())
		}
	}
	if m, _ := ch.readJSON("messages.json"); len(m) != 2 {
		t.Fatalf("cache = %v", m)
	}
}

// The end of the command ends the wait for the lock, not the write.
func TestRememberMessagesOfStoppedCommand(t *testing.T) {
	ch := cache{dir: filepath.Join(t.TempDir(), "cache")}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := ch.rememberMessages(ctx, map[string]string{"msg_a": "thr_a"}); err != nil {
		t.Fatalf("nobody holds the lock: %v", err)
	}
	if thread, _ := ch.threadOf("msg_a"); thread != "thr_a" {
		t.Fatalf("thread %q", thread)
	}
	setMessageCacheWait(t, time.Hour) // a stopped command must not use it
	holdMessageCache(t, ch.dir)
	if err := ch.rememberMessages(ctx, map[string]string{"msg_b": "thr_b"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("a busy cache: %v", err)
	}
}

// It does not end at the first look: another process holds the lock for a moment only.
func TestRememberMessagesOfStoppedCommandAsksAgain(t *testing.T) {
	calls := 0
	t.Cleanup(func() { tryCacheLock = platform.TryLock })
	tryCacheLock = func(f *os.File) (bool, error) {
		if calls++; calls == 1 {
			return false, nil
		}
		return platform.TryLock(f)
	}
	ch := cache{dir: filepath.Join(t.TempDir(), "cache")}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := ch.rememberMessages(ctx, map[string]string{"msg_a": "thr_a"}); err != nil || calls != 2 {
		t.Fatalf("after %d looks: %v", calls, err)
	}
	if thread, _ := ch.threadOf("msg_a"); thread != "thr_a" {
		t.Fatalf("thread %q", thread)
	}
}

// What another process adds while this one waits for the lock is kept.
func TestRememberMessagesReadsAgainUnderLock(t *testing.T) {
	setMessageCacheWait(t, time.Minute)
	ch := cache{dir: filepath.Join(t.TempDir(), "cache")}
	release := holdMessageCache(t, ch.dir)
	done := make(chan error, 1)
	go func() { done <- ch.rememberMessages(t.Context(), map[string]string{"msg_a": "thr_a"}) }()
	select {
	case err := <-done:
		t.Fatalf("the lock was not waited for: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := ch.writeJSON("messages.json", map[string]string{"msg_b": "thr_b"}); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if m, _ := ch.readJSON("messages.json"); len(m) != 2 {
		t.Fatalf("cache = %v", m)
	}
}

// A cache that stays busy costs the hook its reply shortcut, not the delivery.
func TestHookDeliversWithBusyMessageCache(t *testing.T) {
	env, path := hookFixture(t, func(w http.ResponseWriter, r *http.Request) {
		hookPage(w, []envelope.Event{hookEvent(1, "shown anyway")}, "e1.1")
	})
	seedHook(t, path, "e1.0")
	dir, err := cacheDir(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	holdMessageCache(t, dir)
	out, _ := runHookStdin(t, env, `{"hook_event_name":"UserPromptSubmit","session_id":"s"}`, "hook", "--profile", "p", "--event", "user-prompt")
	if !strings.Contains(out, "shown anyway") {
		t.Fatalf("stdout = %q", out)
	}
	if s := readHookState(t, path); s.PollCursor != "e1.1" || len(s.Shown) != 1 {
		t.Fatalf("state = %+v", s)
	}
	if _, err := os.Stat(filepath.Join(dir, "messages.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("written without the lock: %v", err)
	}
}

func TestWatchGoesOnWithBusyMessageCache(t *testing.T) {
	for reader, read := range batchReaders {
		t.Run(reader, func(t *testing.T) {
			setMessageCacheWait(t, time.Millisecond)
			h := newBatchHub(t, `[]`, hookEvent(1, "one"), hookEvent(2, "two"))
			out, errs := new(hookWatchOutput), new(hookWatchOutput)
			w := h.watcher(out, errs)
			w.ch = cache{dir: filepath.Join(t.TempDir(), "cache")}
			holdMessageCache(t, w.ch.dir)
			if err := read(w); err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(out.String(), " delivery "); got != 2 {
				t.Fatalf("%d of 2 deliveries printed", got)
			}
			if got := errs.String(); !strings.Contains(got, "warning: message cache: ") || !strings.Contains(got, "--thread") {
				t.Fatalf("stderr = %q", got)
			}
		})
	}
}

// stopOutput stops the watch as soon as text is out.
type stopOutput struct {
	hookWatchOutput
	text string
	stop func()
}

func (o *stopOutput) Write(p []byte) (int, error) {
	n, err := o.hookWatchOutput.Write(p)
	if strings.Contains(string(p), o.text) {
		o.stop()
	}
	return n, err
}

// A reader often stops the watch when it sees the line, and then replies to it.
func TestReplyAfterWatchStoppedAtItsLine(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(fmt.Sprintf("busy=%t", busy), func(t *testing.T) {
			f := newDisplayFixture(t)
			getenv := func(k string) string { return f.env[k] }
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			lines := 1
			if busy { // the stop comes while the watch waits for the cache, before the line
				lines = 0
				t.Cleanup(func() { tryCacheLock = platform.TryLock })
				tryCacheLock = func(*os.File) (bool, error) { cancel(); return false, nil }
			}
			out, errs := &stopOutput{text: "live delivery", stop: cancel}, new(hookWatchOutput)
			done := make(chan int, 1)
			go func() {
				done <- RunContext(ctx, []string{"watch", "--for-monitor", "--since", "e1.0"}, strings.NewReader(""), out, errs, getenv)
			}()
			select {
			case stream := <-f.open:
				stream.frames <- []envelope.Event{hookSchemaEvent("live delivery")}
			case code := <-done:
				t.Fatalf("exit %d: %s", code, errs.String())
			}
			if code := <-done; code != 0 || strings.Count(out.String(), "live delivery") != lines || errs.String() != "" {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, out.String(), errs.String())
			}
			if s := readHookState(t, f.path); len(s.Displayed) != lines {
				t.Fatalf("displayed = %q", s.Displayed)
			}
			if busy {
				return
			}
			var reply, replyErrs bytes.Buffer
			if code := RunContext(t.Context(), []string{"--net", "p", "reply", "msg_01ARZ3NDEKTSV4RRFFQ69G5FAV", "answer", "--hold"}, strings.NewReader(""), &reply, &replyErrs, getenv); code != 0 || !strings.Contains(reply.String(), "msg_reply") {
				t.Fatalf("reply: exit %d, stdout %q, stderr %q", code, reply.String(), replyErrs.String())
			}
		})
	}
}
