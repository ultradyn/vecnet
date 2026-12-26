package hub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/XertroV/vecnet/internal/audit"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/webhook"
)

// Route kinds (routes.kind).
const (
	RouteKindHTTP    = "http"    // signed webhooks (PROTOCOL §3)
	RouteKindGrokbot = "grokbot" // Grok Bot routine (PROTOCOL §13.3)
)

// RouteKeyOverlap is how long a rotated-out route key stays valid; pushes
// during the overlap carry both signatures (PROTOCOL §3.5).
const RouteKeyOverlap = 24 * time.Hour

// routePrefix tags route ids ("route_<ULID>"); routes are operator config,
// not one of the ten wire id kinds of PROTOCOL §1.3.
const routePrefix ids.Prefix = "route"

// AddRoute creates a push route (PROTOCOL §3) owned by a peer (ownerKind
// "peer") or a principal ("principal") and its first whsec_ key, returned
// once. A peer route becomes that peer's route; a principal route becomes
// the route of every peer of the principal that has none, and serves peers
// enrolled later (routeFor falls back to it at send time). Queued
// deliveries of the affected peers that have no route yet, or one that cannot
// push, pick this one up (waitsForRoute).
//
// The route is not live until Worker.Verify has answered its verification
// challenge (MarkRouteVerified): ClaimDue skips unverified routes (§3.2).
// An unknown owner or an unknown ownerKind is 422 invalid_value; a URL the
// egress guard refuses (egress.Policy.CheckURL: https only unless
// Cfg.AllowPrivateEgress, no userinfo, public host) is 422 invalid_url.
func (h *Hub) AddRoute(ctx context.Context, ownerKind, ownerID, rawURL string) (routeID, whsec string, err error) {
	if ownerKind != "peer" && ownerKind != "principal" {
		return "", "", invalidRouteField("owner_kind", "a route is owned by a peer or a principal")
	}
	if _, uerr := h.EgressPolicy().CheckURL(rawURL); uerr != nil {
		return "", "", invalidURL("url", uerr)
	}
	err = h.DB.Tx(ctx, func(tx *sql.Tx) error {
		var now string
		var err error
		routeID, now, err = h.insertRoute(ctx, tx, newRoute{ownerKind: ownerKind, ownerID: ownerID, kind: RouteKindHTTP, url: rawURL})
		if err != nil {
			return err
		}
		whsec = webhook.NewSecret()
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO route_keys(route_id, whsec, created_at) VALUES (?, ?, ?)`, routeID, whsec, now); err != nil {
			return fmt.Errorf("hub: insert route key: %w", err)
		}
		return nil
	})
	if err != nil {
		return "", "", err
	}
	return routeID, whsec, nil
}

// newRoute is a route being created. keyEnc is a sealed routine key
// (grokbot routes only); verified marks it live at once.
type newRoute struct {
	ownerKind, ownerID, kind, url string
	keyEnc                        string
	grokbotTransport              string
	verified                      bool
}

// insertRoute inserts r for an existing owner, makes it its peer's route (a
// principal route: of every peer of the principal that has none), and hands
// it the deliveries of those peers that wait for one (waitsForRoute).
// An unknown owner is 422 invalid_value. It returns the new id and its creation
// time.
func (h *Hub) insertRoute(ctx context.Context, tx *sql.Tx, r newRoute) (routeID, now string, err error) {
	var one int
	q := `SELECT 1 FROM peers WHERE peer_id = ?`
	if r.ownerKind == "principal" {
		q = `SELECT 1 FROM principals WHERE prn_id = ?`
	}
	err = tx.QueryRowContext(ctx, q, r.ownerID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", invalidRouteField("owner", "unknown route owner")
	}
	if err != nil {
		return "", "", fmt.Errorf("hub: route owner: %w", err)
	}
	now = h.nowStr()
	routeID = ids.New(routePrefix)
	if r.grokbotTransport == "" {
		r.grokbotTransport = GrokbotTransportDeliveryV1
	}
	var verifiedAt, keyEnc any
	if r.verified {
		verifiedAt = now
	}
	if r.keyEnc != "" {
		keyEnc = r.keyEnc
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO routes(route_id, owner_kind, owner_id, kind, url, verified_at, created_at, key_enc, grokbot_transport) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		routeID, r.ownerKind, r.ownerID, r.kind, r.url, verifiedAt, now, keyEnc, r.grokbotTransport); err != nil {
		return "", "", fmt.Errorf("hub: insert route: %w", err)
	}
	if r.ownerKind == "peer" {
		_, err = tx.ExecContext(ctx, `UPDATE peers SET route_id = ? WHERE peer_id = ?`, routeID, r.ownerID)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE peers SET route_id = ? WHERE prn_id = ? AND route_id IS NULL`, routeID, r.ownerID)
	}
	if err != nil {
		return "", "", fmt.Errorf("hub: assign route: %w", err)
	}
	// Backfill. A backoff earned on another route ends, as in rerouteDeliveries.
	if _, err := tx.ExecContext(ctx,
		`UPDATE deliveries SET route_id = ?1, updated_at = ?2,
		        next_attempt_at = CASE state WHEN 'queued' THEN NULL ELSE next_attempt_at END
		 WHERE recipient IN (SELECT peer_id FROM peers WHERE route_id = ?1) AND `+waitsForRoute, routeID, now); err != nil {
		return "", "", fmt.Errorf("hub: backfill route: %w", err)
	}
	if err := audit.Record(ctx, tx, "operator", "route_add", []string{routeID, r.ownerID},
		map[string]any{"owner_kind": r.ownerKind, "kind": r.kind}); err != nil {
		return "", "", err
	}
	return routeID, now, nil
}

// routeRecipients lists the peers with unfinished deliveries on routeID.
func routeRecipients(ctx context.Context, tx *sql.Tx, routeID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT DISTINCT recipient FROM deliveries WHERE route_id = ? AND state IN ('queued', 'pushed', 'dead_letter')`, routeID)
	if err != nil {
		return nil, fmt.Errorf("hub: route recipients: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var peer string
		if err := rows.Scan(&peer); err != nil {
			return nil, fmt.Errorf("hub: route recipients: %w", err)
		}
		out = append(out, peer)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("hub: route recipients: %w", err)
	}
	return out, nil
}

// rerouteDeliveries gives recipient's unfinished deliveries that match onRoute,
// a condition on their current route, the route recipient has now, which may be
// none. Call it after the change that takes the current route away. A backoff
// earned on that route ends with it; a claim keeps its lease and attempt, so the
// push in flight still settles it. A dead letter keeps updated_at, which is
// shown as when it failed.
func rerouteDeliveries(ctx context.Context, tx *sql.Tx, recipient, now, onRoute string, args ...any) error {
	route, _, err := routeFor(ctx, tx, recipient)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE deliveries SET route_id = ?,
		        next_attempt_at = CASE state WHEN 'queued' THEN NULL ELSE next_attempt_at END,
		        updated_at = CASE state WHEN 'dead_letter' THEN updated_at ELSE ? END
		 WHERE recipient = ? AND state IN ('queued', 'pushed', 'dead_letter') AND `+onRoute,
		append([]any{route, now, recipient}, args...)...); err != nil {
		return fmt.Errorf("hub: reroute deliveries: %w", err)
	}
	return nil
}

// waitsForRoute matches the deliveries that take the next route their recipient
// gets, because nothing is pushed where they are: they have no route, or one that
// is not verified, or a drain-mode Grok Bot route that is not their recipient's
// current one (BeginGrokbotPOST refuses it). Any other verified route still pushes
// what it has, so that stays there. Claims match too, in case their push fails. A
// claim holds a lease; a pushed delivery without one is a reaction wake that a
// notification has already carried (EndDispatch), and is not sent again.
const waitsForRoute = `state IN ('queued', 'pushed') AND (state = 'queued' OR next_attempt_at IS NOT NULL)
 AND (route_id IS NULL
      OR EXISTS (SELECT 1 FROM routes r WHERE r.route_id = deliveries.route_id AND r.verified_at IS NULL)
      OR EXISTS (SELECT 1 FROM routes r JOIN peers p ON p.peer_id = deliveries.recipient
                 WHERE r.route_id = deliveries.route_id AND r.grokbot_transport = 'recipient_drain_v1' AND p.route_id != r.route_id))`

// routeWaiting gives recipient's deliveries that wait for a route the one it has
// now, if any.
func routeWaiting(ctx context.Context, tx *sql.Tx, recipient, now string) error {
	route, _, err := routeFor(ctx, tx, recipient)
	if err != nil || route == nil {
		return err
	}
	return rerouteDeliveries(ctx, tx, recipient, now, waitsForRoute+` AND route_id IS NOT ?`, route)
}

// RouteInfo is one route as the operator sees it (GET /v1/admin/routes). It
// never carries a key: not a whsec_, not a routine key, sealed or otherwise.
// Nor the URL's path or query, which can hold a callback credential: only its
// host, as every operator read shows routes (PROTOCOL §2.12, §2.13).
type RouteInfo struct {
	GrokbotTransport *string `json:"grokbot_transport"`
	RouteID          string  `json:"route_id"`
	OwnerKind        string  `json:"owner_kind"`
	OwnerID          string  `json:"owner_id"`
	Kind             string  `json:"kind"`
	Host             string  `json:"host"`
	VerifiedAt       *string `json:"verified_at"`
	CreatedAt        string  `json:"created_at"`
	RunsPerHour      int     `json:"runs_per_hour"`
	// UsedBy is the peers, archived ones left out, whose route in use this is.
	UsedBy []string `json:"used_by,omitempty"`
}

// ListRoutes returns every push route, oldest first.
func (h *Hub) ListRoutes(ctx context.Context) ([]RouteInfo, error) {
	out := []RouteInfo{}
	err := h.DB.ReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT route_id, owner_kind, owner_id, kind, url, verified_at, created_at, runs_per_hour, CASE WHEN kind = 'grokbot' THEN grokbot_transport END
			 FROM routes ORDER BY created_at, route_id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		at := map[string]int{}
		for rows.Next() {
			var r RouteInfo
			var rawURL string
			if err := rows.Scan(&r.RouteID, &r.OwnerKind, &r.OwnerID, &r.Kind, &rawURL, &r.VerifiedAt, &r.CreatedAt, &r.RunsPerHour, &r.GrokbotTransport); err != nil {
				return err
			}
			// A malformed legacy URL shows no host, and is never echoed.
			if parsed, err := url.Parse(rawURL); err == nil {
				r.Host = parsed.Host
			}
			at[r.RouteID] = len(out)
			out = append(out, r)
		}
		if err := rows.Err(); err != nil || len(out) == 0 {
			return err
		}
		users, err := tx.QueryContext(ctx, `SELECT p.peer_id, `+routeInUse+` AS used FROM peers p
			WHERE p.archived_at IS NULL AND used IS NOT NULL ORDER BY p.peer_id`)
		if err != nil {
			return err
		}
		defer users.Close()
		for users.Next() {
			var peer, route string
			if err := users.Scan(&peer, &route); err != nil {
				return err
			}
			if i, ok := at[route]; ok {
				out[i].UsedBy = append(out[i].UsedBy, peer)
			}
		}
		return users.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("hub: list routes: %w", err)
	}
	return out, nil
}

// RemoveRoute removes a push route and its keys. Deliveries keep their
// state, attempts and inbox events. Unfinished ones move to the route their
// recipient has left, or to none, just as for a pull-only owner. An already
// claimed network request may still finish.
// Run reservations remain until their normal expiry so removal cannot
// evade the account-wide rolling-hour Grok budget.
func (h *Hub) RemoveRoute(ctx context.Context, routeID string) error {
	return h.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := routeKind(ctx, tx, routeID); err != nil {
			return err
		}
		if err := invalidateGrokbotWakes(ctx, tx, routeID, "", h.nowStr(), false); err != nil {
			return err
		}
		remove := func(queries ...string) error {
			for _, query := range queries {
				if _, err := tx.ExecContext(ctx, query, routeID); err != nil {
					return fmt.Errorf("hub: remove route: %w", err)
				}
			}
			return nil
		}
		if err := remove(
			// A drain-mode route is pushed to only while its peer has it recorded.
			// One that is not verified is not recorded: the principal's next route
			// would pass the peer by.
			`UPDATE peers SET route_id = (SELECT r.route_id FROM routes r WHERE r.owner_kind = 'peer' AND r.owner_id = peers.peer_id
			  AND r.route_id != ?1 AND r.verified_at IS NOT NULL ORDER BY r.created_at, r.route_id LIMIT 1) WHERE route_id = ?1`,
			`DELETE FROM route_keys WHERE route_id = ?`,
			`DELETE FROM routes WHERE route_id = ?`,
		); err != nil {
			return err
		}
		// With the route gone routeFor finds what is left, while the
		// deliveries still name the route and can be told apart.
		recipients, err := routeRecipients(ctx, tx, routeID)
		if err != nil {
			return err
		}
		now := h.nowStr()
		for _, peer := range recipients {
			if err := rerouteDeliveries(ctx, tx, peer, now, `route_id = ?`, routeID); err != nil {
				return err
			}
		}
		if err := remove(`UPDATE deliveries SET route_id = NULL WHERE route_id = ?`); err != nil { // the finished ones
			return err
		}
		return audit.Record(ctx, tx, "operator", "route_remove", []string{routeID}, nil)
	})
}

// RouteUpdate is a change to an existing route: a new URL, a new routine
// key (grokbot routes only), or both. A nil field is unchanged.
type RouteUpdate struct {
	URL              *string
	Key              *string
	GrokbotTransport *string
}

// UpdateRoute changes routeID in place: its owner, id, keys and queued
// deliveries stay, so nothing falls back to pull between a remove and an
// add. An http route's URL is checked like AddRoute's; a new URL clears its
// verification, since the new receiver has not answered a challenge, and
// pushes wait until it does. A grokbot route's URL must match
// GrokbotURLPattern, and key replaces its routine key (as RotateGrokbotKey);
// it stays verified. Checks run in this order: an empty update is 422
// invalid_value; an unknown route 404 not_found; a key on an http route
// 422 invalid_value (field key); then the key's and the URL's own checks.
// Queued deliveries backing off after failures against the old URL or key
// are due again at once (their attempts are kept), so a fix is not followed
// by an hour's wait. A push already claimed may still finish against the
// old URL. Neither the URL nor the key reaches an error or the audit
// detail, which records only which fields changed.
func (h *Hub) UpdateRoute(ctx context.Context, routeID string, u RouteUpdate) error {
	if u.URL == nil && u.Key == nil && u.GrokbotTransport == nil {
		return invalidRouteField("url", "give a new url, key or both")
	}
	return h.DB.Tx(ctx, func(tx *sql.Tx) error {
		kind, err := routeKind(ctx, tx, routeID)
		if err != nil {
			return err
		}
		if u.Key != nil && kind != RouteKindGrokbot {
			return invalidRouteField("key", "only a grokbot route takes a key")
		}
		if u.GrokbotTransport != nil {
			if kind != RouteKindGrokbot {
				return invalidRouteField("grokbot_transport", "only a grokbot route takes a transport")
			}
			if err := validateGrokbotTransport(*u.GrokbotTransport); err != nil {
				return err
			}
		}
		var sealed string
		if u.Key != nil {
			if sealed, err = h.sealGrokbotKey(*u.Key); err != nil {
				return err
			}
		}
		changed := []string{}
		endpointChanged := false
		if u.URL != nil {
			if kind == RouteKindGrokbot && !GrokbotURLPattern.MatchString(*u.URL) {
				return invalidURL("url", errors.New("not a Grok Bot routine webhook URL"))
			}
			if _, uerr := h.EgressPolicy().CheckURL(*u.URL); uerr != nil {
				return invalidURL("url", uerr)
			}
			var old string
			if err := tx.QueryRowContext(ctx, `SELECT url FROM routes WHERE route_id = ?`, routeID).Scan(&old); err != nil {
				return fmt.Errorf("hub: update route: %w", err)
			}
			if old != *u.URL {
				q := `UPDATE routes SET url = ? WHERE route_id = ?`
				if kind == RouteKindHTTP {
					q = `UPDATE routes SET url = ?, verified_at = NULL WHERE route_id = ?`
				}
				if _, err := tx.ExecContext(ctx, q, *u.URL, routeID); err != nil {
					return fmt.Errorf("hub: update route: %w", err)
				}
				changed = append(changed, "url")
				endpointChanged = true
			}
		}
		if u.Key != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE routes SET key_enc = ? WHERE route_id = ?`, sealed, routeID); err != nil {
				return fmt.Errorf("hub: replace routine key: %w", err)
			}
			changed = append(changed, "key")
			endpointChanged = true
		}
		if u.GrokbotTransport != nil {
			if err := setGrokbotTransport(ctx, tx, routeID, *u.GrokbotTransport, h.Now()); err != nil {
				return err
			}
			changed = append(changed, "grokbot_transport")
		}
		if len(changed) == 0 {
			return nil // the same URL: nothing to do
		}
		if kind == RouteKindGrokbot && endpointChanged {
			if err := invalidateGrokbotWakes(ctx, tx, routeID, "", h.nowStr(), true); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE deliveries SET next_attempt_at = NULL, updated_at = ? WHERE route_id = ? AND state = 'queued' AND next_attempt_at IS NOT NULL`,
			h.nowStr(), routeID); err != nil {
			return fmt.Errorf("hub: reschedule route deliveries: %w", err)
		}
		return audit.Record(ctx, tx, "operator", "route_update", []string{routeID}, map[string]any{"kind": kind, "fields": changed})
	})
}

// RotateRoute issues a new key for routeID and retires every active older
// key RouteKeyOverlap from now (PROTOCOL §3.5). An unknown route is 404
// not_found; a grokbot route, which has no whsec_ to rotate, is 422
// invalid_value (its routine key changes through RotateGrokbotKey).
func (h *Hub) RotateRoute(ctx context.Context, routeID string) (newWhsec string, err error) {
	err = h.DB.Tx(ctx, func(tx *sql.Tx) error {
		kind, err := routeKind(ctx, tx, routeID)
		if err != nil {
			return err
		}
		if kind != RouteKindHTTP {
			return invalidRouteField("route_id", "only an http route has a whsec_ key to rotate")
		}
		nowT := h.Now()
		now := envelope.FormatTime(nowT)
		if _, err := tx.ExecContext(ctx,
			`UPDATE route_keys SET retired_at = ? WHERE route_id = ? AND (retired_at IS NULL OR retired_at > ?)`,
			envelope.FormatTime(nowT.Add(RouteKeyOverlap)), routeID, envelope.FormatTime(nowT.Add(RouteKeyOverlap))); err != nil {
			return fmt.Errorf("hub: retire route keys: %w", err)
		}
		newWhsec = webhook.NewSecret()
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO route_keys(route_id, whsec, created_at) VALUES (?, ?, ?)`, routeID, newWhsec, now); err != nil {
			return fmt.Errorf("hub: insert route key: %w", err)
		}
		return audit.Record(ctx, tx, "operator", "route_rotate", []string{routeID}, nil)
	})
	if err != nil {
		return "", err
	}
	return newWhsec, nil
}

// RouteKeys returns routeID's keys valid at now (retired_at NULL or after
// now), newest first.
func (h *Hub) RouteKeys(ctx context.Context, routeID string, now time.Time) ([]string, error) {
	return routeKeys(ctx, h.DB, routeID, now)
}

type querier interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

func routeKeys(ctx context.Context, q querier, routeID string, now time.Time) ([]string, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT whsec FROM route_keys WHERE route_id = ? AND (retired_at IS NULL OR retired_at > ?)
		 ORDER BY created_at DESC, rowid DESC`, routeID, envelope.FormatTime(now))
	if err != nil {
		return nil, fmt.Errorf("hub: route keys: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, fmt.Errorf("hub: route keys: %w", err)
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("hub: route keys: %w", err)
	}
	return out, nil
}

// RouteURL returns routeID's receiver URL; an unknown route is 404 not_found.
func (h *Hub) RouteURL(ctx context.Context, routeID string) (string, error) {
	var u string
	err := h.DB.QueryRowContext(ctx, `SELECT url FROM routes WHERE route_id = ?`, routeID).Scan(&u)
	if errors.Is(err, sql.ErrNoRows) {
		return "", unknownRoute(routeID)
	}
	if err != nil {
		return "", fmt.Errorf("hub: route url: %w", err)
	}
	return u, nil
}

// MarkRouteVerified records that routeID answered its verification
// challenge (PROTOCOL §3.2); from now on ClaimDue pushes through it.
func (h *Hub) MarkRouteVerified(ctx context.Context, routeID string) error {
	return h.markRouteVerified(ctx, routeID, nil)
}

// MarkRouteVerifiedAt is MarkRouteVerified for the URL that was challenged:
// if UpdateRoute changed the route's URL while the challenge was out, the
// new receiver never answered, so nothing is marked and the answer is 409
// route_changed. Worker.Verify uses it.
func (h *Hub) MarkRouteVerifiedAt(ctx context.Context, routeID, challengedURL string) error {
	return h.markRouteVerified(ctx, routeID, &challengedURL)
}

func (h *Hub) markRouteVerified(ctx context.Context, routeID string, challengedURL *string) error {
	return h.DB.Tx(ctx, func(tx *sql.Tx) error {
		var url string
		err := tx.QueryRowContext(ctx, `SELECT url FROM routes WHERE route_id = ?`, routeID).Scan(&url)
		if errors.Is(err, sql.ErrNoRows) {
			return unknownRoute(routeID)
		}
		if err != nil {
			return fmt.Errorf("hub: verify route: %w", err)
		}
		if challengedURL != nil && *challengedURL != url {
			e := E(http.StatusConflict, "route_changed", "the route's URL changed during verification; verify it again")
			e.Details["route_id"] = routeID
			return e
		}
		if _, err := tx.ExecContext(ctx, `UPDATE routes SET verified_at = ? WHERE route_id = ?`, h.nowStr(), routeID); err != nil {
			return fmt.Errorf("hub: verify route: %w", err)
		}
		return audit.Record(ctx, tx, "operator", "route_verified", []string{routeID}, nil)
	})
}

func routeKind(ctx context.Context, tx *sql.Tx, routeID string) (string, error) {
	var kind string
	err := tx.QueryRowContext(ctx, `SELECT kind FROM routes WHERE route_id = ?`, routeID).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return "", unknownRoute(routeID)
	}
	if err != nil {
		return "", fmt.Errorf("hub: find route: %w", err)
	}
	return kind, nil
}

func invalidRouteField(field, msg string) *APIError {
	e := E(http.StatusUnprocessableEntity, "invalid_value", msg)
	e.Details["field"] = field
	return e
}

func unknownRoute(routeID string) *APIError {
	e := E(http.StatusNotFound, "not_found", "no such route")
	e.Details["route_id"] = routeID
	return e
}
