package cli_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/cli"
	"github.com/XertroV/vecnet/internal/testhub"
)

// startWatch runs the public CLI until stop or test cleanup, and verifies
// cancellation closes the watch cleanly before its test hub is shut down.
func startWatch(t *testing.T, u *user, args ...string) (*syncBuffer, func()) {
	t.Helper()
	// A safety bound only; tests stop the watch themselves. It must outlast
	// every positive waitLine, which can follow other setup in the same test.
	ctx, cancel := context.WithTimeout(context.Background(), 2*watchLineDeadline)
	var out, errb syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- cli.RunContext(ctx, args, strings.NewReader(""), &out, &errb, u.getenv)
	}()
	stopped := false
	stop := func() {
		t.Helper()
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case code := <-done:
			if code != 0 {
				t.Errorf("watch exit = %d; stderr: %s", code, errb.String())
			}
		case <-time.After(5 * time.Second):
			t.Error("watch did not stop after cancellation")
		}
	}
	t.Cleanup(stop)
	return &out, stop
}

// monitorOutput serves a wire-format delivery and a directory with a fixed
// peer id so assertions cover the exact monitor columns through the CLI.
func monitorOutput(t *testing.T, name, text string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/peers/me":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"kind":"peer","peer_id":"peer_watch"}`)
		case "/v1/peers":
			w.Header().Set("Content-Type", "application/json")
			peers := []map[string]string{}
			if name != "" {
				peers = append(peers, map[string]string{"peer_id": "peer_X", "name": name})
			}
			json.NewEncoder(w).Encode(map[string]any{"peers": peers})
		case "/v1/events":
			w.Header().Set("Content-Type", "text/event-stream")
			ev := map[string]any{
				"cursor": "e1.1", "type": "delivery",
				"data": map[string]any{"delivery_id": "dly_X", "message": map[string]any{
					"message_id": "msg_X", "thread_id": "thr_X", "sender": "peer_X",
					"content": map[string]string{"text": text},
				}},
			}
			if r.Header.Get("Accept") != "text/event-stream" {
				w.Header().Set("Content-Type", "application/json")
				events := []any{}
				if r.URL.Query().Get("after") == "" {
					events = append(events, ev)
				}
				json.NewEncoder(w).Encode(map[string]any{"events": events, "next_cursor": "e1.1"})
				return
			}
			raw, _ := json.Marshal(ev)
			fmt.Fprintf(w, "id: e1.1\nevent: delivery\ndata: %s\n\n", raw)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	u := profileUser(t, srv.URL, "vn_peer_test")
	out, stop := startWatch(t, u, "watch", "--for-monitor")
	line := waitLine(t, out, regexp.MustCompile(`^e1\.1 delivery `), watchLineDeadline)
	stop()
	if got := nonEmptyLines(out.String()); len(got) != 1 {
		t.Fatalf("monitor lines = %q, want one event and no header", got)
	}
	return line
}

func TestMonitorLineNamePrefix(t *testing.T) {
	for _, tc := range []struct {
		label, name, want string
	}{
		{"known", "Max", "Max: hello"},
		{"unknown", "", "hello"},
		{"hostile", "\x1b\nMax Name " + strings.Repeat("界", 100), "__Max_Name_" + strings.Repeat("界", 21) + ": hello"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			got := monitorOutput(t, tc.name, "hello")
			if want := "e1.1 delivery thr_X peer_X " + tc.want; got != want {
				t.Fatalf("monitor line = %q, want %q", got, want)
			}
		})
	}
}

func TestMonitorLineStaysOneLineWholeText(t *testing.T) {
	text := "hi\r\n\x1b[2K\t\u2028\u2029\x7f\u009b" + strings.Repeat("é", 500)
	got := monitorOutput(t, "Max", text)
	const columns = "e1.1 delivery thr_X peer_X "
	if !strings.HasPrefix(got, columns) {
		t.Fatalf("monitor columns changed: %q", got)
	}
	excerpt := strings.TrimPrefix(got, columns)
	if strings.ContainsAny(excerpt, "\r\n\x1b\u2028\u2029\x7f\u009b") {
		t.Fatalf("unsafe monitor text: %q", excerpt)
	}
	// Issue #108: the whole message is printed; nothing is silently cut.
	want := "Max: hi  [2K     " + strings.Repeat("é", 500)
	if excerpt != want {
		t.Fatalf("monitor text = %q, want %q", excerpt, want)
	}
}

func TestInboxHeaderAndFrom(t *testing.T) {
	env := testhub.Start(t)
	aID, aSec := env.NewPeer("session", "Max")
	bID, bSec := env.NewPeer("session", "Watcher")
	a := profileUser(t, env.URL, aSec)
	b := profileUser(t, env.URL, bSec)
	sent := a.send(bID, "hello", "--hold")
	out, stop := startWatch(t, b, "watch")
	line := waitLine(t, out, regexp.MustCompile(` delivery .* hello$`), watchLineDeadline)
	stop()
	const header = "CURSOR TYPE THREAD FROM MSG DELIVERY TEXT"
	if lines := nonEmptyLines(out.String()); len(lines) < 2 || lines[0] != header || strings.Count(out.String(), header) != 1 {
		t.Fatalf("watch must start with one header: %q", out.String())
	}
	if want := "Max(" + aID + ")"; !strings.Contains(line, " "+want+" ") {
		t.Fatalf("watch FROM lacks %q: %q", want, line)
	}

	for _, tc := range []struct {
		label string
		u     *user
		from  string
	}{
		{"cached", b, "Max(" + aID + ")"},
		// No cached directory: the delivery's own sender_info names it.
		{"uncached", profileUser(t, env.URL, bSec), "Max(" + aID + ")"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			got := tc.u.mustRun("inbox")
			lines := nonEmptyLines(got)
			if len(lines) != 2 || lines[0] != header || strings.Count(got, header) != 1 {
				t.Fatalf("inbox = %q, want header and one event", got)
			}
			fields := strings.Fields(lines[1])
			if len(fields) != 7 || fields[3] != tc.from || fields[4] != sent.MessageID || fields[6] != "hello" {
				t.Fatalf("inbox fields = %q, want FROM %s and original message", fields, tc.from)
			}
			if evs := tc.u.inboxJSON(); len(evs) != 1 || evs[0].Data.Message.Sender != aID {
				t.Fatalf("inbox JSON changed: %+v", evs)
			}
		})
	}
	b.mustRun("inbox", "--ack")
	if got := b.mustRun("inbox"); got != header+"\n" {
		t.Fatalf("empty inbox = %q, want header only", got)
	}
	env.NewPeer("session", "Directory change")
	lines := nonEmptyLines(b.mustRun("inbox"))
	if len(lines) != 2 || !strings.HasSuffix(lines[1], " directory_updated - - - - -") {
		t.Fatalf("empty human fields must keep dashes: %q", lines)
	}
}

func TestWatchRefreshesNamesOnDirectoryUpdated(t *testing.T) {
	for _, deliveriesOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("deliveries-only=%t", deliveriesOnly), func(t *testing.T) {
			env := testhub.Start(t)
			aID, aSec := env.NewPeer("session", "Watcher")
			_, bSec := env.NewPeer("session", "Before")
			a := profileUser(t, env.URL, aSec)
			b := profileUser(t, env.URL, bSec)
			args := []string{"watch", "--for-monitor"}
			if deliveriesOnly {
				args = append(args, "--deliveries-only")
			}
			out, stop := startWatch(t, a, args...)
			b.send(aID, "ready", "--hold")
			waitLine(t, out, regexp.MustCompile(` Before: ready$`), watchLineDeadline)

			// Enrolment emits directory_updated to the already running watch.
			// The next sender did not exist in its initial directory fetch.
			cID, cSec := env.NewPeer("session", "New Name")
			c := profileUser(t, env.URL, cSec)
			sent := c.send(aID, "after refresh", "--hold")
			line := waitLine(t, out, regexp.MustCompile(` delivery `+regexp.QuoteMeta(sent.ThreadID)+` `), watchLineDeadline)
			if want := " " + cID + " New_Name: after refresh"; !strings.HasSuffix(line, want) {
				t.Fatalf("directory update did not refresh name: %q, want suffix %q", line, want)
			}
			// The delivery names its sender itself, so the fetch can follow it.
			for end := time.Now().Add(watchLineDeadline); !strings.Contains(a.mustRun("inbox"), "New_Name("+cID+")") && time.Now().Before(end); {
				time.Sleep(10 * time.Millisecond)
			}
			stop()
			if got := a.mustRun("inbox"); !strings.Contains(got, "New_Name("+cID+")") {
				t.Fatalf("refreshed name was not persisted for inbox: %q", got)
			}
			if deliveriesOnly && strings.Contains(out.String(), "directory_updated") {
				t.Fatalf("--deliveries-only printed a directory update: %q", out.String())
			}
		})
	}
}

func TestPeerNameFetchFailureKeepsWatching(t *testing.T) {
	for _, mode := range []string{"startup", "refresh-http", "refresh-json"} {
		t.Run(mode, func(t *testing.T) {
			env := testhub.Start(t)
			aID, aSec := env.NewPeer("session", "Watcher")
			_, bSec := env.NewPeer("session", "Max")
			target, err := url.Parse(env.URL)
			if err != nil {
				t.Fatal(err)
			}
			proxy := httputil.NewSingleHostReverseProxy(target)
			var fail, fetches atomic.Int32
			if mode == "startup" {
				fail.Store(1)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/peers" {
					fetches.Add(1)
					switch fail.Load() {
					case 1:
						http.Error(w, "directory unavailable", http.StatusServiceUnavailable)
						return
					case 2:
						fmt.Fprint(w, `{"peers":[`)
						return
					}
				}
				proxy.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
			a := profileUser(t, srv.URL, aSec)
			b := profileUser(t, env.URL, bSec)
			out, stop := startWatch(t, a, "watch", "--for-monitor", "--deliveries-only")
			b.send(aID, "ready", "--hold")
			waitLine(t, out, regexp.MustCompile(` ready$`), watchLineDeadline)
			initialFetches := fetches.Load()
			if initialFetches == 0 {
				t.Fatal("watch did not fetch the initial directory")
			}
			fail.Store(1)
			if mode == "refresh-json" {
				fail.Store(2)
			}
			env.NewPeer("session", "Trigger directory update")
			sent := b.send(aID, "still watching", "--hold")
			line := waitLine(t, out, regexp.MustCompile(` delivery `+regexp.QuoteMeta(sent.ThreadID)+` `), watchLineDeadline)
			// The fetch follows the batch, so it can come after the line.
			for end := time.Now().Add(watchLineDeadline); fetches.Load() <= initialFetches; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("directory update did not retry fetch: still %d", initialFetches)
				}
			}
			// Even when the startup fetch failed, the delivery's sender_info
			// names the sender: no directory lookup is needed (PROTOCOL §14).
			want := " Max: still watching"
			if !strings.HasSuffix(line, want) {
				t.Fatalf("fetch failure lost previous name: %q, want suffix %q", line, want)
			}
			stop()
			beforeInbox := fetches.Load()
			if got := a.mustRun("inbox"); mode != "startup" && !strings.Contains(got, "Max(") {
				t.Fatalf("fetch failure lost persisted name: %q", got)
			}
			if fetches.Load() != beforeInbox {
				t.Fatal("inbox fetched the directory instead of using cached names")
			}
			if mode != "startup" {
				// A new watch retains persisted names when its startup fetch fails.
				restarted, stopAgain := startWatch(t, a, "watch", "--for-monitor")
				waitLine(t, restarted, regexp.MustCompile(` Max: ready$`), watchLineDeadline)
				stopAgain()
			}
		})
	}
}

func TestHelpExplainsAddressingAndWatchAck(t *testing.T) {
	out := newUser(t).mustRun("help")
	for _, want := range []string{"recipients are peer ids", "names are refused", "does not ack", "--auto-ack", "vecnet ack <cursor>", "avoid replaying"} {
		if !strings.Contains(out, want) {
			t.Errorf("help lacks %q", want)
		}
	}
}

func TestWatchJSONUnchanged(t *testing.T) {
	env := testhub.Start(t)
	aID, aSec := env.NewPeer("session", "Max")
	bID, bSec := env.NewPeer("session", "Watcher")
	a := profileUser(t, env.URL, aSec)
	b := profileUser(t, env.URL, bSec)
	const text = "hello\n\x1b[2K界"
	sent := a.send(bID, text, "--hold")
	// Global --json wins over --for-monitor and retains the original event.
	out, stop := startWatch(t, b, "--json", "watch", "--for-monitor")
	line := waitLine(t, out, regexp.MustCompile(`"type":"delivery"`), watchLineDeadline)
	stop()
	var ev inboxEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Cursor == "" || ev.Data.Message.MessageID != sent.MessageID || ev.Data.Message.Sender != aID || ev.Data.Message.Content.Text != text {
		t.Fatalf("watch JSON changed the event: %s", line)
	}
	for _, line := range nonEmptyLines(out.String()) {
		if !json.Valid([]byte(line)) {
			t.Fatalf("watch JSON contains a header or non-JSON line: %q", line)
		}
	}
}

func TestWatchPlainIgnoresShownState(t *testing.T) {
	for _, args := range [][]string{{"watch"}, {"--json", "watch", "--for-monitor"}} {
		t.Run(strings.Join(args, "-"), func(t *testing.T) {
			env := testhub.Start(t)
			_, senderSecret := env.NewPeer("session", "Sender")
			recipient, secret := env.NewPeer("session", "Watcher")
			sender := profileUser(t, env.URL, senderSecret)
			u := profileUser(t, env.URL, secret)
			u.env["XDG_CONFIG_HOME"] = filepath.Join(filepath.Dir(u.conf), "xdg")
			sent := sender.send(recipient, "already shown", "--hold")
			path := filepath.Join(filepath.Dir(u.conf), "state", "p.json")
			if err := cliFixtureMkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(map[string]any{"shown": []string{sent.Deliveries[0].DeliveryID}})
			if err := cliFixtureWriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			out, stop := startWatch(t, u, args...)
			waitLine(t, out, regexp.MustCompile(regexp.QuoteMeta(sent.MessageID)), watchLineDeadline)
			stop()
			got, err := os.ReadFile(path)
			if err != nil || string(got) != string(raw) {
				t.Fatalf("plain/JSON watch modified shown state: %s, %v", got, err)
			}
		})
	}
}

// Foreign state cannot authorize output or suppress a correctly scoped live
// delivery. Only explicit trusted repair permits the retained event to resume.
func TestWatchMismatchedStateDefersUntilRepair(t *testing.T) {
	ev := map[string]any{
		"cursor": "e1.1", "type": "delivery",
		"data": map[string]any{"delivery_id": "dly_X", "message": map[string]any{
			"message_id": "msg_X", "thread_id": "thr_X", "sender": "peer_X",
			"content": map[string]string{"text": "live for the new identity"},
		}},
	}
	blocked := make(chan struct{}, 1)
	resumes := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/peers/me":
			fmt.Fprint(w, `{"kind":"peer","peer_id":"peer_A"}`)
		case r.URL.Path == "/v1/peers":
			fmt.Fprint(w, `{"peers":[]}`)
		case r.URL.Path == "/v1/events" && r.Header.Get("Accept") != "text/event-stream":
			fmt.Fprint(w, `{"events":[],"next_cursor":"e1.0"}`)
		case r.URL.Path == "/v1/events":
			resumes <- r.Header.Get("Last-Event-ID")
			defer func() {
				select {
				case blocked <- struct{}{}:
				default:
				}
			}()
			w.Header().Set("Content-Type", "text/event-stream")
			raw, _ := json.Marshal(ev)
			fmt.Fprintf(w, "id: e1.1\nevent: delivery\ndata: %s\n\n", raw)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	u := profileUser(t, srv.URL, "vn_peer_test")
	state := filepath.Join(filepath.Dir(u.conf), "state", "p.json")
	if err := cliFixtureMkdirAll(filepath.Dir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	stale := `{"hub":"http://other-hub.example","caller":"peer_OTHER","cred":"0123456789abcdef","poll_cursor":"e9.9","shown":["dly_X"],"displayed":["dly_X"]}`
	if err := cliFixtureWriteFile(state, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	out, stop := startWatch(t, u, "watch", "--for-monitor")
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("foreign state did not defer and close transport")
	}
	if strings.Contains(out.String(), "live for the new identity") {
		t.Fatal("foreign proof authorized monitor output")
	}
	if raw, err := os.ReadFile(state); err != nil || string(raw) != stale {
		t.Fatal("monitor automatically overwrote foreign proof/cursor")
	}
	if first := <-resumes; first != "" {
		t.Fatalf("first stream unexpectedly resumed from %q", first)
	}
	select {
	case <-resumes:
		t.Fatal("monitor advanced transport past foreign state")
	default:
	}
	// This explicit fixture repair is trusted; the monitor must not do it.
	// Atomic replacement leaves every reader a complete state object.
	repaired, err := json.Marshal(map[string]any{"hub": srv.URL, "caller": "peer_A", "shown": []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(state+".repair", repaired, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(state+".repair", state); err != nil {
		t.Fatal(err)
	}
	waitLine(t, out, regexp.MustCompile(`live for the new identity$`), watchLineDeadline)
	stop()
	raw, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil || got["caller"] != "peer_A" || got["poll_cursor"] != nil || len(got["displayed"].([]any)) != 1 {
		t.Fatalf("watch did not retain the trusted repaired identity: %s", raw)
	}
	if strings.Count(out.String(), "live for the new identity") != 1 {
		t.Fatal("trusted repair skipped or duplicated the retained delivery")
	}
	proof, ok := got["displayed"].([]any)
	if !ok || len(proof) != 1 || proof[0] != "dly_X" {
		t.Fatal("trusted repair lost exact successful display proof")
	}
}

// A real hub spills a send above 4096 UTF-8 bytes (§2.2 step 6): the
// delivery's content.text is a preview with truncated true and the whole
// text is the spill blob. The monitor line marks the cut and names that
// blob, and the named blob is exactly the message's full text, fetchable
// with the watcher's own profile through `blob get` (issue #108 review).
func TestWatchMarksSpilledDelivery(t *testing.T) {
	env := testhub.Start(t)
	aID, aSec := env.NewPeer("session", "Watcher")
	_, bSec := env.NewPeer("session", "Spiller")
	a := profileUser(t, env.URL, aSec)
	b := profileUser(t, env.URL, bSec)
	out, stop := startWatch(t, a, "watch", "--for-monitor")
	full := strings.Repeat("a", 5000)
	sent := b.send(aID, full, "--hold")
	sum := sha256.Sum256([]byte(full))
	sha := hex.EncodeToString(sum[:])
	marker := fmt.Sprintf(" …[+%d bytes; full text: blob get %s]", len(full)-4096, sha)
	line := waitLine(t, out, regexp.MustCompile(regexp.QuoteMeta(marker)+`$`), watchLineDeadline)
	stop()
	if !strings.Contains(line, sent.ThreadID) || !strings.Contains(line, full[:4096]) {
		t.Fatalf("spilled monitor line lacks the thread or the whole preview: %.120q…", line)
	}
	// The reference the marker names is the full text, readable with the
	// same profile that runs the monitor.
	path := filepath.Join(t.TempDir(), "full.md")
	a.mustRun("blob", "get", sha, "--out", path)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != full {
		t.Fatalf("blob %s holds %d bytes, want the message's %d-byte full text", sha, len(got), len(full))
	}
}
