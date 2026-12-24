package cli

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// silenceWatch runs a monitor on a fake clock for d. serve answers the n-th
// stream request (from 1).
func silenceWatch(t *testing.T, d time.Duration, serve func(n int, r *http.Request) (*http.Response, error)) (string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	var out, errs hookWatchOutput
	c := newClient("http://hub.example", "test")
	streams := 0
	c.hc.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Accept") != "text/event-stream" {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"peers":[]}`)), Request: r}, nil
		}
		streams++
		return serve(streams, r)
	})
	w := watcher{identityOff: true, a: &app{ctx: ctx, stdout: &out, stderr: &errs}, c: c, forMonitor: true, replayed: true, seen: newDedupe(dedupeWindow)}
	if err := w.run(); err != nil {
		t.Errorf("watch ended: %v", err)
	}
	return out.String(), errs.String()
}

// liveStream answers r with a stream that sends a heartbeat every 15 s, and one
// event after the given number of them, until the request ends.
func liveStream(r *http.Request, heartbeats int) *http.Response {
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		for n := 0; ; n++ {
			frame := ": hb\n\n"
			if n == heartbeats {
				frame = silenceEvent
			}
			if _, err := io.WriteString(pw, frame); err != nil {
				return
			}
			select {
			case <-time.After(15 * time.Second):
			case <-r.Context().Done():
				return
			}
		}
	}()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: pr, Request: r}
}

const silenceEvent = "id: e1.1\nevent: presence\ndata: {\"cursor\":\"e1.1\",\"type\":\"presence\",\"data\":{\"state\":\"active\"}}\n\n"

// A proxy can accept the stream request and never answer it. The silence limit
// covers that wait too, so the watch tries again and says the hub is away.
func TestWatchRetriesUnansweredStreamRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var answered time.Duration
		out, errs := silenceWatch(t, 10*time.Minute, func(n int, r *http.Request) (*http.Response, error) {
			if n <= 2 {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			answered = time.Since(start)
			return liveStream(r, 0), nil
		})
		if !strings.Contains(out, " presence ") {
			t.Fatalf("event after the stalled requests was not printed: out=%q stderr=%q", out, errs)
		}
		// Two silent waits and two short backoffs.
		if answered < 2*watchSilence || answered > 2*watchSilence+10*time.Second {
			t.Errorf("third request after %v", answered)
		}
		if !strings.Contains(errs, "hub unreachable for ") || !strings.Contains(errs, "reconnected after ") {
			t.Errorf("stderr = %q", errs)
		}
	})
}

// The limit on the answer must not end a stream that did answer.
func TestWatchKeepsAnsweredStreamPastTheSilenceLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		streams := 0
		out, errs := silenceWatch(t, 5*time.Minute, func(n int, r *http.Request) (*http.Response, error) {
			streams = n
			time.Sleep(watchSilence - time.Second) // a slow but timely answer
			return liveStream(r, 8), nil
		})
		if streams != 1 || !strings.Contains(out, " presence ") || errs != "" {
			t.Fatalf("%d streams, out=%q stderr=%q", streams, out, errs)
		}
	})
}
