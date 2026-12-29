package localhub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/clientproc"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/localapi"
)

const (
	launchTokenTTL = time.Hour

	parentViaAncestry = "ancestry"
	parentViaToken    = "token"
	parentViaTeammate = "teammate"

	maxAncestorClients = 64

	// reachesSQL reports whether peer ?1 appears in peer ?2's parent chain,
	// including ?2 itself.
	reachesSQL = `EXISTS (
		WITH RECURSIVE up(peer) AS (
			SELECT ?2
			UNION
			SELECT s.parent_peer_id FROM local_sessions s JOIN up ON s.peer_id = up.peer
			WHERE s.parent_peer_id IS NOT NULL)
		SELECT 1 FROM up WHERE peer = ?1)`
)

var allClients = []string{
	localapi.ClientClaude,
	localapi.ClientAgy,
	localapi.ClientCodex,
	localapi.ClientPi,
}

// beforeRecheckChild runs after ancestor finds a parent and before it checks
// that the child is still the same process. beforeNextAncestor runs before
// stepping past an unregistered client. Only tests set them.
var (
	beforeRecheckChild = func() {}
	beforeNextAncestor = func() {}
)

// LaunchToken issues a one-hour, single-use launch token for c. Only its hash
// is stored, and no audit row is written.
func (s *Service) LaunchToken(ctx context.Context, c Caller) (localapi.LaunchToken, error) {
	if c.Hidden {
		return localapi.LaunchToken{}, hub.E(http.StatusConflict, localapi.CodeHiddenConversation, localapi.TextHiddenConversation)
	}
	if c.Client == localapi.ClientTerminal {
		return localapi.LaunchToken{}, hub.E(http.StatusForbidden, localapi.CodeNotASession, localapi.TextNotASession)
	}
	if c.Peer == "" {
		return localapi.LaunchToken{}, notRegistered()
	}
	plain, hash := auth.NewSecret("launch")
	var expiresAt string
	if err := s.write(ctx, func(tx *sql.Tx) error {
		now := s.o.Hub.Now()
		createdAt := envelope.FormatTime(now)
		expiresAt = envelope.FormatTime(now.Add(launchTokenTTL))
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_launch_tokens(token_hash, parent_peer_id, created_at, expires_at)
			VALUES (?, ?, ?, ?)`, hash, c.Peer, createdAt, expiresAt); err != nil {
			return fmt.Errorf("localhub: save launch token: %w", err)
		}
		return nil
	}); err != nil {
		return localapi.LaunchToken{}, err
	}
	return localapi.LaunchToken{API: localapi.API, Token: plain, ExpiresAt: expiresAt}, nil
}

// link sets the parent of child when its record is created (or for an unlinked
// teammate). It returns the lead that it has linked a teammate to, and the zero record
// for any other parent.
func (s *Service) link(ctx context.Context, tx *sql.Tx, child record, launch clientproc.Launch, token string) (record, error) {
	asker, err := s.spendToken(ctx, tx, token)
	if err != nil {
		return record{}, err
	}
	if child.role == roleTeammate {
		if child.parentVia != "" {
			return record{}, nil
		}
		lead, err := s.lead(ctx, tx, "", launch.ParentSessionID)
		if err != nil || lead.peer == "" {
			return record{}, err
		}
		ok, err := s.setParent(ctx, tx, child.peer, lead.peer, parentViaTeammate)
		if err != nil || !ok {
			return record{}, err
		}
		return lead, nil
	}
	parent, err := s.ancestor(ctx, tx, child)
	if err != nil {
		return record{}, err
	}
	if parent != "" {
		if _, err := s.setParent(ctx, tx, child.peer, parent, parentViaAncestry); err != nil {
			return record{}, err
		}
		return record{}, nil
	}
	if asker != "" {
		if _, err := s.setParent(ctx, tx, child.peer, asker, parentViaToken); err != nil {
			return record{}, err
		}
	}
	return record{}, nil
}

// linkToken spends a live launch token presented for an existing record and links
// the record if it is an unlinked ordinary session.
func (s *Service) linkToken(ctx context.Context, tx *sql.Tx, child record, token string) error {
	asker, err := s.spendToken(ctx, tx, token)
	if err != nil || asker == "" || child.role == roleTeammate {
		return err
	}
	_, err = s.setParent(ctx, tx, child.peer, asker, parentViaToken)
	return err
}

// ancestor returns the peer to link child to by process ancestry, or "" for none.
func (s *Service) ancestor(ctx context.Context, tx *sql.Tx, child record) (string, error) {
	childNS := s.o.Tree.Namespaces(child.proc.PID)
	if childNS == 0 {
		return "", nil
	}
	startParent := s.o.Tree.Parent(child.proc.PID)
	prev, pid := child.proc, startParent
	var found string
	for range maxAncestorClients {
		if pid <= 0 {
			break
		}
		proc, client, ok := s.o.Tree.Nearest(pid, allClients...)
		if !ok {
			break
		}
		if now, ok := s.o.Tree.ID(prev.PID); !ok || now != prev || s.o.Tree.Parent(prev.PID) != pid {
			break
		}
		ns := s.o.Tree.Namespaces(proc.PID)
		if ns == 0 || ns < childNS {
			break
		}
		if client == localapi.ClientClaude {
			launch, err := s.o.Tree.Launch(proc.PID, client)
			if err != nil || launch.Daemon {
				break
			}
		}
		// Ensure proc was not replaced while reading its status and arguments.
		if now, ok := s.o.Tree.ID(proc.PID); !ok || now != proc {
			break
		}
		rec, err := current(ctx, tx, proc)
		if err != nil {
			return "", err
		}
		if rec.peer != "" && rec.client == client {
			if rec.role == roleTeammate {
				if rec.lead != "" {
					lead, err := byPeer(ctx, tx, rec.lead)
					if err != nil {
						return "", err
					}
					if lead.peer != "" && !sameSession(lead, child) {
						found = lead.peer
					}
				}
				break
			}
			if !sameSession(rec, child) {
				found = rec.peer
			}
			break
		}
		nextPID := s.o.Tree.Parent(proc.PID)
		if now, ok := s.o.Tree.ID(proc.PID); !ok || now != proc {
			break
		}
		beforeNextAncestor()
		prev, pid = proc, nextPID
	}
	if found == "" {
		return "", nil
	}
	beforeRecheckChild()
	if now, ok := s.o.Tree.ID(child.proc.PID); !ok || now != child.proc || s.o.Tree.Parent(child.proc.PID) != startParent {
		return "", nil
	}
	return found, nil
}

func sameSession(a, b record) bool {
	return a.peer == b.peer || (a.client == b.client && a.sessionID == b.sessionID)
}

// spendToken marks a live token used and returns who asked for it, "" if not live.
func (s *Service) spendToken(ctx context.Context, tx *sql.Tx, token string) (string, error) {
	if !localapi.ValidLaunchToken(token) {
		return "", nil
	}
	var parent string
	err := tx.QueryRowContext(ctx, `UPDATE local_launch_tokens SET used_at = ?1
		WHERE token_hash = ?2 AND used_at IS NULL AND expires_at > ?1
		RETURNING parent_peer_id`,
		envelope.FormatTime(s.o.Hub.Now()), auth.HashSecret(token)).Scan(&parent)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("localhub: spend launch token: %w", err)
	}
	return parent, nil
}

// tokenLive only reads. hookRecord calls it in its snapshot read to decide
// whether a run with an unchanged record still needs a transaction.
func (s *Service) tokenLive(ctx context.Context, q *sql.Conn, token string) (bool, error) {
	if !localapi.ValidLaunchToken(token) {
		return false, nil
	}
	var live bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM local_launch_tokens
		WHERE token_hash = ?1 AND used_at IS NULL AND expires_at > ?2)`,
		auth.HashSecret(token), envelope.FormatTime(s.o.Hub.Now())).Scan(&live); err != nil {
		return false, fmt.Errorf("localhub: check launch token: %w", err)
	}
	return live, nil
}

// wouldCycle reports whether linking child to parent would create a self-link or cycle.
func wouldCycle(ctx context.Context, q querier, child, parent string) (bool, error) {
	if child == "" || parent == "" {
		return false, nil
	}
	if child == parent {
		return true, nil
	}
	var cycle bool
	if err := q.QueryRowContext(ctx, `SELECT `+reachesSQL, child, parent).Scan(&cycle); err != nil {
		return false, fmt.Errorf("localhub: check cycle: %w", err)
	}
	return cycle, nil
}

// setParent records parent as child's parent if child has never been linked and
// doing so creates no self-link or cycle. For a teammate link it also requires
// the row to still have role 'teammate'. It reports whether it made the link.
func (s *Service) setParent(ctx context.Context, tx *sql.Tx, child, parent, via string) (bool, error) {
	if child == "" || parent == "" || child == parent {
		return false, nil
	}
	res, err := tx.ExecContext(ctx, `UPDATE local_sessions SET parent_peer_id = ?2, parent_via = ?3
		WHERE peer_id = ?1 AND parent_via IS NULL
			AND (?3 <> 'teammate' OR role = 'teammate')
			AND NOT `+reachesSQL,
		child, parent, via)
	if err != nil {
		return false, fmt.Errorf("localhub: link session: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("localhub: link session: %w", err)
	}
	if n == 0 {
		return false, nil
	}
	if via != parentViaTeammate {
		if err := s.notice(ctx, tx, child, noticeLinkedParent, parent); err != nil {
			return false, err
		}
		if err := s.notice(ctx, tx, parent, noticeLinkedChild, child); err != nil {
			return false, err
		}
	}
	return true, nil
}

// parentLink reads peer's current parent_peer_id and parent_via inside q.
func parentLink(ctx context.Context, q querier, peer string) (parent, via string, err error) {
	if err := q.QueryRowContext(ctx, `SELECT coalesce(parent_peer_id, ''), coalesce(parent_via, '') FROM local_sessions WHERE peer_id = ?`, peer).Scan(&parent, &via); err != nil {
		return "", "", fmt.Errorf("localhub: read parent: %w", err)
	}
	return parent, via, nil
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
