package localhub

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/XertroV/vecnet/internal/agystate"
	"github.com/XertroV/vecnet/internal/clientproc"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/localapi"
)

const (
	formatOK = "ok"

	// statusBy is how long after its last activity an interactive Claude session
	// must have a status in its row.
	statusBy = time.Minute

	// overFor is how long the turn of a process must have been over before a row in
	// doubt that still says busy counts as wrong.
	overFor = 3 * time.Second

	// openFor is how long, in units of clientproc.ID.Start, a teammate's process can start
	// after its lead has asked for it: the shell in its new pane starts first.
	openFor = 1000
)

// process is what the hub knows of a client's process beside what the client records.
type process struct {
	session  string    // the id in Claude's last start or prompt, or agy's last prompt
	requests int       // how many have come that say that it works
	prompts  int       // how many its user has typed since its last stop
	ahead    bool      // the last stop had more than one prompt, so a typed-ahead turn may be under way
	over     time.Time // when its last turn ended, zero while it may be in one
	behind   bool      // the last stop left an agent or a teammate at work, so the row says busy
	mate     bool      // a teammate was among them, which mates may not hold: it can be from before the hub

	// Once a Claude session has started a teammate, the row of its process can say busy
	// for good, whatever session the process runs later. While there are any here, the
	// row is in doubt.
	mates []clientproc.ID

	asks int // how many requests for a vecnet_wait its agy session got since the last one was parked

	unsure []unsure // what the hooks of a Claude session's prompts got
}

// state is what r's session is doing now.
func (s *Service) state(r record) localapi.State {
	state, _, _ := s.look(r)
	return state
}

// look is state with the format of what r's client records (ok, TextUnsupportedVersion,
// or blank when there was nothing to tell it from) and when the client last updated it.
func (s *Service) look(r record) (state localapi.State, format string, updated time.Time) {
	state, format, updated = s.recordedDetail(r)
	if r.client == localapi.ClientClaude && state == localapi.StateWorking && s.turnOver(r.proc) {
		state = localapi.StateIdle
	}
	return state, format, updated
}

// recorded reads what r's client itself records about the session, because no hook
// runs after Esc.
func (s *Service) recorded(r record) (state localapi.State, format string) {
	state, format, _ = s.recordedDetail(r)
	return state, format
}

func (s *Service) recordedDetail(r record) (state localapi.State, format string, updated time.Time) {
	switch {
	case r.client == localapi.ClientTerminal:
		return localapi.StateIdle, "", time.Time{}
	case !s.running(r):
		return localapi.StateNotRunning, "", time.Time{}
	case r.client == localapi.ClientAgy:
		return s.lookAgy(r)
	case r.client != localapi.ClientClaude:
		return localapi.StateUnknown, "", time.Time{}
	}
	row, err := s.claudeRow(r.clientDir, r.proc)
	if errors.Is(err, clientproc.ErrFormat) {
		return localapi.StateUnknown, localapi.TextUnsupportedVersion, time.Time{}
	}
	if err != nil {
		return localapi.StateUnknown, "", time.Time{}
	}
	if row.SessionID == r.sessionID {
		updated = row.Updated
	}
	// Claude writes the row before it has a status, and a headless session may
	// never get one. In any other the status has moved.
	if row.Status == "" && (r.headless || s.activity(r) >= envelope.FormatTime(s.o.Hub.Now().Add(-statusBy))) {
		return localapi.StateUnknown, "", updated
	}
	state = clientproc.ClaudeState(row.Status)
	if state == localapi.StateUnknown {
		return state, localapi.TextUnsupportedVersion, updated
	}
	if row.SessionID != r.sessionID { // the row lags behind a change of id
		state = localapi.StateUnknown
	}
	return state, formatOK, updated
}

// claudeRow reads the row of proc. When it says idle and no teammate runs any more, it is
// right again.
func (s *Service) claudeRow(dir string, proc clientproc.ID) (clientproc.ClaudeRow, error) {
	mates := s.mates(proc)
	row, err := s.o.Tree.ClaudeRow(dir, proc)
	if err == nil && row.Status == "idle" && len(mates) > 0 && !slices.ContainsFunc(mates, s.o.Tree.Alive) {
		s.mu.Lock()
		if p := s.process(proc); slices.Equal(p.mates, mates) { // no other has started since
			p.mates = nil
		}
		s.mu.Unlock()
	}
	return row, err
}

// process returns what is known of proc. The caller holds s.mu.
func (s *Service) process(proc clientproc.ID) *process {
	if s.processes == nil {
		s.processes = map[clientproc.ID]*process{}
	}
	if s.processes[proc] == nil {
		s.processes[proc] = &process{}
	}
	return s.processes[proc]
}

// mates returns the teammates that put the row of proc in doubt.
func (s *Service) mates(proc clientproc.ID) []clientproc.ID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.process(proc).mates
}

// inDoubt reports whether the row can say busy although the turn is over. The caller holds
// Service.mu.
func (p *process) inDoubt() bool { return len(p.mates) > 0 || p.behind }

// doubt puts the rows of the processes in doubt that have started a teammate: those that
// had the session, which its arguments name, when its process started. More than one can
// have had it, and nothing tells which of them it was. A teammate starts none. where, a
// constant condition, selects stays of the teammate and of the lead, mate and lead.
func (s *Service) doubt(ctx context.Context, q querier, where string, args ...any) error {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT lead.boot_id, lead.pid, lead.proc_start, mate.pid, mate.proc_start
		FROM local_session_ids mate JOIN local_session_ids lead
			ON lead.client = 'claude' AND lead.session_id = mate.lead_id AND lead.boot_id = mate.boot_id
		WHERE mate.lead_id <> '' AND lead.lead_id = ''
			AND max(lead.since, CAST(lead.proc_start AS INT)) <= CAST(mate.proc_start AS INT)
			AND (lead.until IS NULL OR lead.until + ? >= CAST(mate.proc_start AS INT))
			AND `+where, append([]any{openFor}, args...)...)
	if err != nil {
		return fmt.Errorf("localhub: read who started a teammate: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var lead, mate clientproc.ID
		if err := rows.Scan(&lead.Boot, &lead.PID, &lead.Start, &mate.PID, &mate.Start); err != nil {
			return fmt.Errorf("localhub: read who started a teammate: %w", err)
		}
		mate.Boot = lead.Boot
		s.mu.Lock()
		if p := s.process(lead); !slices.Contains(p.mates, mate) { // which can have ended, and the row still says busy
			p.mates = append(p.mates, mate)
		}
		s.mu.Unlock()
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("localhub: read who started a teammate: %w", err)
	}
	return nil
}

func (s *Service) lookAgy(r record) (state localapi.State, format string, updated time.Time) {
	row, err := agystate.Read(context.Background(), r.clientDir, r.sessionID)
	if errors.Is(err, agystate.ErrFormat) {
		return localapi.StateUnknown, localapi.TextUnsupportedVersion, time.Time{}
	}
	if err != nil {
		return localapi.StateUnknown, "", time.Time{}
	}
	updated = row.Updated
	if row.Status == "" { // agy writes the row about a second after the first turn began
		return localapi.StateUnknown, "", updated
	}
	if state = agystate.State(row.Status); state == localapi.StateUnknown {
		return state, localapi.TextUnsupportedVersion, updated
	}
	if open, _, _ := s.o.Tree.AgyConversation(r.proc.PID); open != r.sessionID { // no hook has told of the change yet
		state = localapi.StateUnknown
	}
	return state, formatOK, updated
}
