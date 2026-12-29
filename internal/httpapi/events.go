package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/eventlog"
	"github.com/XertroV/vecnet/internal/hub"
)

// Defaults for GET /v1/events (PROTOCOL §2.3); Deps fields override them.
const (
	DefaultHeartbeat = 15 * time.Second // SSE ": hb" interval while idle
	DefaultWait      = 25 * time.Second // long-poll hold when ?wait= is absent
	MaxWait          = 30 * time.Second // long-poll hold cap, kept under proxy timeouts
	DefaultSSEStall  = 15 * time.Second // SSE queue-full wait before a stuck client is dropped
)

// eventsReadLimit is the batch size of one log read.
const eventsReadLimit = 500

// activeStreams counts running SSE handlers (tests watch it fall to zero
// once clients go away).
var activeStreams atomic.Int64

func (s *server) heartbeat() time.Duration {
	if s.Heartbeat > 0 {
		return s.Heartbeat
	}
	return DefaultHeartbeat
}

func (s *server) sseStall() time.Duration {
	if s.SSEStall > 0 {
		return s.SSEStall
	}
	return DefaultSSEStall
}

// waitFor converts the ?wait= query (seconds) into a hold duration:
// absent → DefaultWait, capped at MaxWait; WaitUnit scales one second.
func (s *server) waitFor(q string) (time.Duration, error) {
	maxWait, def, unit := s.MaxWait, s.DefaultWait, s.WaitUnit
	if maxWait <= 0 {
		maxWait = MaxWait
	}
	if def <= 0 {
		def = DefaultWait
	}
	if unit <= 0 {
		unit = time.Second
	}
	if q == "" {
		return min(def, maxWait), nil
	}
	n, err := strconv.Atoi(q)
	if err != nil || n < 0 {
		e := hub.E(http.StatusUnprocessableEntity, "invalid_value", "wait must be a non-negative number of seconds")
		e.Details["field"] = "wait"
		return 0, e
	}
	if time.Duration(n) > maxWait/unit {
		return maxWait, nil
	}
	return time.Duration(n) * unit, nil
}

// pollOptions are the query parameters of a long poll; a stream refuses limit
// and detail.
type pollOptions struct {
	wait  time.Duration
	limit int  // most events in one answer
	refs  bool // answer refsData in place of each event's data
}

func invalidOption(field, msg string) error {
	e := hub.E(http.StatusUnprocessableEntity, "invalid_value", msg)
	e.Details["field"] = field
	return e
}

func (s *server) pollOptionsFor(q url.Values) (pollOptions, error) {
	wait, err := s.waitFor(q.Get("wait"))
	if err != nil {
		return pollOptions{}, err
	}
	o := pollOptions{wait: wait, limit: eventsReadLimit}
	if v := q.Get("limit"); v != "" {
		if o.limit, err = strconv.Atoi(v); err != nil || o.limit < 1 || o.limit > eventsReadLimit {
			return pollOptions{}, invalidOption("limit", "limit must be a number from 1 to "+strconv.Itoa(eventsReadLimit))
		}
	}
	switch q.Get("detail") {
	case "":
	case "refs":
		o.refs = true
	default:
		return pollOptions{}, invalidOption("detail", "detail must be refs, or left out for whole events")
	}
	return o, nil
}

// streamOptionsFor refuses the options of a long poll: a client that sent one
// to a stream would take whole events without a bound for what it asked for.
func streamOptionsFor(q url.Values) (pollOptions, error) {
	for _, field := range []string{"limit", "detail"} {
		if q.Get(field) != "" {
			return pollOptions{}, invalidOption(field, field+" is not for an event stream; leave it out, or poll with Accept: application/json")
		}
	}
	return pollOptions{limit: eventsReadLimit}, nil
}

// getEvents is GET /v1/events (PROTOCOL §2.3): SSE when Accept names
// text/event-stream, else long-poll JSON.
func (s *server) getEvents(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store") // the same request has another answer as soon as something arrives
	ctx := r.Context()
	c := callerFrom(ctx)
	owners, ackOwner, ackScope, err := s.Hub.StreamOwners(ctx, c, r.URL.Query().Get("peer"))
	if errors.Is(err, hub.ErrPeerDisabled) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	cur, err := s.startCursor(ctx, r, owners, ackOwner, ackScope)
	if err != nil {
		writeError(w, err)
		return
	}
	sse := strings.Contains(r.Header.Get("Accept"), "text/event-stream")
	optionsFor := s.pollOptionsFor
	if sse {
		optionsFor = streamOptionsFor
	}
	opts, err := optionsFor(r.URL.Query())
	if err != nil {
		writeError(w, err)
		return
	}
	if !sse {
		// A long poll holds the request for up to wait: lift the server's
		// read deadline and give the write the hold plus a margin (§20.3).
		rc := http.NewResponseController(w)
		holdOpen(rc, time.Now().Add(opts.wait+sseWriteTimeout))
		defer drainWritesOnStop(rc, s.Stop)()
	}
	// The first read validates the cursor (409 before any 200 is written).
	first, err := s.Hub.Log.Read(ctx, owners, cur, opts.limit)
	if err != nil {
		writeError(w, err)
		return
	}
	// A stream outlives the check that let it in, so it repeats that check.
	peer, token := r.URL.Query().Get("peer"), bearer(r)
	alive := func(ctx context.Context) bool {
		c, err := s.Hub.Auth.Resolve(ctx, token)
		if err != nil {
			return false
		}
		now, _, _, err := s.Hub.StreamOwners(ctx, c, peer)
		return err == nil && slices.Equal(now, owners)
	}
	if sse {
		s.streamSSE(w, r, c.PrincipalID, owners, cur, first, alive)
		return
	}
	s.longPoll(w, r, c.PrincipalID, owners, cur, first, opts, alive)
}

// startCursor picks the cursor (PROTOCOL §2.3): Last-Event-ID, else ?after=,
// else the stream's acked cursor; both given and different is 400
// cursor_mismatch. A stream that has never acked has acked nothing, so it
// starts at the oldest retained event: a consumer's first read sees what
// arrived before it connected (hold deliveries wait for exactly that), and
// clients never need to build a cursor. after=head ("from now") resolves to
// the owners' current cursor.
func (s *server) startCursor(ctx context.Context, r *http.Request, owners []string, ackOwner, ackScope string) (eventlog.Cursor, error) {
	lei := r.Header.Get("Last-Event-ID")
	after := r.URL.Query().Get("after")
	if lei != "" && after != "" && lei != after {
		e := hub.E(http.StatusBadRequest, "cursor_mismatch", "Last-Event-ID and ?after= differ")
		e.Details["last_event_id"], e.Details["after"] = lei, after
		return eventlog.Cursor{}, e
	}
	raw, field := lei, "Last-Event-ID"
	if raw == "" {
		raw, field = after, "after"
	}
	cur := eventlog.Head
	switch {
	case raw == "head":
	case raw != "":
		c, err := eventlog.ParseCursor(raw)
		if err != nil {
			e := hub.E(http.StatusUnprocessableEntity, "invalid_value", "cursor must look like e<epoch>.<seq>")
			e.Details["field"] = field
			return eventlog.Cursor{}, e
		}
		cur = c
	default:
		c, ok, err := s.Hub.Log.Acked(ctx, ackOwner, ackScope)
		if err != nil {
			return eventlog.Cursor{}, err
		}
		if !ok {
			if c, err = s.Hub.Log.OldestFor(ctx, owners); err != nil {
				return eventlog.Cursor{}, err
			}
		}
		cur = c
	}
	if cur == eventlog.Head {
		return s.Hub.Log.Current(ctx, owners)
	}
	return cur, nil
}

// pollBody is the long-poll response [EX06].
type pollBody struct {
	Events        []envelope.Event `json:"events"`
	NextCursor    string           `json:"next_cursor"`
	HubRestarting *restartHint     `json:"hub_restarting,omitempty"`
}

type restartHint struct {
	RetryAfterMS int64 `json:"retry_after_ms"`
}

// longPoll answers at once when first has events, else holds until an
// append for the owners, a change to the credential or opts.wait elapses; once
// alive reports false it answers empty, and the next poll meets the new state.
func (s *server) longPoll(w http.ResponseWriter, r *http.Request, prn string, owners []string, cur eventlog.Cursor, first []envelope.Event, opts pollOptions, alive func(context.Context) bool) {
	drain, done := s.Drain.join()
	defer done()
	ctx := r.Context()
	var restarting *restartHint
	evs := first
	if len(evs) == 0 && opts.wait > 0 {
		timer := time.NewTimer(opts.wait)
		defer timer.Stop()
	hold:
		for {
			wctx, cancel := context.WithCancel(ctx)
			woke := s.Hub.Log.Wait(wctx, waitKeys(prn, owners))
			if !alive(ctx) {
				cancel()
				evs = []envelope.Event{} // nil would encode as null
				break hold
			}
			// Re-read after registering, so an append that landed between
			// the first read and Wait is not missed.
			var err error
			evs, err = s.Hub.Log.Read(ctx, owners, cur, opts.limit)
			if err != nil || len(evs) > 0 {
				cancel()
				if err != nil {
					writeError(w, err)
					return
				}
				break hold
			}
			select {
			case <-woke:
				cancel()
				if ctx.Err() != nil {
					return
				}
			case <-timer.C:
				cancel()
				break hold
			case <-drain.C():
				cancel()
				break hold
			case <-s.Stop: // nil (never) unless the server is shutting down
				cancel()
				break hold
			}
		}
		// A wake can pass credential checks and reread events after the
		// announcement. Give the held poll's pinned drain (or shutdown, which
		// carries the default hint) precedence over every successful exit,
		// preserving its original cursor and hint.
		restart := true
		select {
		case <-drain.C():
		case <-s.Stop:
		default:
			restart = false
		}
		if restart {
			evs = []envelope.Event{}
			restarting = &restartHint{RetryAfterMS: drain.RetryAfter().Milliseconds()}
		}
	}
	next := cur.String()
	if len(evs) > 0 {
		next = evs[len(evs)-1].Cursor
	}
	if opts.refs {
		for i := range evs {
			if evs[i].Type != "hub_notice" {
				evs[i].Data = refsData(evs[i].Data)
			}
		}
	} else {
		projected, err := s.Hub.ProjectEventBlobStates(ctx, callerFrom(ctx), evs)
		if err != nil {
			writeError(w, err)
			return
		}
		if len(evs) > 0 {
			evs = projected
		}
	}
	writeJSON(w, http.StatusOK, pollBody{Events: evs, NextCursor: next, HubRestarting: restarting})
}

// refsData is the data of an event under detail=refs: the members that say what
// it touched, as they stand in the full data. A null stays null and an absent
// member stays absent, which a client can tell apart. Maps rather than a
// struct, which would also take a member spelt in another case.
func refsData(data json.RawMessage) json.RawMessage {
	var full, message map[string]json.RawMessage
	_ = json.Unmarshal(data, &full) // anything but an object has none of them
	refs := map[string]any{}
	for _, k := range []string{"thread_id", "peer_id", "reason"} {
		if v, ok := full[k]; ok {
			refs[k] = v
		}
	}
	if raw, ok := full["message"]; ok && json.Unmarshal(raw, &message) == nil {
		if message == nil {
			refs["message"] = nil
		} else if v, ok := message["thread_id"]; ok {
			refs["message"] = map[string]json.RawMessage{"thread_id": v}
		}
	}
	out, err := json.Marshal(refs)
	if err != nil {
		return json.RawMessage("{}")
	}
	return out
}

// waitKeys are what a stream waits on: its owners' logs, and the principal,
// which is notified when its credential or peer set changes.
func waitKeys(prn string, owners []string) []string {
	return slices.Concat([]string{prn}, owners)
}

// streamSSE serves the SSE mode: retry and priming frames, replay from cur,
// then tail with heartbeats. It exits when the client goes away, when the
// server shuts down (Deps.Stop), when a write fails, when the frame queue stays
// full for the stall timeout, or when alive reports the credential gone or the
// owners changed: rotation, a move and disabling all reach an open stream that
// way, and the client's reconnect meets the new state. A client that keeps
// reading gets backpressure, so a replay larger than the queue completes on one
// connection. No database transaction is open while frames are queued or
// written: reads finish before their frames are queued.
func (s *server) streamSSE(w http.ResponseWriter, r *http.Request, prn string, owners []string, cur eventlog.Cursor, first []envelope.Event, alive func(context.Context) bool) {
	drain, done := s.Drain.join()
	defer done()
	activeStreams.Add(1)
	defer activeStreams.Add(-1)
	defer s.streamReach(owners)() // connected while open; runs before the counter drops
	// The stream ends when the client goes away or the server shuts down.
	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	// A restart (Drain announcement or shutdown) ends the stream at once,
	// rather than holding the whole grace period.
	restart, release := restartSignal(drain, s.Stop)
	defer release()
	go func() {
		select {
		case <-restart:
			stop()
		case <-ctx.Done():
		}
	}()
	conn := startSSE(w, s.sseStall())
	conn.draining = restart
	// The final frame also covers a restart that interrupts send while the
	// queue is full, before the handler reaches its idle select.
	defer conn.closeForRestart(r.Context(), restart, drain.RetryAfter)

	if !conn.send(ctx, []byte("retry: 3000\n\n")) || !conn.send(ctx, []byte("id: "+cur.String()+"\ndata:\n\n")) {
		return
	}
	// Whatever ended the stream, frames still queued do not go to a credential
	// or an owner set that has gone. A restart flushes them instead, and it can
	// cancel ctx during the check, so ctx is read after it.
	defer func() {
		if !alive(ctx) && ctx.Err() == nil {
			conn.dropQueued()
		}
	}()
	// arm registers a wakeup and then checks that the stream may go on, in that
	// order, so no change falls between the two.
	arm := func() (woke <-chan struct{}, release context.CancelFunc, ok bool) {
		wctx, release := context.WithCancel(ctx)
		woke = s.Hub.Log.Wait(wctx, waitKeys(prn, owners))
		return woke, release, alive(ctx)
	}
	// emit queues evs and advances cur; false means drop the connection. Once
	// woke fires it checks the stream again, once for each wake and not for each
	// frame, so a page being sent stops soon after its credential goes. The
	// caller's woke stays fired, which tells it to read again after the page.
	emit := func(evs []envelope.Event, woke <-chan struct{}) bool {
		projected, err := s.Hub.ProjectEventBlobStates(ctx, callerFrom(ctx), evs)
		if err != nil {
			return false
		}
		evs = projected
		release := func() {}
		defer func() { release() }()
		for _, ev := range evs {
			select {
			case <-woke:
				release()
				var ok bool
				if woke, release, ok = arm(); !ok {
					return false
				}
			default:
			}
			f, err := sseFrame(ev)
			if err != nil || !conn.send(ctx, f) {
				return false
			}
			c, err := eventlog.ParseCursor(ev.Cursor)
			if err != nil {
				return false
			}
			cur = c
		}
		return true
	}
	woke, release, ok := arm()
	ok = ok && emit(first, woke)
	release()
	if !ok {
		return
	}
	hb := time.NewTicker(s.heartbeat())
	defer hb.Stop()
	for {
		if !s.sseTail(ctx, conn, owners, &cur, hb.C, arm, emit) {
			return
		}
	}
}

// sseTail arms a wakeup and the check behind it, then sends one page of what
// follows *cur (the read runs after the registration, so no append is missed).
// After a full page it returns for the next one; otherwise it waits for an
// append, a heartbeat tick, the client leaving or the writer failing. Every
// page, wake and tick comes back through here, so nothing is read for a
// credential or an owner set that has gone. It reports false when the stream
// must end.
func (s *server) sseTail(ctx context.Context, conn *sseConn, owners []string, cur *eventlog.Cursor, tick <-chan time.Time, arm func() (<-chan struct{}, context.CancelFunc, bool), emit func([]envelope.Event, <-chan struct{}) bool) bool {
	woke, release, ok := arm()
	defer release() // unregisters the waiter
	if !ok {
		return false
	}
	evs, err := s.Hub.Log.Read(ctx, owners, *cur, eventsReadLimit)
	if err != nil {
		return false // cursor purged mid-stream or ctx done: the client reconnects
	}
	if !emit(evs, woke) {
		return false
	}
	if len(evs) == eventsReadLimit {
		return true
	}
	select {
	case <-conn.draining:
		return false // streamSSE flushes the joined generation's final frame
	case <-ctx.Done():
		return false
	case <-conn.failed():
		return false
	case <-woke:
		return true
	case <-tick:
		return conn.send(ctx, []byte(": hb\n\n"))
	}
}

// sseFrame renders one Event as "id: <cursor>\nevent: <type>\ndata: <json>\n\n".
// The JSON is compact, so it holds no newline.
func sseFrame(ev envelope.Event) ([]byte, error) {
	data, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.Grow(len(data) + len(ev.Cursor) + len(ev.Type) + 24)
	b.WriteString("id: ")
	b.WriteString(ev.Cursor)
	b.WriteString("\nevent: ")
	b.WriteString(ev.Type)
	b.WriteString("\ndata: ")
	b.Write(data)
	b.WriteString("\n\n")
	return b.Bytes(), nil
}

// ackBody is the POST /v1/ack body.
type ackBody struct {
	Cursor string `json:"cursor"`
}

// postAck is POST /v1/ack (PROTOCOL §2.4): 204. ?peer= narrows a principal's
// ack to one of its peers, as on GET /v1/events.
func (s *server) postAck(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, err)
		return
	}
	body, err := decodeAck(raw)
	if err != nil {
		writeError(w, err)
		return
	}
	cur, err := eventlog.ParseCursor(body.Cursor)
	if err != nil {
		e := hub.E(http.StatusUnprocessableEntity, "invalid_value", "cursor must look like e<epoch>.<seq>")
		e.Details["field"] = "cursor"
		writeError(w, e)
		return
	}
	if err := s.Hub.Ack(r.Context(), callerFrom(r.Context()), r.URL.Query().Get("peer"), cur); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// decodeAck parses {"cursor": "<string>"}; anything else is 400
// invalid_body with the JSON pointer of the first violation.
func decodeAck(raw []byte) (ackBody, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return ackBody{}, &envelope.SchemaError{Path: "", Message: "body must be a JSON object"}
	}
	for k := range top {
		if k != "cursor" {
			return ackBody{}, &envelope.SchemaError{Path: "/" + envelope.UnknownProperty, Message: "unknown field"}
		}
	}
	c, ok := top["cursor"]
	if !ok {
		return ackBody{}, &envelope.SchemaError{Path: "/cursor", Message: "cursor is required"}
	}
	var b ackBody
	if err := json.Unmarshal(c, &b.Cursor); err != nil {
		return ackBody{}, &envelope.SchemaError{Path: "/cursor", Message: "cursor must be a string"}
	}
	return b, nil
}
