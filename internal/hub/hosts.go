package hub

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/XertroV/vecnet/internal/audit"
	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/logging"
	"github.com/XertroV/vecnet/internal/opapi"
)

// shellPlainURL matches a URL that a shell takes as it is.
var shellPlainURL = regexp.MustCompile(`^[A-Za-z0-9:/._~%-]+$`)

// shellURL returns the public URL as one shell word, without a final slash. The
// startup check accepts a path prefix with spaces, quotes or $(…).
func shellURL(url string) string {
	url = strings.TrimRight(url, "/")
	if shellPlainURL.MatchString(url) {
		return url
	}
	return "'" + strings.ReplaceAll(url, "'", `'"'"'`) + "'"
}

// CreateHostInvite returns a new single-use invite for one machine, once,
// with the command that redeems it. ttl 0 means auth.DefaultEnrolTTL; outside
// [MinEnrolTTL, auth.MaxEnrolTTL] it is 422 invalid_value. Audited as
// "host_invite".
func (h *Hub) CreateHostInvite(ctx context.Context, ttl time.Duration) (opapi.HostInvite, error) {
	if ttl == 0 {
		ttl = auth.DefaultEnrolTTL
	}
	if ttl < MinEnrolTTL || ttl > auth.MaxEnrolTTL {
		return opapi.HostInvite{}, invalidValue("ttl_seconds", fmt.Sprintf("ttl_seconds must be between %d and %d",
			int(MinEnrolTTL/time.Second), int(auth.MaxEnrolTTL/time.Second)))
	}
	token, hash := auth.NewSecret("hostinvite")
	now := h.Now()
	expires := envelope.FormatTime(now.Add(ttl))
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO host_invites(token_hash, created_at, expires_at) VALUES (?, ?, ?)`,
			hash, envelope.FormatTime(now), expires); err != nil {
			return fmt.Errorf("hub: insert host invite: %w", err)
		}
		return audit.Record(ctx, tx, "operator", "host_invite", nil, nil)
	})
	if err != nil {
		return opapi.HostInvite{}, err
	}
	return opapi.HostInvite{
		Token:     token,
		ExpiresAt: expires,
		Command:   "printf %s '" + token + "' | vecnet local enable --web --hub " + shellURL(h.Cfg.PublicURL) + " --token - --write",
	}, nil
}

// hostLabel returns a machine's name as it is stored, shown and audited: valid
// UTF-8 without outer spaces, any credential in it masked. A credential is no
// reason to refuse the machine, because a hostname can look like one.
func hostLabel(label string) string {
	return logging.Redact(strings.TrimSpace(strings.ToValidUTF8(label, "\ufffd")))
}

// RedeemHostInvite exchanges an invite for a new host and its secret, returned
// once. An unknown or used invite is auth.ErrUnauthenticated and an unused one
// past its expiry is 410 host_invite_expired. A label that is empty or too long
// is 422 invalid_value and leaves the invite good. Audited as "host_enrol".
func (h *Hub) RedeemHostInvite(ctx context.Context, token, label string) (hostID, secret string, err error) {
	label = hostLabel(label)
	if n := utf8.RuneCountInString(label); n == 0 || n > opapi.MaxHostLabel {
		return "", "", invalidValue("label", fmt.Sprintf("label must contain 1 to %d characters", opapi.MaxHostLabel))
	}
	// A read alone, as in Enrol: the route is public, so a stream of guesses
	// must not queue on the store's write lock.
	hash := auth.HashSecret(token)
	var expires string
	var used sql.NullString
	err = h.DB.QueryRowContext(ctx,
		`SELECT expires_at, used_at FROM host_invites WHERE token_hash = ?`, hash).Scan(&expires, &used)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && used.Valid) {
		return "", "", auth.ErrUnauthenticated
	}
	if err != nil {
		return "", "", fmt.Errorf("hub: find host invite: %w", err)
	}
	now := h.nowStr()
	if expires <= now { // fixed-width UTC: text order is time order
		return "", "", E(http.StatusGone, "host_invite_expired", "the host invite has expired; ask the operator for a new one")
	}

	hostID = ids.New(ids.Host)
	secret, secretHash := auth.NewSecret("host")
	err = h.DB.Tx(ctx, func(tx *sql.Tx) error {
		// The host goes first, because the invite refers to it.
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO hosts(host_id, label, secret_hash, created_at) VALUES (?, ?, ?, ?)`,
			hostID, label, secretHash, now); err != nil {
			return fmt.Errorf("hub: insert host: %w", err)
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE host_invites SET used_at = ?, host_id = ? WHERE token_hash = ? AND used_at IS NULL`, now, hostID, hash)
		if err != nil {
			return fmt.Errorf("hub: spend host invite: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return auth.ErrUnauthenticated // another machine spent it since the read
		}
		return audit.Record(ctx, tx, hostID, "host_enrol", []string{hostID}, map[string]any{"label": label})
	})
	if err != nil {
		return "", "", err
	}
	return hostID, secret, nil
}

// AuthenticateHost maps a host secret to its host id. An empty, unknown or
// revoked secret is auth.ErrUnauthenticated.
func (h *Hub) AuthenticateHost(ctx context.Context, bearer string) (hostID string, err error) {
	err = h.DB.QueryRowContext(ctx,
		`SELECT host_id FROM hosts WHERE secret_hash = ? AND revoked_at IS NULL`, auth.HashSecret(bearer)).Scan(&hostID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", auth.ErrUnauthenticated
	}
	if err != nil {
		return "", fmt.Errorf("hub: authenticate host: %w", err)
	}
	return hostID, nil
}

// RevokeHost ends a host's credential for good; the machine needs a new invite
// to come back. Its sessions are dropped at once. An unknown or already revoked
// id is 404 unknown_host. Audited as "host_revoke".
func (h *Hub) RevokeHost(ctx context.Context, hostID string) error {
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE hosts SET revoked_at = ? WHERE host_id = ? AND revoked_at IS NULL`, h.nowStr(), hostID)
		if err != nil {
			return fmt.Errorf("hub: revoke host: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return unknownHost()
		}
		return audit.Record(ctx, tx, "operator", "host_revoke", []string{hostID}, nil)
	})
	if err != nil {
		return err
	}
	h.hosts.revoke(hostID)
	h.Activity.Publish(hostActivity(hostID, h.nowStr()))
	return nil
}

func unknownHost() *APIError {
	return E(http.StatusNotFound, "unknown_host", "no such host")
}

const (
	hostReportEvery  = time.Second      // the most often one host may report
	hostOfflineAfter = 90 * time.Second // without a report
	hostSaveEvery    = time.Minute      // the most often one host's row is written
)

// hostTable is what the hub knows of its hosts beyond their rows. Sessions,
// with their titles and paths, are only ever here. The zero value is ready.
type hostTable struct {
	mu   sync.Mutex // never held across a database call or a publish
	byID map[string]*hostState
	// saving is held while a report writes its row, one at a time: a write that
	// waits for the store's lock keeps one of the few connections that every
	// request needs. A report that finds it held leaves its row to the next one.
	saving sync.Mutex
}

type hostState struct {
	taken    time.Time           // when TakeHostReport last allowed a report
	received time.Time           // when the last report came
	saved    time.Time           // when the row was last due to be written
	label    string              // the last one reported; "" when none was
	report   *opapi.HostReport   // nil when offline; never changed once it is here
	byKey    []opapi.HostSession // the report's sessions, sorted by key
	revoked  bool                // refuses a report that was on its way at the revoke
}

func (s *hostState) online(now time.Time) bool {
	return s.report != nil && now.Sub(s.received) < hostOfflineAfter
}

// state returns hostID's entry, made if need be; t.mu held.
func (t *hostTable) state(hostID string) *hostState {
	s := t.byID[hostID]
	if s == nil {
		if t.byID == nil {
			t.byID = map[string]*hostState{}
		}
		s = &hostState{}
		t.byID[hostID] = s
	}
	return s
}

// put replaces hostID's snapshot. changed is false when only times differ from
// the one before; save says that the caller must now write the row, with label,
// and then unlock t.saving.
func (t *hostTable) put(hostID string, r opapi.HostReport, now time.Time) (label string, changed, save bool, err error) {
	// The order does not count as a change, because the machine sorts by last
	// activity. Sorted before the lock, which every host and reader shares.
	byKey := slices.SortedStableFunc(slices.Values(r.Sessions), func(x, y opapi.HostSession) int { return strings.Compare(x.Key, y.Key) })
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.state(hostID)
	if s.revoked {
		return "", false, false, auth.ErrUnauthenticated
	}
	if r.Label == "" {
		r.Label = s.label
	}
	changed = !s.online(now) || s.report.Version != r.Version || s.report.Label != r.Label || s.report.Total != r.Total ||
		!slices.EqualFunc(s.byKey, byKey, sameHostSession)
	if save = now.Sub(s.saved) >= hostSaveEvery && t.saving.TryLock(); save {
		s.saved = now
	}
	s.received, s.label, s.report, s.byKey = now, r.Label, &r, byKey
	return s.label, changed, save, nil
}

func (t *hostTable) revoke(hostID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	*t.state(hostID) = hostState{revoked: true}
}

// fill adds to a host's row what its last report says at now.
func (t *hostTable) fill(host *opapi.Host, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.byID[host.HostID]
	if s == nil || s.received.IsZero() {
		return
	}
	if s.label != "" {
		host.Label = s.label
	}
	received := envelope.FormatTime(s.received)
	if host.LastSeen == nil || *host.LastSeen < received { // fixed-width UTC: text order is time order
		host.LastSeen = &received
	}
	if s.online(now) {
		host.Online, host.ReceivedAt = true, &received
		host.Version, host.Total, host.Sessions = s.report.Version, s.report.Total, s.report.Sessions
	}
}

// sameHostSession reports whether x and y differ at most in times.
func sameHostSession(x, y opapi.HostSession) bool {
	if (x.Parent == nil) != (y.Parent == nil) || x.Parent != nil && *x.Parent != *y.Parent {
		return false
	}
	x.Parent, x.LastActivity = y.Parent, y.LastActivity
	return x == y
}

// useHubClock moves every last activity in r from the machine's clock to the
// hub's, on which r came at received. None is later than that. A time that
// cannot be read becomes "", and without a readable r.Now nothing moves.
func useHubClock(r *opapi.HostReport, received time.Time) {
	now, err := envelope.ParseTime(r.Now)
	if err != nil {
		now = received
	}
	for i := range r.Sessions {
		s := &r.Sessions[i]
		at, err := envelope.ParseTime(s.LastActivity)
		if err != nil {
			s.LastActivity = ""
			continue
		}
		// Its age on the machine's clock. Sub stops at 292 years, so the result
		// keeps a year of four digits however far off the machine is.
		s.LastActivity = envelope.FormatTime(received.Add(-max(0, now.Sub(at))))
	}
}

// TakeHostReport allows a host one report per second; a faster one is 429
// rate_limited. The handler calls it before it reads the body, so ReportHost
// does not check the rate.
func (h *Hub) TakeHostReport(hostID string) error {
	now := h.Now()
	h.hosts.mu.Lock()
	defer h.hosts.mu.Unlock()
	s := h.hosts.state(hostID)
	if now.Sub(s.taken) < hostReportEvery {
		e := E(http.StatusTooManyRequests, "rate_limited", "a host may report once per second; retry in 1s")
		e.Details["retry_after_seconds"] = 1
		return e
	}
	s.taken = now
	return nil
}

// ReportHost replaces a host's snapshot with r, in memory. Subscribers of
// Activity are told when anything except times changed. The label and the time
// go to the host's row at most once per hostSaveEvery; a failed write is only
// logged. More than opapi.MaxHostSessions sessions is 422 invalid_value, and a
// host revoked since its credential was checked is auth.ErrUnauthenticated.
func (h *Hub) ReportHost(ctx context.Context, hostID string, r opapi.HostReport) error {
	if len(r.Sessions) > opapi.MaxHostSessions {
		return invalidValue("sessions", fmt.Sprintf("a report holds at most %d sessions; send the most recently active ones", opapi.MaxHostSessions))
	}
	r.Sessions = slices.Clone(r.Sessions) // the caller's stay as they are
	r.Label = hostLabel(r.Label)          // before Clip, which can cut a credential too short to be recognised
	r.Clip()
	now := h.Now()
	useHubClock(&r, now)
	label, changed, save, err := h.hosts.put(hostID, r, now)
	if err != nil {
		return err
	}
	if changed {
		h.Activity.Publish(hostActivity(hostID, envelope.FormatTime(now)))
	}
	if !save {
		return nil
	}
	defer h.hosts.saving.Unlock()
	// The next write is a minute away, so a machine that hangs up must not
	// cancel this one.
	if _, err := h.DB.ExecContext(context.WithoutCancel(ctx),
		`UPDATE hosts SET label = coalesce(nullif(?, ''), label), last_seen = ? WHERE host_id = ? AND revoked_at IS NULL`,
		label, envelope.FormatTime(now), hostID); err != nil {
		slog.Error("hub: save host", "host", hostID, "err", err)
	}
	return nil
}

// Hosts lists the hosts that are not revoked, by label, then id. Their Sessions
// are the hub's own copy, for reading only; so are HostByID's.
func (h *Hub) Hosts(ctx context.Context) ([]opapi.Host, error) {
	hosts, err := h.readHosts(ctx, "")
	if err != nil {
		return nil, err
	}
	// Not in SQL: a new label is in memory before it is in the row.
	slices.SortFunc(hosts, func(a, b opapi.Host) int {
		return cmp.Or(strings.Compare(a.Label, b.Label), strings.Compare(a.HostID, b.HostID))
	})
	return hosts, nil
}

// HostByID returns one host. An unknown or revoked id is 404 unknown_host.
func (h *Hub) HostByID(ctx context.Context, hostID string) (opapi.Host, error) {
	hosts, err := h.readHosts(ctx, ` AND host_id = ?`, hostID)
	if err != nil {
		return opapi.Host{}, err
	}
	if len(hosts) == 0 {
		return opapi.Host{}, unknownHost()
	}
	return hosts[0], nil
}

// readHosts returns the hosts that are not revoked and match and, each with
// its last report. Whether a host is online is decided here, not by the sweep.
func (h *Hub) readHosts(ctx context.Context, and string, args ...any) ([]opapi.Host, error) {
	rows, err := h.DB.QueryContext(ctx,
		`SELECT host_id, label, created_at, last_seen FROM hosts WHERE revoked_at IS NULL`+and, args...)
	if err != nil {
		return nil, fmt.Errorf("hub: read hosts: %w", err)
	}
	defer rows.Close()
	hosts := []opapi.Host{}
	for rows.Next() {
		host := opapi.Host{Sessions: []opapi.HostSession{}}
		if err := rows.Scan(&host.HostID, &host.Label, &host.CreatedAt, &host.LastSeen); err != nil {
			return nil, fmt.Errorf("hub: read hosts: %w", err)
		}
		hosts = append(hosts, host)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("hub: read hosts: %w", err)
	}
	now := h.Now()
	for i := range hosts {
		h.hosts.fill(&hosts[i], now)
	}
	return hosts, nil
}

// sweepHosts drops the snapshots of the hosts that are offline at now and tells
// the subscribers of Activity, once per host.
func (h *Hub) sweepHosts(now time.Time) {
	var gone []ActivityEvent
	h.hosts.mu.Lock()
	for id, s := range h.hosts.byID {
		if s.report != nil && !s.online(now) {
			s.report, s.byKey = nil, nil
			gone = append(gone, hostActivity(id, envelope.FormatTime(now)))
		}
	}
	h.hosts.mu.Unlock()
	h.Activity.Publish(gone...)
}
