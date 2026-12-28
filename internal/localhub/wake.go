package localhub

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/XertroV/vecnet/internal/clientproc"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/localapi"
)

const (
	restartRetry = time.Second

	// saveFor is how long a wait may take to save something. What its hook run
	// reports is saved also after the client has left.
	saveFor = 5 * time.Second

	// promptFor is how long after a prompt no wake is sent: the hook that shows the
	// mail starts together with the waiter, and Claude's row may still say idle.
	promptFor = 2 * time.Second

	// maxWaits is how many waits the server of one agy keeps.
	maxWaits = 64

	// leadCheck is how long a wake has to show an effect while the row says busy and is in
	// doubt. A message of a teammate may have started a turn, which runs no prompt hook.
	leadCheck = time.Minute

	// recheckFor is how old a wake may be that the hub checks after a restart.
	recheckFor = time.Hour
)

// wakeSQL finds the oldest message that may still wake a peer. See waitingSQL for
// its form.
const wakeSQL = `SELECT coalesce(min(d.event_seq), 0) FROM deliveries d INDEXED BY deliveries_open
	WHERE d.recipient = ?1 AND d.state IN ('queued', 'pushed') AND d.priority = 'wake'
		AND d.event_seq > (SELECT woken_seq FROM local_sessions WHERE peer_id = ?1)`

// wait is one parked request of a client's process. key is the route that it is,
// blank if none.
type wait struct {
	proc clientproc.ID
	key  string
}

// routeKey is where the wait for r's session is in Service.routes. A Claude waiter
// serves its process, and after a /clear its next session has the same peer. An agy
// wait serves one conversation, and those before a /clear keep theirs.
func routeKey(r record) string {
	if r.client == localapi.ClientAgy {
		return r.peer + " " + r.sessionID
	}
	return r.peer
}

// wake is a claimed message whose effect is not known yet.
type wake struct {
	fresh bool // claimed less than WakeCheck ago, and not before the hub started
	asked bool // the process has made a request since
}

// claimed is a wake with the session that it is for and its message.
type claimed struct {
	w       *wake
	r       record
	seq     int64
	doubted bool // the row of r's process was in doubt
}

// Waiter registers the session of a Claude hook like Hook, and then waits until a
// message is there for whichever session the process runs by then.
func (s *Service) Waiter(ctx context.Context, pid int, r localapi.HookRequest) (localapi.WaitResponse, error) {
	if r.Client != localapi.ClientClaude {
		return localapi.WaitResponse{}, invalid("client", "client must be claude")
	}
	proc, err := s.clientOf(pid, r.Client, r.SessionID)
	if err != nil {
		return localapi.WaitResponse{}, err
	}
	saving, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveFor)
	_, err = s.hookRecord(saving, proc, r)
	cancel()
	if err != nil {
		return localapi.WaitResponse{}, err
	}
	// Claude waits for its waiter at the end if nobody sits in front of it, so when
	// the arguments cannot be read there is none.
	if launch, err := s.o.Tree.Launch(proc.PID, r.Client); err != nil || launch.Headless || launch.AgentID != "" {
		return waited(localapi.WaitNotNeeded), nil
	}
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	return s.park(ctx, proc, func() (record, bool) {
		rec, err := current(ctx, s.o.Hub.DB, proc)
		if err != nil {
			fail(err)
		}
		return rec, rec.client == localapi.ClientClaude && rec.role == roleSession
	})
}

// Wait waits until a message is there for the agy conversation c. While another one is
// on screen, and c.Hidden may be true from the start, it stays and wakes nobody.
func (s *Service) Wait(ctx context.Context, c Caller) (localapi.WaitResponse, error) {
	if c.Sub {
		return localapi.WaitResponse{}, hub.E(http.StatusForbidden, localapi.CodeNotMainSession, localapi.TextNotMainSession)
	}
	// `agy -p` would never end beside a wait. If its arguments cannot be read, the wait
	// stays: the end of one starts a turn.
	if launch, _ := s.o.Tree.Launch(c.Proc.PID, c.Client); launch.Headless {
		return waited(localapi.WaitNotNeeded), nil
	}
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	return s.park(ctx, c.Proc, func() (record, bool) {
		rec, err := current(ctx, s.o.Hub.DB, c.Proc)
		if err != nil {
			fail(err)
		}
		return rec, rec.client == localapi.ClientAgy && rec.sessionID == c.SessionID
	})
}

func waited(result string) localapi.WaitResponse {
	r := localapi.WaitResponse{API: localapi.API, Result: result}
	if result == localapi.WaitRestart {
		r.RetryMS = int(restartRetry.Milliseconds())
	}
	return r
}

// park waits until the session that current names has a message to wake it for,
// and claims that message. current is asked again after each change to the sessions
// of proc. While it returns false the wait is no route. When ctx ends, park returns
// its cause.
func (s *Service) park(ctx context.Context, proc clientproc.ID, current func() (record, bool)) (localapi.WaitResponse, error) {
	w := &wait{proc: proc}
	defer s.serve(w, "")
	s.count(proc, 1)
	defer s.count(proc, -1)
	for {
		result, err := s.parkOnce(ctx, w, proc, current)
		if err != nil {
			return localapi.WaitResponse{}, err
		}
		if result != "" {
			return waited(result), nil
		}
	}
}

// parkOnce looks once and then waits for a change. The result is blank if there
// was one.
func (s *Service) parkOnce(ctx context.Context, w *wait, proc clientproc.ID, current func() (record, bool)) (result string, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Each Wait comes before the read that it belongs to, so that no change is missed.
	moved := s.o.Hub.Log.Wait(ctx, []string{proc.Key()})
	rec, ok := current()
	key := ""
	var mail <-chan struct{}
	var again <-chan time.Time // only while a message waits
	if ok {
		key = routeKey(rec)
		mail = s.o.Hub.Log.Wait(ctx, []string{rec.peer})
	}
	select { // first, also when something else happened too
	case <-s.o.Stop:
		return localapi.WaitRestart, nil
	case <-ctx.Done():
		return "", context.Cause(ctx)
	default:
	}
	if !s.serve(w, key) {
		return localapi.WaitNotNeeded, nil
	}
	if ok {
		var seq int64
		if err := s.o.Hub.DB.QueryRowContext(ctx, wakeSQL, rec.peer).Scan(&seq); err != nil {
			return "", fmt.Errorf("localhub: read what may wake: %w", err)
		}
		if seq > 0 {
			held := s.heldBack(rec)
			if held <= 0 && s.state(rec) == localapi.StateIdle {
				won, err := s.claim(ctx, rec, seq)
				if won {
					result = localapi.WaitWake
				}
				return result, err
			}
			if held <= 0 || held > s.o.Poll {
				held = s.o.Poll
			}
			again = time.After(held)
		}
	}
	select {
	case <-moved:
	case <-mail:
	case <-again:
	case <-s.o.Stop:
	case <-ctx.Done():
	}
	return "", nil
}

// serve makes w the route with this key and no other. It returns false when the
// process has another wait there. One of the process that the session ran in before
// does not count: it is about to end.
func (s *Service) serve(w *wait, key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if other := s.routes[key]; other != nil && other != w && other.proc == w.proc {
		return false
	}
	if s.routes[w.key] == w {
		delete(s.routes, w.key)
	}
	if w.key = key; key != "" {
		s.routes[key] = w
	}
	return true
}

func (s *Service) count(proc clientproc.ID, change int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if change > 0 {
		s.process(proc).asks = 0
	}
	if s.parked[proc] += change; s.parked[proc] == 0 {
		delete(s.parked, proc)
	}
}

// mayWait reports whether another wait could serve r's session.
func (s *Service) mayWait(r record) bool {
	s.mu.Lock()
	full := s.parked[r.proc] >= maxWaits
	s.mu.Unlock()
	return !full && !s.hasRoute(r)
}

// hasRoute reports whether a wait is parked for r's session now.
func (s *Service) hasRoute(r record) bool {
	s.mu.Lock()
	w := s.routes[routeKey(r)]
	s.mu.Unlock()
	return w != nil && s.onScreen(r)
}

// onScreen is false for an agy conversation that its user has left, also when no hook has
// run since.
func (s *Service) onScreen(r record) bool {
	if r.client != localapi.ClientAgy {
		return true
	}
	open, _, _ := s.o.Tree.AgyConversation(r.proc.PID)
	return open == r.sessionID
}

// notePrompt keeps wakes back from now on. A prompt hook does this before it waits
// for anything, because a claim can be ahead of it.
func (s *Service) notePrompt(proc clientproc.ID) {
	now := s.o.Hub.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.prompted, func(_ clientproc.ID, at time.Time) bool { return now.Sub(at) >= promptFor })
	s.prompted[proc] = now
}

// heldBack is how much longer something else may be showing r's session its mail,
// 0 or less if nothing is.
func (s *Service) heldBack(r record) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	until := s.prompted[r.proc].Add(promptFor)
	if l := s.leases[r.peer]; l != nil && l.until.After(until) {
		until = l.until
	}
	return until.Sub(s.o.Hub.Now())
}

// claim takes the message at seq, and those before it, for one wake of r's
// session. won is false if another wait was first, or if the session is not to be
// woken any more. It ends with ctx, so that a waiter that has gone neither uses up
// the wake nor keeps the route from the next one.
func (s *Service) claim(ctx context.Context, r record, seq int64) (won bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, saveFor)
	defer cancel()
	if err := s.write(ctx, func(tx *sql.Tx) error {
		// Again, because the writes before this one can have taken seconds.
		if s.heldBack(r) > 0 || s.state(r) != localapi.StateIdle {
			return nil
		}
		done, err := tx.ExecContext(ctx, `UPDATE local_sessions SET woken_seq = ?1, woken_at = ?2
			WHERE peer_id = ?3 AND woken_seq < ?1 AND ended_at IS NULL`, seq, envelope.FormatTime(s.o.Hub.Now()), r.peer)
		if err != nil {
			return fmt.Errorf("localhub: claim a wake: %w", err)
		}
		n, err := done.RowsAffected()
		won = n == 1
		return err
	}); err != nil || !won {
		return false, err
	}
	s.mu.Lock()
	doubted := s.process(r.proc).inDoubt()
	s.mu.Unlock()
	// After a stop the next hub does it.
	go s.checkWakes(context.Background(), s.o.Stop, claimed{s.watch(r, true), r, seq, doubted})
	return true, nil
}

// watch notes from now on whether r's process makes a request.
func (s *Service) watch(r record, fresh bool) *wake {
	w := &wake{fresh: fresh}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wakes[r.proc] = w
	if fresh { // the wait that claimed it is over; for justWoken a route is a later one
		delete(s.routes, routeKey(r))
	}
	return w
}

// heard follows every request of a client's process.
func (s *Service) heard(proc clientproc.ID) { s.heardHook(proc, localapi.HookRequest{}) }

// heardHook is heard for a hook run, the only request that can say that a turn is over, or
// that the model has what came with a prompt. The caller calls belongs with the peer and
// the time of the run once that is known to be about the session of proc. If a request has
// come since, the turn is not over.
func (s *Service) heardHook(proc clientproc.ID, r localapi.HookRequest) (belongs func(peer string, at time.Time)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.process(proc)
	if r.Event == "" && p.behind {
		// An agent in the background shares the process and MCP server, so its calls
		// say nothing about the session's own turn. A wake runs a prompt or tool hook.
		return func(string, time.Time) {}
	}
	if r.Client == localapi.ClientClaude { // not for heard, which has no client
		// A hook can come after a /clear or /branch that came behind it: Claude does not wait
		// for the waiter that reports a stop. Then it says nothing about the session of now,
		// which only a start or a prompt can change, as in decide.
		if r.Event == eventStart || r.Event == eventPrompt {
			p.follow(r.SessionID)
		} else if p.session != "" && p.session != r.SessionID {
			return func(string, time.Time) {}
		}
	}
	if w := s.wakes[proc]; w != nil {
		w.asked = true
	}
	switch {
	case r.Retry, r.Event == eventStart && r.Source == "compact":
		// The waiter has only come back, and Claude also compacts within a turn.
	case r.Event == eventStop && p.prompts > 1:
		// Another prompt was typed in that turn, and its own begins now. Not one less:
		// after Esc there is no stop, and Claude can take two prompts into one turn.
		p.prompts, p.ahead = 0, true
		return func(string, time.Time) {
			s.mu.Lock()
			defer s.mu.Unlock()
			p.behind, p.mate = r.Background, r.Teammate
		}
	case r.Event == eventStop, r.Event == eventStart:
		confirm := !p.ahead || p.prompts == 0
		p.prompts, p.ahead = 0, false
		requests := p.requests
		return func(peer string, at time.Time) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if p.requests == requests {
				p.over = at
			}
			if r.Event == eventStop { // a session-start cannot tell either
				// A teammate's report starts a turn without a prompt hook, also its last one,
				// after which this stop does not name it any more.
				if confirm && len(p.mates) == 0 && !p.mate && !r.Teammate {
					p.seen(peer)
				}
				p.behind, p.mate = r.Background, r.Teammate
			}
		}
	default:
		p.requests++
		p.over = time.Time{}
		if r.Event == eventTool { // the turn takes in what was typed before the tool ended
			p.prompts, p.ahead = 1, false
			return func(peer string, _ time.Time) {
				s.mu.Lock()
				defer s.mu.Unlock()
				p.seen(peer)
			}
		}
	}
	return func(string, time.Time) {}
}

// typed counts a prompt of session id. Its hook runs when the user types it, also during a turn.
func (s *Service) typed(proc clientproc.ID, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.process(proc)
	p.follow(id)
	p.prompts++
}

// follow notes that the process runs session id now. The prompts counted so far were
// another one's if the start of this one was lost. The caller holds Service.mu.
func (p *process) follow(id string) {
	if p.session != "" && p.session != id {
		p.prompts, p.ahead = 0, false
	}
	p.session = id
}

// turnOver reports whether the row of proc is in doubt, its last turn ended a while ago,
// and nothing has come from it since.
func (s *Service) turnOver(proc clientproc.ID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.process(proc)
	return p.inDoubt() && !p.over.IsZero() && s.o.Hub.Now().Sub(p.over) >= overFor
}

// justWoken reports whether r's session was woken less than WakeCheck ago and its
// own file can still say idle because of that. The next wait is parked when the
// woken turn begins, together with the prompt hook, or when it is over.
func (s *Service) justWoken(r record) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.wakes[r.proc]; w == nil || !w.fresh {
		return false
	}
	return s.routes[routeKey(r)] == nil || s.o.Hub.Now().Before(s.prompted[r.proc].Add(promptFor))
}

// checkWakes checks each wake after WakeCheck, and once more after leadCheck if it was
// too early to tell. It ends with stop.
func (s *Service) checkWakes(ctx context.Context, stop <-chan struct{}, all ...claimed) {
	for _, last := range []bool{false, true} {
		after := s.o.WakeCheck
		if last {
			after = leadCheck - s.o.WakeCheck
		}
		select {
		case <-time.After(after):
		case <-stop:
			return
		}
		if all = slices.DeleteFunc(all, func(c claimed) bool { return s.checkWake(ctx, c, last) }); len(all) == 0 {
			return
		}
	}
}

// checkWake tells the senders when the wake c had no effect: Claude Code sometimes
// ignores one. It returns false if only the last check can tell.
func (s *Service) checkWake(ctx context.Context, c claimed, last bool) (done bool) {
	// The first call of the model can be slow, and runs no hook before its answer. A row
	// in doubt that says busy proves nothing.
	state, _ := s.recorded(c.r)
	busy := state == localapi.StateWorking
	s.mu.Lock()
	asked := c.w.asked
	if !asked && busy && c.doubted && !last {
		c.w.fresh = false
		s.mu.Unlock()
		return false
	}
	if s.wakes[c.r.proc] == c.w {
		delete(s.wakes, c.r.proc)
	}
	s.mu.Unlock()
	failed := !asked && (!busy || c.doubted)
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if failed {
			if err := s.wakeFailed(ctx, tx, c.r.peer, c.seq); err != nil {
				return err
			}
		}
		// A later wake has a check of its own.
		if _, err := tx.ExecContext(ctx, `UPDATE local_sessions SET woken_at = NULL WHERE peer_id = ? AND woken_seq = ?`,
			c.r.peer, c.seq); err != nil {
			return fmt.Errorf("localhub: end the check of a wake: %w", err)
		}
		return nil
	}); err != nil && ctx.Err() == nil {
		slog.Error("local hub: check a wake", "err", err)
	}
	return true
}

// wakeFailed adds a notice about each message that was to wake peer and waits,
// unless the one at seq and those before it have been shown. A terminal gets
// none, because no hook runs there.
func (s *Service) wakeFailed(ctx context.Context, tx *sql.Tx, peer string, seq int64) error {
	type message struct{ id, sender string }
	rows, err := tx.QueryContext(ctx, `WITH stuck AS (
			SELECT d.msg_id, d.event_seq FROM deliveries d INDEXED BY deliveries_open
			WHERE d.recipient = ? AND d.state IN ('queued', 'pushed') AND d.priority = 'wake')
		SELECT m.msg_id, m.sender FROM stuck JOIN messages m ON m.msg_id = stuck.msg_id
			JOIN local_sessions f ON f.peer_id = m.sender
		WHERE (SELECT min(event_seq) FROM stuck) <= ? AND f.client <> 'terminal'
			AND NOT EXISTS (SELECT 1 FROM local_notices n WHERE n.peer_id = m.sender AND n.kind = ? AND n.ref = m.msg_id)
		ORDER BY stuck.event_seq`, peer, seq, noticeWakeFailed)
	if err != nil {
		return fmt.Errorf("localhub: read what did not wake: %w", err)
	}
	defer rows.Close()
	var all []message
	for rows.Next() {
		var m message
		if err := rows.Scan(&m.id, &m.sender); err != nil {
			return fmt.Errorf("localhub: read what did not wake: %w", err)
		}
		all = append(all, m)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("localhub: read what did not wake: %w", err)
	}
	for _, m := range all {
		if err := s.notice(ctx, tx, m.sender, noticeWakeFailed, m.id); err != nil {
			return err
		}
	}
	return nil
}

// recheck does the checks that the hub before this one did not come to, after it has
// found out which rows are in doubt. An error means that it could not read that.
func (s *Service) recheck(ctx context.Context) error {
	var all []claimed
	if err := s.o.Hub.DB.ReadSnapshot(ctx, func(q *sql.Conn) error {
		if err := s.doubt(ctx, q, `true`); err != nil {
			return err
		}
		woken, err := records(ctx, q, `s.ended_at IS NULL AND s.woken_at IS NOT NULL`)
		if err != nil {
			return err
		}
		for _, r := range woken {
			c := claimed{r: r, doubted: len(s.mates(r.proc)) > 0}
			var at string
			if err := q.QueryRowContext(ctx, `SELECT woken_seq, woken_at FROM local_sessions WHERE peer_id = ?`,
				r.peer).Scan(&c.seq, &at); err != nil {
				return fmt.Errorf("localhub: read a wake: %w", err)
			}
			// This hub checks its own wakes. It can have sent some if an earlier read failed.
			if s.running(r) && at <= envelope.FormatTime(s.started) && at >= envelope.FormatTime(s.o.Hub.Now().Add(-recheckFor)) {
				all = append(all, c)
			}
		}
		return nil
	}); err != nil || len(all) == 0 {
		return err
	}
	for i := range all {
		all[i].w = s.watch(all[i].r, false)
	}
	s.checkWakes(ctx, ctx.Done(), all...)
	return nil
}
