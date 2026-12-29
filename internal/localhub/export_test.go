//go:build linux

package localhub

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/XertroV/vecnet/internal/clientproc"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/localapi"
)

var NewName = newName

const (
	WaitingSQL = waitingSQL
	CutSQL     = cutSQL
	WakeSQL    = wakeSQL
)

func (s *Service) EndGone(ctx context.Context) error { return s.endGone(ctx) }

func (s *Service) ScanOnce(ctx context.Context, now time.Time) error { return s.scanOnce(ctx, now) }

func (s *Service) ReportOnce(ctx context.Context, now time.Time) { s.reportOnce(ctx, now) }

func (s *Service) CloseReportIdle() { s.closeReportIdle() }

// SetReportTransportHook replaces reportTransportHook until the returned function runs.
func SetReportTransportHook(f func(*http.Transport)) func() {
	old := reportTransportHook
	reportTransportHook = f
	return func() { reportTransportHook = old }
}

// SetReportTimeout replaces reportTimeoutOverride until the returned function runs.
func SetReportTimeout(d time.Duration) func() {
	old := reportTimeoutOverride
	reportTimeoutOverride = d
	return func() { reportTimeoutOverride = old }
}

// ScanSeen is the number of live unregistered candidates tracked by the scan.
func (s *Service) ScanSeen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.scanSeen)
}

// SetBeforeRecheckScan replaces beforeRecheckScan until the returned function runs.
func SetBeforeRecheckScan(f func(pid int)) func() {
	old := beforeRecheckScan
	beforeRecheckScan = f
	return func() { beforeRecheckScan = old }
}

// Tail stands for the last call in proc's queue; it is nil when there is none.
func (s *Service) Tail(proc clientproc.ID) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last[proc]
}

// Ended is the ended time in the record that a hook works with.
func (s *Service) Ended(ctx context.Context, pid int, r localapi.HookRequest) (string, error) {
	proc, _ := s.o.Tree.ID(pid)
	rec, err := s.hookRecord(ctx, proc, r)
	return rec.ended, err
}

// Routes is the number of waits that would wake a session.
func (s *Service) Routes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.routes)
}

// Park waits as the waiter of process pid does. It calls read each time after it has
// read the record of the process, and before it goes on with that record.
func (s *Service) Park(ctx context.Context, pid int, read func()) (localapi.WaitResponse, error) {
	proc, _ := s.o.Tree.ID(pid)
	return s.park(ctx, proc, func() (record, bool) {
		rec, err := current(ctx, s.o.Hub.DB, proc)
		read()
		return rec, err == nil && rec.peer != ""
	})
}

// Prompts is the number of processes whose last prompt is known.
func (s *Service) Prompts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.prompted)
}

// Processes is the number of processes that the hub remembers something about.
func (s *Service) Processes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.processes)
}

// Mates is the number of teammates that put the row of process pid in doubt.
func (s *Service) Mates(pid int) int {
	proc, _ := s.o.Tree.ID(pid)
	return len(s.mates(proc))
}

// Recall does what Run does first about the teammates from before the hub started.
func (s *Service) Recall(ctx context.Context) error {
	return s.o.Hub.DB.ReadSnapshot(ctx, func(q *sql.Conn) error { return s.doubt(ctx, q, `true`) })
}

// Claim takes the message at seq for a wake of the session that process pid runs.
func (s *Service) Claim(ctx context.Context, pid int, seq int64) (won bool, err error) {
	proc, _ := s.o.Tree.ID(pid)
	r, err := current(ctx, s.o.Hub.DB, proc)
	if err != nil {
		return false, err
	}
	return s.claim(ctx, r, seq)
}

// Resolve returns the peer that address names for c, and what it is doing.
func (s *Service) Resolve(ctx context.Context, c Caller, address string) (peer string, state localapi.State, err error) {
	r, err := s.resolve(ctx, c, address)
	if err != nil {
		return r.peer, "", err
	}
	return r.peer, s.state(r), nil
}

// Scan registers a Claude session as the scan of the hosts stage will, and
// returns the peer that process pid has then.
func (s *Service) Scan(ctx context.Context, pid int, id, lastActive string) (peer string, err error) {
	at, err := envelope.ParseTime(lastActive)
	if err != nil {
		return "", err
	}
	proc, _ := s.o.Tree.ID(pid)
	err = s.o.Hub.DB.Tx(ctx, func(tx *sql.Tx) error {
		rec, err := s.register(ctx, tx, registration{
			client: localapi.ClientClaude, sessionID: id, proc: proc, eligible: true, at: at,
		}, foundByScan)
		peer = rec.peer
		return err
	})
	return peer, err
}

// Notice adds a notice for peer.
func (s *Service) Notice(ctx context.Context, peer, kind, ref string) error {
	return s.o.Hub.DB.Tx(ctx, func(tx *sql.Tx) error { return s.notice(ctx, tx, peer, kind, ref) })
}

// SetBeforeRecheckChild replaces beforeRecheckChild until the returned function runs.
func SetBeforeRecheckChild(f func()) func() {
	old := beforeRecheckChild
	beforeRecheckChild = f
	return func() { beforeRecheckChild = old }
}

// SetBeforeNextAncestor replaces beforeNextAncestor until the returned function runs.
func SetBeforeNextAncestor(f func()) func() {
	old := beforeNextAncestor
	beforeNextAncestor = f
	return func() { beforeNextAncestor = old }
}

// HookParent runs hookRecord and returns the parent peer on the returned record.
func (s *Service) HookParent(ctx context.Context, pid int, r localapi.HookRequest) (string, error) {
	proc, err := s.clientOf(pid, r.Client, r.SessionID)
	if err != nil {
		return "", err
	}
	rec, err := s.hookRecord(ctx, proc, r)
	return rec.parent, err
}
