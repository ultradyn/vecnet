package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/eventlog"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/store"
)

// stuckWriter is a ResponseWriter whose Write blocks until a write deadline
// in the past is set, like a TCP connection whose peer stopped reading.
type stuckWriter struct {
	hdr       http.Header
	mu        sync.Mutex
	unblock   chan struct{}
	unblocked bool
	writes    int
}

func newStuckWriter() *stuckWriter {
	return &stuckWriter{hdr: http.Header{}, unblock: make(chan struct{})}
}

func (w *stuckWriter) Header() http.Header { return w.hdr }
func (w *stuckWriter) WriteHeader(int)     {}
func (w *stuckWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.writes++
	w.mu.Unlock()
	<-w.unblock
	return 0, errors.New("write deadline exceeded")
}
func (w *stuckWriter) Flush() {}
func (w *stuckWriter) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !t.IsZero() && !t.After(time.Now()) && !w.unblocked {
		w.unblocked = true
		close(w.unblock)
	}
	return nil
}

// TestSSEDropsStuckConsumer pins Review Focus 4 at the writer: frames queue
// while the connection is stuck, a full queue that makes no room for the
// stall timeout turns into a refusal (the handler then drops the connection)
// and close unblocks the stuck write so the handler goroutine can exit.
func TestSSEDropsStuckConsumer(t *testing.T) {
	const stall = 50 * time.Millisecond
	ctx := context.Background()
	w := newStuckWriter()
	c := startSSE(w, stall)
	if got := w.hdr.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("Content-Type = %q", got)
	}
	refused := make(chan int, 1)
	start := time.Now()
	go func() {
		for i := 0; i < 10*sseBuffer; i++ {
			if !c.send(ctx, []byte("data: x\n\n")) {
				refused <- i
				return
			}
		}
		refused <- -1
	}()
	select {
	case i := <-refused:
		if i < 0 || i > sseBuffer+1 {
			t.Fatalf("send refused at frame %d, want once the %d-frame buffer is full", i, sseBuffer)
		}
		if took := time.Since(start); took < stall {
			t.Fatalf("send refused after %v, want it to wait the %v stall first", took, stall)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("send blocked on a stuck consumer")
	}
	closed := make(chan struct{})
	go func() { c.close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("close did not unblock the stuck writer")
	}
	if c.send(ctx, []byte("data: y\n\n")) {
		t.Fatal("send after close succeeded")
	}
}

// TestSSESendWaitsForRoomAndHonoursCtx: with a full queue, send returns as
// soon as ctx is done rather than waiting out the stall.
func TestSSESendWaitsForRoomAndHonoursCtx(t *testing.T) {
	w := newStuckWriter()
	c := startSSE(w, time.Hour)
	defer c.close()
	ctx, cancel := context.WithCancel(context.Background())
	// One frame is taken by the stuck writer; fill the queue behind it.
	for i := 0; i <= sseBuffer; i++ {
		if !c.send(ctx, []byte("data: x\n\n")) {
			t.Fatalf("send %d refused before the queue was full", i)
		}
	}
	res := make(chan bool, 1)
	go func() { res <- c.send(ctx, []byte("data: x\n\n")) }()
	select {
	case ok := <-res:
		t.Fatalf("send on a full queue returned %v without waiting", ok)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	select {
	case ok := <-res:
		if ok {
			t.Fatal("send succeeded after ctx was cancelled")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("send ignored ctx cancellation")
	}
}

// newLogHub returns a hub on an empty store.
func newLogHub(t *testing.T) *hub.Hub {
	t.Helper()
	db, err := store.OpenWithSynchronous(filepath.Join(t.TempDir(), "hub.db"), "normal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	h, err := hub.New(db, hub.Config{DataDir: t.TempDir()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// heldWriter holds its first write until release is closed, or for 10 s.
type heldWriter struct {
	*httptest.ResponseRecorder
	held    chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *heldWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		close(w.held)
		select {
		case <-w.release:
		case <-time.After(10 * time.Second):
		}
	})
	return w.ResponseRecorder.Write(p)
}

// Once the queued frames are dropped, the client gets the frame being written
// and none that was queued behind it, before or after the drop: a later frame
// without the earlier ones would be a gap that a resume never fills. The final
// frame of a restart carries no id, and still goes out.
func TestSSEDropQueuedLeavesNoGap(t *testing.T) {
	ctx := context.Background()
	w := &heldWriter{ResponseRecorder: httptest.NewRecorder(), held: make(chan struct{}), release: make(chan struct{})}
	c := startSSE(w, 10*time.Second)
	frame := func(i int) []byte { return fmt.Appendf(nil, "id: e1.%d\ndata:\n\n", i) }
	queue := func(from, to int) {
		for i := from; i <= to; i++ {
			if !c.send(ctx, frame(i)) {
				t.Fatalf("frame %d refused", i)
			}
		}
	}
	queue(1, 1)
	<-w.held
	queue(2, sseBuffer/2)
	c.dropQueued()
	queue(sseBuffer/2+1, sseBuffer)
	close(w.release)
	final := "event: hub_restarting\n\n"
	c.finish([]byte(final), 10*time.Second)
	if got, want := w.Body.String(), string(frame(1))+final; got != want {
		t.Fatalf("written = %q, want %q", got, want)
	}
}

// The same through the handler, over many streams: each ends with its credential
// while the writer is held in one write, and the check that finds it gone lets
// the writer go on. How much is then written is up to timing, but it is always an
// unbroken start of the replay.
func TestSSEStreamsThatEndLeaveNoGap(t *testing.T) {
	const owner = "peer_ended"
	h := newLogHub(t)
	ctx := context.Background()
	replay := make([]envelope.Event, sseBuffer-1) // fills the queue, with the priming frame
	var ids []string
	for i := range replay {
		id := eventlog.Cursor{Epoch: h.Log.Epoch(), Seq: int64(i + 1)}.String()
		replay[i] = envelope.Event{Cursor: id, Type: "presence", Data: json.RawMessage("{}")}
		ids = append(ids, id)
	}
	s := &server{Deps: Deps{Hub: h, Heartbeat: time.Hour}}
	var work atomic.Int64
	for trial := range 1000 {
		w := &heldWriter{ResponseRecorder: httptest.NewRecorder(), held: make(chan struct{}), release: make(chan struct{})}
		checks := 0
		alive := func(context.Context) bool {
			if checks++; checks == 1 {
				return true
			}
			if checks == 3 { // the last one, just before the queue is dropped
				close(w.release)
				for range 10 * (trial % 100) { // meet the writer at different frames
					work.Add(1)
				}
			}
			return false
		}
		s.streamSSE(w, httptest.NewRequest("GET", "/v1/events", nil).WithContext(ctx), "", []string{owner},
			eventlog.Cursor{Epoch: h.Log.Epoch()}, replay, alive)
		if checks != 3 {
			t.Fatalf("trial %d: %d credential checks, want 3", trial, checks)
		}
		n := 0
		for _, f := range strings.Split(w.Body.String(), "\n\n") {
			if !strings.Contains(f, "\nevent: ") {
				continue
			}
			if id, _, _ := strings.Cut(strings.TrimPrefix(f, "id: "), "\n"); id != ids[n] {
				t.Fatalf("trial %d: event %d written is %s, want %s", trial, n, id, ids[n])
			}
			n++
		}
	}
}

// wakingWriter notifies the log as each of the given event frames is written,
// and stops the stream at the last frame.
type wakingWriter struct {
	*httptest.ResponseRecorder
	frames int
	wakeAt map[int]bool
	last   int
	wake   func()
	stop   func()
}

func (w *wakingWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "\nevent: ") {
		w.frames++
		if w.wakeAt[w.frames] {
			w.wake()
		}
		if w.frames == w.last {
			w.stop()
		}
	}
	return len(p), nil
}

// A replay checks its credential once for each page and once for each wake, not
// once for each frame that follows a wake.
func TestSSECredentialCheckedPerPageAndWake(t *testing.T) {
	const owner, events = "peer_counted", 2 * eventsReadLimit
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h := newLogHub(t)
	if err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		for range events {
			if _, err := h.Log.Append(ctx, tx, owner, "presence", time.Now(), map[string]any{}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := &wakingWriter{ResponseRecorder: httptest.NewRecorder(), wakeAt: map[int]bool{100: true, 700: true}, last: events,
		wake: func() { h.Log.Notify(owner) }, stop: cancel}
	var checks atomic.Int64
	alive := func(context.Context) bool { checks.Add(1); return true }
	s := &server{Deps: Deps{Hub: h, Heartbeat: time.Hour}}
	s.streamSSE(w, httptest.NewRequest("GET", "/v1/events", nil).WithContext(ctx), "", []string{owner},
		eventlog.Cursor{Epoch: h.Log.Epoch()}, nil, alive)
	if w.frames != events {
		t.Fatalf("frames = %d, want %d", w.frames, events)
	}
	// The empty first page, two full pages, the empty read after them, the two
	// wakes with the read that each may cause, and the end of the stream.
	if n := checks.Load(); n > 10 {
		t.Fatalf("credential checks = %d for %d frames, want at most 10", n, events)
	}
}
