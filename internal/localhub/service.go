// Package localhub is what a local hub adds to package hub: one record for each
// client session on this machine, found through the client's process. Its rules
// are section 10 of
// docs/superpowers/specs/2026-12-24-local-sessions-interfaces.md.
package localhub

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/XertroV/vecnet/internal/clientproc"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/selfupdate"
)

const (
	recheckEvery = time.Minute // while it fails
	pruneEvery   = time.Hour
)

// Options is what a Service works with.
type Options struct {
	Hub     *hub.Hub
	Machine string // the machine principal
	Paths   localapi.Paths
	Tree    clientproc.Tree
	Version string
	Stop    <-chan struct{}     // closed when the server begins to shut down; ends the waits
	Update  *selfupdate.Service // nil when updates cannot run
	Sibling string              // the vecnet beside this hub, for the commands after an update

	Poll, WakeCheck time.Duration // 0 means 2 s and 10 s

	// Run runs a program; nil does so for real.
	Run func(ctx context.Context, name string, args ...string) ([]byte, error)
}

// Service is the behaviour of one local hub.
type Service struct {
	o       Options
	started time.Time

	mu     sync.Mutex
	last   map[clientproc.ID]chan struct{} // closed when the last call in the process's queue is done
	active map[string]time.Time            // a running session's last activity, by peer; the database may be behind
	leases map[string]*lease               // who may show mail, by peer
	missed map[string]missed               // what hooks got and did not report, by delivery id or noticeKey
	atStop map[string][]string             // the deliveries that agy's stop hooks got since the last prompt and may have shown, by peer
	failed string                          // the last database write's error, blank if it succeeded

	routes   map[string]*wait            // the parked wait that wakes a session, by routeKey
	parked   map[clientproc.ID]int       // how many waits a process has, also those that are no route
	prompted map[clientproc.ID]time.Time // the last prompt of a process, for promptFor or longer
	wakes    map[clientproc.ID]*wake     // the last wake of a process, until it is checked

	processes map[clientproc.ID]*process // nil at first; see Service.process
	scanSeen  map[scanKey]time.Time      // when each live unreported process and id was first seen

	updates updates
	report  reporter
}

// New returns a Service. Its timers need Run, and its updates RunUpdates.
func New(o Options) *Service {
	o.Poll = cmp.Or(o.Poll, 2*time.Second)
	o.WakeCheck = cmp.Or(o.WakeCheck, 10*time.Second)
	return &Service{
		o: o, started: o.Hub.Now(),
		last: map[clientproc.ID]chan struct{}{}, active: map[string]time.Time{},
		leases: map[string]*lease{}, missed: map[string]missed{}, atStop: map[string][]string{},
		routes: map[string]*wait{}, parked: map[clientproc.ID]int{}, prompted: map[clientproc.ID]time.Time{}, wakes: map[clientproc.ID]*wake{},
		scanSeen: map[scanKey]time.Time{},
		updates:  updates{file: readUpdates(o.Paths, o.Version)},
	}
}

// Run does the periodic work until ctx ends. An error is logged, and the work
// is tried again at its next time.
func (s *Service) Run(ctx context.Context) {
	do := func(what string, f func(context.Context) error) (ok bool) {
		err := f(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("local hub: "+what, "err", err)
		}
		return err == nil
	}
	every := func(d time.Duration, what string, f func(context.Context) error) {
		t := time.NewTicker(d)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				do(what, f)
			}
		}
	}
	var others sync.WaitGroup
	defer others.Wait()
	others.Go(func() { // once it has worked, never again
		for !do("check the last wakes", s.recheck) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(recheckEvery):
			}
		}
	})
	// By itself, because it can take long when the hub was off for weeks.
	others.Go(func() {
		do("delete old messages", s.prune)
		every(pruneEvery, "delete old messages", s.prune)
	})
	others.Go(func() {
		s.runReporter(ctx)
	})
	// Reset a timer after each pass instead of using a fixed-grid ticker so
	// every gap is at least scanEvery and three passes always reach scanSettle.
	t := time.NewTimer(scanEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			do("scan sessions", func(ctx context.Context) error {
				return s.scanOnce(ctx, s.o.Hub.Now())
			})
			if ctx.Err() != nil {
				return
			}
			t.Reset(scanEvery)
		}
	}
}

func (s *Service) prune(ctx context.Context) error {
	err := s.o.Hub.PruneLocal(ctx)
	s.wrote(ctx, err)
	return err
}

// queue waits until all earlier calls for proc are done, and returns the
// function that lets the next one go.
func (s *Service) queue(ctx context.Context, proc clientproc.ID) (func(), error) {
	mine := make(chan struct{})
	s.mu.Lock()
	ahead := s.last[proc]
	s.last[proc] = mine
	s.mu.Unlock()
	done := func() {
		s.mu.Lock()
		if s.last[proc] == mine {
			delete(s.last, proc)
		}
		s.mu.Unlock()
		close(mine)
	}
	if ahead == nil {
		return done, nil
	}
	select {
	case <-ahead:
		return done, nil
	case <-ctx.Done():
		go func() { // the call behind this one still waits for the one ahead
			<-ahead
			done()
		}()
		return nil, ctx.Err()
	}
}

// write runs f in a transaction.
func (s *Service) write(ctx context.Context, f func(tx *sql.Tx) error) error {
	err := s.o.Hub.DB.Tx(ctx, f)
	s.wrote(ctx, err)
	return err
}

// wrote keeps the error of a database write for Status. A refusal says nothing
// about the database, nor does a caller that has gone.
func (s *Service) wrote(ctx context.Context, err error) {
	var refused *hub.APIError
	if errors.As(err, &refused) || errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed = ""
	if err != nil {
		s.failed = err.Error()
	}
}
