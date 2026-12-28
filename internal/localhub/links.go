package localhub

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/XertroV/vecnet/internal/clientproc"
	"github.com/XertroV/vecnet/internal/localapi"
)

// link sets the parent of child and returns it, or the zero record when there is none.
// Only a teammate gets one so far: its lead. It runs when the record is created, and
// again for one that has none.
func (s *Service) link(ctx context.Context, tx *sql.Tx, child record, launch clientproc.Launch, token string) (record, error) {
	if child.role != roleTeammate || child.parent != "" {
		return record{}, nil
	}
	lead, err := s.lead(ctx, tx, "", launch.ParentSessionID)
	if err != nil || lead.peer == "" {
		return record{}, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE local_sessions SET parent_peer_id = ?, parent_via = 'teammate'
		WHERE peer_id = ? AND role = 'teammate' AND parent_peer_id IS NULL`, lead.peer, child.peer)
	if err != nil {
		return record{}, fmt.Errorf("localhub: link teammate: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return record{}, fmt.Errorf("localhub: link teammate: %w", err)
	} else if n == 0 {
		return record{}, nil
	}
	return lead, nil
}

// lead returns the session that a teammate acts for: the peer it was linked to,
// because its lead's id can run in a second process too. Without a link it is the
// Claude session that has or had the id: a running one before one that has stopped,
// then one that has it now, then the last used. It is the zero record when no hook
// has registered that session.
func (s *Service) lead(ctx context.Context, q querier, linked, id string) (record, error) {
	if linked != "" {
		if r, err := byPeer(ctx, q, linked); err != nil || r.peer != "" {
			return r, err
		}
	}
	known, err := s.known(ctx, q, localapi.ClientClaude, id)
	if err != nil {
		return record{}, err
	}
	var lead record
	best := 0
	for _, r := range known {
		rank := 1
		if s.running(r) {
			rank += 2
		}
		if r.sessionID == id {
			rank++
		}
		if r.role == roleSession && rank > best {
			lead, best = r, rank
		}
	}
	return lead, nil
}
