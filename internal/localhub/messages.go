package localhub

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/eventlog"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/localapi"
)

const (
	leaseFor = 2 * time.Second

	// A delivery that this many hooks got and none reported stays out of hooks for
	// a while. Otherwise it would come with every step while nothing can be saved.
	missesAllowed = 3
	leftOutFor    = 10 * time.Minute

	hookMessages = 8        // most messages for one hook run
	pageBytes    = 32 << 10 // most text of an inbox or thread page, unless one message is longer

	defaultLog = 50
	maxLog     = 500
)

// The mail of a peer: what no hook has shown, and what one has cut. SQLite has
// no statistics here, so without INDEXED BY it reads the peer's whole history.
// The states must be spelled out for the index to apply.
const (
	waitingSQL = `SELECT d.dly_id, d.event_seq FROM deliveries d INDEXED BY deliveries_open
		WHERE d.recipient = ? AND d.state IN ('queued', 'pushed') ORDER BY d.event_seq`
	cutSQL = `SELECT d.dly_id, d.event_seq FROM local_shown w INDEXED BY local_shown_cut
		CROSS JOIN deliveries d ON d.dly_id = w.dly_id
		WHERE w.full = 0 AND d.recipient = ? ORDER BY d.event_seq`
)

// Send starts a thread with the session that r.To names.
func (s *Service) Send(ctx context.Context, c Caller, r localapi.SendRequest) (localapi.SendResponse, error) {
	to, err := s.resolve(ctx, c, r.To)
	if err != nil {
		return localapi.SendResponse{}, err
	}
	return s.post(ctx, c, to, r.Hold, envelope.SendRequest{
		IdempotencyKey: r.Key, Content: envelope.SendContent{Text: r.Text},
	})
}

// Reply continues the thread of a message with the other session in it.
func (s *Service) Reply(ctx context.Context, c Caller, r localapi.ReplyRequest) (localapi.SendResponse, error) {
	thread, err := s.o.Hub.ReplyThread(ctx, s.as(c.Peer), "", r.MessageID)
	if err = s.hubError(ctx, err); err != nil {
		return localapi.SendResponse{}, err
	}
	others, err := records(ctx, s.o.Hub.DB, `s.peer_id IN (
		SELECT peer_id FROM thread_participants WHERE thr_id = ? AND peer_id <> ?)`, thread, c.Peer)
	if err != nil {
		return localapi.SendResponse{}, err
	}
	if len(others) == 0 { // deleted since
		return localapi.SendResponse{}, notFound()
	}
	to := others[0]
	out, err := s.optedOut(ctx, s.o.Hub.DB)
	if err != nil {
		return localapi.SendResponse{}, err
	}
	switch {
	case out[to.address()]:
		return localapi.SendResponse{}, unknownAddress()
	case to.role == roleTeammate: // resumed as one since
		return localapi.SendResponse{}, notAddressable()
	}
	return s.post(ctx, c, to, r.Hold, envelope.SendRequest{
		IdempotencyKey: r.Key, ThreadID: &thread, InReplyTo: &r.MessageID, Content: envelope.SendContent{Text: r.Text},
	})
}

// post sends r to one session. The answer names that session, which can have
// another id than the one the caller used.
func (s *Service) post(ctx context.Context, c Caller, to record, hold bool, r envelope.SendRequest) (localapi.SendResponse, error) {
	if strings.TrimSpace(r.Content.Text) == "" {
		return localapi.SendResponse{}, invalid("text", "text must not be blank")
	}
	r.Recipients, r.Priority = []string{to.peer}, "wake"
	if hold {
		r.Priority = "hold"
	}
	body, err := json.Marshal(r)
	if err != nil {
		return localapi.SendResponse{}, fmt.Errorf("localhub: encode message: %w", err)
	}
	// Storing the message starts the wake, which ends the route.
	state := s.state(to)
	if state == localapi.StateIdle && s.justWoken(to) {
		state = localapi.StateWorking
	}
	next := localapi.NextFor(state, s.hasRoute(to), hold)
	sent, _, err := s.o.Hub.Send(ctx, s.as(c.Peer), body, "http_send")
	if err = s.hubError(ctx, err); err != nil {
		return localapi.SendResponse{}, err
	}
	return localapi.SendResponse{
		API: localapi.API, MessageID: sent.MessageID, ThreadID: sent.ThreadID,
		To: to.address(), ToName: to.name, Stored: true, Next: next,
	}, nil
}

// as is the caller that peer is for the hub's own methods.
func (s *Service) as(peer string) auth.Caller {
	return auth.Caller{Kind: "peer", PrincipalID: s.o.Machine, PeerID: peer, PeerKind: "session"}
}

// hubError follows a hub method that writes.
func (s *Service) hubError(ctx context.Context, err error) error {
	err = refusal(err)
	s.wrote(ctx, err)
	return err
}

// refusal says what the hub refused in the terms of the local API.
func refusal(err error) error {
	var bad *envelope.SchemaError
	if errors.As(err, &bad) { // of all that a caller chooses, only the key is left to the schema
		return invalid("key", "key must be 1 to 128 letters, digits or ._:- and start with a letter or digit")
	}
	var e *hub.APIError
	if !errors.As(err, &e) {
		return err
	}
	switch e.Code {
	case localapi.CodeNotFound, "unknown_thread", "not_participant":
		return notFound()
	case "not_in_thread":
		if _, ok := e.Details["after"]; ok {
			return invalid("after", "after is not a message of this thread")
		}
		return notFound() // the message has been deleted since
	case "idempotency_conflict":
		return invalid("key", "key was already used for another message")
	case localapi.CodeMaxDepthExceeded:
		n, _ := e.Details["max_depth"].(int)
		e.Message = localapi.TextMaxDepthExceeded(n)
	case localapi.CodeThreadBudgetExhausted:
		e.Message = localapi.TextThreadBudgetExhausted
	case localapi.CodePayloadTooLarge:
		e.Message = fmt.Sprintf("text is longer than %d bytes. Send it in parts, or save it in a file and send the path", hub.MaxSendTextBytes)
	}
	if e.Details["field"] == "content.text" {
		e.Details["field"] = "text"
	}
	return e
}

func notFound() error {
	return hub.E(http.StatusNotFound, localapi.CodeNotFound,
		"this session has no message or thread with that id. Use an id that came with one of its messages")
}

// stored is a message with what the database says about it now. Text can be a
// preview.
type stored struct {
	localapi.Message
	to   string // the recipient's peer
	body envelope.Message
}

// messages returns the messages for which where, a constant condition, holds.
// Every local message has one delivery.
func messages(ctx context.Context, q querier, where string, args ...any) ([]stored, error) {
	rows, err := q.QueryContext(ctx, `SELECT m.body, d.dly_id, d.recipient,
			f.client, f.session_id, p.name, t.client, t.session_id,
			CASE WHEN d.state IN ('queued', 'pushed') THEN 'waiting' WHEN w.full = 0 THEN 'cut' ELSE 'shown' END
		FROM deliveries d JOIN messages m ON m.msg_id = d.msg_id
			JOIN local_sessions f ON f.peer_id = m.sender JOIN peers p ON p.peer_id = m.sender
			JOIN local_sessions t ON t.peer_id = d.recipient
			LEFT JOIN local_shown w ON w.dly_id = d.dly_id
		WHERE `+where+` ORDER BY d.event_seq`, args...)
	if err != nil {
		return nil, fmt.Errorf("localhub: read messages: %w", err)
	}
	defer rows.Close()
	var all []stored
	for rows.Next() {
		var m stored
		var body, fromClient, fromID, toClient, toID string
		if err := rows.Scan(&body, &m.DeliveryID, &m.to, &fromClient, &fromID, &m.FromName, &toClient, &toID, &m.Status); err != nil {
			return nil, fmt.Errorf("localhub: read messages: %w", err)
		}
		if m.body, err = hub.StoredMessage(body); err != nil {
			return nil, fmt.Errorf("localhub: read messages: %w", err)
		}
		m.MessageID, m.ThreadID, m.InReplyTo = m.body.MessageID, m.body.ThreadID, m.body.InReplyTo
		m.From, m.To = localapi.Address(fromClient, fromID), localapi.Address(toClient, toID)
		m.Hold, m.SentAt = m.body.Priority == "hold", m.body.CreatedAt
		m.Text, m.Truncated = m.body.Content.Text, m.body.Content.Truncated
		all = append(all, m)
	}
	return all, rows.Err()
}

// mail is a delivery that waits or was cut, and its place in the peer's log.
type mail struct {
	delivery string
	seq      int64
}

// mailOf runs waitingSQL or cutSQL.
func mailOf(ctx context.Context, q querier, query, peer string) ([]mail, error) {
	rows, err := q.QueryContext(ctx, query, peer)
	if err != nil {
		return nil, fmt.Errorf("localhub: read mail: %w", err)
	}
	defer rows.Close()
	var all []mail
	for rows.Next() {
		var m mail
		if err := rows.Scan(&m.delivery, &m.seq); err != nil {
			return nil, fmt.Errorf("localhub: read mail: %w", err)
		}
		all = append(all, m)
	}
	return all, rows.Err()
}

// unread returns all mail of peer that it has not seen in full, oldest first.
func unread(ctx context.Context, q querier, peer string) ([]mail, error) {
	waiting, err := mailOf(ctx, q, waitingSQL, peer)
	if err != nil {
		return nil, err
	}
	cut, err := mailOf(ctx, q, cutSQL, peer)
	all := append(waiting, cut...)
	slices.SortFunc(all, func(a, b mail) int { return cmp.Compare(a.seq, b.seq) })
	return all, err
}

// delivered returns the messages of these deliveries.
func delivered(ctx context.Context, q querier, all []mail) ([]stored, error) {
	list := make([]string, len(all))
	for i, m := range all {
		list[i] = m.delivery
	}
	return messages(ctx, q, `d.dly_id IN (SELECT value FROM json_each(?))`, jsonOf(list))
}

// jsonOf is a list for json_each. Lists of strings, numbers and ShownItems
// always encode.
func jsonOf(list any) string {
	b, _ := json.Marshal(list)
	return string(b)
}

// show adds what a hook run of r's session may show to resp, with the lease for it.
// While another run or an inbox has the lease there is nothing. What a stop hook
// shows makes the turn go on, so with atStop there are notices only beside messages,
// and no message that a stop hook of the same turn got and may have shown.
func (s *Service) show(ctx context.Context, r record, resp *localapi.HookResponse, atStop bool) error {
	l, _ := s.takeLease(resp.Peer, nil)
	if l == nil {
		return nil
	}
	unsure := s.due(r)
	var found []stored
	var told []localapi.Notice
	var more int
	err := s.o.Hub.DB.ReadSnapshot(ctx, func(q *sql.Conn) error {
		waiting, err := mailOf(ctx, q, waitingSQL, resp.Peer)
		if err != nil {
			return err
		}
		waiting = slices.DeleteFunc(waiting, func(m mail) bool {
			return s.leftOut(m.delivery) || atStop && s.gotAtStop(resp.Peer, m.delivery)
		})
		n := min(len(waiting), hookMessages)
		more = len(waiting) - n
		if found, err = delivered(ctx, q, waiting[:n]); err != nil || atStop && len(found) == 0 {
			return err
		}
		if told, err = aboutUnsure(ctx, q, unsure); err != nil {
			return err
		}
		saved, err := s.notices(ctx, q, resp.Peer)
		told = slices.DeleteFunc(append(told, saved...), func(n localapi.Notice) bool { return s.leftOut(noticeKey(resp.Peer, n.ID)) })
		told = told[:min(len(told), maxNotices)]
		return err
	})
	if err != nil || len(found)+len(told) == 0 {
		s.releaseLease(resp.Peer, l.id)
		return err
	}
	resp.Lease, resp.More, resp.Notices = l.id, more, told
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range found {
		resp.Messages = append(resp.Messages, m.Message)
		l.got = append(l.got, m.DeliveryID)
	}
	if atStop {
		s.atStop[resp.Peer] = append(s.atStop[resp.Peer], l.got...)
	}
	for _, n := range told {
		l.got = append(l.got, noticeKey(resp.Peer, n.ID))
	}
	return nil
}

func (s *Service) gotAtStop(peer, delivery string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.atStop[peer], delivery)
}

// Inbox returns c's mail that has not been shown in full.
func (s *Service) Inbox(ctx context.Context, c Caller) (localapi.Inbox, error) {
	if c.Sub {
		return localapi.Inbox{}, hub.E(http.StatusForbidden, localapi.CodeNotMainSession, localapi.TextNotMainSession)
	}
	l, err := s.awaitLease(ctx, c.Peer)
	if err != nil {
		return localapi.Inbox{}, err
	}
	box := localapi.Inbox{API: localapi.API, Peer: c.Peer, Lease: l.id}
	var all []mail
	var found []stored
	if err = s.o.Hub.DB.ReadSnapshot(ctx, func(q *sql.Conn) (err error) {
		if all, err = unread(ctx, q, c.Peer); err != nil {
			return err
		}
		found, err = delivered(ctx, q, all[:min(len(all), hub.MaxPageLimit)])
		return err
	}); err == nil {
		box.Messages, err = s.page(ctx, c, found, true)
	}
	if err != nil || len(box.Messages) == 0 {
		s.releaseLease(c.Peer, l.id)
		box.Lease = ""
	}
	if err != nil {
		return localapi.Inbox{}, err
	}
	box.More = len(all) - len(box.Messages)
	return box, nil
}

// page returns the first messages that fit in one answer, with their whole text.
// c must be in their threads. A message whose full text cannot be read keeps its
// preview and stays marked as cut. An inbox shows those again each time, so there
// they have a limit of their own and do not block the others.
func (s *Service) page(ctx context.Context, c Caller, all []stored, inbox bool) ([]localapi.Message, error) {
	var page []localapi.Message
	var whole, lost int
	for _, m := range all {
		size := &whole
		text, err := s.o.Hub.FullText(ctx, s.as(c.Peer), m.body)
		switch gone := (*hub.APIError)(nil); {
		case err == nil:
			m.Text, m.Truncated = text, false
		case ctx.Err() != nil:
			return nil, err
		default:
			if inbox {
				size = &lost
			}
			if !errors.As(err, &gone) {
				slog.Error("local hub: a message is shown cut", "message", m.MessageID, "err", err)
			}
		}
		if *size += len(m.Text); *size > pageBytes && *size > len(m.Text) { // not the first one
			if size == &lost {
				continue
			}
			break
		}
		if m.to != c.Peer {
			m.DeliveryID = ""
		}
		page = append(page, m.Message)
	}
	return page, nil
}

// Thread returns the messages after one of them, or from the start, of a thread
// that c is in. id names the thread or any message in it.
func (s *Service) Thread(ctx context.Context, c Caller, id, after string) (localapi.Thread, error) {
	if ids.Is(ids.Msg, id) {
		if err := s.o.Hub.DB.QueryRowContext(ctx,
			`SELECT coalesce((SELECT thr_id FROM messages WHERE msg_id = ?), '')`, id).Scan(&id); err != nil {
			return localapi.Thread{}, fmt.Errorf("localhub: find thread: %w", err)
		}
	}
	history, next, err := s.o.Hub.ThreadMessages(ctx, s.as(c.Peer), id, after, hub.MaxPageLimit)
	if err != nil {
		return localapi.Thread{}, refusal(err)
	}
	list := make([]string, len(history))
	for i, m := range history {
		list[i] = m.MessageID
	}
	all, err := messages(ctx, s.o.Hub.DB, `m.msg_id IN (SELECT value FROM json_each(?))`, jsonOf(list))
	if err != nil {
		return localapi.Thread{}, err
	}
	page, err := s.page(ctx, c, all, false)
	if err != nil {
		return localapi.Thread{}, err
	}
	if n := len(page); n < len(all) {
		next = &page[n-1].MessageID
	}
	return localapi.Thread{API: localapi.API, ThreadID: id, Messages: page, NextAfter: next}, nil
}

// Log returns the last messages of all sessions, with long texts cut. limit 0
// means 50.
func (s *Service) Log(ctx context.Context, limit int) ([]localapi.Message, error) {
	if limit < 0 || limit > maxLog {
		return nil, invalid("limit", fmt.Sprintf("limit must be 1 to %d", maxLog))
	}
	all, err := messages(ctx, s.o.Hub.DB,
		`d.dly_id IN (SELECT dly_id FROM deliveries ORDER BY event_seq DESC LIMIT ?)`, cmp.Or(limit, defaultLog))
	if err != nil {
		return nil, err
	}
	list := make([]localapi.Message, len(all))
	for i, m := range all {
		list[i] = m.Message
		list[i].DeliveryID = ""
	}
	return list, nil
}

// Shown records what a client wrote to its session, and gives the lease back. A
// request without items and notices only does the latter. Deliveries that have
// been deleted are left out, and an expired lease does not matter: the text was
// shown.
func (s *Service) Shown(ctx context.Context, r localapi.ShownRequest) error {
	deliveries := make([]string, len(r.Items))
	for i, item := range r.Items {
		deliveries[i] = item.DeliveryID
	}
	if len(r.Items)+len(r.Notices) > 0 {
		var notify []string
		if err := s.write(ctx, func(tx *sql.Tx) (err error) {
			notify, err = s.saveShown(ctx, tx, r, deliveries)
			return err
		}); err != nil {
			return err
		}
		s.o.Hub.Log.Notify(notify...)
	}
	if slices.Contains(r.Notices, unsureNotice) {
		s.told(r.Peer)
	}
	s.releaseLease(r.Peer, r.Lease)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range deliveries {
		delete(s.missed, d)
	}
	for _, id := range r.Notices {
		delete(s.missed, noticeKey(r.Peer, id))
	}
	return nil
}

// saveShown returns the peers to notify after the commit.
func (s *Service) saveShown(ctx context.Context, tx *sql.Tx, r localapi.ShownRequest, deliveries []string) (notify []string, err error) {
	var others, mine int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE recipient <> ?1), count(*) FILTER (WHERE recipient = ?1)
		FROM deliveries WHERE dly_id IN (SELECT value FROM json_each(?2))`, r.Peer, jsonOf(deliveries)).Scan(&others, &mine); err != nil {
		return nil, fmt.Errorf("localhub: check deliveries: %w", err)
	}
	if others > 0 {
		return nil, hub.E(http.StatusForbidden, localapi.CodeNotYourPeer, "a delivery belongs to another session")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM local_notices WHERE peer_id = ? AND id IN (SELECT value FROM json_each(?))`,
		r.Peer, jsonOf(r.Notices)); err != nil {
		return nil, fmt.Errorf("localhub: delete notices: %w", err)
	}
	if mine == 0 {
		return nil, nil
	}
	// The report of a cut text can come after that of the whole one. WHERE true
	// tells SQLite that ON CONFLICT does not belong to the join.
	if _, err := tx.ExecContext(ctx, `INSERT INTO local_shown(dly_id, shown_at, full)
		SELECT d.dly_id, ?, i.value ->> 'full' FROM json_each(?) i JOIN deliveries d ON d.dly_id = i.value ->> 'delivery_id' WHERE true
		ON CONFLICT (dly_id) DO UPDATE SET full = 1, shown_at = excluded.shown_at WHERE excluded.full = 1 AND full = 0`,
		envelope.FormatTime(s.o.Hub.Now()), jsonOf(r.Items)); err != nil {
		return nil, fmt.Errorf("localhub: save what was shown: %w", err)
	}
	if notify, err = s.o.Hub.AcceptShownTx(ctx, tx, r.Peer, deliveries); err != nil {
		return nil, err
	}
	left, err := unread(ctx, tx, r.Peer)
	if err != nil {
		return nil, err
	}
	at := eventlog.Cursor{Epoch: s.o.Hub.Log.Epoch()}
	if len(left) > 0 {
		at.Seq = left[0].seq - 1
	} else if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(seq), 0) FROM events WHERE owner = ?`, r.Peer).Scan(&at.Seq); err != nil {
		return nil, fmt.Errorf("localhub: newest event: %w", err)
	}
	return notify, s.o.Hub.Log.Ack(ctx, tx, r.Peer, "*", at)
}

// lease is the right to show a peer's mail. Without it, hooks that run at the
// same time would all show the same messages.
type lease struct {
	id    string
	until time.Time
	done  chan struct{} // closed when it is given back
	got   []string      // what a hook got with it: delivery ids and notice keys
}

// noticeKey stands for a notice where deliveries go by their id.
func noticeKey(peer string, id int64) string { return fmt.Sprintf("%s notice %d", peer, id) }

// missed counts the leases of hooks that got a delivery or a notice and ended
// without a report.
type missed struct {
	times int
	last  time.Time // when the last of them ended
}

// takeLease gives out peer's lease, or returns the one that is held. over is a
// lease that counts as expired.
func (s *Service) takeLease(peer string, over *lease) (mine, held *lease) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.o.Hub.Now()
	if l := s.leases[peer]; l != nil {
		if l != over && now.Before(l.until) {
			return nil, l
		}
		for _, key := range l.got {
			s.missed[key] = missed{times: s.missed[key].times + 1, last: l.until}
		}
	}
	mine = &lease{id: fmt.Sprintf("%016x", rand.Uint64()), until: now.Add(leaseFor), done: make(chan struct{})}
	s.leases[peer] = mine
	return mine, nil
}

// awaitLease takes peer's lease as soon as the one who has it is done, or its
// time is up.
func (s *Service) awaitLease(ctx context.Context, peer string) (*lease, error) {
	var over *lease
	for {
		mine, held := s.takeLease(peer, over)
		if mine != nil {
			return mine, nil
		}
		select {
		case <-held.done:
		case <-time.After(held.until.Sub(s.o.Hub.Now())):
			over = held
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// releaseLease gives a lease back, unless it has expired and another one was taken.
// A message that a hook got with it and that still waits was not shown, so the
// next stop hook may have it.
func (s *Service) releaseLease(peer, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l := s.leases[peer]; l != nil && l.id == id {
		if all := s.atStop[peer]; len(all) > 0 {
			s.atStop[peer] = slices.DeleteFunc(all, func(d string) bool { return slices.Contains(l.got, d) })
		}
		delete(s.leases, peer)
		close(l.done)
	}
}

// leftOut reports whether hooks do not get the delivery or notice for now.
func (s *Service) leftOut(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.missed[key]
	if m.times < missesAllowed {
		return false
	}
	if s.o.Hub.Now().Before(m.last.Add(leftOutFor)) {
		return true
	}
	delete(s.missed, key)
	return false
}
