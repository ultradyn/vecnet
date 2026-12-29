package localhub

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localconfig"
)

// listedFor is how long a stopped session stays in the default list.
const listedFor = 7 * 24 * time.Hour

// Sessions lists the machine's sessions: running ones first, then by last
// activity. Without all it leaves out those that stopped over 7 days ago.
func (s *Service) Sessions(ctx context.Context, all bool) ([]localapi.Session, error) {
	list, _, err := s.list(ctx, all)
	return list, err
}

// Whoami describes c, which for a teammate is its lead.
func (s *Service) Whoami(ctx context.Context, c Caller) (localapi.Whoami, error) {
	r, err := byPeer(ctx, s.o.Hub.DB, c.Peer)
	if err != nil {
		return localapi.Whoami{}, err
	}
	if r.peer == "" {
		return localapi.Whoami{}, notRegistered()
	}
	parent, err := s.parentOf(ctx, r)
	if err != nil {
		return localapi.Whoami{}, err
	}
	w := localapi.Whoami{API: localapi.API, Address: r.address(), Name: r.name, Client: r.client, Wake: s.hasRoute(r)}
	if parent.peer != "" {
		w.Parent = new(parent.address())
	}
	return w, nil
}

// Status describes the hub itself.
func (s *Service) Status(ctx context.Context) (localapi.Status, error) {
	list, formats, err := s.list(ctx, false)
	if err != nil {
		return localapi.Status{}, err
	}
	st := localapi.Status{
		API: localapi.API, Version: s.o.Version, StartedAt: envelope.FormatTime(s.started),
		Sessions: localapi.StatusSessions{Listed: len(list)},
		Formats:  formats,
	}
	c, cfgErr := localconfig.Load(s.o.Paths.Config)
	if cfgErr != nil {
		st.ConfigError = cfgErr.Error()
	}
	st.Updates = s.updateStatus(c)
	st.Web = s.webStatus(c.WebList)
	s.mu.Lock()
	st.StorageError = s.failed
	s.mu.Unlock()
	for _, l := range list {
		if l.State != localapi.StateNotRunning {
			st.Sessions.Running++
		}
	}
	return st, nil
}

// parentOf returns the record that r is linked to, the zero record if there is
// none or if that session opted out.
func (s *Service) parentOf(ctx context.Context, r record) (record, error) {
	parent, err := byPeer(ctx, s.o.Hub.DB, r.parent)
	if err != nil || parent.peer == "" {
		return record{}, err
	}
	out, err := s.optedOut(ctx, s.o.Hub.DB)
	if err != nil || out[parent.address()] {
		return record{}, err
	}
	return parent, nil
}

// list returns the sessions, and for each client whether the files of its
// running ones have a known format; one that has not is enough to say so.
func (s *Service) list(ctx context.Context, all bool) ([]localapi.Session, map[string]string, error) {
	var found []record
	var out map[string]bool
	if err := s.o.Hub.DB.ReadSnapshot(ctx, func(q *sql.Conn) (err error) {
		if found, err = records(ctx, q, `s.client <> 'terminal'`); err != nil {
			return err
		}
		out, err = s.optedOut(ctx, q)
		return err
	}); err != nil {
		return nil, nil, err
	}
	formats := map[string]string{localapi.ClientClaude: "", localapi.ClientAgy: ""}
	states := make([]localapi.State, len(found))
	updated := make([]time.Time, len(found))
	addressOf := map[string]string{} // by peer
	// By address, also for what the list leaves out: a session that stopped long
	// ago can still be reached, so it still makes an address ambiguous.
	running, known := map[string]int{}, map[string]int{}
	for i, r := range found {
		var format string
		states[i], format, updated[i] = s.look(r)
		if format != "" && formats[r.client] != localapi.TextUnsupportedVersion {
			formats[r.client] = format
		}
		address := r.address()
		addressOf[r.peer] = address
		known[address]++
		if states[i] != localapi.StateNotRunning {
			running[address]++
		}
	}

	var list []localapi.Session
	now := s.o.Hub.Now()
	oldest := envelope.FormatTime(now.Add(-listedFor))
	for i, r := range found {
		address := r.address()
		if out[address] || !all && r.ended != "" && r.ended < oldest {
			continue
		}
		lastActive := s.activity(r)
		if !updated[i].IsZero() {
			u := updated[i]
			if u.After(now) {
				u = now
			}
			lastActive = max(lastActive, envelope.FormatTime(u))
		}
		l := localapi.Session{
			Address: address, Client: r.client, ID: r.sessionID, Name: r.name, Unnamed: true, // all names are generated
			Title: r.title, State: states[i], Wake: s.hasRoute(r), Headless: r.headless, Addressable: r.role == roleSession,
			Ambiguous: running[address] > 1 || running[address] == 0 && known[address] > 1,
			Cwd:       r.cwd, Model: r.model, Version: r.version, PID: r.proc.PID, TmuxPane: r.tmuxPane,
			LastActiveAt: lastActive, Peer: r.peer,
		}
		if parent := addressOf[r.parent]; r.parent != "" && !out[parent] {
			l.Parent, l.ParentPeer = &parent, r.parent
		}
		if r.ended != "" {
			l.EndedAt = new(r.ended)
		}
		list = append(list, l)
	}
	slices.SortFunc(list, func(a, b localapi.Session) int {
		stopped := func(l localapi.Session) int {
			if l.State == localapi.StateNotRunning {
				return 1
			}
			return 0
		}
		return cmp.Or(stopped(a)-stopped(b), cmp.Compare(b.LastActiveAt, a.LastActiveAt), cmp.Compare(b.Peer, a.Peer))
	})
	return list, formats, nil
}
