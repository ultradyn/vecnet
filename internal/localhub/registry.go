package localhub

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/XertroV/vecnet/internal/agystate"
	"github.com/XertroV/vecnet/internal/clientproc"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/localapi"
)

const (
	roleSession  = "session"
	roleTeammate = "teammate"

	foundByHook = "hook"
	foundByScan = "scan"

	eventStart  = "session-start"
	eventPrompt = "prompt"
	eventTool   = "tool"
	eventStop   = "stop"

	// agyTurnDone is why agy stops at the normal end of a turn.
	agyTurnDone = "NO_TOOL_CALL"

	// askAfter is how long the waits have to come back after a start of the hub.
	askAfter = time.Minute

	// maxAsks is how often in a row an agent is asked for a wait and does not start one. It
	// may not have the tool, and each request costs a call of its model.
	maxAsks = 3
)

// activityLag is how far last_active_at may be behind before endGone saves it.
const activityLag = 10 * time.Minute

// record is one row of local_sessions with its peer's name.
type record struct {
	peer, name        string
	client, sessionID string
	role              string
	proc              clientproc.ID
	headless          bool
	details
	parent, parentVia string // the peer it is linked to, and how
	lead              string // a teammate's: the peer that link found for it
	lastActive, ended string // as stored
}

func (r record) address() string { return localapi.Address(r.client, r.sessionID) }

// details is what a client says about its session. Blank means not known.
type details struct{ clientDir, cwd, version, tmuxPane, title, model string }

// update takes over what is known now.
func (d *details) update(now details) {
	d.clientDir = cmp.Or(now.clientDir, d.clientDir)
	d.cwd = cmp.Or(now.cwd, d.cwd)
	d.version = cmp.Or(now.version, d.version)
	d.tmuxPane = cmp.Or(now.tmuxPane, d.tmuxPane)
	d.title = cmp.Or(now.title, d.title)
	d.model = cmp.Or(now.model, d.model)
}

// registration says that process proc runs session sessionID now.
type registration struct {
	client, sessionID string
	proc              clientproc.ID
	eligible          bool  // may create a record or change its id
	clear             bool  // the client dropped its conversation for a new one
	begins            bool  // the process has the session only since now
	startup           bool  // the client says that the process has just started
	now               int64 // in the unit of proc.Start, or 0
	launch            clientproc.Launch
	launchErr         error // launch may lack a flag
	token             string
	at                time.Time // last activity
	retry             bool      // at is none: a waiter has only come back
	details
}

// querier is a *sql.Tx or the *sql.Conn of a snapshot.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// records returns the records for which where, a constant condition, holds.
func records(ctx context.Context, q querier, where string, args ...any) ([]record, error) {
	rows, err := q.QueryContext(ctx, `SELECT s.peer_id, p.name, s.client, s.session_id, s.role,
			s.pid, s.proc_start, s.boot_id, s.headless,
			s.client_dir, s.cwd, s.version, s.tmux_pane, s.title, s.model,
			coalesce(s.parent_peer_id, ''), coalesce(s.parent_via, ''),
			iif(s.parent_via = 'teammate', coalesce(s.parent_peer_id, ''), ''),
			s.last_active_at, coalesce(s.ended_at, '')
		FROM local_sessions s JOIN peers p ON p.peer_id = s.peer_id WHERE `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("localhub: read sessions: %w", err)
	}
	defer rows.Close()
	var all []record
	for rows.Next() {
		var r record
		if err := rows.Scan(&r.peer, &r.name, &r.client, &r.sessionID, &r.role,
			&r.proc.PID, &r.proc.Start, &r.proc.Boot, &r.headless,
			&r.clientDir, &r.cwd, &r.version, &r.tmuxPane, &r.title, &r.model,
			&r.parent, &r.parentVia, &r.lead, &r.lastActive, &r.ended); err != nil {
			return nil, fmt.Errorf("localhub: read sessions: %w", err)
		}
		all = append(all, r)
	}
	return all, rows.Err()
}

// byPeer returns the record of peer, the zero record if there is none.
func byPeer(ctx context.Context, q querier, peer string) (record, error) {
	found, err := records(ctx, q, `s.peer_id = ?`, peer)
	if err != nil || len(found) == 0 {
		return record{}, err
	}
	return found[0], nil
}

// current returns the record of the session that proc runs, the zero record if
// it has none. After an exec, which changes neither pid nor start time, it can
// be that of the client before.
func current(ctx context.Context, q querier, proc clientproc.ID) (record, error) {
	found, err := records(ctx, q, `s.boot_id = ? AND s.pid = ? AND s.proc_start = ?
		AND s.ended_at IS NULL AND s.client <> 'terminal'`, proc.Boot, proc.PID, proc.Start)
	if err != nil || len(found) == 0 {
		return record{}, err
	}
	return found[0], nil
}

// known returns the records that have or had the id, last active first.
func (s *Service) known(ctx context.Context, q querier, client, id string) ([]record, error) {
	found, err := records(ctx, q, `s.peer_id IN (
		SELECT peer_id FROM local_session_ids WHERE client = ? AND session_id = ?)`, client, id)
	slices.SortFunc(found, s.lastUsed)
	return found, err
}

// lastUsed sorts the last active record first.
func (s *Service) lastUsed(a, b record) int {
	return cmp.Or(cmp.Compare(s.activity(b), s.activity(a)), cmp.Compare(b.peer, a.peer))
}

// activity is r's last activity, also when the database is behind.
func (s *Service) activity(r record) string {
	s.mu.Lock()
	at, ok := s.active[r.peer]
	s.mu.Unlock()
	if !ok {
		return r.lastActive
	}
	return max(r.lastActive, envelope.FormatTime(at))
}

func (s *Service) running(r record) bool { return r.ended == "" && s.o.Tree.Alive(r.proc) }

func excluded(ctx context.Context, q querier, proc clientproc.ID) (is bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM local_excluded WHERE boot_id = ? AND pid = ? AND proc_start = ?)`,
		proc.Boot, proc.PID, proc.Start).Scan(&is)
	if err != nil {
		return false, fmt.Errorf("localhub: read exclusions: %w", err)
	}
	return is, nil
}

// Hook registers the session of a hook run, if it may, and returns what the run
// may show. pid is the process that called.
func (s *Service) Hook(ctx context.Context, pid int, r localapi.HookRequest) (localapi.HookResponse, error) {
	resp := localapi.HookResponse{API: localapi.API}
	proc, err := s.clientOf(pid, r.Client, r.SessionID)
	if err != nil {
		return resp, err
	}
	if r.Event == eventPrompt {
		s.typed(proc, r.SessionID) // not for its waiter, which says prompt too
	}
	if r.Event == eventStart {
		s.mu.Lock()
		s.process(proc).asks = 0
		s.mu.Unlock()
	}
	rec, err := s.hookRecord(ctx, proc, r)
	if err != nil || rec.role != roleSession {
		return resp, err
	}
	resp.Registered = true
	resp.Peer, resp.Address, resp.Name = rec.peer, rec.address(), rec.name
	turnDone := r.Client == localapi.ClientAgy && r.Event == eventStop && r.Termination == agyTurnDone
	if turnDone && !r.Continuation {
		if resp.AskWait, err = s.askWait(ctx, rec); err != nil {
			return resp, err
		}
	}
	if r.Event == eventPrompt {
		s.mu.Lock()
		delete(s.atStop, rec.peer)
		s.mu.Unlock()
		s.promptCame(rec)
	}
	// What is shown before a turn could no longer wake a resumed session.
	if r.Event == eventPrompt || r.Event == eventTool || turnDone {
		err = s.show(ctx, rec, &resp, turnDone)
	}
	if r.Client == localapi.ClientClaude {
		s.came(rec, resp.Messages, r.Event == eventPrompt)
	}
	return resp, err
}

// askWait reports whether the agent of r's agy session, which has ended its turn, is
// to be asked for a vecnet_wait. Only a session that others know of needs one, and a
// session that was open before vecnet was installed can have the hooks without the
// tool.
func (s *Service) askWait(ctx context.Context, r record) (ask bool, err error) {
	s.mu.Lock()
	asks := s.process(r.proc).asks
	s.mu.Unlock()
	if r.headless || asks >= maxAsks || s.o.Hub.Now().Sub(s.started) < askAfter || !s.mayWait(r) {
		return false, nil
	}
	if err := s.o.Hub.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM thread_participants WHERE peer_id = ?1)
		OR EXISTS (SELECT 1 FROM local_sessions WHERE parent_peer_id = ?1 OR peer_id = ?1 AND parent_peer_id IS NOT NULL)`,
		r.peer).Scan(&ask); err != nil {
		return false, fmt.Errorf("localhub: read who knows a session: %w", err)
	}
	if !ask || !s.o.Tree.HasServer(r.proc.PID) {
		return false, nil
	}
	s.mu.Lock()
	s.process(r.proc).asks++
	s.mu.Unlock()
	return true, nil
}

// hookRecord registers the session of a hook run in proc, if it may, and returns
// its record: the zero record when the run's conversation is not the one that its
// process has open, or is not known.
func (s *Service) hookRecord(ctx context.Context, proc clientproc.ID, r localapi.HookRequest) (record, error) {
	if !slices.Contains([]string{eventStart, eventPrompt, eventTool, eventStop}, r.Event) {
		return record{}, invalid("event", "event must be session-start, prompt, tool or stop")
	}
	belongs := s.heardHook(proc, r)
	if r.Event == eventPrompt {
		s.notePrompt(proc)
	}
	now := s.o.Tree.Now()
	done, err := s.queue(ctx, proc)
	if err != nil {
		return record{}, err
	}
	defer done()

	reg, open := s.observe(ctx, proc, r)
	reg.now = now
	if !open {
		return record{}, nil
	}
	var before, rec record
	var live bool
	if err := s.o.Hub.DB.ReadSnapshot(ctx, func(q *sql.Conn) (err error) {
		before, rec, err = s.decide(ctx, q, reg, foundByHook)
		if err != nil || rec != before || !reg.eligible || rec.peer == "" {
			return err
		}
		live, err = s.tokenLive(ctx, q, reg.token)
		return err
	}); err != nil {
		return record{}, err
	}
	wrote := rec != before || live
	if wrote {
		if err := s.write(ctx, func(tx *sql.Tx) (err error) {
			rec, err = s.register(ctx, tx, reg, foundByHook)
			return err
		}); err != nil {
			return record{}, err
		}
	}
	if rec.client != r.Client || rec.sessionID != r.SessionID {
		return record{}, nil
	}
	belongs(rec.peer, reg.at)
	if !wrote && rec.role == roleTeammate {
		if rec.parentVia == "" {
			// Its lead may have registered since. Check for a cycle in the read path so a
			// refused link never opens a write tx.
			var lead record
			var refused bool
			if err := s.o.Hub.DB.ReadSnapshot(context.WithoutCancel(ctx), func(q *sql.Conn) (err error) {
				lead, err = s.lead(context.WithoutCancel(ctx), q, "", reg.launch.ParentSessionID)
				if err != nil || lead.peer == "" {
					return err
				}
				refused, err = wouldCycle(context.WithoutCancel(ctx), q, rec.peer, lead.peer)
				return err
			}); err != nil {
				return record{}, err
			}
			if lead.peer != "" && !refused {
				if err := s.write(ctx, func(tx *sql.Tx) (err error) {
					lead, err = s.link(ctx, tx, rec, reg.launch, "")
					return err
				}); err != nil {
					return record{}, err
				}
				if lead.peer != "" {
					rec.parent, rec.parentVia, rec.lead = lead.peer, parentViaTeammate, lead.peer
				}
			}
		}
	}
	s.mu.Lock()
	if !reg.retry {
		s.active[rec.peer] = reg.at
	}
	if before.peer != rec.peer {
		delete(s.active, before.peer)
		delete(s.atStop, before.peer)
	}
	s.mu.Unlock()
	if before.peer != rec.peer || before.sessionID != rec.sessionID {
		s.o.Hub.Log.Notify(before.peer, rec.peer, proc.Key())
	}
	return rec, nil
}

// clientOf checks what a request says about its session and finds the client's
// process.
func (s *Service) clientOf(pid int, client, sessionID string) (clientproc.ID, error) {
	if client != localapi.ClientClaude && client != localapi.ClientAgy {
		return clientproc.ID{}, invalid("client", "client must be claude or agy")
	}
	if !localapi.ValidSessionID(sessionID) {
		return clientproc.ID{}, invalid("session_id", "session_id is not a session id")
	}
	proc, _, ok := s.o.Tree.Nearest(pid, client)
	if !ok {
		return clientproc.ID{}, callerUnknown()
	}
	return proc, nil
}

func invalid(field, message string) error {
	e := hub.E(http.StatusUnprocessableEntity, localapi.CodeInvalidValue, message)
	e.Details["field"] = field
	return e
}

// observe reads what the client's own files and arguments add to a hook. open is
// false for an agy conversation that is not on screen.
func (s *Service) observe(ctx context.Context, proc clientproc.ID, r localapi.HookRequest) (reg registration, open bool) {
	reg = registration{
		client: r.Client, sessionID: r.SessionID, proc: proc, token: r.LaunchToken, at: s.o.Hub.Now(), retry: r.Retry,
		begins:  r.Event == eventStart && r.Source != "compact",
		startup: r.Source == "startup",
		details: details{cwd: r.Cwd, title: r.Title, model: r.Model},
	}
	reg.launch, reg.launchErr = s.o.Tree.Launch(proc.PID, r.Client)
	if r.Client == localapi.ClientAgy {
		id, dataDir, ok := s.o.Tree.AgyConversation(proc.PID)
		if !ok || id != r.SessionID {
			return registration{}, false
		}
		reg.eligible, reg.clear = true, r.Event == eventStart
		row, _ := agystate.Read(ctx, dataDir, id)
		reg.clientDir, reg.tmuxPane, reg.title = dataDir, r.TmuxPane, row.Title
		return reg, true
	}
	reg.eligible = r.Event == eventStart || r.Event == eventPrompt
	reg.clear = r.Event == eventStart && r.Source == "clear"
	reg.clientDir = cmp.Or(r.ClientDir, filepath.Join(s.o.Paths.Home, ".claude"))
	// The row lags behind the payload, so the payload wins. During /branch the row
	// still names the session before, and then it says nothing about this one.
	if row, err := s.claudeRow(reg.clientDir, proc); err == nil && row.SessionID == r.SessionID {
		known := details{cwd: row.Cwd, title: row.Name, version: row.Version, tmuxPane: tmuxPane(row.Tmux)}
		known.update(reg.details)
		reg.details = known
	}
	return reg, true
}

// tmuxPane returns the pane of session:@window.%pane.
func tmuxPane(place string) string {
	if i := strings.LastIndexByte(place, '%'); i >= 0 {
		return place[i:]
	}
	return ""
}

// decide applies the rules of section 10.1. now is the record of the process,
// next what it has to be; they are equal when there is nothing to write. A new
// record has no peer yet.
func (s *Service) decide(ctx context.Context, q querier, r registration, foundBy string) (now, next record, err error) {
	if out, err := excluded(ctx, q, r.proc); err != nil || out {
		return record{}, record{}, err
	}
	if now, err = current(ctx, q, r.proc); err != nil {
		return record{}, record{}, err
	}
	scan := foundBy == foundByScan
	if scan && now.peer != "" {
		return now, now, nil
	}
	next = now
	if now.client != r.client || now.sessionID != r.sessionID {
		if !r.eligible {
			return now, now, nil
		}
		if next, err = s.recordFor(ctx, q, r, now); err != nil {
			return record{}, record{}, err
		}
		if scan && next.peer != "" && next.sessionID != r.sessionID {
			return now, now, nil // it had this id before a /clear; only a hook may give it back
		}
	}

	next.ended = "" // it may be an earlier session of this same process
	moved := next.proc != r.proc
	if moved {
		next.proc = r.proc
		next.version, next.tmuxPane = "", "" // those of the process before
	}
	if next.sessionID != r.sessionID {
		next.sessionID, next.title = r.sessionID, ""
	}
	// Claude's payload has a title only in the hooks that may register. In the
	// others r.title is the row's, which must not take turns with the payload's.
	if !r.eligible && next.title != "" {
		r.title = ""
	}
	next.details.update(r.details)
	// Arguments that cannot be read say nothing new about a process seen before.
	// For another one, nothing may count on a user who sits in front of it.
	if r.launchErr == nil || moved {
		next.headless = r.launch.Headless || r.launchErr != nil
		next.role = roleSession
		if r.launch.AgentID != "" {
			next.role = roleTeammate
		}
	}
	return now, next, nil
}

// recordFor finds the record that gets r's id, which is not the current one of
// now, the record of the process. It is a new one if it has no peer.
func (s *Service) recordFor(ctx context.Context, q querier, r registration, now record) (record, error) {
	known, err := s.known(ctx, q, r.client, r.sessionID)
	if err != nil {
		return record{}, err
	}
	// As in find: those that have the id now come before those that had it before a /clear.
	holders := slices.DeleteFunc(slices.Clone(known), func(k record) bool { return k.sessionID != r.sessionID })
	switch had := slices.ContainsFunc(known, func(k record) bool { return k.peer == now.peer }); {
	case len(holders) > 0 && !slices.ContainsFunc(holders, s.running):
		return holders[0], nil
	case had, now.client == r.client && r.clear && len(known) == 0:
		return now, nil
	case len(known) > 0 && !slices.ContainsFunc(known, s.running):
		return known[0], nil
	}
	return record{client: r.client}, nil
}

// register makes r's session the current one of its process and returns the
// process's record. foundByScan may add a record, but never changes the id of one,
// and does nothing for a process that has one.
func (s *Service) register(ctx context.Context, tx *sql.Tx, r registration, foundBy string) (record, error) {
	now, next, err := s.decide(ctx, tx, r, foundBy)
	if err != nil {
		return record{}, err
	}
	created := next.peer == ""
	if next != now {
		if err := s.store(ctx, tx, r, now, &next, foundBy); err != nil {
			return record{}, err
		}
	} else if created || !r.eligible || !localapi.ValidLaunchToken(r.token) {
		return next, nil
	}
	switch {
	case created || next.role == roleTeammate && next.parentVia == "":
		tok := ""
		if r.eligible {
			tok = r.token
		}
		lead, err := s.link(ctx, tx, next, r.launch, tok)
		if err != nil {
			return record{}, err
		}
		if lead.peer != "" {
			next.parent, next.parentVia, next.lead = lead.peer, parentViaTeammate, lead.peer
		} else if created && next.role == roleSession {
			if next.parent, next.parentVia, err = parentLink(ctx, tx, next.peer); err != nil {
				return record{}, err
			}
		}
	case r.eligible && localapi.ValidLaunchToken(r.token):
		if err := s.linkToken(ctx, tx, next, r.token); err != nil {
			return record{}, err
		}
		if next.parent, next.parentVia, err = parentLink(ctx, tx, next.peer); err != nil {
			return record{}, err
		}
	}
	return next, nil
}

// store writes next, which differs from now, the record of the process. It creates the
// peer of a new record.
func (s *Service) store(ctx context.Context, tx *sql.Tx, r registration, now record, next *record, foundBy string) error {
	at := envelope.FormatTime(s.o.Hub.Now())
	if now.peer != "" && now.peer != next.peer {
		if err := s.end(ctx, tx, now, r.now, at); err != nil {
			return err
		}
	}
	created := next.peer == ""
	if created {
		next.name = newName()
		var err error
		if next.peer, err = s.o.Hub.InsertLocalPeer(ctx, tx, s.o.Machine, next.name); err != nil {
			return err
		}
	}
	if created || !r.retry {
		next.lastActive = max(next.lastActive, envelope.FormatTime(r.at))
	}
	if err := save(ctx, tx, *next, foundBy, at); err != nil {
		return err
	}
	if next.role == roleSession && next.parentVia == parentViaTeammate {
		// save() cleared the teammate link when a person resumed the conversation.
		next.parent, next.parentVia, next.lead = "", "", ""
	}
	return s.stay(ctx, tx, *next, r, at)
}

// save writes r, which runs now. foundBy and at are for a new record only. A teammate's
// conversation that a person has resumed is a session like any other, and loses its lead.
func save(ctx context.Context, tx *sql.Tx, r record, foundBy, at string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO local_sessions(peer_id, client, session_id, role, found_by,
			boot_id, pid, proc_start, headless,
			client_dir, cwd, version, tmux_pane, title, model, created_at, last_active_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (peer_id) DO UPDATE SET session_id = excluded.session_id, role = excluded.role,
			boot_id = excluded.boot_id, pid = excluded.pid, proc_start = excluded.proc_start, headless = excluded.headless,
			client_dir = excluded.client_dir, cwd = excluded.cwd, version = excluded.version, tmux_pane = excluded.tmux_pane,
			title = excluded.title, model = excluded.model, last_active_at = excluded.last_active_at, ended_at = NULL,
			parent_peer_id = iif(excluded.role = 'session' AND parent_via = 'teammate', NULL, parent_peer_id),
			parent_via = iif(excluded.role = 'session' AND parent_via = 'teammate', NULL, parent_via)`,
		r.peer, r.client, r.sessionID, r.role, foundBy,
		r.proc.Boot, r.proc.PID, r.proc.Start, r.headless,
		r.clientDir, r.cwd, r.version, r.tmuxPane, r.title, r.model, at, r.lastActive)
	if err != nil {
		return fmt.Errorf("localhub: save session: %w", err)
	}
	return nil
}

// end marks r as not running, unless it has moved to another process. now is at in the unit
// of proc.Start.
func (s *Service) end(ctx context.Context, tx *sql.Tx, r record, now int64, at string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE local_sessions SET ended_at = ?, last_active_at = ?
		WHERE peer_id = ? AND ended_at IS NULL AND boot_id = ? AND pid = ? AND proc_start = ?`,
		at, s.activity(r), r.peer, r.proc.Boot, r.proc.PID, r.proc.Start); err != nil {
		return fmt.Errorf("localhub: end session: %w", err)
	}
	return leave(ctx, tx, r.proc, now)
}

// stay notes that the process of rec has its session, and puts in doubt who that concerns.
// When r is not the start of the session, the hub has missed that, and the process can have
// had the session for as long as the hub thought that it had the one before.
func (s *Service) stay(ctx context.Context, tx *sql.Tx, rec record, r registration, at string) error {
	var id, since int64
	var left, same bool
	var before string
	err := tx.QueryRowContext(ctx, `SELECT stay, since, until IS NOT NULL, lead_id, client = ? AND session_id = ? AND peer_id = ?
		FROM local_session_ids WHERE boot_id = ? AND pid = ? AND proc_start = ? ORDER BY stay DESC LIMIT 1`,
		rec.client, rec.sessionID, rec.peer, rec.proc.Boot, rec.proc.PID, rec.proc.Start).Scan(&id, &since, &left, &before, &same)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("localhub: read session id: %w", err)
	}
	lead := ""
	if rec.role == roleTeammate {
		lead = cmp.Or(r.launch.ParentSessionID, before) // the arguments cannot be read at times
	}
	if same {
		if !left && lead == before {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE local_session_ids SET until = NULL, lead_id = ? WHERE stay = ?`, lead, id)
	} else {
		if r.begins && (err == nil || !r.startup) { // else it can have had it from its start on
			since = r.now
		}
		if err := leave(ctx, tx, rec.proc, r.now); err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `INSERT INTO local_session_ids(client, session_id, peer_id, boot_id, pid, proc_start, since, lead_id, first_seen)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING stay`, rec.client, rec.sessionID, rec.peer,
			rec.proc.Boot, rec.proc.PID, rec.proc.Start, since, lead, at).Scan(&id)
	}
	if err != nil {
		return fmt.Errorf("localhub: save session id: %w", err)
	}
	if err := s.doubt(ctx, tx, `lead.stay = ?`, id); err != nil {
		return err
	}
	return s.doubt(ctx, tx, `mate.stay = ?`, id)
}

// leave notes that proc does not have its session any more.
func leave(ctx context.Context, tx *sql.Tx, proc clientproc.ID, now int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE local_session_ids SET until = nullif(?, 0)
		WHERE boot_id = ? AND pid = ? AND proc_start = ? AND until IS NULL`, now, proc.Boot, proc.PID, proc.Start); err != nil {
		return fmt.Errorf("localhub: save session id: %w", err)
	}
	return nil
}

// Exclude keeps the calling client process out and ends its record.
func (s *Service) Exclude(ctx context.Context, pid int, r localapi.ExcludeRequest) error {
	proc, err := s.clientOf(pid, r.Client, r.SessionID)
	if err != nil {
		return err
	}
	done, err := s.queue(ctx, proc)
	if err != nil {
		return err
	}
	defer done()
	var same bool
	if err := s.o.Hub.DB.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM local_excluded WHERE boot_id = ? AND pid = ? AND proc_start = ? AND client = ? AND session_id = ?)`,
		proc.Boot, proc.PID, proc.Start, r.Client, r.SessionID).Scan(&same); err != nil {
		return fmt.Errorf("localhub: read exclusions: %w", err)
	}
	if same {
		return nil
	}
	var rec record
	if err := s.write(ctx, func(tx *sql.Tx) (err error) {
		at := envelope.FormatTime(s.o.Hub.Now())
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_excluded(boot_id, pid, proc_start, client, session_id, seen_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (boot_id, pid, proc_start) DO UPDATE SET client = excluded.client, session_id = excluded.session_id`,
			proc.Boot, proc.PID, proc.Start, r.Client, r.SessionID, at); err != nil {
			return fmt.Errorf("localhub: save exclusion: %w", err)
		}
		if rec, err = current(ctx, tx, proc); err != nil || rec.peer == "" {
			return err
		}
		return s.end(ctx, tx, rec, s.o.Tree.Now(), at)
	}); err != nil {
		return err
	}
	if rec.peer != "" {
		s.ended(rec)
	}
	return nil
}

// ended follows the commit that ended the records.
func (s *Service) ended(all ...record) {
	for _, r := range all {
		s.mu.Lock()
		delete(s.active, r.peer)
		delete(s.atStop, r.peer)
		s.mu.Unlock()
		s.o.Hub.Log.Notify(r.peer, r.proc.Key())
	}
}

// endGone ends the records whose process is gone, deletes the exclusions of
// such processes, and saves activity that the database is far behind on.
func (s *Service) endGone(ctx context.Context) error {
	var running []record
	var out []exclusion
	if err := s.o.Hub.DB.ReadSnapshot(ctx, func(q *sql.Conn) (err error) {
		if running, err = records(ctx, q, `s.ended_at IS NULL AND s.client <> 'terminal'`); err != nil {
			return err
		}
		out, err = exclusions(ctx, q)
		return err
	}); err != nil {
		return err
	}
	var gone, behind []record
	for _, r := range running {
		saved, err := envelope.ParseTime(r.lastActive)
		if err != nil {
			return fmt.Errorf("localhub: last activity of %s: %w", r.peer, err)
		}
		s.mu.Lock()
		at := s.active[r.peer]
		s.mu.Unlock()
		if !s.o.Tree.Alive(r.proc) {
			gone = append(gone, r)
		} else if at.Sub(saved) > activityLag {
			behind = append(behind, r)
		}
	}
	out = slices.DeleteFunc(out, func(x exclusion) bool { return s.o.Tree.Alive(x.proc) })
	s.mu.Lock()
	processes := maps.Clone(s.processes)
	s.mu.Unlock()
	for proc := range processes {
		if !s.o.Tree.Alive(proc) {
			s.mu.Lock()
			delete(s.processes, proc)
			s.mu.Unlock()
		}
	}
	if len(gone)+len(behind)+len(out) == 0 {
		return nil
	}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		at := envelope.FormatTime(s.o.Hub.Now())
		for _, r := range gone {
			if err := s.end(ctx, tx, r, s.o.Tree.Now(), at); err != nil {
				return err
			}
		}
		for _, r := range behind {
			if _, err := tx.ExecContext(ctx, `UPDATE local_sessions SET last_active_at = max(last_active_at, ?) WHERE peer_id = ?`,
				s.activity(r), r.peer); err != nil {
				return fmt.Errorf("localhub: save activity: %w", err)
			}
		}
		for _, x := range out {
			if _, err := tx.ExecContext(ctx, `DELETE FROM local_excluded WHERE boot_id = ? AND pid = ? AND proc_start = ?`,
				x.proc.Boot, x.proc.PID, x.proc.Start); err != nil {
				return fmt.Errorf("localhub: delete exclusion: %w", err)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	s.ended(gone...)
	return nil
}

// exclusion is a process that stays out, and the session it runs.
type exclusion struct {
	proc    clientproc.ID
	address string
}

func exclusions(ctx context.Context, q querier) ([]exclusion, error) {
	rows, err := q.QueryContext(ctx, `SELECT pid, proc_start, boot_id, client, session_id FROM local_excluded`)
	if err != nil {
		return nil, fmt.Errorf("localhub: read exclusions: %w", err)
	}
	defer rows.Close()
	var all []exclusion
	for rows.Next() {
		var x exclusion
		var client, id string
		if err := rows.Scan(&x.proc.PID, &x.proc.Start, &x.proc.Boot, &client, &id); err != nil {
			return nil, fmt.Errorf("localhub: read exclusions: %w", err)
		}
		x.address = localapi.Address(client, id)
		all = append(all, x)
	}
	return all, rows.Err()
}

// optedOut returns the addresses of the sessions that stay out now. Nothing may
// name or reach a record with such an address, also one from an earlier run.
func (s *Service) optedOut(ctx context.Context, q querier) (map[string]bool, error) {
	all, err := exclusions(ctx, q)
	out := map[string]bool{}
	for _, x := range all {
		if s.o.Tree.Alive(x.proc) {
			out[x.address] = true
		}
	}
	return out, err
}
