package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/eventlog"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/testhub"
)

// approvalReq is an approval_request asking options, expiring at expires.
func approvalReq(key, apr string, expires time.Time, options []string, recipients ...string) map[string]any {
	b := req(key, recipients...)
	b["kind"] = "approval_request"
	b["approval_request"] = map[string]any{
		"approval_id": apr,
		"question":    "ship it?",
		"options":     options,
		"expires_at":  envelope.FormatTime(expires),
	}
	return b
}

// approvalResp answers apr with decision inside thr.
func approvalResp(key, thr, apr, decision string) map[string]any {
	b := req(key)
	b["thread_id"] = thr
	b["kind"] = "approval_response"
	b["approval_response"] = map[string]any{"approval_id": apr, "decision": decision}
	return b
}

type approvalRow struct {
	closed, decision, decidedBy *string
	options                     []string
}

func loadApproval(t *testing.T, env *testhub.Env, apr string) approvalRow {
	t.Helper()
	var r approvalRow
	var opts string
	if err := env.Hub.DB.QueryRow(`SELECT options, closed_at, decision, decided_by FROM approvals WHERE apr_id = ?`, apr).
		Scan(&opts, &r.closed, &r.decision, &r.decidedBy); err != nil {
		t.Fatalf("load approval %s: %v", apr, err)
	}
	if err := json.Unmarshal([]byte(opts), &r.options); err != nil {
		t.Fatalf("decode options: %v", err)
	}
	return r
}

func threadBudget(t *testing.T, env *testhub.Env, thr string) int {
	t.Helper()
	return count(t, env, `SELECT budget_remaining FROM threads WHERE thr_id = ?`, thr)
}

func TestApprovalFirstValidResponseCloses(t *testing.T) {
	env := testhub.Start(t)
	_, aSec := env.NewPeer("session", "A")
	b, bSec := env.NewPeer("session", "B")
	c, cSec := env.NewPeer("session", "C")
	d, dSec := env.NewPeer("session", "D")

	// kind approval_request without approval_request is a schema violation.
	bad := req("bad", b, c)
	bad["kind"] = "approval_request"
	_, det := mustReject(t, env, aSec, bad, http.StatusBadRequest, "invalid_body")
	if det["path"] != "/approval_request" {
		t.Fatalf("details.path = %v, want /approval_request", det["path"])
	}

	apr := ids.New(ids.Apr)
	sr := mustSend(t, env, aSec, approvalReq("q1", apr, env.Now.Now().Add(time.Hour), []string{"yes", "no"}, b, c))
	if row := loadApproval(t, env, apr); row.closed != nil || len(row.options) != 2 || row.options[0] != "yes" || row.options[1] != "no" {
		t.Fatalf("approval row = %+v, want open with options [yes no]", row)
	}
	// D joins the thread but is not addressed by the request.
	join := req("join", d)
	join["thread_id"] = sr.ThreadID
	mustSend(t, env, aSec, join)

	mustReject(t, env, cSec, approvalResp("r0", sr.ThreadID, ids.New(ids.Apr), "yes"), http.StatusNotFound, "unknown_approval")
	_, det = mustReject(t, env, cSec, approvalResp("r1", sr.ThreadID, apr, "maybe"), http.StatusUnprocessableEntity, "invalid_option")
	if row := loadApproval(t, env, apr); row.closed != nil {
		t.Fatalf("invalid option closed the approval: %+v", row)
	}
	mustSend(t, env, cSec, approvalResp("r2", sr.ThreadID, apr, "no"))
	row := loadApproval(t, env, apr)
	if row.closed == nil || row.decision == nil || *row.decision != "no" || row.decidedBy == nil || *row.decidedBy != c {
		t.Fatalf("approval after C's no = closed %v decision %v by %v; want closed, no, C", row.closed, row.decision, row.decidedBy)
	}
	mustReject(t, env, bSec, approvalResp("r3", sr.ThreadID, apr, "yes"), http.StatusUnprocessableEntity, "approval_closed")
	mustReject(t, env, dSec, approvalResp("r4", sr.ThreadID, apr, "yes"), http.StatusForbidden, "not_addressed")
	if row := loadApproval(t, env, apr); *row.decision != "no" || *row.decidedBy != c {
		t.Fatalf("later responses changed the decision: %v by %v", *row.decision, *row.decidedBy)
	}
}

func TestApprovalExpiryHubMessage(t *testing.T) {
	env := testhub.Start(t)
	a, aSec := env.NewPeer("session", "A")
	b, bSec := env.NewPeer("session", "B")
	c, _ := env.NewPeer("session", "C")
	ctx := context.Background()

	apr := ids.New(ids.Apr)
	sr := mustSend(t, env, aSec, approvalReq("q1", apr, env.Now.Now().Add(time.Hour), []string{"yes", "no"}, b, c))
	reqLoop := storedLoop(t, env, sr.MessageID)
	budget := threadBudget(t, env, sr.ThreadID)

	if n, err := env.Hub.ExpireApprovals(ctx, env.Now.Now()); err != nil || n != 0 {
		t.Fatalf("ExpireApprovals before expiry = %d, %v; want 0", n, err)
	}
	env.Now.Advance(2 * time.Hour)
	n, err := env.Hub.ExpireApprovals(ctx, env.Now.Now())
	if err != nil || n != 1 {
		t.Fatalf("ExpireApprovals = %d, %v; want 1", n, err)
	}
	row := loadApproval(t, env, apr)
	if row.closed == nil || row.decision == nil || *row.decision != "expired" {
		t.Fatalf("approval after expiry = closed %v decision %v; want closed, expired", row.closed, row.decision)
	}
	if got := threadBudget(t, env, sr.ThreadID); got != budget {
		t.Fatalf("budget_remaining = %d after the hub message, want unchanged %d", got, budget)
	}

	var hubMsgID string
	for _, p := range []string{a, b, c} {
		evs, err := env.Hub.Log.Read(ctx, []string{p}, eventlog.Cursor{Epoch: env.Hub.Log.Epoch(), Seq: 0}, 0)
		if err != nil {
			t.Fatal(err)
		}
		idx := -1
		for i, ev := range evs {
			if ev.Type == "approval_expired" {
				idx = i
				break
			}
		}
		if idx < 0 || idx+1 >= len(evs) {
			t.Fatalf("%s's log %+v: want approval_expired followed by a delivery", p, evs)
		}
		evJSON, _ := json.Marshal(evs[idx])
		if err := envelope.Validate("event", evJSON); err != nil {
			t.Fatalf("approval_expired event violates the schema: %v; %s", err, evJSON)
		}
		var ex map[string]any
		if err := json.Unmarshal(evs[idx].Data, &ex); err != nil {
			t.Fatal(err)
		}
		if len(ex) != 2 || ex["approval_id"] != apr || ex["thread_id"] != sr.ThreadID {
			t.Fatalf("approval_expired data = %v, want {approval_id, thread_id}", ex)
		}
		next := evs[idx+1]
		if next.Type != "delivery" {
			t.Fatalf("%s: event after approval_expired is %q, want delivery", p, next.Type)
		}
		dl, ts, m := decodeDelivery(t, next.Data) // validates against the schema
		if m.Sender != "hub" || m.Kind != "approval_response" || m.ApprovalResponse == nil ||
			m.ApprovalResponse.ApprovalID != apr || m.ApprovalResponse.Decision != "expired" {
			t.Fatalf("%s: hub message = %+v", p, m)
		}
		if dl.Ingress != "hub" || m.Priority != "hold" || dl.Recipient != p {
			t.Fatalf("%s: delivery ingress %q priority %q recipient %q; want hub, hold, %s", p, dl.Ingress, m.Priority, dl.Recipient, p)
		}
		if m.InReplyTo == nil || *m.InReplyTo != sr.MessageID {
			t.Fatalf("%s: hub message in_reply_to = %v, want the request %s", p, m.InReplyTo, sr.MessageID)
		}
		if m.Loop.Depth != reqLoop.Depth || m.Loop.MaxDepth != reqLoop.MaxDepth || !chainEq(m.Loop.SenderChain, reqLoop.SenderChain) {
			t.Fatalf("%s: hub message loop = %+v, want depth/chain of the request %+v", p, m.Loop, reqLoop)
		}
		if ts.BudgetRemaining == nil || *ts.BudgetRemaining != budget {
			t.Fatalf("%s: delivery thread budget_remaining = %v, want %d", p, ts.BudgetRemaining, budget)
		}
		if hubMsgID == "" {
			hubMsgID = m.MessageID
		} else if m.MessageID != hubMsgID {
			t.Fatalf("hub message ids differ across deliveries: %s vs %s", m.MessageID, hubMsgID)
		}
	}
	if n := count(t, env, `SELECT count(*) FROM messages WHERE thr_id = ? AND sender = 'hub' AND kind = 'approval_response'`, sr.ThreadID); n != 1 {
		t.Fatalf("hub messages stored = %d, want 1", n)
	}

	// A response after expiry is to a closed approval; a second sweep is a no-op.
	mustReject(t, env, bSec, approvalResp("late", sr.ThreadID, apr, "yes"), http.StatusUnprocessableEntity, "approval_closed")
	if n, err := env.Hub.ExpireApprovals(ctx, env.Now.Now()); err != nil || n != 0 {
		t.Fatalf("second ExpireApprovals = %d, %v; want 0", n, err)
	}
}

func TestApprovalCountsAgainstBudgetAndDepth(t *testing.T) {
	env := testhub.Start(t)
	a, aSec := env.NewPeer("session", "A")
	b, bSec := env.NewPeer("session", "B")

	m1 := mustSend(t, env, aSec, req("m1", b))
	parent := storedLoop(t, env, m1.MessageID)
	budget := threadBudget(t, env, m1.ThreadID)

	apr := ids.New(ids.Apr)
	q := approvalReq("q1", apr, env.Now.Now().Add(time.Hour), []string{"go", "stop", "wait"})
	q["thread_id"], q["in_reply_to"], q["recipients"] = m1.ThreadID, m1.MessageID, []string{a}
	qr := mustSend(t, env, bSec, q)
	if l := storedLoop(t, env, qr.MessageID); l.Depth != parent.Depth+1 {
		t.Fatalf("approval_request depth = %d, want parent+1 = %d", l.Depth, parent.Depth+1)
	}
	if got := threadBudget(t, env, m1.ThreadID); got != budget-1 {
		t.Fatalf("budget after approval_request = %d, want %d", got, budget-1)
	}
	r := approvalResp("r1", m1.ThreadID, apr, "wait")
	r["in_reply_to"] = qr.MessageID
	rr := mustSend(t, env, aSec, r)
	if l := storedLoop(t, env, rr.MessageID); l.Depth != parent.Depth+2 {
		t.Fatalf("approval_response depth = %d, want %d", l.Depth, parent.Depth+2)
	}
	if got := threadBudget(t, env, m1.ThreadID); got != budget-2 {
		t.Fatalf("budget after approval_response = %d, want %d", got, budget-2)
	}
}

// The hub expiry message must not raise the thread's inherited
// loop.expires_at (PROTOCOL §6): a thread whose loop TTL passed stays
// closed after the sweep, whether a send names in_reply_to or continues
// the thread from its latest message, yet the notice itself is still
// delivered.
func TestApprovalExpiryDoesNotReviveExpiredThread(t *testing.T) {
	env := testhub.Start(t)
	_, aSec := env.NewPeer("session", "A")
	b, bSec := env.NewPeer("session", "B")
	ctx := context.Background()

	start := env.Now.Now()
	apr := ids.New(ids.Apr)
	q := approvalReq("q1", apr, start.Add(3*time.Hour), []string{"yes", "no"}, b)
	loopExp := envelope.FormatTime(start.Add(time.Hour))
	q["expires_at"] = loopExp
	sr := mustSend(t, env, aSec, q)

	// parent "" is a plain send into the thread: its loop parent is the
	// thread's latest message (PROTOCOL §6), so it is refused as well.
	reply := func(key, parent string) map[string]any {
		r := req(key)
		r["thread_id"] = sr.ThreadID
		if parent != "" {
			r["in_reply_to"] = parent
		}
		return r
	}
	env.Now.Advance(2 * time.Hour)
	mustReject(t, env, bSec, reply("before", ""), http.StatusUnprocessableEntity, "expired")
	mustReject(t, env, bSec, reply("before-r", sr.MessageID), http.StatusUnprocessableEntity, "expired")

	env.Now.Advance(2 * time.Hour)
	if n, err := env.Hub.ExpireApprovals(ctx, env.Now.Now()); err != nil || n != 1 {
		t.Fatalf("ExpireApprovals = %d, %v; want 1", n, err)
	}
	var hubMsg string
	if err := env.Hub.DB.QueryRow(`SELECT msg_id FROM messages WHERE thr_id = ? AND sender = 'hub'`, sr.ThreadID).Scan(&hubMsg); err != nil {
		t.Fatalf("hub message: %v", err)
	}
	if l := storedLoop(t, env, hubMsg); l.ExpiresAt != loopExp {
		t.Fatalf("hub message loop.expires_at = %s, want the request's %s (never raised)", l.ExpiresAt, loopExp)
	}
	mustReject(t, env, bSec, reply("after", ""), http.StatusUnprocessableEntity, "expired")
	mustReject(t, env, bSec, reply("after-r", hubMsg), http.StatusUnprocessableEntity, "expired")

	// The notice is still deliverable: its deliveries outlive the sweep.
	nowS := envelope.FormatTime(env.Now.Now())
	if n := count(t, env, `SELECT count(*) FROM deliveries WHERE msg_id = ? AND expires_at > ?`, hubMsg, nowS); n != 2 {
		t.Fatalf("live hub-message deliveries = %d, want 2", n)
	}
	if n, err := env.Hub.ExpireDeliveries(ctx, env.Now.Now()); err != nil {
		t.Fatal(err)
	} else if m := count(t, env, `SELECT count(*) FROM deliveries WHERE msg_id = ? AND state = 'expired'`, hubMsg); m != 0 {
		t.Fatalf("ExpireDeliveries (%d) expired %d hub-message deliveries, want 0", n, m)
	}
}

// The expiry notice is neutral for a send that names no in_reply_to: the
// next one sees the loop it would have seen without the notice.
func TestApprovalExpiryKeepsLatestLoop(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name            string
		approval, reply time.Duration
	}{
		{"lapsed thread revived by the operator", 30 * time.Hour, 25 * time.Hour},
		{"thread extended by the operator before it lapses", 24 * time.Hour, 20 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testhub.Start(t)
			_, aSec := env.NewPeer("session", "A")
			b, bSec := env.NewPeer("session", "B")
			apr := ids.New(ids.Apr)
			q := mustSend(t, env, aSec, approvalReq("q1", apr, env.Now.Now().Add(tc.approval), []string{"yes", "no"}, b))

			env.Now.Advance(tc.reply)
			mustSend(t, env, env.OperatorSecret, replyReq("op", q.ThreadID, ""))
			last := mustSend(t, env, bSec, replyReq("b1", q.ThreadID, ""))

			env.Now.Advance(tc.approval - tc.reply + time.Minute)
			if n, err := env.Hub.ExpireApprovals(ctx, env.Now.Now()); err != nil || n != 1 {
				t.Fatalf("ExpireApprovals = %d, %v; want 1", n, err)
			}
			want, got := storedLoop(t, env, last.MessageID), storedLoop(t, env, hubMessage(t, env, q.ThreadID))
			if got.Depth != want.Depth || got.MaxDepth != want.MaxDepth || got.ExpiresAt != want.ExpiresAt || !chainEq(got.SenderChain, want.SenderChain) {
				t.Fatalf("notice loop = %+v, want the latest message's %+v", got, want)
			}
			next := mustSend(t, env, bSec, replyReq("b2", q.ThreadID, ""))
			if l := storedLoop(t, env, next.MessageID); l.Depth != want.Depth+1 || l.ExpiresAt != want.ExpiresAt {
				t.Fatalf("send after the notice has loop %+v, want depth %d and expires_at %s", l, want.Depth+1, want.ExpiresAt)
			}
		})
	}
}

func TestApprovalExpiryDoesNotResetDepth(t *testing.T) {
	env := testhub.Start(t)
	_, aSec := env.NewPeer("session", "A")
	b, bSec := env.NewPeer("session", "B")
	apr := ids.New(ids.Apr)
	body := approvalReq("q1", apr, env.Now.Now().Add(time.Hour), []string{"yes", "no"}, b)
	body["max_depth"] = 2
	q := mustSend(t, env, aSec, body)
	mustSend(t, env, bSec, replyReq("d1", q.ThreadID, ""))
	mustSend(t, env, aSec, replyReq("d2", q.ThreadID, ""))
	mustReject(t, env, bSec, replyReq("d3", q.ThreadID, ""), http.StatusUnprocessableEntity, "max_depth_exceeded")

	env.Now.Advance(2 * time.Hour)
	if n, err := env.Hub.ExpireApprovals(context.Background(), env.Now.Now()); err != nil || n != 1 {
		t.Fatalf("ExpireApprovals = %d, %v; want 1", n, err)
	}
	mustReject(t, env, bSec, replyReq("d4", q.ThreadID, ""), http.StatusUnprocessableEntity, "max_depth_exceeded")
}

// The notice still points at the request, and its deliveries outlive a loop
// that ends later than the default TTL.
func TestApprovalExpiryNoticeDeliveryFollowsLatestLoop(t *testing.T) {
	env := testhub.Start(t)
	_, aSec := env.NewPeer("session", "A")
	b, _ := env.NewPeer("session", "B")
	apr := ids.New(ids.Apr)
	q := mustSend(t, env, aSec, approvalReq("q1", apr, env.Now.Now().Add(time.Hour), []string{"yes", "no"}, b))
	op := replyReq("op", q.ThreadID, "")
	late := envelope.FormatTime(env.Now.Now().Add(5 * 24 * time.Hour))
	op["expires_at"] = late
	mustSend(t, env, env.OperatorSecret, op)

	env.Now.Advance(2 * time.Hour)
	if n, err := env.Hub.ExpireApprovals(context.Background(), env.Now.Now()); err != nil || n != 1 {
		t.Fatalf("ExpireApprovals = %d, %v; want 1", n, err)
	}
	msg := hubMessage(t, env, q.ThreadID)
	if n := count(t, env, `SELECT count(*) FROM deliveries WHERE msg_id = ? AND expires_at = ?`, msg, late); n != 3 {
		t.Fatalf("notice deliveries expiring at %s = %d, want 3", late, n)
	}
	if n := count(t, env, `SELECT count(*) FROM messages WHERE msg_id = ? AND json_extract(body, '$.in_reply_to') = ?`, msg, q.MessageID); n != 1 {
		t.Fatal("the notice does not reply to the approval request")
	}
}

// One approval that cannot be closed is logged and left open; the ones
// before and after it in the same sweep still close, in expiry order.
func TestApprovalExpiryIsolatesFailure(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	_, aSec := env.NewPeer("session", "A")
	b, _ := env.NewPeer("session", "B")
	start := env.Now.Now()
	aprs := []string{ids.New(ids.Apr), ids.New(ids.Apr), ids.New(ids.Apr)}
	var threads []string
	// Asked in the reverse of the order they expire in.
	for i := len(aprs) - 1; i >= 0; i-- {
		sr := mustSend(t, env, aSec, approvalReq(fmt.Sprint("q", i), aprs[i], start.Add(time.Duration(i+1)*time.Minute), []string{"yes", "no"}, b))
		threads = append([]string{sr.ThreadID}, threads...)
	}
	if _, err := env.Hub.DB.Exec(`UPDATE approvals SET msg_id = 'msg_gone' WHERE apr_id = ?`, aprs[1]); err != nil {
		t.Fatal(err)
	}
	before := count(t, env, `SELECT coalesce(max(seq), 0) FROM events`)

	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	env.Now.Advance(time.Hour)
	env.Hub.Tick(ctx, false)
	slog.SetDefault(old)

	for i, closed := range []bool{true, false, true} {
		if row := loadApproval(t, env, aprs[i]); (row.closed != nil) != closed {
			t.Errorf("approval %d closed = %v, want %v", i, row.closed != nil, closed)
		}
	}
	if got := strings.Count(logs.String(), "\n"); got != 1 || !strings.Contains(logs.String(), aprs[1]) {
		t.Errorf("log has %d lines, want one naming %s:\n%s", got, aprs[1], logs.String())
	}
	// The failed one left nothing behind, and each of the others wrote its
	// event and then its delivery.
	rows, err := env.Hub.DB.Query(`SELECT type, coalesce(json_extract(data, '$.thread_id'), json_extract(data, '$.thread.thread_id')) FROM events
		WHERE seq > ? AND owner = ? AND type IN ('approval_expired', 'delivery') ORDER BY seq`, before, b)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var typ, thr string
		if err := rows.Scan(&typ, &thr); err != nil {
			t.Fatal(err)
		}
		got = append(got, typ+" "+thr)
	}
	want := []string{"approval_expired " + threads[0], "delivery " + threads[0], "approval_expired " + threads[2], "delivery " + threads[2]}
	if err := rows.Err(); err != nil || !slices.Equal(got, want) {
		t.Fatalf("events = %v, %v; want %v", got, err, want)
	}
}

// An approval answered after the sweep listed it keeps its answer, and its
// thread gets no expiry notice. The trigger stands in for the answer.
func TestApprovalExpirySkipsOneAnsweredMidSweep(t *testing.T) {
	env := testhub.Start(t)
	_, aSec := env.NewPeer("session", "A")
	b, _ := env.NewPeer("session", "B")
	start := env.Now.Now()
	first, second := ids.New(ids.Apr), ids.New(ids.Apr)
	mustSend(t, env, aSec, approvalReq("q1", first, start.Add(time.Minute), []string{"yes", "no"}, b))
	sr := mustSend(t, env, aSec, approvalReq("q2", second, start.Add(2*time.Minute), []string{"yes", "no"}, b))
	if _, err := env.Hub.DB.Exec(fmt.Sprintf(`CREATE TRIGGER answer AFTER UPDATE OF closed_at ON approvals WHEN NEW.apr_id = '%s'
		BEGIN UPDATE approvals SET closed_at = NEW.closed_at, decision = 'yes', decided_by = '%s' WHERE apr_id = '%s'; END`, first, b, second)); err != nil {
		t.Fatal(err)
	}
	env.Now.Advance(time.Hour)
	if n, err := env.Hub.ExpireApprovals(context.Background(), env.Now.Now()); err != nil || n != 1 {
		t.Fatalf("ExpireApprovals = %d, %v; want 1", n, err)
	}
	if row := loadApproval(t, env, second); *row.decision != "yes" || *row.decidedBy != b {
		t.Fatalf("answered approval = %s by %s, want yes by B", *row.decision, *row.decidedBy)
	}
	if n := count(t, env, `SELECT count(*) FROM messages WHERE thr_id = ? AND sender = 'hub'`, sr.ThreadID); n != 0 {
		t.Fatalf("expiry notices in the answered thread = %d, want 0", n)
	}
}

// hubMessage is the id of the one hub-authored message of thr.
func hubMessage(t *testing.T, env *testhub.Env, thr string) string {
	t.Helper()
	var id string
	if err := env.Hub.DB.QueryRow(`SELECT msg_id FROM messages WHERE thr_id = ? AND sender = 'hub'`, thr).Scan(&id); err != nil {
		t.Fatalf("hub message of %s: %v", thr, err)
	}
	return id
}
