package localhub

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/localapi"
)

const (
	addressParent = "parent"
	minPrefix     = 8 // characters of an id that can stand for all of it
)

// resolve returns the session that address names for c, or refuses. The forms
// are those of section 10.2; a name is not one of them. A session that opted out
// is treated as if it had no record.
func (s *Service) resolve(ctx context.Context, c Caller, address string) (record, error) {
	var to record
	var err error
	switch address {
	case addressParent:
		to, err = s.callersParent(ctx, c)
	case localapi.ClientTerminal:
		var t Caller
		if t, err = s.terminal(ctx); err == nil {
			to, err = byPeer(ctx, s.o.Hub.DB, t.Peer)
		}
	default:
		to, err = s.find(ctx, c, address)
	}
	switch {
	case err != nil:
		return record{}, err
	case to.peer == c.Peer:
		return record{}, hub.E(http.StatusUnprocessableEntity, localapi.CodeSelfAddress, localapi.TextSelfAddress)
	case to.role == roleTeammate:
		return record{}, notAddressable()
	}
	return to, nil
}

func (s *Service) callersParent(ctx context.Context, c Caller) (record, error) {
	r, err := byPeer(ctx, s.o.Hub.DB, c.Peer)
	if err != nil {
		return record{}, err
	}
	parent, err := s.parentOf(ctx, r)
	if err == nil && parent.peer == "" {
		err = hub.E(http.StatusNotFound, localapi.CodeNoParent, localapi.TextNoParent)
	}
	return parent, err
}

// find returns the one session whose id, or the start of it, address gives. An
// exact id is tried in all groups before any prefix.
func (s *Service) find(ctx context.Context, c Caller, address string) (record, error) {
	client, id, named := strings.Cut(address, ":")
	if !named {
		id = address
	}
	var group []record
	if err := s.o.Hub.DB.ReadSnapshot(ctx, func(q *sql.Conn) error {
		out, err := s.optedOut(ctx, q)
		if err != nil {
			return err
		}
		not, err := json.Marshal(slices.AppendSeq([]string{}, maps.Keys(out)))
		if err != nil {
			return err
		}
		// An id that opted out matches nothing, also as another session's earlier id.
		matching := func(where string, args ...any) ([]record, error) {
			found, err := records(ctx, q, `s.peer_id IN (SELECT peer_id FROM local_session_ids
				WHERE (NOT ? OR client = ?) AND client || ':' || session_id NOT IN (SELECT value FROM json_each(?))
				AND `+where+`)`, append([]any{named, client, string(not)}, args...)...)
			return slices.DeleteFunc(found, func(r record) bool { return out[r.address()] }), err
		}
		found, err := matching(`session_id = ?`, id)
		if err != nil {
			return err
		}
		group = s.firstGroup(found, func(r record) bool { return r.sessionID == id })
		if len(group) > 0 || len(id) < minPrefix {
			return nil
		}
		found, err = matching(`substr(session_id, 1, ?) = ?`, len(id), id)
		group = s.firstGroup(found, func(r record) bool { return strings.HasPrefix(r.sessionID, id) })
		return err
	}); err != nil {
		return record{}, err
	}
	switch len(group) {
	case 0:
		return record{}, unknownAddress()
	case 1:
		return group[0], nil
	}
	return record{}, s.ambiguous(c, group)
}

// firstGroup returns the records of the first group that has any: running
// sessions with a match in the current id, any sessions with one, and those
// where only an earlier id matches. found has all three.
func (s *Service) firstGroup(found []record, current func(record) bool) []record {
	var running, now []record
	for _, r := range found {
		if !current(r) {
			continue
		}
		now = append(now, r)
		if s.running(r) {
			running = append(running, r)
		}
	}
	switch {
	case len(running) > 0:
		return running
	case len(now) > 0:
		return now
	}
	return found
}

// ambiguous is the refusal that lists group as candidates. It leaves out c and
// teammates, which would be refused too, unless there is nothing else to list.
func (s *Service) ambiguous(c Caller, group []record) error {
	var others []record
	for _, r := range group {
		if r.peer != c.Peer && r.role != roleTeammate {
			others = append(others, r)
		}
	}
	if len(others) > 0 {
		group = others
	}
	slices.SortFunc(group, s.lastUsed)
	list := make([]localapi.Candidate, len(group))
	for i, r := range group {
		list[i] = localapi.Candidate{Address: r.address(), Name: r.name, State: s.state(r), Cwd: r.cwd, PID: r.proc.PID}
	}
	e := hub.E(http.StatusConflict, localapi.CodeAmbiguousAddress, localapi.TextAmbiguousAddress)
	e.Details["candidates"] = list
	return e
}

func unknownAddress() error {
	return hub.E(http.StatusNotFound, localapi.CodeUnknownAddress, localapi.TextUnknownAddress)
}

func notAddressable() error {
	return hub.E(http.StatusUnprocessableEntity, localapi.CodeNotAddressable, localapi.TextNotAddressable)
}
