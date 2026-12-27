package hub

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/XertroV/vecnet/internal/audit"
	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/blob"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/mcpdiag"
)

// Operator powers behind /v1/admin/... (PROTOCOL §2.12, §5.5, §12). The HTTP
// layer admits only the operator credential to these paths; the methods
// themselves trust their caller and audit with actor "operator".

func unknownPeer(peerID string) *APIError {
	e := E(http.StatusNotFound, "not_found", "no such peer")
	e.Details["peer_id"] = peerID
	return e
}

// peerRow reads peerID's principal and kind inside tx; a missing peer is
// 404 not_found.
func peerRow(ctx context.Context, tx *sql.Tx, peerID string) (prn, kind string, disabled bool, err error) {
	var d int
	err = tx.QueryRowContext(ctx, `SELECT prn_id, kind, disabled FROM peers WHERE peer_id = ?`, peerID).Scan(&prn, &kind, &d)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, unknownPeer(peerID)
	}
	if err != nil {
		return "", "", false, fmt.Errorf("hub: find peer: %w", err)
	}
	return prn, kind, d != 0, nil
}

// PeerPrincipal returns the principal peerID belongs to; 404 not_found
// when there is no such peer.
func (h *Hub) PeerPrincipal(ctx context.Context, peerID string) (string, error) {
	var prn string
	err := h.DB.ReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		prn, _, _, err = peerRow(ctx, tx, peerID)
		return err
	})
	return prn, err
}

// MovePeer reassigns peerID to principal prnID (PROTOCOL §2.12 "peer
// move", R10): from now on the new principal's credential acts for it and
// its stream carries the peer's events. A peer served by its old
// principal's route switches to the new principal's route, or to none, and so
// do its unfinished deliveries; those on the peer's own route stay there.
// The operator peer cannot move; an unknown principal is 422
// invalid_value; an unknown peer 404 not_found.
func (h *Hub) MovePeer(ctx context.Context, peerID, prnID string) error {
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		return h.movePeer(ctx, tx, peerID, prnID, "operator")
	})
	if err != nil {
		return err
	}
	// Wake whoever now reads this peer's log, and whoever follows the new
	// principal's peer set: nothing else tells them it has grown.
	h.Log.Notify(peerID, prnID)
	return nil
}

// movePeer is MovePeer's work inside tx, audited with actor.
func (h *Hub) movePeer(ctx context.Context, tx *sql.Tx, peerID, prnID, actor string) error {
	oldPrn, kind, _, err := peerRow(ctx, tx, peerID)
	if err != nil {
		return err
	}
	if kind == "operator" {
		return invalidValue("peer_id", "the operator peer cannot move")
	}
	var one int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM principals WHERE prn_id = ?`, prnID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return invalidValue("principal_id", "unknown principal")
	}
	if err != nil {
		return fmt.Errorf("hub: find principal: %w", err)
	}
	if oldPrn == prnID {
		return nil
	}
	if err := invalidateGrokbotWakes(ctx, tx, "", peerID, h.nowStr(), true); err != nil {
		return err
	}
	now := h.nowStr()
	if _, err := tx.ExecContext(ctx, `UPDATE peers SET prn_id = ? WHERE peer_id = ?`, prnID, peerID); err != nil {
		return fmt.Errorf("hub: move peer: %w", err)
	}
	// A route inherited from the old principal follows the principal.
	var viaOld bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM peers p JOIN routes r ON r.route_id = p.route_id
		                WHERE p.peer_id = ? AND r.owner_kind = 'principal' AND r.owner_id = ?)`,
		peerID, oldPrn).Scan(&viaOld); err != nil {
		return fmt.Errorf("hub: move peer route: %w", err)
	}
	if viaOld {
		var newRoute any
		var r string
		err := tx.QueryRowContext(ctx,
			`SELECT route_id FROM routes WHERE owner_kind = 'principal' AND owner_id = ? ORDER BY created_at DESC, route_id DESC LIMIT 1`,
			prnID).Scan(&r)
		switch {
		case err == nil:
			newRoute = r
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("hub: move peer route: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE peers SET route_id = ? WHERE peer_id = ?`, newRoute, peerID); err != nil {
			return fmt.Errorf("hub: move peer route: %w", err)
		}
	}
	// Not only when viaOld: a peer enrolled after its principal's route has no
	// route of its own recorded, and a delivery can predate the peer's route.
	if err := rerouteDeliveries(ctx, tx, peerID, now,
		`route_id IN (SELECT route_id FROM routes WHERE owner_kind = 'principal' AND owner_id = ?)`, oldPrn); err != nil {
		return err
	}
	if err := routeWaiting(ctx, tx, peerID, now); err != nil {
		return err
	}
	return audit.Record(ctx, tx, actor, "peer_move", []string{peerID, oldPrn, prnID}, nil)
}

// DotLinkTTL is how long a link code stays valid (PROTOCOL §4.5, R15).
const DotLinkTTL = 10 * time.Minute

// A link code is DotLinkLen characters from dotLinkAlphabet (31^12, about
// 59 bits), shown in groups of four joined by '-' ("ABCD-EFGH-JKMN"). The
// hyphens, case and spaces are forgiven when it is typed back.
const (
	dotLinkAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789" // no I, L, O, 0 or 1
	DotLinkLen      = 12
	dotLinkGroup    = 4
)

// oauthLinkKinds is the space-separated allowlist for issuing and consuming
// OAuth link codes. Keep both checks on this single list as new clients join.
const oauthLinkKinds = "dot grokbot"

func oauthLinkKind(kind string) bool {
	return slices.Contains(strings.Fields(oauthLinkKinds), kind)
}

// ErrDotLink is every refused link code: unknown, used, expired, or naming a
// peer that is no longer enabled or eligible for OAuth linking. The cases are not told apart.
var ErrDotLink = errors.New("hub: invalid link code")

// newDotLinkCode draws DotLinkLen uniform characters from the alphabet and
// returns them as stored and as shown (grouped with hyphens).
func newDotLinkCode() (stored, shown string, err error) {
	limit := big.NewInt(int64(len(dotLinkAlphabet)))
	b := make([]byte, DotLinkLen)
	for i := range b {
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return "", "", fmt.Errorf("hub: link code: %w", err)
		}
		b[i] = dotLinkAlphabet[n.Int64()]
	}
	var groups []string
	for i := 0; i < len(b); i += dotLinkGroup {
		groups = append(groups, string(b[i:i+dotLinkGroup]))
	}
	return string(b), strings.Join(groups, "-"), nil
}

// DotLink mints the one-time code that binds an OAuth principal to eligible peer
// peerID on first login (PROTOCOL §4.5, R15, §20.1). The code is returned
// once, grouped for reading, and only its hash is stored; it lasts
// DotLinkTTL. Issuing a code ends a link-code lockout (DotLinkFailed). A peer
// of another kind, or a disabled one, is 422 invalid_value; an unknown peer
// 404 not_found. Audited as "dot_link".
func (h *Hub) DotLink(ctx context.Context, peerID string) (string, error) {
	code, shown, err := newDotLinkCode()
	if err != nil {
		return "", err
	}
	err = h.DB.Tx(ctx, func(tx *sql.Tx) error {
		return h.insertDotLinkTx(ctx, tx, peerID, code, "operator", nil)
	})
	if err != nil {
		return "", err
	}
	h.linkGuard.unlock()
	return shown, nil
}

// insertDotLinkTx stores the hash of code for peerID inside tx. code is the
// ungrouped secret; the caller shows the grouped form and, after commit,
// ends a link-code lockout. actor is the dot_link audit actor. extra is the
// audit detail (nil for DotLink's historical empty detail).
func (h *Hub) insertDotLinkTx(ctx context.Context, tx *sql.Tx, peerID, code, actor string, extra map[string]any) error {
	_, kind, disabled, err := peerRow(ctx, tx, peerID)
	if err != nil {
		return err
	}
	if !oauthLinkKind(kind) {
		return invalidValue("peer_id", "only a dot or grokbot peer can be linked")
	}
	if disabled {
		return invalidValue("peer_id", "the peer is disabled")
	}
	now := h.Now()
	if _, err := tx.ExecContext(ctx, `DELETE FROM dot_links WHERE expires_at <= ?`, envelope.FormatTime(now)); err != nil {
		return fmt.Errorf("hub: prune link codes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO dot_links(code_hash, peer_id, expires_at) VALUES (?, ?, ?)`,
		auth.HashSecret(code), peerID, envelope.FormatTime(now.Add(DotLinkTTL))); err != nil {
		return fmt.Errorf("hub: insert link code: %w", err)
	}
	return audit.Record(ctx, tx, actor, "dot_link", []string{peerID}, extra)
}

// ConsumeDotLink spends code and returns the peer it names. Any code that
// cannot be spent is ErrDotLink.
func (h *Hub) ConsumeDotLink(ctx context.Context, code string) (string, error) {
	var peerID string
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		peerID, err = h.ConsumeDotLinkTx(ctx, tx, code)
		return err
	})
	if err != nil {
		return "", err
	}
	return peerID, nil
}

// normDotLink is code as stored, ok false when it cannot be one. People type
// these codes, so case, hyphens and spaces are forgiven.
func normDotLink(code string) (string, bool) {
	code = strings.Map(func(r rune) rune {
		if r == '-' || unicode.IsSpace(r) {
			return -1
		}
		return unicode.ToUpper(r)
	}, code)
	if len(code) != DotLinkLen || strings.Trim(code, dotLinkAlphabet) != "" {
		return "", false
	}
	return code, true
}

// DotLinkLive reports, by a read alone, whether code could be spent now. It
// cheaply turns away a guess; ConsumeDotLinkTx still decides.
func (h *Hub) DotLinkLive(ctx context.Context, code string) (bool, error) {
	code, ok := normDotLink(code)
	if !ok {
		return false, nil
	}
	var live bool
	err := h.DB.QueryRowContext(ctx,
		`SELECT used_at IS NULL AND expires_at > ? AND expires_at > ? FROM dot_links WHERE code_hash = ?`,
		h.nowStr(), h.linkGuard.cancelledTo(), auth.HashSecret(code)).Scan(&live)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("hub: check link code: %w", err)
	}
	return live, nil
}

// ConsumeDotLinkTx is ConsumeDotLink inside tx, so a failed bind leaves the
// code unspent. Audited as "dot_link_consume" by "hub".
func (h *Hub) ConsumeDotLinkTx(ctx context.Context, tx *sql.Tx, code string) (string, error) {
	code, ok := normDotLink(code)
	if !ok {
		return "", ErrDotLink
	}
	hash := auth.HashSecret(code)
	var peerID, expires string
	var used sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT peer_id, expires_at, used_at FROM dot_links WHERE code_hash = ?`, hash).
		Scan(&peerID, &expires, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrDotLink
	}
	if err != nil {
		return "", fmt.Errorf("hub: find link code: %w", err)
	}
	exp, err := envelope.ParseTime(expires)
	if err != nil || used.Valid || !h.Now().Before(exp) || expires <= h.linkGuard.cancelledTo() {
		return "", ErrDotLink
	}
	_, kind, disabled, err := peerRow(ctx, tx, peerID)
	if err != nil {
		return "", err
	}
	if !oauthLinkKind(kind) || disabled {
		return "", ErrDotLink
	}
	res, err := tx.ExecContext(ctx, `UPDATE dot_links SET used_at = ? WHERE code_hash = ? AND used_at IS NULL`, h.nowStr(), hash)
	if err != nil {
		return "", fmt.Errorf("hub: spend link code: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", ErrDotLink
	}
	if _, err := tx.ExecContext(ctx, `UPDATE peers SET last_seen=? WHERE peer_id=?`, h.nowStr(), peerID); err != nil {
		return "", fmt.Errorf("hub: observe link redemption: %w", err)
	}
	if err := audit.Record(ctx, tx, "hub", "dot_link_consume", []string{peerID}, nil); err != nil {
		return "", err
	}
	return peerID, nil
}

// BindDotPrincipalTx moves an OAuth-linkable peer peerID under a new principal named "dot:"
// + the peer's name, inside tx, on the authority of the operator's link code
// (PROTOCOL §2.12, §4.5), and ends any bearer left on it with the Events
// subscriptions that bearer made. It returns the principal and those
// subscriptions. After commit, log them and wake readers with
// Log.Notify(peerID, prnID).
func (h *Hub) BindDotPrincipalTx(ctx context.Context, tx *sql.Tx, peerID string) (string, PausedSubscriptions, error) {
	var name string
	err := tx.QueryRowContext(ctx, `SELECT name FROM peers WHERE peer_id = ?`, peerID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, unknownPeer(peerID)
	}
	if err != nil {
		return "", nil, fmt.Errorf("hub: find peer: %w", err)
	}
	prnID := ids.New(ids.Prn)
	if err := insertPrincipal(ctx, tx, prnID, "dot:"+name, h.nowStr()); err != nil {
		return "", nil, err
	}
	if err := h.movePeer(ctx, tx, peerID, prnID, "hub"); err != nil {
		return "", nil, err
	}
	// A link code cuts off whoever had this peer, including any bearer or
	// enrolment token from before the OAuth binding.
	if err := h.Auth.RevokePeerCredentialsTx(ctx, tx, peerID); err != nil {
		return "", nil, err
	}
	paused, err := h.pauseBearerSubscriptions(ctx, tx, peerID)
	if err != nil {
		return "", nil, err
	}
	return prnID, paused, nil
}

// RetireOAuthPrincipalTx ends the login of the OAuth principal bound to peerID, if
// any: its tokens, its unspent codes and then the binding, without which its
// consent cookie approves nobody. The principal's row stays. Audited as
// "oauth_principal_retire" by "hub".
func (h *Hub) RetireOAuthPrincipalTx(ctx context.Context, tx *sql.Tx, peerID string, at time.Time) error {
	_, err := h.retireOAuthPrincipalTx(ctx, tx, peerID, at)
	return err
}

func (h *Hub) retireOAuthPrincipalTx(ctx context.Context, tx *sql.Tx, peerID string, at time.Time) (bool, error) {
	var prn string
	err := tx.QueryRowContext(ctx, `SELECT prn_id FROM oauth_principals WHERE peer_id = ?`, peerID).Scan(&prn)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("hub: find OAuth principal: %w", err)
	}
	now := envelope.FormatTime(at)
	for _, step := range []struct{ query, name string }{
		{`UPDATE oauth_tokens SET revoked_at = ?1 WHERE principal_id = ?2 AND revoked_at IS NULL`, "revoke OAuth tokens"},
		{`UPDATE oauth_codes SET used_at = ?1 WHERE principal_id = ?2 AND used_at IS NULL`, "spend OAuth codes"},
		{`UPDATE oauth_principals SET peer_id = NULL WHERE prn_id = ?2`, "unbind OAuth principal"},
	} {
		if _, err := tx.ExecContext(ctx, step.query, now, prn); err != nil {
			return false, fmt.Errorf("hub: %s: %w", step.name, err)
		}
	}
	if err := audit.Record(ctx, tx, "hub", "oauth_principal_retire", []string{peerID, prn}, nil); err != nil {
		return false, err
	}
	return true, nil
}

// PausedCredentialRotated is the paused_reason of an MCP Events subscription
// whose bearer was rotated, or ended by a link code or an archive. Each cuts off
// whoever held it, and the subscription is what that credential chose: it stops
// in the same transaction, and the holder of the new credential subscribes again.
const PausedCredentialRotated = "credential_rotated"

// PausedOperator is the paused_reason of the operator's own stop. Only the
// operator lifts it: neither a re-subscribe nor a rotation replaces it.
const PausedOperator = "operator"

// pauseBearerSubscriptions stops the Events subscriptions the credential of
// subject made (subject is a peer or principal id). An operator's pause stays
// the operator's. Paused subscriptions keep their cursor, so nothing is lost.
// Returned identities describe only changed rows; emit them after commit.
func (h *Hub) pauseBearerSubscriptions(ctx context.Context, tx *sql.Tx, subject string) (PausedSubscriptions, error) {
	now := h.nowStr()
	rows, err := tx.QueryContext(ctx,
		`UPDATE event_subscriptions SET paused_reason = ?, updated_at = ?
		 WHERE principal_kind = 'vecnet' AND principal_id = ? AND coalesce(paused_reason, '') NOT IN (?, ?)
		 RETURNING sub_id, peer_id`,
		PausedCredentialRotated, now, subject, PausedOperator, PausedCredentialRotated)
	if err != nil {
		return nil, fmt.Errorf("hub: pause subscriptions: %w", err)
	}
	defer rows.Close()
	var paused PausedSubscriptions
	for rows.Next() {
		var sub pausedBearerSubscription
		if err := rows.Scan(&sub.id, &sub.peerID); err != nil {
			return nil, fmt.Errorf("hub: pause subscriptions: %w", err)
		}
		paused = append(paused, sub)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("hub: pause subscriptions: %w", err)
	}
	return paused, nil
}

type pausedBearerSubscription struct{ id, peerID string }

// PausedSubscriptions are the Events subscriptions that a transaction paused
// because it ended the bearer that made them.
type PausedSubscriptions []pausedBearerSubscription

// Log emits one events.pause record for each. Call it after the commit.
func (p PausedSubscriptions) Log() {
	for _, sub := range p {
		mcpdiag.Emit("events.pause", map[string]any{
			"subscription_id": sub.id, "peer_id": sub.peerID,
			"reason": PausedCredentialRotated, "result": "paused",
		})
	}
}

// RotatePeer revokes peerID's peer credentials and returns a new secret, once
// (PROTOCOL §2.12, §12), and pauses the Events subscriptions the old one made.
// A dot has no bearer to rotate: 422 invalid_value. 404 not_found for an
// unknown peer. Open streams on the old credential end (they wake here).
func (h *Hub) RotatePeer(ctx context.Context, peerID string) (string, error) {
	var secret string
	var paused PausedSubscriptions
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		_, kind, _, err := peerRow(ctx, tx, peerID)
		if err != nil {
			return err
		}
		if kind == "dot" {
			return invalidValue("peer_id", "a dot holds no vecnet secret; issue a link code instead")
		}
		if secret, err = h.Auth.RotateTx(ctx, tx, "peer", peerID); err != nil {
			return err
		}
		paused, err = h.pauseBearerSubscriptions(ctx, tx, peerID)
		return err
	})
	if err != nil {
		return "", err
	}
	paused.Log()
	h.Log.Notify(peerID)
	return secret, nil
}

// RotatePrincipal revokes principal prnID's credential and returns a new
// one, once, and pauses the Events subscriptions the old one made. The
// operator principal's credential stays an operator credential. 404
// not_found for an unknown principal. Open streams on the old credential end.
func (h *Hub) RotatePrincipal(ctx context.Context, prnID string) (string, error) {
	var secret string
	var paused PausedSubscriptions
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		kind := "principal"
		var isOp bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM credentials WHERE subject_id = ? AND kind = 'operator')`, prnID).Scan(&isOp); err != nil {
			return fmt.Errorf("hub: rotate principal: %w", err)
		}
		if isOp {
			kind = "operator"
		}
		var err error
		if secret, err = h.Auth.RotateTx(ctx, tx, kind, prnID); err != nil {
			return err
		}
		paused, err = h.pauseBearerSubscriptions(ctx, tx, prnID)
		return err
	})
	if errors.Is(err, auth.ErrUnknownSubject) {
		e := E(http.StatusNotFound, "not_found", "no such principal")
		e.Details["principal_id"] = prnID
		return "", e
	}
	if err != nil {
		return "", err
	}
	paused.Log()
	h.Log.Notify(prnID)
	return secret, nil
}

// SetScopes replaces peerID's send scopes with allow and deny lists of
// peer, team or group ids (PROTOCOL §12): empty lists mean allow all. An
// unknown target, or one in both lists, is 422 invalid_value. Audited as
// "scope_change".
func (h *Hub) SetScopes(ctx context.Context, peerID string, allow, deny []string) error {
	return h.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, _, _, err := peerRow(ctx, tx, peerID); err != nil {
			return err
		}
		inAllow := map[string]bool{}
		for _, id := range allow {
			inAllow[id] = true
		}
		for _, list := range []struct {
			field string
			ids   []string
		}{{"allow", allow}, {"deny", deny}} {
			for _, id := range list.ids {
				if list.field == "deny" && inAllow[id] {
					return invalidValue("deny", "an id is in both allow and deny")
				}
				var ok bool
				if err := tx.QueryRowContext(ctx,
					`SELECT EXISTS (SELECT 1 FROM peers WHERE peer_id = ?1) OR EXISTS (SELECT 1 FROM teams WHERE team_id = ?1)
					     OR EXISTS (SELECT 1 FROM groups WHERE grp_id = ?1)`, id).Scan(&ok); err != nil {
					return fmt.Errorf("hub: scope target: %w", err)
				}
				if !ok {
					e := invalidValue(list.field, "unknown peer, team or group")
					e.Details["id"] = id
					return e
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM scopes WHERE peer_id = ?`, peerID); err != nil {
			return fmt.Errorf("hub: clear scopes: %w", err)
		}
		for mode, list := range map[string][]string{"allow": allow, "deny": deny} {
			for _, id := range list {
				if _, err := tx.ExecContext(ctx,
					`INSERT OR IGNORE INTO scopes(peer_id, mode, target_id) VALUES (?, ?, ?)`, peerID, mode, id); err != nil {
					return fmt.Errorf("hub: insert scope: %w", err)
				}
			}
		}
		return audit.Record(ctx, tx, "operator", "scope_change", []string{peerID},
			map[string]any{"allow": len(allow), "deny": len(deny)})
	})
}

// SetPeerLimits sets peerID's per-peer rate limits (PROTOCOL §16.2); each
// must be at least 1 (422 invalid_value). Audited as "limits_change".
func (h *Hub) SetPeerLimits(ctx context.Context, peerID string, sendsPerMin, threadsPerHour int) error {
	if sendsPerMin < 1 {
		return invalidValue("sends_per_min", "sends_per_min is at least 1")
	}
	if threadsPerHour < 1 {
		return invalidValue("threads_per_hour", "threads_per_hour is at least 1")
	}
	return h.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, _, _, err := peerRow(ctx, tx, peerID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE peers SET sends_per_min = ?, threads_per_hour = ? WHERE peer_id = ?`,
			sendsPerMin, threadsPerHour, peerID); err != nil {
			return fmt.Errorf("hub: set limits: %w", err)
		}
		return audit.Record(ctx, tx, "operator", "limits_change", []string{peerID},
			map[string]any{"sends_per_min": sendsPerMin, "threads_per_hour": threadsPerHour})
	})
}

// SetPeerDisabled disables or re-enables peerID. A disabled peer's
// credential is refused (401; GET /v1/events answers 204) and it leaves the
// directory ("removed"); re-enabling brings it back ("enrolled"). The
// operator peer cannot be disabled, and an archived one not enabled (422
// invalid_value). Audited.
func (h *Hub) SetPeerDisabled(ctx context.Context, peerID string, disabled bool) error {
	var changed bool
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		changed, err = h.setPeerDisabledTx(ctx, tx, peerID, disabled, stoppedByOperator)
		return err
	})
	if err != nil {
		return err
	}
	if changed {
		h.notifyEnabled(ctx)
		h.Log.Notify(peerID) // a disabled peer's open stream notices
	}
	return nil
}

// stoppedByOperator is the peers.disabled_by of a peer that the operator disabled,
// archived or unarchived, or the idle sweep archived. NULL, which older hubs left,
// counts as the same. The other value is the principal that created the peer.
const stoppedByOperator = "operator"

// setPeerDisabledTx shares the operator guard, directory event and audit with
// principal provisioning. The caller notifies readers after commit. actor is
// stoppedByOperator or the peer's principal.
func (h *Hub) setPeerDisabledTx(ctx context.Context, tx *sql.Tx, peerID string, disabled bool, actor string) (changed bool, err error) {
	var kind, by string
	var was, archived bool
	err = tx.QueryRowContext(ctx, `SELECT kind, disabled, coalesce(disabled_by, ?), archived_at IS NOT NULL FROM peers WHERE peer_id = ?`, stoppedByOperator, peerID).Scan(&kind, &was, &by, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return false, unknownPeer(peerID)
	}
	if err != nil {
		return false, fmt.Errorf("hub: find peer: %w", err)
	}
	if kind == "operator" && disabled {
		return false, invalidValue("peer_id", "the operator peer cannot be disabled")
	}
	if archived && !disabled {
		return false, enableArchived()
	}
	if was == disabled {
		if !disabled || actor != stoppedByOperator || by == stoppedByOperator {
			return false, nil
		}
		// The peer's principal had stopped it. The operator's stop takes over.
		if _, err := tx.ExecContext(ctx, `UPDATE peers SET disabled_by = ? WHERE peer_id = ?`, actor, peerID); err != nil {
			return false, fmt.Errorf("hub: disable peer: %w", err)
		}
		return false, audit.Record(ctx, tx, actor, "peer_disable", []string{peerID}, nil)
	}
	if err := invalidateGrokbotWakes(ctx, tx, "", peerID, h.nowStr(), !disabled); err != nil {
		return false, err
	}
	v, action, change := 0, "peer_enable", "enrolled"
	var stoppedBy any
	if disabled {
		v, action, change, stoppedBy = 1, "peer_disable", "removed", actor
	}
	if _, err := tx.ExecContext(ctx, `UPDATE peers SET disabled = ?, disabled_by = ? WHERE peer_id = ?`, v, stoppedBy, peerID); err != nil {
		return false, fmt.Errorf("hub: disable peer: %w", err)
	}
	fields := enrolledFields
	if disabled {
		fields = nil
	}
	if err := h.DirectoryUpdated(ctx, tx, peerID, change, fields); err != nil {
		return false, err
	}
	if err := audit.Record(ctx, tx, actor, action, []string{peerID}, nil); err != nil {
		return false, err
	}
	return true, nil
}

// enableArchived refuses to enable an archived peer. Callers check it before they
// look for a change: an older hub could leave a peer archived and enabled.
func enableArchived() *APIError {
	// The next step first: the TUI cuts the text at the width of the terminal.
	return invalidValue("peer_id", "unarchive it first, then enable it; the peer is archived, and only the operator can unarchive it")
}

// RequirePeerLifecycle is the single authorization check used by every
// administrative surface for peer lifecycle changes.
func RequirePeerLifecycle(c auth.Caller) error {
	if c.Kind != "operator" {
		return E(http.StatusForbidden, "forbidden", "operator credential required")
	}
	return nil
}

// SetPeerArchived archives or unarchives a peer. Archiving is a soft state:
// message and audit history remain, while credentials, the OAuth login, pending
// enrolment/link codes and open streams are stopped. Unarchive deliberately
// does not mint or revive any credential.
func (h *Hub) SetPeerArchived(ctx context.Context, peerID string, archived bool) error {
	var changed, endedAccess bool
	var paused PausedSubscriptions
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		changed, endedAccess, paused, err = h.setPeerArchivedTx(ctx, tx, peerID, archived, "operator", nil, h.Now())
		return err
	})
	if err != nil {
		return err
	}
	paused.Log()
	if changed {
		h.notifyEnabled(ctx)
	}
	if changed || endedAccess {
		h.Log.Notify(peerID)
	}
	if changed && archived {
		if _, err := h.archiveAbandonedThreads(ctx, h.Now(), peerID); err != nil {
			slog.Error("hub: archive peer threads", "err", err)
		}
	}
	return nil
}

// endPeerAccessTx ends every way into peerID: its bearers, its unused enrolment
// tokens and link codes, its OAuth login and what its bearer subscribed. It
// reports whether any access was actually ended. After commit, log the
// subscriptions it returns.
func (h *Hub) endPeerAccessTx(ctx context.Context, tx *sql.Tx, peerID string, at time.Time) (bool, PausedSubscriptions, error) {
	now := envelope.FormatTime(at)
	ended := false
	for _, q := range []string{
		`UPDATE credentials SET revoked_at=? WHERE subject_id=? AND revoked_at IS NULL`,
		`UPDATE enrol_tokens SET used_at=? WHERE peer_id=? AND used_at IS NULL`,
		`UPDATE dot_links SET used_at=? WHERE peer_id=? AND used_at IS NULL`,
	} {
		res, err := tx.ExecContext(ctx, q, now, peerID)
		if err != nil {
			return false, nil, fmt.Errorf("hub: end peer access: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return false, nil, fmt.Errorf("hub: end peer access: %w", err)
		} else if n > 0 {
			ended = true
		}
	}
	retired, err := h.retireOAuthPrincipalTx(ctx, tx, peerID, at)
	if err != nil {
		return false, nil, err
	}
	if retired {
		ended = true
	}
	paused, err := h.pauseBearerSubscriptions(ctx, tx, peerID)
	if err != nil {
		return false, nil, err
	}
	if len(paused) > 0 {
		ended = true
	}
	return ended, paused, nil
}

// setPeerArchivedTx is shared by manual archival and the idle sweep. The caller
// owns the transaction, and after commit logs the subscriptions it paused and
// notifies directory and peer readers.
func (h *Hub) setPeerArchivedTx(ctx context.Context, tx *sql.Tx, peerID string, archived bool, actor string, detail map[string]any, atTime time.Time) (bool, bool, PausedSubscriptions, error) {
	var changed, endedAccess bool
	var paused PausedSubscriptions
	err := func() error {
		var kind string
		var was, disabled bool
		if err := tx.QueryRowContext(ctx, `SELECT kind, archived_at IS NOT NULL, disabled FROM peers WHERE peer_id=?`, peerID).Scan(&kind, &was, &disabled); errors.Is(err, sql.ErrNoRows) {
			return unknownPeer(peerID)
		} else if err != nil {
			return fmt.Errorf("hub: find peer: %w", err)
		}
		if kind == "operator" {
			return invalidValue("peer_id", "the operator peer cannot be archived")
		}
		if was == archived {
			if !archived {
				return nil
			}
			// An archived, disabled peer from an older hub can still carry an
			// OAuth login or other access. End it without touching archived_at,
			// disabled_by or the directory, and write nothing if nothing stood.
			if disabled {
				var err error
				if endedAccess, paused, err = h.endPeerAccessTx(ctx, tx, peerID, atTime); err != nil {
					return err
				}
				if !endedAccess {
					return nil
				}
				return audit.Record(ctx, tx, actor, "peer_archive", []string{peerID}, detail)
			}
		}
		now := envelope.FormatTime(atTime)
		if err := invalidateGrokbotWakes(ctx, tx, "", peerID, now, !archived); err != nil {
			return err
		}
		// Unarchive too: a peer that an older hub had archived and enabled at once
		// can hold credentials from after its archive, and none may come back.
		var err error
		if _, paused, err = h.endPeerAccessTx(ctx, tx, peerID, atTime); err != nil {
			return err
		}
		if archived {
			if _, err := tx.ExecContext(ctx, `UPDATE peers SET archived_at=?, disabled=1, disabled_by=? WHERE peer_id=?`, now, stoppedByOperator, peerID); err != nil {
				return fmt.Errorf("hub: archive peer: %w", err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, `UPDATE peers SET archived_at=NULL, disabled=1, disabled_by=?, unarchived_at=? WHERE peer_id=?`, stoppedByOperator, now, peerID); err != nil {
				return fmt.Errorf("hub: unarchive peer: %w", err)
			}
		}
		if archived || !disabled { // such a peer leaves the directory only now
			if err := h.DirectoryUpdated(ctx, tx, peerID, "removed", nil); err != nil {
				return err
			}
		}
		action := "peer_unarchive"
		if archived {
			action = "peer_archive"
		}
		if err := audit.Record(ctx, tx, actor, action, []string{peerID}, detail); err != nil {
			return err
		}
		changed = true
		return nil
	}()
	return changed, endedAccess, paused, err
}

// RenamePeer sets peerID's display name. The peer id, threads, routes,
// scopes and credentials stay. An empty name is 422 invalid_value, the same
// check as AddPeerWith. Any other name must pass checkAgentName (shape,
// name_reserved, name_taken). Submitting the current name is a no-op: a
// free-form operator-set name, including a reserved one, is left as it is.
// A real change audits peer_rename (old_name, new_name) and appends
// directory_updated with change "updated" and fields ["name"]. An unknown
// peer is 404 not_found.
func (h *Hub) RenamePeer(ctx context.Context, peerID, name string) error {
	if name == "" {
		return invalidValue("name", "peer name is required")
	}
	var changed bool
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		var cur string
		err := tx.QueryRowContext(ctx, `SELECT name FROM peers WHERE peer_id = ?`, peerID).Scan(&cur)
		if errors.Is(err, sql.ErrNoRows) {
			return unknownPeer(peerID)
		}
		if err != nil {
			return fmt.Errorf("hub: find peer: %w", err)
		}
		if cur == name {
			return nil
		}
		if err := checkAgentName(ctx, tx, peerID, name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE peers SET name = ? WHERE peer_id = ?`, name, peerID); err != nil {
			return fmt.Errorf("hub: rename peer: %w", err)
		}
		if err := h.DirectoryUpdated(ctx, tx, peerID, "updated", []string{"name"}); err != nil {
			return err
		}
		changed = true
		return audit.Record(ctx, tx, "operator", "peer_rename", []string{peerID},
			map[string]any{"old_name": cur, "new_name": name})
	})
	if err != nil {
		return err
	}
	if changed {
		h.notifyEnabled(ctx)
	}
	return nil
}

// UnarchiveGroup unarchives ad hoc group grpID (PROTOCOL §7, R21) and marks
// it active now, so the next idle sweep does not archive it again. An
// unknown group is 404 not_found; an unarchived one is left as is.
func (h *Hub) UnarchiveGroup(ctx context.Context, grpID string) error {
	return h.DB.Tx(ctx, func(tx *sql.Tx) error {
		var archived sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT archived_at FROM groups WHERE grp_id = ?`, grpID).Scan(&archived)
		if errors.Is(err, sql.ErrNoRows) {
			e := E(http.StatusNotFound, "not_found", "no such group")
			e.Details["group_id"] = grpID
			return e
		}
		if err != nil {
			return fmt.Errorf("hub: find group: %w", err)
		}
		if !archived.Valid {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE groups SET archived_at = NULL, last_active_at = ? WHERE grp_id = ?`, h.nowStr(), grpID); err != nil {
			return fmt.Errorf("hub: unarchive group: %w", err)
		}
		return audit.Record(ctx, tx, "operator", "group_unarchive", []string{grpID}, nil)
	})
}

// DeadLetter is one entry of GET /v1/admin/dead-letters (PROTOCOL §5.5).
type DeadLetter struct {
	DeliveryID string  `json:"delivery_id"`
	Recipient  string  `json:"recipient"`
	ThreadID   string  `json:"thread_id"`
	Attempt    int     `json:"attempt"`
	LastStatus *int    `json:"last_status"`
	LastError  *string `json:"last_error"`
	UpdatedAt  string  `json:"updated_at"`
}

// DeadLetters lists every delivery in state dead_letter, oldest first.
// Nothing is auto-deleted (§5.5); discarded ones are no longer listed.
func (h *Hub) DeadLetters(ctx context.Context) ([]DeadLetter, error) {
	rows, err := h.DB.QueryContext(ctx,
		`SELECT dly_id, recipient, thr_id, attempt, last_status, last_error, updated_at
		 FROM deliveries WHERE state = 'dead_letter' ORDER BY updated_at, dly_id`)
	if err != nil {
		return nil, fmt.Errorf("hub: dead letters: %w", err)
	}
	defer rows.Close()
	out := []DeadLetter{}
	for rows.Next() {
		var d DeadLetter
		var st sql.NullInt64
		var le sql.NullString
		if err := rows.Scan(&d.DeliveryID, &d.Recipient, &d.ThreadID, &d.Attempt, &st, &le, &d.UpdatedAt); err != nil {
			return nil, fmt.Errorf("hub: dead letters: %w", err)
		}
		if st.Valid {
			v := int(st.Int64)
			d.LastStatus = &v
		}
		d.LastError = nullable(le)
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("hub: dead letters: %w", err)
	}
	return out, nil
}

func unknownDeadLetter(dly string) *APIError {
	e := E(http.StatusNotFound, "not_found", "no such dead letter")
	e.Details["delivery_id"] = dly
	return e
}

func expiredDeadLetter(dly, expires string) *APIError {
	// The next step first: the TUI cuts the text at the width of the terminal.
	e := E(http.StatusUnprocessableEntity, "expired", "discard it and send the message again; this delivery has expired")
	e.Details["delivery_id"] = dly
	e.Details["expires_at"] = expires
	return e
}

// RetryDeadLetter re-queues dead letter dly for push now (PROTOCOL §5.5,
// R18): same delivery_id, the attempt counter continues, and a fresh budget
// of PushAttempts attempts. It goes to the route its recipient has now, which
// may not be the one that refused it. A delivery that is not a dead letter is
// 404 not_found; one past its expires_at is 422 expired and stays a dead
// letter. Callers kick the push worker.
func (h *Hub) RetryDeadLetter(ctx context.Context, dly string) error {
	var notify []string
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		now := h.nowStr()
		var recipient, expires string
		err := tx.QueryRowContext(ctx,
			`SELECT recipient, expires_at FROM deliveries WHERE dly_id = ? AND state = 'dead_letter'`, dly).Scan(&recipient, &expires)
		if errors.Is(err, sql.ErrNoRows) {
			return unknownDeadLetter(dly)
		}
		if err != nil {
			return fmt.Errorf("hub: find dead letter: %w", err)
		}
		if expires <= now { // ClaimDue would never take it
			return expiredDeadLetter(dly, expires)
		}
		// Before invalidateGrokbotDelivery, which reads the route from the row.
		route, err := retryRoute(ctx, tx, dly, recipient)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE deliveries SET state = 'queued', route_id = ?, attempts_left = ?, next_attempt_at = ?, held = 0, updated_at = ?
			 WHERE dly_id = ?`, route, PushAttempts, now, now, dly); err != nil {
			return fmt.Errorf("hub: retry dead letter: %w", err)
		}
		if err := supersedeRequeuedReaction(ctx, tx, dly, now); err != nil {
			return err
		}
		if err := invalidateGrokbotDelivery(ctx, tx, dly, h.nowStr(), true); err != nil {
			return err
		}
		if err := audit.Record(ctx, tx, "operator", "dead_letter_retry", []string{dly}, nil); err != nil {
			return err
		}
		var thread string
		if err := tx.QueryRowContext(ctx, `SELECT thr_id FROM deliveries WHERE dly_id = ?`, dly).Scan(&thread); err != nil {
			return err
		}
		notify, err = h.noteOperatorView(ctx, tx, "dead_letter", thread)
		return err
	})
	if err == nil && len(notify) > 0 {
		h.Log.Notify(notify...)
	}
	return err
}

// retryRoute returns the route for a retry of dead letter dly: the one its
// recipient has now. Only if that was never verified, so that nothing is pushed
// there, the delivery stays on a verified route that is still its recipient's. A
// drain-mode Grok Bot route pushes only as the current route.
func retryRoute(ctx context.Context, tx *sql.Tx, dly, recipient string) (any, error) {
	current, _, err := routeFor(ctx, tx, recipient)
	if err != nil || current == nil {
		return current, err
	}
	var own string
	err = tx.QueryRowContext(ctx,
		`SELECT r.route_id FROM deliveries d
		 JOIN peers p ON p.peer_id = d.recipient
		 JOIN routes r ON r.route_id = d.route_id
		 WHERE d.dly_id = ?1 AND r.verified_at IS NOT NULL
		   AND ((r.owner_kind = 'peer' AND r.owner_id = p.peer_id) OR (r.owner_kind = 'principal' AND r.owner_id = p.prn_id))
		   AND r.grokbot_transport != 'recipient_drain_v1'
		   AND EXISTS (SELECT 1 FROM routes c WHERE c.route_id = ?2 AND c.verified_at IS NULL)`, dly, current).Scan(&own)
	if errors.Is(err, sql.ErrNoRows) {
		return current, nil
	}
	if err != nil {
		return nil, fmt.Errorf("hub: route of dead letter: %w", err)
	}
	return own, nil
}

// DiscardDeadLetter moves dead letter dly to the terminal state discarded;
// it is no longer listed. Not a dead letter: 404 not_found. Audited.
func (h *Hub) DiscardDeadLetter(ctx context.Context, dly string) error {
	var notify []string
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE deliveries SET state = 'discarded', next_attempt_at = NULL, updated_at = ?
			 WHERE dly_id = ? AND state = 'dead_letter'`, h.nowStr(), dly)
		if err != nil {
			return fmt.Errorf("hub: discard dead letter: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return unknownDeadLetter(dly)
		}
		if err := invalidateGrokbotDelivery(ctx, tx, dly, h.nowStr(), false); err != nil {
			return err
		}
		if err := audit.Record(ctx, tx, "operator", "dead_letter_discard", []string{dly}, nil); err != nil {
			return err
		}
		var thread string
		if err := tx.QueryRowContext(ctx, `SELECT thr_id FROM deliveries WHERE dly_id = ?`, dly).Scan(&thread); err != nil {
			return err
		}
		notify, err = h.noteOperatorView(ctx, tx, "dead_letter", thread)
		return err
	})
	if err == nil && len(notify) > 0 {
		h.Log.Notify(notify...)
	}
	return err
}

// ThreadPatch is a PATCH /v1/admin/threads/{id} body. A *Set flag means
// the field was present; a nil Budget then means unlimited and a nil Title
// clears the title.
type ThreadPatch struct {
	BudgetSet     bool
	Budget        *int
	TitleSet      bool
	Title         *string
	HistoryAccess *string // "from_join" | "full"
	Locked        *bool
}

// PatchThread applies p to thread thrID (PROTOCOL §2.12: raise the budget,
// rename; §16.3: history_access, locked_participants) and appends a
// thread_updated Event with the new ThreadSummary to every participant. A
// negative budget or unknown history_access is 422 invalid_value; an
// unknown thread 404 unknown_thread. Audited with the changed field names.
func (h *Hub) PatchThread(ctx context.Context, thrID string, p ThreadPatch) error {
	if p.BudgetSet && p.Budget != nil && *p.Budget < 0 {
		return invalidValue("budget_remaining", "budget_remaining is a non-negative integer or null")
	}
	if p.HistoryAccess != nil && *p.HistoryAccess != "from_join" && *p.HistoryAccess != "full" {
		return invalidValue("history_access", "history_access is from_join or full")
	}
	var notify []string
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		thr, err := loadThread(ctx, tx, thrID)
		if err != nil {
			return err
		}
		var fields []string
		if p.BudgetSet {
			thr.Budget = p.Budget
			fields = append(fields, "budget_remaining")
		}
		if p.TitleSet {
			thr.Title = p.Title
			fields = append(fields, "title")
		}
		if p.HistoryAccess != nil {
			thr.HistoryAccess = *p.HistoryAccess
			fields = append(fields, "history_access")
		}
		if p.Locked != nil {
			thr.Locked = *p.Locked
			fields = append(fields, "locked_participants")
		}
		var budget any
		if thr.Budget != nil {
			budget = *thr.Budget
		}
		locked := 0
		if thr.Locked {
			locked = 1
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE threads SET budget_remaining = ?, title = ?, history_access = ?, locked_participants = ? WHERE thr_id = ?`,
			budget, thr.Title, thr.HistoryAccess, locked, thrID); err != nil {
			return fmt.Errorf("hub: patch thread: %w", err)
		}
		sum := thr.summary()
		now := h.Now()
		for _, pt := range thr.participants {
			if _, err := h.Log.Append(ctx, tx, pt, "thread_updated", now, sum); err != nil {
				return err
			}
		}
		notify = thr.participants
		return audit.Record(ctx, tx, "operator", "thread_patch", []string{thrID}, map[string]any{"fields": fields})
	})
	if err != nil {
		return err
	}
	if len(notify) > 0 {
		h.Log.Notify(notify...)
	}
	// A rename changes what thread lists show: open feeds re-read the row.
	h.Activity.Publish(ActivityEvent{Type: "thread", ThreadID: thrID, At: h.nowStr()})
	return nil
}

// PurgeBlob removes sha's bytes and keeps its tombstone (PROTOCOL §11);
// later reads are 410 blob_purged. An unknown hash is 404 unknown_blob.
// Audited as "purge".
func (h *Hub) PurgeBlob(ctx context.Context, sha string) error {
	if err := h.Blobs.Purge(ctx, sha); err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			e := E(http.StatusNotFound, "unknown_blob", "no such blob")
			e.Details["sha256"] = sha
			return e
		}
		return err
	}
	return h.DB.Tx(ctx, func(tx *sql.Tx) error {
		return audit.Record(ctx, tx, "operator", "purge", []string{sha}, nil)
	})
}

// AuditEntry is one audit row as GET /v1/admin/audit returns it.
type AuditEntry struct {
	ID      int64          `json:"id"`
	At      string         `json:"at"`
	Actor   string         `json:"actor"`
	Action  string         `json:"action"`
	Targets []string       `json:"target_ids"`
	Detail  map[string]any `json:"detail"`
}

// AuditPage returns up to limit audit rows (≤ 0 means DefaultPageLimit,
// capped at MaxPageLimit) with id below before (0 means from the newest),
// newest first, and next: the before of the following page, or nil on the
// last page.
func (h *Hub) AuditPage(ctx context.Context, limit int, before int64) ([]AuditEntry, *string, error) {
	limit = pageLimit(limit)
	q := `SELECT id, at, actor, action, target_ids, detail FROM audit`
	args := []any{}
	if before > 0 {
		q += ` WHERE id < ?`
		args = append(args, before)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit+1)
	rows, err := h.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("hub: audit: %w", err)
	}
	defer rows.Close()
	out := []AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		var targets, detail string
		if err := rows.Scan(&e.ID, &e.At, &e.Actor, &e.Action, &targets, &detail); err != nil {
			return nil, nil, fmt.Errorf("hub: audit: %w", err)
		}
		if err := json.Unmarshal([]byte(targets), &e.Targets); err != nil {
			return nil, nil, fmt.Errorf("hub: audit %d targets: %w", e.ID, err)
		}
		if err := json.Unmarshal([]byte(detail), &e.Detail); err != nil {
			return nil, nil, fmt.Errorf("hub: audit %d detail: %w", e.ID, err)
		}
		if e.Targets == nil {
			e.Targets = []string{}
		}
		if e.Detail == nil {
			e.Detail = map[string]any{}
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("hub: audit: %w", err)
	}
	if len(out) <= limit {
		return out, nil, nil
	}
	out = out[:limit]
	next := strconv.FormatInt(out[limit-1].ID, 10)
	return out, &next, nil
}

// AdminCounters are the dashboard counters of GET /v1/admin/counters.
var AdminCounters = []string{CounterLoopCut, CounterRateLimited, CounterDeadLetters, CounterPushConflicts, CounterPushAuthFailed, CounterEventsPushFailed, CounterEventsPaused}

// Counters returns every AdminCounters value (0 when never bumped).
func (h *Hub) Counters(ctx context.Context) (map[string]int, error) {
	out := make(map[string]int, len(AdminCounters))
	for _, name := range AdminCounters {
		var v int
		if err := h.DB.QueryRowContext(ctx,
			`SELECT coalesce((SELECT value FROM counters WHERE name = ?), 0)`, name).Scan(&v); err != nil {
			return nil, fmt.Errorf("hub: counter %s: %w", name, err)
		}
		out[name] = v
	}
	return out, nil
}
