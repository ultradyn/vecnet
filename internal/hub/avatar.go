package hub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/XertroV/vecnet/internal/audit"
	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/avatar"
	"github.com/XertroV/vecnet/internal/egress"
	"github.com/XertroV/vecnet/internal/envelope"
)

// Peer avatars (PROTOCOL §8.1). A peer sets or clears its own; the operator
// sets or clears any peer's. Every image is normalised by internal/avatar to
// a 128×128 PNG and stored in the avatars table under its SHA-256, which the
// directory carries as `avatar`.

const (
	// DefaultAvatarChangesPerHour is a peer's self-service avatar changes
	// (sets and clears) allowed per rolling hour. Operator changes are not
	// counted.
	DefaultAvatarChangesPerHour = 10
	// AvatarFetchTimeout bounds a hub-side fetch of an avatar URL, body
	// included.
	AvatarFetchTimeout = 10 * time.Second
	// AvatarFetchesPerHour is how many avatar URLs the hub fetches for one
	// peer's self-service sets per rolling hour, whatever comes of them.
	AvatarFetchesPerHour = 30
	// avatarWindow is the window of both limits.
	avatarWindow = time.Hour
	// maxAvatarDecodes bounds concurrent decodes.
	maxAvatarDecodes = 2
	// smallAvatarDecode is the avatar.DecodeBytes over which a decode runs
	// alone: the worst one, a WebP, adds about 330 MB to the hub's memory for
	// a moment, and a Fly machine has 512 MB.
	smallAvatarDecode = 8 << 20
	// MaxAvatarImages is how many avatar images of up to avatar.MaxBytes,
	// uploaded or fetched, the hub holds at once.
	MaxAvatarImages = 8
	// MaxAvatarImagesPerCaller is how many of them one caller may have, so
	// that its slow uploads leave places for everybody else.
	MaxAvatarImagesPerCaller = 2
	// DefaultAvatarWait is how long an avatar set waits for each place it
	// needs. An answer after the server's 60 s write timeout is lost, and the
	// slowest set takes 30 s to send its body, then waits for a place to
	// fetch, fetches for AvatarFetchTimeout and waits for its decode.
	DefaultAvatarWait = 8 * time.Second
	// avatarRetrySeconds is the hint of avatarBusy.
	avatarRetrySeconds = 5
)

var (
	avatarImages      = make(chan struct{}, MaxAvatarImages)
	avatarCallers     avatarShares
	avatarDecodes     = make(chan struct{}, maxAvatarDecodes)
	largeAvatarDecode = make(chan struct{}, 1)
)

// avatarFields is the fields list of an avatar's directory_updated Event.
var avatarFields = []string{"avatar"}

// avatarTarget is the peer an avatar change applies to and how it was
// authorised.
type avatarTarget struct {
	peer    string
	actor   string // audit actor: the peer itself, or "operator"
	limited bool   // counts against the per-peer rate limit
}

// selfTarget resolves the peer a self-service call acts for, as a send's
// sender is resolved (PROTOCOL §2.2 step 1): a peer credential is its own
// peer, a principal names one of its peers with as, the operator credential
// is the operator peer (or as, under the operator principal).
func (h *Hub) selfTarget(c auth.Caller, as string) func(ctx context.Context, tx *sql.Tx) (avatarTarget, error) {
	return func(ctx context.Context, tx *sql.Tx) (avatarTarget, error) {
		s, err := h.resolveSender(ctx, tx, c, as)
		if err != nil {
			return avatarTarget{}, err
		}
		return avatarTarget{peer: s.peer, actor: s.peer, limited: c.Kind != "operator"}, nil
	}
}

// operatorTarget is any existing peer, disabled ones included, for the
// operator (404 not_found otherwise).
func operatorTarget(peerID string) func(ctx context.Context, tx *sql.Tx) (avatarTarget, error) {
	return func(ctx context.Context, tx *sql.Tx) (avatarTarget, error) {
		if _, _, _, err := peerRow(ctx, tx, peerID); err != nil {
			return avatarTarget{}, err
		}
		return avatarTarget{peer: peerID, actor: "operator"}, nil
	}
}

// SetAvatar sets the caller's own avatar from image bytes (PROTOCOL §8.1)
// and returns its sha256. as is the principal's acting peer, as on
// POST /v1/presence.
func (h *Hub) SetAvatar(ctx context.Context, c auth.Caller, as string, data []byte) (string, error) {
	return h.setAvatar(ctx, h.selfTarget(c, as), uploaded(data))
}

// SetAvatarURL is SetAvatar from an https URL the hub fetches through the
// egress guard: public addresses on port 443 only, no redirects,
// AvatarFetchTimeout, avatar.MaxBytes. The URL is never stored or passed on.
func (h *Hub) SetAvatarURL(ctx context.Context, c auth.Caller, as, rawURL string) (string, error) {
	u, err := h.checkAvatarURL(rawURL)
	if err != nil {
		return "", err
	}
	return h.setAvatar(ctx, h.selfTarget(c, as), h.fetched(ctx, c, u))
}

// ClearAvatar removes the caller's own avatar; clearing none is a no-op.
func (h *Hub) ClearAvatar(ctx context.Context, c auth.Caller, as string) error {
	return h.clearAvatar(ctx, h.selfTarget(c, as))
}

// AdminSetAvatar sets peerID's avatar for the operator (no rate limit).
func (h *Hub) AdminSetAvatar(ctx context.Context, peerID string, data []byte) (string, error) {
	return h.setAvatar(ctx, operatorTarget(peerID), uploaded(data))
}

// AdminSetAvatarURL is AdminSetAvatar from a URL, fetched as SetAvatarURL does.
// c is the operator, whom the fetched image counts for.
func (h *Hub) AdminSetAvatarURL(ctx context.Context, c auth.Caller, peerID, rawURL string) (string, error) {
	u, err := h.checkAvatarURL(rawURL)
	if err != nil {
		return "", err
	}
	target := func(ctx context.Context, tx *sql.Tx) (avatarTarget, error) {
		if err := h.Auth.Recheck(ctx, tx, c); err != nil {
			return avatarTarget{}, err
		}
		return operatorTarget(peerID)(ctx, tx)
	}
	return h.setAvatar(ctx, target, h.fetched(ctx, c, u))
}

// AdminClearAvatar removes peerID's avatar for the operator.
func (h *Hub) AdminClearAvatar(ctx context.Context, peerID string) error {
	return h.clearAvatar(ctx, operatorTarget(peerID))
}

// avatarSource returns the image bytes of a set for t, and the function that
// gives back the place they take.
type avatarSource func(t avatarTarget) (data []byte, release func(), err error)

// uploaded is for bytes the caller has: an HTTP body, in a place the caller
// holds (HoldAvatarImage), or an MCP argument, which is too small to need one.
func uploaded(data []byte) avatarSource {
	return func(avatarTarget) ([]byte, func(), error) { return data, func() {}, nil }
}

// fetched fetches u into a place for one image of c's.
func (h *Hub) fetched(ctx context.Context, c auth.Caller, u *url.URL) avatarSource {
	return func(t avatarTarget) (data []byte, release func(), err error) {
		place, err := h.HoldAvatarImage(ctx, c)
		if err != nil {
			return nil, nil, err
		}
		defer func() {
			if release == nil { // the fetch failed or panicked
				place()
			}
		}()
		if data, err = h.fetchCounted(ctx, t, u); err != nil {
			return nil, nil, err
		}
		return data, place, nil
	}
}

// fetchCounted fetches u, counting it against t's peer before the request goes
// out.
func (h *Hub) fetchCounted(ctx context.Context, t avatarTarget, u *url.URL) ([]byte, error) {
	if t.limited {
		if retry := h.avatarFetches.take(t.peer, h.Now()); retry > 0 {
			e := E(http.StatusTooManyRequests, "rate_limited", "avatar URL fetch rate limit exceeded; upload the image instead, or try again later")
			e.Details["limit"] = "avatar_url_fetches_per_hour"
			e.Details["max"] = AvatarFetchesPerHour
			e.Details["retry_after_seconds"] = retry
			return nil, e
		}
	}
	return h.fetchAvatar(ctx, u)
}

// HoldAvatarImage waits for a place for one avatar image of c's in memory and
// returns the function that gives it back. Take it before reading the image,
// and keep it until the image is set or refused. With no place in time it is
// 429 avatar_busy.
func (h *Hub) HoldAvatarImage(ctx context.Context, c auth.Caller) (release func(), err error) {
	return waitAvatarPlace(ctx, h.avatarWait(), func(ctx context.Context) (func(), error) {
		return avatarCallers.take(ctx, avatarCaller(c))
	})
}

// avatarCaller is whom an image of c's counts for: its peer, or its principal
// for the operator and for a principal that names a peer in each request.
func avatarCaller(c auth.Caller) string {
	if c.Kind == "operator" || c.PeerID == "" {
		return c.PrincipalID
	}
	return c.PeerID
}

// avatarShares hands out the places of avatarImages, at most
// MaxAvatarImagesPerCaller to one caller.
type avatarShares struct {
	mu     sync.Mutex
	shares map[string]*avatarShare // caller → its share, while a request uses it
}

type avatarShare struct {
	held chan struct{} // one entry for each place the caller has
	uses int           // requests that have a place or wait for one; guarded by avatarShares.mu
}

// take waits for one of caller's own places first, so that a caller with many
// requests has no more of them in the queue for avatarImages than it has
// places.
func (a *avatarShares) take(ctx context.Context, caller string) (release func(), err error) {
	a.mu.Lock()
	s := a.shares[caller]
	if s == nil {
		s = &avatarShare{held: make(chan struct{}, MaxAvatarImagesPerCaller)}
		if a.shares == nil {
			a.shares = map[string]*avatarShare{}
		}
		a.shares[caller] = s
	}
	s.uses++
	a.mu.Unlock()
	leave := func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if s.uses--; s.uses == 0 {
			delete(a.shares, caller)
		}
	}
	select {
	case s.held <- struct{}{}:
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
	select {
	case avatarImages <- struct{}{}:
	case <-ctx.Done():
		<-s.held
		leave()
		return nil, ctx.Err()
	}
	return func() {
		<-avatarImages
		<-s.held
		leave()
	}, nil
}

func (h *Hub) avatarWait() time.Duration {
	if h.AvatarWait > 0 {
		return h.AvatarWait
	}
	return DefaultAvatarWait
}

// waitAvatarPlace runs take, which waits for a place until its context ends,
// for at most wait.
func waitAvatarPlace(ctx context.Context, wait time.Duration, take func(context.Context) (func(), error)) (release func(), err error) {
	limited, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	release, err = take(limited)
	if err != nil && ctx.Err() == nil {
		return nil, avatarBusy()
	}
	return release, err
}

// avatarFetches counts each peer's avatar URL fetches of the last
// avatarWindow. It is in memory, so a restart starts every count again.
type avatarFetches struct {
	mu    sync.Mutex
	times map[string][]time.Time // peer → its fetches, oldest first
}

// take counts one fetch for peer and returns 0, or, when the peer is at
// AvatarFetchesPerHour, counts nothing and returns the whole seconds until one
// is allowed.
func (f *avatarFetches) take(peer string, now time.Time) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	old := func(at time.Time) bool { return !at.After(now.Add(-avatarWindow)) }
	for p, times := range f.times {
		if times = slices.DeleteFunc(times, old); len(times) == 0 {
			delete(f.times, p)
		} else {
			f.times[p] = times
		}
	}
	times := f.times[peer]
	if len(times) >= AvatarFetchesPerHour {
		return max(1, int(math.Ceil(times[0].Add(avatarWindow).Sub(now).Seconds())))
	}
	if f.times == nil {
		f.times = map[string][]time.Time{}
	}
	f.times[peer] = append(times, now)
	return 0
}

// setAvatar authorises and rate-checks first, so a refused caller costs no
// fetch or decode; then normalises the image outside any transaction; then
// re-checks and writes. Setting the avatar a peer already has changes
// nothing and is not counted as a change.
func (h *Hub) setAvatar(ctx context.Context, target func(context.Context, *sql.Tx) (avatarTarget, error), load avatarSource) (string, error) {
	var t avatarTarget
	if err := h.DB.Tx(ctx, func(tx *sql.Tx) (err error) {
		if t, err = target(ctx, tx); err != nil {
			return err
		}
		return h.avatarRate(ctx, tx, t)
	}); err != nil {
		return "", err
	}
	data, release, err := load(t)
	if err != nil {
		return "", err
	}
	defer release()
	res, err := normalizeAvatar(ctx, h.avatarWait(), data)
	if err != nil {
		return "", err
	}
	changed := false
	err = h.DB.Tx(ctx, func(tx *sql.Tx) error {
		t, err := target(ctx, tx)
		if err != nil {
			return err
		}
		old, err := currentAvatar(ctx, tx, t.peer)
		if err != nil || (old != nil && *old == res.SHA256) {
			return err
		}
		if err := h.avatarRate(ctx, tx, t); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO avatars(sha256, png, created_at) VALUES (?, ?, ?) ON CONFLICT(sha256) DO NOTHING`,
			res.SHA256, res.PNG, h.nowStr()); err != nil {
			return fmt.Errorf("hub: store avatar: %w", err)
		}
		changed = true
		return h.writeAvatar(ctx, tx, t, old, &res.SHA256, "avatar_set")
	})
	if err != nil {
		return "", err
	}
	if changed {
		h.notifyEnabled(ctx)
	}
	return res.SHA256, nil
}

func (h *Hub) clearAvatar(ctx context.Context, target func(context.Context, *sql.Tx) (avatarTarget, error)) error {
	changed := false
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		t, err := target(ctx, tx)
		if err != nil {
			return err
		}
		old, err := currentAvatar(ctx, tx, t.peer)
		if err != nil || old == nil {
			return err
		}
		if err := h.avatarRate(ctx, tx, t); err != nil {
			return err
		}
		changed = true
		return h.writeAvatar(ctx, tx, t, old, nil, "avatar_clear")
	})
	if err == nil && changed {
		h.notifyEnabled(ctx)
	}
	return err
}

// writeAvatar points t.peer at sha (nil clears), counts a limited change,
// deletes the old image when no peer names it any more, tells every peer
// (directory_updated, fields ["avatar"]) and audits action.
func (h *Hub) writeAvatar(ctx context.Context, tx *sql.Tx, t avatarTarget, old, sha *string, action string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE peers SET avatar = ? WHERE peer_id = ?`, sha, t.peer); err != nil {
		return fmt.Errorf("hub: set avatar: %w", err)
	}
	if t.limited {
		now := h.Now()
		if _, err := tx.ExecContext(ctx, `DELETE FROM avatar_ops WHERE at <= ?`, envelope.FormatTime(now.Add(-avatarWindow))); err != nil {
			return fmt.Errorf("hub: prune avatar ops: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO avatar_ops(peer_id, at) VALUES (?, ?)`, t.peer, envelope.FormatTime(now)); err != nil {
			return fmt.Errorf("hub: count avatar op: %w", err)
		}
	}
	if old != nil {
		if _, err := tx.ExecContext(ctx, `DELETE FROM avatars WHERE sha256 = ? AND NOT EXISTS (SELECT 1 FROM peers WHERE avatar = ?)`, *old, *old); err != nil {
			return fmt.Errorf("hub: drop old avatar: %w", err)
		}
	}
	if err := h.DirectoryUpdated(ctx, tx, t.peer, "updated", avatarFields); err != nil {
		return err
	}
	detail := map[string]any{}
	if sha != nil {
		detail["sha256"] = *sha
	}
	return audit.Record(ctx, tx, t.actor, action, []string{t.peer}, detail)
}

// avatarRate is 429 rate_limited when t is limited and its peer has made
// Cfg.AvatarChangesPerHour changes in the last hour (PROTOCOL §8.1).
func (h *Hub) avatarRate(ctx context.Context, tx *sql.Tx, t avatarTarget) error {
	if !t.limited {
		return nil
	}
	limit := h.Cfg.AvatarChangesPerHour
	if limit <= 0 {
		limit = DefaultAvatarChangesPerHour
	}
	retry, err := windowRetry(ctx, tx, `SELECT at FROM avatar_ops WHERE peer_id = ? AND at > ? ORDER BY at`,
		t.peer, limit, avatarWindow, h.Now())
	if err != nil || retry == 0 {
		return err
	}
	e := E(http.StatusTooManyRequests, "rate_limited", "avatar change rate limit exceeded")
	e.Details["limit"] = "avatar_changes_per_hour"
	e.Details["max"] = limit
	e.Details["retry_after_seconds"] = retry
	return e
}

func currentAvatar(ctx context.Context, tx *sql.Tx, peerID string) (*string, error) {
	var cur sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT avatar FROM peers WHERE peer_id = ?`, peerID).Scan(&cur); err != nil {
		return nil, fmt.Errorf("hub: read avatar: %w", err)
	}
	return nullable(cur), nil
}

// avatarDecodeSlot waits until a decode of need bytes may run and returns the
// function that gives its place back. A large decode takes every place, so
// that none runs beside it. It queues for the large place first: only one
// collects places at a time, so two cannot each hold a part and wait for the
// other, and small ones get their turn between two large ones. A channel
// serves its senders in order, so small ones that keep coming cannot hold a
// large one up for ever.
func avatarDecodeSlot(ctx context.Context, need int64) (release func(), err error) {
	large, places := need > smallAvatarDecode, 1
	if large {
		places = maxAvatarDecodes
		select {
		case largeAvatarDecode <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	free := func(n int) {
		for range n {
			<-avatarDecodes
		}
		if large {
			<-largeAvatarDecode
		}
	}
	for held := range places {
		select {
		case avatarDecodes <- struct{}{}:
		case <-ctx.Done():
			free(held)
			return nil, ctx.Err()
		}
	}
	return func() {
		if large {
			// Otherwise the next one's memory adds to what this one left.
			runtime.GC()
		}
		free(places)
	}, nil
}

// normalizeAvatar runs avatar.Normalize under the decode bounds, waiting at most
// wait for a place, and maps its errors onto the wire (PROTOCOL §8.1).
func normalizeAvatar(ctx context.Context, wait time.Duration, data []byte) (avatar.Result, error) {
	need, err := avatar.DecodeBytes(data)
	if err != nil {
		return avatar.Result{}, avatarError(err)
	}
	release, err := waitAvatarPlace(ctx, wait, func(ctx context.Context) (func(), error) { return avatarDecodeSlot(ctx, need) })
	if err != nil {
		return avatar.Result{}, err
	}
	defer release()
	res, err := avatar.Normalize(data)
	if err != nil {
		return avatar.Result{}, avatarError(err)
	}
	return res, nil
}

// avatarError is the APIError for an error of internal/avatar.
func avatarError(err error) error {
	switch {
	case errors.Is(err, avatar.ErrTooLarge):
		return avatarTooLarge()
	case errors.Is(err, avatar.ErrUnsupported):
		e := E(http.StatusUnsupportedMediaType, "unsupported_media_type", "an avatar must be a PNG, JPEG, GIF or WebP image")
		e.Details["accepted"] = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}
		return e
	case errors.Is(err, avatar.ErrDimensions):
		e := E(http.StatusUnprocessableEntity, "invalid_image", "image dimensions exceed the avatar pixel cap")
		if errors.Is(err, avatar.ErrDecodedBytes) {
			e.Message = fmt.Sprintf("decoding this image would take more than %d MiB of memory; send a smaller one", avatar.MaxDecodedBytes>>20)
			e.Details["max_decoded_bytes"] = avatar.MaxDecodedBytes
		}
		e.Details["reason"] = "too_many_pixels"
		e.Details["max_pixels"] = avatar.MaxPixels
		e.Details["max_side"] = avatar.MaxSide
		return e
	case errors.Is(err, avatar.ErrInvalid):
		e := E(http.StatusUnprocessableEntity, "invalid_image", "the image could not be decoded")
		e.Details["reason"] = "undecodable"
		return e
	}
	return err
}

// avatarBusy is the 429 for a set that got no place in time.
func avatarBusy() *APIError {
	e := E(http.StatusTooManyRequests, "avatar_busy", "the hub is busy with other avatar images; try again in a few seconds")
	e.Details["retry_after_seconds"] = avatarRetrySeconds
	return e
}

// avatarTooLarge is the 413 for an image over avatar.MaxBytes.
func avatarTooLarge() *APIError {
	e := E(http.StatusRequestEntityTooLarge, "payload_too_large", "avatar image exceeds 2 MiB")
	e.Details["limit"] = avatar.MaxBytes
	return e
}

var errAvatarPort = errors.New("the port must be 443")

// checkAvatarURL parses rawURL and refuses, as 422 invalid_url, what the
// egress guard refuses and any port but the default https one, so the hub is
// no probe of a host's other ports. The dev override waives the port rule for
// local servers.
func (h *Hub) checkAvatarURL(rawURL string) (*url.URL, error) {
	policy := h.EgressPolicy()
	u, err := policy.CheckURL(rawURL)
	if err != nil {
		return nil, invalidURL("url", err)
	}
	if port := u.Port(); !policy.AllowPrivate && port != "" && port != "443" {
		e := invalidURL("url", errAvatarPort)
		e.Message = "an avatar URL must use the default https port, 443"
		return nil, e
	}
	return u, nil
}

// fetchAvatar GETs u through the egress guard and returns at most
// avatar.MaxBytes of body. A refused address is 422 invalid_url; any other
// failure is 422 fetch_failed with a reason that never quotes the URL.
func (h *Hub) fetchAvatar(ctx context.Context, u *url.URL) ([]byte, error) {
	client := h.AvatarClient
	if client == nil {
		client = h.EgressPolicy().Client(AvatarFetchTimeout)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, invalidURL("url", egress.ErrInvalidURL)
	}
	req.Header.Set("Accept", "image/png, image/jpeg, image/gif, image/webp")
	req.Header.Set("User-Agent", "vecnet-hub (avatar fetch)")
	resp, err := client.Do(req)
	if err != nil {
		for _, refused := range []error{egress.ErrPrivateAddress, egress.ErrScheme, egress.ErrUserinfo, egress.ErrInvalidURL} {
			if errors.Is(err, refused) {
				return nil, invalidURL("url", refused)
			}
		}
		reason := EgressErr(err)
		if errors.Is(err, egress.ErrRedirect) {
			reason = "redirect refused"
		}
		return nil, fetchFailed(reason)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fetchFailed(fmt.Sprintf("status %d", resp.StatusCode))
	}
	if resp.ContentLength > avatar.MaxBytes {
		return nil, avatarTooLarge()
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, avatar.MaxBytes+1))
	if err != nil {
		return nil, fetchFailed(EgressErr(err))
	}
	if len(data) > avatar.MaxBytes {
		return nil, avatarTooLarge()
	}
	return data, nil
}

func fetchFailed(reason string) *APIError {
	e := E(http.StatusUnprocessableEntity, "fetch_failed", "the avatar URL could not be fetched")
	e.Details["field"] = "url"
	e.Details["reason"] = reason
	return e
}

// Avatar returns peerID's avatar PNG and its sha256 for c (PROTOCOL §8.1):
// any authenticated caller may read an enabled peer's, as it may read the
// directory; a disabled peer's only the operator. "me" is the caller's own
// peer. No such peer, or no avatar, is 404 not_found.
func (h *Hub) Avatar(ctx context.Context, c auth.Caller, peerID string) ([]byte, string, error) {
	if peerID == "me" {
		peerID = c.PeerID
	}
	none := E(http.StatusNotFound, "not_found", "no avatar")
	if peerID == "" {
		return nil, "", none
	}
	var (
		disabled int
		sha      sql.NullString
		png      []byte
	)
	err := h.DB.QueryRowContext(ctx,
		`SELECT p.disabled, a.sha256, a.png FROM peers p LEFT JOIN avatars a ON a.sha256 = p.avatar WHERE p.peer_id = ?`,
		peerID).Scan(&disabled, &sha, &png)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", none
	}
	if err != nil {
		return nil, "", fmt.Errorf("hub: read avatar: %w", err)
	}
	if !sha.Valid || (disabled != 0 && c.Kind != "operator") {
		return nil, "", none
	}
	return png, sha.String, nil
}
