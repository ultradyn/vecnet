package localhub

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strings"

	"github.com/XertroV/vecnet/internal/clientproc"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/localapi"
)

// Caller is one resolved session. Hidden is true only for an agy conversation
// that is not on screen; it has no Peer, so nothing can be read or sent for it.
// Sub is true for a teammate, which acts for its lead, and for an agy subagent,
// which acts for its root.
type Caller struct {
	Peer, Client, SessionID string
	Proc                    clientproc.ID // the client process that called; zero for the terminal
	Hidden, Sub             bool
}

// Caller finds the session that process pid calls for, or refuses.
func (s *Service) Caller(ctx context.Context, pid int, header localapi.Caller) (Caller, error) {
	switch header {
	case localapi.CallerShell:
		proc, client, ok := s.o.Tree.Nearest(pid)
		if !ok {
			if s.o.Tree.NoClient(pid) {
				return s.terminal(ctx)
			}
			return Caller{}, callerUnknown()
		}
		if client != localapi.ClientClaude && client != localapi.ClientAgy {
			return Caller{}, hub.E(http.StatusForbidden, localapi.CodeUnsupportedClient, localapi.TextUnsupportedClient(client))
		}
		return s.sessionOf(ctx, proc, client)
	case localapi.CallerClaudeMCP:
		proc, client, ok := s.o.Tree.Nearest(pid, localapi.ClientClaude)
		if !ok {
			return Caller{}, callerUnknown()
		}
		return s.sessionOf(ctx, proc, client)
	}
	part := strings.Split(string(header), " ")
	if len(part) != 4 || part[0] != "mcp" || part[1] != localapi.ClientAgy ||
		!localapi.ValidSessionID(part[2]) || !localapi.ValidSessionID(part[3]) {
		return Caller{}, callerUnknown()
	}
	proc, _, ok := s.o.Tree.Nearest(pid, localapi.ClientAgy)
	if !ok {
		return Caller{}, callerUnknown()
	}
	return s.agyCaller(ctx, proc, part[2], part[3])
}

// sessionOf returns the current session of proc, or the lead of a teammate.
func (s *Service) sessionOf(ctx context.Context, proc clientproc.ID, client string) (Caller, error) {
	s.heard(proc)
	if err := s.refuseExcluded(ctx, proc); err != nil {
		return Caller{}, err
	}
	rec, err := current(ctx, s.o.Hub.DB, proc)
	if err != nil {
		return Caller{}, err
	}
	if rec.client != client {
		rec = record{}
	}
	// If the arguments cannot be read now, the record still tells a teammate, and
	// its lead if it was linked to one.
	launch, _ := s.o.Tree.Launch(proc.PID, client)
	sub := launch.AgentID != "" || rec.role == roleTeammate
	if sub {
		if rec, err = s.lead(ctx, s.o.Hub.DB, rec.lead, launch.ParentSessionID); err != nil {
			return Caller{}, err
		}
	}
	if rec.peer == "" {
		return Caller{}, notRegistered()
	}
	return Caller{Peer: rec.peer, Client: rec.client, SessionID: rec.sessionID, Proc: proc, Sub: sub}, nil
}

// agyCaller returns the session of a tool call from conversation, which differs
// from root when a subagent calls.
func (s *Service) agyCaller(ctx context.Context, proc clientproc.ID, root, conversation string) (Caller, error) {
	s.heard(proc)
	if err := s.refuseExcluded(ctx, proc); err != nil {
		return Caller{}, err
	}
	c := Caller{Client: localapi.ClientAgy, SessionID: root, Proc: proc, Sub: conversation != root}
	if open, _, _ := s.o.Tree.AgyConversation(proc.PID); open != root {
		c.Hidden = true
		return c, nil
	}
	rec, err := current(ctx, s.o.Hub.DB, proc)
	if err != nil {
		return Caller{}, err
	}
	// It is on screen, but none of its hooks has run yet.
	if rec.client != localapi.ClientAgy || rec.sessionID != root {
		return Caller{}, notRegistered()
	}
	c.Peer = rec.peer
	return c, nil
}

// terminal returns the peer that all shells outside a client share. The first
// call makes it.
func (s *Service) terminal(ctx context.Context) (Caller, error) {
	c := Caller{Client: localapi.ClientTerminal}
	find := func(q querier) error {
		found, err := records(ctx, q, `s.client = 'terminal'`)
		if len(found) > 0 {
			c.Peer = found[0].peer
		}
		return err
	}
	if err := find(s.o.Hub.DB); err != nil || c.Peer != "" {
		return c, err
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		err := find(tx)
		if err != nil || c.Peer != "" {
			return err
		}
		if c.Peer, err = s.o.Hub.InsertLocalPeer(ctx, tx, s.o.Machine, localapi.ClientTerminal); err != nil {
			return err
		}
		at := envelope.FormatTime(s.o.Hub.Now())
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_sessions(peer_id, client, session_id, created_at, last_active_at)
			VALUES (?, 'terminal', '', ?, ?)`, c.Peer, at, at); err != nil {
			return fmt.Errorf("localhub: save terminal: %w", err)
		}
		return nil
	})
	if err != nil {
		return Caller{}, err
	}
	return c, nil
}

func (s *Service) refuseExcluded(ctx context.Context, proc clientproc.ID) error {
	out, err := excluded(ctx, s.o.Hub.DB, proc)
	if err != nil || !out {
		return err
	}
	return hub.E(http.StatusForbidden, localapi.CodeOptedOut, localapi.TextOptedOut)
}

func callerUnknown() error {
	return hub.E(http.StatusForbidden, localapi.CodeCallerUnknown, localapi.TextCallerUnknown)
}

func notRegistered() error {
	return hub.E(http.StatusConflict, localapi.CodeSessionNotRegistered, localapi.TextSessionNotRegistered)
}
