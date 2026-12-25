package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/eventlog"
)

// slowStream takes a stream's frames. With hold set, the first event waits
// until hold is closed, as for a client that has stopped reading.
type slowStream struct {
	mu     sync.Mutex
	header http.Header
	out    strings.Builder
	hold   chan struct{}
}

func (w *slowStream) Header() http.Header              { return w.header }
func (w *slowStream) WriteHeader(int)                  {}
func (w *slowStream) Flush()                           {}
func (w *slowStream) SetReadDeadline(time.Time) error  { return nil }
func (w *slowStream) SetWriteDeadline(time.Time) error { return nil }
func (w *slowStream) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.out.Write(p)
	if w.hold != nil && strings.Contains(string(p), "event: receipt") {
		<-w.hold
		w.hold = nil
	}
	return len(p), nil
}

// streamPage streams a first page of n events to w. alive gets the number of
// the check, from 1.
func streamPage(t *testing.T, w *slowStream, n int, stop chan struct{}, alive func(check int, ctx context.Context) bool) (done chan struct{}) {
	t.Helper()
	h := newLogHub(t)
	s := &server{Deps: Deps{Hub: h, Heartbeat: time.Hour, Drain: NewDrain(), Stop: stop}}
	var first []envelope.Event
	for i := range n {
		first = append(first, envelope.Event{Cursor: "e1." + strconv.Itoa(i+1), Type: "receipt", At: "2026-12-25T00:00:00.000Z", Data: []byte(`{"thread_id":"t"}`)})
	}
	ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), ctxKey{}, auth.Caller{}), 20*time.Second)
	checks := 0
	done = make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		s.streamSSE(w, httptest.NewRequest("GET", "/v1/events", nil).WithContext(ctx), "prn_x", []string{"peer_x"}, eventlog.Cursor{Epoch: h.Log.Epoch()}, first,
			func(ctx context.Context) bool { checks++; return alive(checks, ctx) })
	}()
	return done
}

// Security: the credential can go between the request's own check and the
// first page, which was read before.
func TestStreamChecksCredentialBeforeFirstPage(t *testing.T) {
	w := &slowStream{header: http.Header{}}
	<-streamPage(t, w, 500, make(chan struct{}), func(int, context.Context) bool { return false })
	if n := strings.Count(w.out.String(), "event: receipt"); n != 0 {
		t.Fatalf("%d events went to a credential that had gone", n)
	}
}

// A restart is no reason to drop what waits behind a slow client.
func TestStreamRestartWritesQueuedEvents(t *testing.T) {
	w := &slowStream{header: http.Header{}, hold: make(chan struct{})}
	hold, stop, queued, ending := w.hold, make(chan struct{}), make(chan struct{}), make(chan struct{})
	done := streamPage(t, w, 40, stop, func(check int, ctx context.Context) bool {
		switch check {
		case 2: // before the second page, so all of the first is queued
			close(queued)
		case 3: // at the end of the stream
			close(ending)
		}
		return ctx.Err() == nil
	})
	<-queued
	close(stop)
	<-ending
	time.Sleep(50 * time.Millisecond) // time to drop the queue, which must not happen
	close(hold)
	<-done
	out := w.out.String()
	if n := strings.Count(out, "event: receipt"); n != 40 || !strings.Contains(out, "hub_restarting") {
		t.Fatalf("%d of 40 queued events written, final frame %v", n, strings.Contains(out, "hub_restarting"))
	}
}
