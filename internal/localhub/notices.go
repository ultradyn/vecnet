package localhub

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/localapi"
)

const (
	noticeWakeFailed   = "wake_failed"
	noticeLinkedParent = "linked_parent"
	noticeLinkedChild  = "linked_child"
)

const (
	// maxNotices is how many notices one hook run gets.
	maxNotices = 5

	// unsureNotice is the id of the notice about unsure messages, which is not stored.
	unsureNotice = 0

	// unsureLines is how many prompts in a row bring that notice. Without a Stop hook, as
	// in claude -p, nothing tells the end of a turn that used no tool.
	unsureLines = 3

	maxUnsure = 3 * hookMessages // of one process, so that the notice fits into one run
)

// unsure is a message that came with a prompt, or that a notice with a prompt was about,
// before a sign that the model has it. Claude drops a hook's text together with the prompt
// when its user takes that back, or another hook blocks it, and no hook tells.
type unsure struct {
	peer, delivery string
	due            bool // another prompt came first
	lines          int
}

// notice tells peer's session something at its next prompt or tool hook. ref is
// a message id for wake_failed and a peer id for the other kinds. It also deletes
// the notices of peer that are no longer true, because nothing reports those as
// shown.
func (s *Service) notice(ctx context.Context, tx *sql.Tx, peer, kind, ref string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM local_notices WHERE peer_id = ?1 AND (
		(kind = ?2 AND NOT EXISTS (SELECT 1 FROM deliveries d WHERE d.msg_id = ref AND d.state IN ('queued', 'pushed')))
		OR (kind IN (?3, ?4) AND NOT EXISTS (SELECT 1 FROM local_sessions o WHERE o.peer_id = ref))
	)`, peer, noticeWakeFailed, noticeLinkedParent, noticeLinkedChild); err != nil {
		return fmt.Errorf("localhub: delete old notices: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO local_notices(peer_id, kind, ref, created_at) VALUES (?, ?, ?, ?)`,
		peer, kind, ref, envelope.FormatTime(s.o.Hub.Now())); err != nil {
		return fmt.Errorf("localhub: save notice: %w", err)
	}
	return nil
}

// notices returns the oldest notices for peer's session that are still true: a
// message that did not wake its recipient can have been shown or deleted since,
// and the other session of a link notice can have been deleted or opted out.
func (s *Service) notices(ctx context.Context, q querier, peer string) ([]localapi.Notice, error) {
	out, err := s.optedOut(ctx, q)
	if err != nil {
		return nil, err
	}
	excluded := "[]"
	if len(out) > 0 {
		excluded = jsonOf(slices.AppendSeq([]string{}, maps.Keys(out)))
	}
	rows, err := q.QueryContext(ctx, `SELECT n.id, n.kind, n.ref,
			CASE WHEN n.kind = ?2 THEN wr.client ELSE o.client END,
			CASE WHEN n.kind = ?2 THEN wr.session_id ELSE o.session_id END,
			coalesce(op.name, '')
		FROM local_notices n
		LEFT JOIN deliveries d ON n.kind = ?2 AND d.msg_id = n.ref AND d.state IN ('queued', 'pushed')
		LEFT JOIN local_sessions wr ON wr.peer_id = d.recipient
		LEFT JOIN local_sessions o ON n.kind IN (?3, ?4) AND o.peer_id = n.ref
			AND o.client || ':' || o.session_id NOT IN (SELECT value FROM json_each(?6))
		LEFT JOIN peers op ON op.peer_id = o.peer_id
		WHERE n.peer_id = ?1
			AND ((n.kind = ?2 AND wr.peer_id IS NOT NULL)
				OR (n.kind IN (?3, ?4) AND o.peer_id IS NOT NULL))
		ORDER BY n.id
		LIMIT ?5`,
		peer, noticeWakeFailed, noticeLinkedParent, noticeLinkedChild, maxNotices, excluded)
	if err != nil {
		return nil, fmt.Errorf("localhub: read notices: %w", err)
	}
	defer rows.Close()
	var all []localapi.Notice
	for rows.Next() {
		var n localapi.Notice
		var kind, ref, client, id, name string
		if err := rows.Scan(&n.ID, &kind, &ref, &client, &id, &name); err != nil {
			return nil, fmt.Errorf("localhub: read notices: %w", err)
		}
		addr := localapi.Address(client, id)
		switch kind {
		case noticeWakeFailed:
			n.Text = localapi.TextWakeFailed(ref, addr)
		case noticeLinkedParent:
			n.Text = localapi.TextLinkedParent(addr, name)
		case noticeLinkedChild:
			n.Text = localapi.TextLinkedChild(addr, name)
		}
		all = append(all, n)
	}
	return all, rows.Err()
}

// promptCame makes all unsure messages of r's session due.
func (s *Service) promptCame(r record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.process(r.proc)
	p.unsure = slices.DeleteFunc(p.unsure, func(u unsure) bool { return u.peer == r.peer && u.lines == unsureLines })
	for i := range p.unsure {
		p.unsure[i].due = p.unsure[i].due || p.unsure[i].peer == r.peer
	}
}

// came notes what a hook of r's session got. A message can come again, when the hook that
// got it before has not reported it.
func (s *Service) came(r record, all []localapi.Message, withPrompt bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.process(r.proc)
	for _, m := range all {
		p.unsure = slices.DeleteFunc(p.unsure, func(u unsure) bool { return u.delivery == m.DeliveryID })
		if withPrompt {
			p.unsure = append(p.unsure, unsure{peer: r.peer, delivery: m.DeliveryID})
		}
	}
	p.unsure = p.unsure[max(0, len(p.unsure)-maxUnsure):]
}

// seen follows a sign that the model has what came with the last prompt of peer's session.
// The caller holds Service.mu.
func (p *process) seen(peer string) {
	p.unsure = slices.DeleteFunc(p.unsure, func(u unsure) bool { return u.peer == peer && !u.due })
}

// told follows the report of a notice about unsure messages. It may have come with a
// prompt, which can be taken back too.
func (s *Service) told(peer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.processes {
		for i, u := range p.unsure {
			if u.peer == peer && u.due {
				p.unsure[i].due, p.unsure[i].lines = false, u.lines+1
			}
		}
	}
}

// due returns the deliveries that a notice for r's session is to name.
func (s *Service) due(r record) (all []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range s.process(r.proc).unsure {
		if u.peer == r.peer && u.due {
			all = append(all, u.delivery)
		}
	}
	return all
}

// aboutUnsure returns the notice about those of the deliveries that a hook has reported as
// shown. The others wait, and come again by themselves.
func aboutUnsure(ctx context.Context, q querier, deliveries []string) ([]localapi.Notice, error) {
	if len(deliveries) == 0 {
		return nil, nil
	}
	shown, err := messages(ctx, q, `d.state NOT IN ('queued', 'pushed') AND d.dly_id IN (SELECT value FROM json_each(?))`, jsonOf(deliveries))
	if err != nil || len(shown) == 0 {
		return nil, err
	}
	ids := make([]string, len(shown))
	for i, m := range shown {
		ids[i] = m.MessageID
	}
	return []localapi.Notice{{ID: unsureNotice, Text: localapi.TextUnsure(ids)}}, nil
}
