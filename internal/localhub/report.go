package localhub

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hubid"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localconfig"
	"github.com/XertroV/vecnet/internal/logging"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/platform"
)

const (
	reportEvery     = 2 * time.Second
	reportKeepalive = 28 * time.Second // on a 2 s tick, 28 keeps every gap within 30
	reportTimeout   = 15 * time.Second
	refusedRetry    = 10 * time.Minute

	reportMinGap       = time.Second // main hub accepts at most one report per host per second
	reportRetryInitial = 2 * time.Second
	reportRetryMax     = 60 * time.Second
	maxHostFileBytes   = 64 << 10
	maxReportRespBytes = 16 << 10
)

const (
	webStateOff          = "off"
	webStateReporting    = "reporting"
	webStateRetrying     = "retrying"
	webStateRefused      = "refused"
	webStateHubMoved     = "hub_moved"
	webStateNoCredential = "no_credential"
)

var (
	// errorCodeRE matches protocol error codes (snake_case ASCII) before logging.
	errorCodeRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

	// Test seams; nil/zero in production.
	reportTransportHook   func(*http.Transport)
	reportTimeoutOverride time.Duration
	reportHostnameFn      = os.Hostname
)

type hostCred struct {
	file     localapi.HostFile
	cleanURL string
	postURL  string
	info     os.FileInfo
}

type configCache struct {
	known   bool
	missing bool
	info    os.FileInfo
	webList bool
}

type reporter struct {
	opMu sync.Mutex // serializes reportOnce; never acquired by Status or messaging

	mu       sync.Mutex // guards the state below; never held across I/O or Sessions()
	cfgCache configCache

	client    *http.Client
	transport *http.Transport
	conns     map[net.Conn]struct{}
	connURL   string // where the last request went, so where conns lead

	// Rate-limit floor: when the last HTTP POST finished. Never reset by a
	// credential change, switch-off or reporter restart.
	hasAttempt  bool
	lastAttempt time.Time

	// Hub and credential that received the last accepted report in this process,
	// so switching off sends one empty report there even if host.json changed or
	// disappeared since.
	acceptedCred *hostCred

	state        string
	loggedState  string
	hasCred      bool
	cred         hostCred
	hasDigest    bool
	lastDigest   [32]byte // canonical digest of last accepted report; keeps no titles or paths
	hasAccepted  bool
	lastAccepted time.Time

	lastFail  time.Time
	retryWait time.Duration
}

func sameFileStat(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.Mode() == b.Mode() && a.ModTime().Equal(b.ModTime())
}

func sameCred(a, b hostCred) bool {
	return a.file == b.file && sameFileStat(a.info, b.info)
}

func validHeaderValue(s string) bool {
	return strings.TrimSpace(s) != "" && !strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f })
}

func validErrorCode(s string) string {
	if !errorCodeRE.MatchString(s) || logging.Redact(s) != s {
		return ""
	}
	return s
}

// readHostCred opens host.json without following symlinks, applies platform's
// private-file check (owner, regular file, no group/other access), and validates
// the JSON fields and hub URL. It never returns an error quoting file contents.
func readHostCred(path string) (hostCred, bool) {
	f, err := platform.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return hostCred{}, false
	}
	defer f.Close()
	if err := platform.CheckFile(f, false, true); err != nil {
		return hostCred{}, false
	}
	info, err := f.Stat()
	if err != nil {
		return hostCred{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxHostFileBytes+1))
	if err != nil || len(raw) > maxHostFileBytes {
		return hostCred{}, false
	}
	var hf localapi.HostFile
	if json.Unmarshal(raw, &hf) != nil || hf.HubURL == "" || strings.TrimSpace(hf.HostID) == "" || !validHeaderValue(hf.Secret) {
		return hostCred{}, false
	}
	if hubid.CheckHubURL(hf.HubURL) != nil {
		return hostCred{}, false
	}
	cleanURL := strings.TrimRight(hf.HubURL, "/")
	return hostCred{
		file:     hf,
		cleanURL: cleanURL,
		postURL:  cleanURL + "/v1/hosts/report",
		info:     info,
	}, true
}

func (r *reporter) loadWebList(path string, force bool) bool {
	st, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		r.mu.Lock()
		r.cfgCache = configCache{known: true, missing: true, webList: false}
		r.mu.Unlock()
		return false
	}
	if err != nil {
		r.mu.Lock()
		r.cfgCache = configCache{}
		r.mu.Unlock()
		return false
	}
	if !force {
		r.mu.Lock()
		cached := r.cfgCache
		r.mu.Unlock()
		if cached.known && !cached.missing && sameFileStat(cached.info, st) {
			return cached.webList
		}
	}
	c, loadErr := localconfig.Load(path)
	webList := loadErr == nil && c.WebList
	st2, err2 := os.Stat(path)
	r.mu.Lock()
	if err2 == nil && sameFileStat(st, st2) {
		r.cfgCache = configCache{known: true, missing: false, info: st2, webList: webList}
	} else {
		r.cfgCache = configCache{}
	}
	r.mu.Unlock()
	return webList
}

// setState updates r.state (with r.mu held) and logs only state changes, with
// status and validated error code only.
func (r *reporter) setState(next string, status int, code string) {
	prev := r.loggedState
	r.state = next
	if next == prev {
		return
	}
	r.loggedState = next
	if prev == "" && next == webStateOff {
		return
	}
	attrs := []any{"state", next}
	if status != 0 {
		attrs = append(attrs, "status", status)
	}
	if r.hasCred && r.cred.file.Secret != "" && strings.Contains(code, r.cred.file.Secret) {
		code = ""
	}
	if code = validErrorCode(code); code != "" {
		attrs = append(attrs, "code", code)
	}
	slog.Info("local hub: host report", attrs...)
}

// clearActive drops per-credential state (r.mu held), keeping lastAttempt and
// acceptedCred intact.
func (r *reporter) clearActive() {
	r.hasCred = false
	r.cred = hostCred{}
	r.hasDigest = false
	r.lastDigest = [32]byte{}
	r.hasAccepted = false
	r.lastAccepted = time.Time{}
	r.lastFail = time.Time{}
	r.retryWait = 0
}

// resetForCred resets per-credential state when host.json changes (r.mu held).
func (r *reporter) resetForCred(cred hostCred) {
	r.clearActive()
	r.hasCred = true
	r.cred = cred
	r.state = ""
}

// clampClock re-anchors stored timestamps if a clock without a monotonic part
// stepped backward (r.mu held), so reports neither stall for hours nor violate
// the 1/s ceiling.
func (r *reporter) clampClock(now time.Time) {
	if r.hasAttempt && now.Sub(r.lastAttempt) < 0 {
		r.lastAttempt = now
	}
	if r.hasAccepted && now.Sub(r.lastAccepted) < 0 {
		r.lastAccepted = now
	}
	if r.retryWait > 0 && now.Sub(r.lastFail) < 0 {
		r.lastFail = now
	}
}

// passClock returns a function giving the handed-in now plus any positive
// elapsed time on the hub's clock since the pass began.
func (s *Service) passClock(now time.Time) func() time.Time {
	start := s.o.Hub.Now()
	return func() time.Time {
		if d := s.o.Hub.Now().Sub(start); d > 0 {
			return now.Add(d)
		}
		return now
	}
}

type trackedReportConn struct {
	net.Conn
	once  sync.Once
	onEnd func()
}

func (c *trackedReportConn) Close() error {
	c.once.Do(c.onEnd)
	return c.Conn.Close()
}

func (s *Service) newReportTransport() *http.Transport {
	var tr *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		tr = base.Clone()
	} else {
		tr = &http.Transport{ForceAttemptHTTP2: true}
	}
	tr.HTTP2 = &http.HTTP2Config{
		SendPingTimeout: 20 * time.Second,
		PingTimeout:     15 * time.Second,
	}
	if reportTransportHook != nil {
		reportTransportHook(tr)
	}
	dial := tr.DialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		tc := &trackedReportConn{Conn: c}
		tc.onEnd = func() {
			s.report.mu.Lock()
			delete(s.report.conns, tc)
			s.report.mu.Unlock()
		}
		s.report.mu.Lock()
		if s.report.conns == nil {
			s.report.conns = map[net.Conn]struct{}{}
		}
		s.report.conns[tc] = struct{}{}
		s.report.mu.Unlock()
		return tc, nil
	}
	return tr
}

func (s *Service) reportHTTPClient() *http.Client {
	r := &s.report
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.client != nil {
		return r.client
	}
	tr := s.newReportTransport()
	r.transport = tr
	r.client = &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return r.client
}

func (r *reporter) closeIdle() {
	r.mu.Lock()
	tr := r.transport
	var conns []net.Conn
	for c := range r.conns {
		conns = append(conns, c)
	}
	r.mu.Unlock()
	if tr != nil {
		tr.CloseIdleConnections()
	}
	// Go's HTTP/2 client returns a 204/empty response before its background
	// stream cleanup clears len(cc.streams), which can cause CloseIdleConnections
	// alone to leave an idle connection open. closeIdle only runs when no report
	// request is in flight, so closing remaining connections drops it at once.
	for _, c := range conns {
		_ = c.Close()
	}
}

func (s *Service) closeReportIdle() {
	s.report.closeIdle()
}

func (s *Service) postReport(ctx context.Context, postURL, secret string, body []byte) (status int, code string, err error) {
	timeout := reportTimeout
	if reportTimeoutOverride > 0 {
		timeout = reportTimeoutOverride
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	s.report.mu.Lock()
	s.report.connURL = postURL
	s.report.mu.Unlock()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, postURL, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := s.reportHTTPClient().Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxReportRespBytes))
		return resp.StatusCode, "", nil
	}

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxReportRespBytes))
	var wire struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &wire) == nil {
		code = validErrorCode(wire.Error.Code)
	}
	return resp.StatusCode, code, nil
}

// needsClock checks whether the reporter has work to do before reading the
// hub's clock. When web.list is off and no switch-off empty report is pending,
// it stays off without touching the clock, host.json or the database.
func (r *reporter) needsClock(configPath string) bool {
	if r.loadWebList(configPath, false) {
		return true
	}
	r.mu.Lock()
	if r.acceptedCred != nil {
		r.mu.Unlock()
		return true
	}
	r.clearActive()
	r.setState(webStateOff, 0, "")
	r.mu.Unlock()
	r.closeIdle()
	return false
}

// nextReportWait returns how long runReporter should wait after a pass before
// the next tick. It keeps a reportEvery pause after normal and slow passes,
// trimming the wait only to what remains until the 28 s keepalive is due.
func (s *Service) nextReportWait(tickStart time.Time) time.Duration {
	r := &s.report
	r.mu.Lock()
	active := r.state == webStateReporting && r.hasAccepted
	lastAccepted := r.lastAccepted
	hasAttempt := r.hasAttempt
	lastAttempt := r.lastAttempt
	r.mu.Unlock()
	if !active {
		return reportEvery
	}
	if !tickStart.IsZero() && tickStart.Sub(lastAccepted) >= reportKeepalive {
		return reportEvery
	}
	now := s.o.Hub.Now()
	if !tickStart.IsZero() && now.Sub(tickStart) >= reportEvery {
		return reportEvery
	}
	elapsed := now.Sub(lastAccepted)
	if elapsed < 0 {
		return reportEvery
	}
	wait := reportKeepalive - elapsed
	if wait >= reportEvery {
		return reportEvery
	}
	if wait < 0 {
		wait = 0
	}
	if hasAttempt {
		if gap := reportMinGap - now.Sub(lastAttempt); gap > wait {
			wait = min(gap, reportEvery)
		}
	}
	return wait
}

// runReporter sends an initial report immediately when web.list is on, then
// ticks every reportEvery until ctx ends.
func (s *Service) runReporter(ctx context.Context) {
	defer s.closeReportIdle()
	var lastTick time.Time
	tick := func() {
		if !s.report.needsClock(s.o.Paths.Config) {
			return
		}
		lastTick = s.o.Hub.Now()
		s.reportOnce(ctx, lastTick)
	}
	tick()
	if ctx.Err() != nil {
		return
	}
	t := time.NewTimer(s.nextReportWait(lastTick))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			tick()
			if ctx.Err() != nil {
				return
			}
			t.Reset(s.nextReportWait(lastTick))
		}
	}
}

// reportOnce evaluates web.list and sends at most one host report.
func (s *Service) reportOnce(ctx context.Context, now time.Time) {
	if ctx.Err() != nil {
		return
	}
	r := &s.report
	r.opMu.Lock()
	defer r.opMu.Unlock()
	if ctx.Err() != nil {
		return
	}

	if !r.loadWebList(s.o.Paths.Config, false) {
		s.reportOff(ctx, now)
		return
	}

	passNow := s.passClock(now)

	cred, ok := readHostCred(s.o.Paths.Host)
	if !ok {
		r.mu.Lock()
		r.clearActive()
		r.setState(webStateNoCredential, 0, "")
		r.mu.Unlock()
		s.closeReportIdle()
		return
	}

	r.mu.Lock()
	otherHub := r.connURL != "" && r.connURL != cred.postURL
	if !r.hasCred || !sameCred(r.cred, cred) {
		r.resetForCred(cred)
	}
	r.mu.Unlock()
	if otherHub {
		s.closeReportIdle()
	}

	r.mu.Lock()
	r.clampClock(now)

	switch r.state {
	case webStateHubMoved:
		r.mu.Unlock()
		return
	case webStateRefused, webStateRetrying:
		if now.Sub(r.lastFail) < r.retryWait {
			r.mu.Unlock()
			return
		}
	case webStateReporting:
		if r.hasAccepted && now.Sub(r.lastAccepted) < reportEvery {
			r.mu.Unlock()
			return
		}
	}
	if r.hasAttempt && now.Sub(r.lastAttempt) < reportMinGap {
		r.mu.Unlock()
		return
	}
	forceSend := r.state != webStateReporting || !r.hasDigest || now.Sub(r.lastAccepted) >= reportKeepalive
	prevDigest := r.lastDigest
	r.mu.Unlock()

	sessions, err := s.Sessions(ctx, false)
	if err != nil || ctx.Err() != nil {
		return
	}
	rep, body, err := buildReport(sessions, reportLabel(reportHostnameFn), s.o.Version, now)
	if err != nil {
		return
	}
	digest := reportDigest(rep)
	if !forceSend && digest == prevDigest {
		return
	}

	// Re-read local.toml immediately before every post.
	if !r.loadWebList(s.o.Paths.Config, true) {
		s.reportOff(ctx, passNow())
		return
	}
	if ctx.Err() != nil {
		return
	}

	status, code, err := s.postReport(ctx, cred.postURL, cred.file.Secret, body)
	finish := passNow()

	r.mu.Lock()
	r.hasAttempt = true
	r.lastAttempt = finish
	r.mu.Unlock()

	if ctx.Err() != nil {
		return
	}

	// Re-check local.toml and host.json after the request so a stale answer
	// never decides the state after switching off or replacing host.json.
	if !r.loadWebList(s.o.Paths.Config, true) {
		r.mu.Lock()
		if err == nil && status == http.StatusNoContent {
			c := cred
			r.acceptedCred = &c
		}
		r.clearActive()
		r.setState(webStateOff, 0, "")
		r.mu.Unlock()
		return
	}
	afterCred, ok := readHostCred(s.o.Paths.Host)
	if !ok {
		r.mu.Lock()
		if err == nil && status == http.StatusNoContent {
			c := cred
			r.acceptedCred = &c
		}
		r.clearActive()
		r.setState(webStateNoCredential, 0, "")
		r.mu.Unlock()
		s.closeReportIdle()
		return
	}
	if !sameCred(cred, afterCred) {
		r.mu.Lock()
		if err == nil && status == http.StatusNoContent {
			c := cred
			r.acceptedCred = &c
		}
		r.resetForCred(afterCred)
		r.mu.Unlock()
		if cred.cleanURL != afterCred.cleanURL {
			s.closeReportIdle()
		}
		return
	}

	closeIdle := false
	r.mu.Lock()
	switch {
	case err == nil && status == http.StatusNoContent:
		c := cred
		r.acceptedCred = &c
		r.hasDigest = true
		r.lastDigest = digest
		r.hasAccepted = true
		r.lastAccepted = now
		r.retryWait = 0
		r.lastFail = time.Time{}
		r.setState(webStateReporting, status, "")
	case err == nil && status == http.StatusUnauthorized:
		r.lastFail = finish
		r.retryWait = refusedRetry
		r.setState(webStateRefused, status, code)
		closeIdle = true
	case err == nil && status == http.StatusGone && code == "hub_moved":
		r.lastFail = finish
		r.retryWait = 0
		r.setState(webStateHubMoved, status, code)
		closeIdle = true
	default:
		if r.state == webStateRetrying {
			r.retryWait = min(r.retryWait*2, reportRetryMax)
		} else {
			r.retryWait = reportRetryInitial
		}
		r.lastFail = finish
		r.setState(webStateRetrying, status, code)
	}
	r.mu.Unlock()
	if closeIdle {
		s.closeReportIdle()
	}
}

// reportOff transitions to off and, if a report was accepted in this process,
// makes one attempt to send an empty report to the hub and credential that
// accepted it (subject to the 1/s rate ceiling).
func (s *Service) reportOff(ctx context.Context, now time.Time) {
	r := &s.report
	closeIdle := true
	defer func() {
		if closeIdle {
			s.closeReportIdle()
		}
	}()
	r.mu.Lock()
	r.clearActive()
	r.setState(webStateOff, 0, "")
	if r.acceptedCred == nil {
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()

	passNow := s.passClock(now)
	r.mu.Lock()
	r.clampClock(now)
	if r.acceptedCred == nil || (r.hasAttempt && now.Sub(r.lastAttempt) < reportMinGap) {
		closeIdle = r.acceptedCred == nil
		r.mu.Unlock()
		return
	}
	target := *r.acceptedCred
	r.acceptedCred = nil
	r.mu.Unlock()

	_, body, err := buildReport(nil, reportLabel(reportHostnameFn), s.o.Version, now)
	if err != nil || ctx.Err() != nil {
		return
	}

	_, _, _ = s.postReport(ctx, target.postURL, target.file.Secret, body)
	finish := passNow()
	r.mu.Lock()
	r.hasAttempt = true
	r.lastAttempt = finish
	r.mu.Unlock()
}

// webStatus returns the web reporting section of Status. With webList off it
// reads nothing from host.json.
func (s *Service) webStatus(webList bool) localapi.StatusWeb {
	if !webList {
		return localapi.StatusWeb{State: webStateOff}
	}
	cred, ok := readHostCred(s.o.Paths.Host)
	if !ok {
		return localapi.StatusWeb{List: true, State: webStateNoCredential}
	}
	w := localapi.StatusWeb{
		List:   true,
		State:  webStateReporting,
		HubURL: cred.cleanURL,
		HostID: cred.file.HostID,
	}
	r := &s.report
	hubNow := s.o.Hub.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hasCred && sameCred(r.cred, cred) {
		if r.state != "" {
			w.State = r.state
		}
		if r.hasAccepted {
			at := r.lastAccepted.Round(0)
			if cur := hubNow.Round(0); at.After(cur) {
				at = cur
			}
			formatted := envelope.FormatTime(at)
			w.LastReportAt = &formatted
		}
	}
	return w
}

// reportDigest hashes everything in r except Now and each session's
// LastActivity (and order changes caused only by activity times). Keeping only
// this digest instead of the last report leaves no session title or path in
// reporter memory after a request ends.
func reportDigest(r opapi.HostReport) [32]byte {
	h := sha256.New()
	writeStr := func(s string) {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], uint64(len(s)))
		h.Write(buf[:])
		h.Write([]byte(s))
	}
	writeInt := func(n int) {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], uint64(n))
		h.Write(buf[:])
	}
	writeStr(r.Version)
	writeStr(r.Label)
	writeInt(r.Total)
	writeInt(len(r.Sessions))
	if len(r.Sessions) > 0 {
		sorted := slices.SortedStableFunc(slices.Values(r.Sessions), func(x, y opapi.HostSession) int {
			return cmp.Compare(x.Key, y.Key)
		})
		for _, s := range sorted {
			writeStr(s.Key)
			writeStr(s.Client)
			writeStr(s.ID)
			writeStr(s.Name)
			if s.Unnamed {
				h.Write([]byte{1})
			} else {
				h.Write([]byte{0})
			}
			writeStr(s.Title)
			writeStr(s.Cwd)
			writeStr(s.Model)
			writeStr(s.State)
			if s.Parent == nil {
				h.Write([]byte{0})
			} else {
				h.Write([]byte{1})
				writeStr(*s.Parent)
			}
		}
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

const unnamedHostLabel = "unnamed"

func normalizeHostLabel(label string) string {
	if label = strings.TrimSpace(label); label != "" {
		return label
	}
	return unnamedHostLabel
}

// reportLabel returns the hostname from hostnameFn, or "unnamed" when it fails
// or is blank. Callers pass os.Hostname.
func reportLabel(hostname func() (string, error)) string {
	name, err := hostname()
	if err != nil {
		return unnamedHostLabel
	}
	return normalizeHostLabel(name)
}

// buildReport maps, orders by last activity, clips, and cuts to MaxHostSessions
// and MaxHostReport bytes. It returns the report and its JSON encoded without
// HTML escaping. Any parent not in the returned session list is cleared so its
// key appears nowhere in the report.
func buildReport(list []localapi.Session, label, version string, now time.Time) (opapi.HostReport, []byte, error) {
	label = normalizeHostLabel(label)
	total := len(list)
	sessions := make([]opapi.HostSession, len(list))
	for i, s := range list {
		hs := opapi.HostSession{
			Key:          s.Peer,
			Client:       s.Client,
			ID:           s.ID,
			Name:         s.Name,
			Unnamed:      s.Unnamed,
			Title:        s.Title,
			Cwd:          s.Cwd,
			Model:        s.Model,
			State:        string(s.State),
			LastActivity: s.LastActiveAt,
		}
		if s.ParentPeer != "" {
			parent := s.ParentPeer
			hs.Parent = &parent
		}
		sessions[i] = hs
	}
	slices.SortFunc(sessions, compareActivityDesc)
	if len(sessions) > opapi.MaxHostSessions {
		sessions = sessions[:opapi.MaxHostSessions]
	}

	rep := opapi.HostReport{
		Version:  version,
		Label:    label,
		Now:      envelope.FormatTime(now),
		Total:    total,
		Sessions: sessions,
	}
	rep.Clip()
	pruneMissingParents(rep.Sessions)

	shellRep := rep
	shellRep.Sessions = []opapi.HostSession{}
	shell, err := encodeNoEscape(shellRep)
	if err != nil {
		return opapi.HostReport{}, nil, err
	}
	used := len(shell)
	keep := 0
	for i := range rep.Sessions {
		row, err := encodeNoEscape(rep.Sessions[i])
		if err != nil {
			return opapi.HostReport{}, nil, err
		}
		sep := 0
		if i > 0 {
			sep = 1
		}
		if used+sep+len(row) > opapi.MaxHostReport {
			break
		}
		used += sep + len(row)
		keep = i + 1
	}
	if keep < len(rep.Sessions) {
		rep.Sessions = rep.Sessions[:keep]
		pruneMissingParents(rep.Sessions)
	}

	body, err := encodeNoEscape(rep)
	if err != nil {
		return opapi.HostReport{}, nil, err
	}
	for len(body) > opapi.MaxHostReport && len(rep.Sessions) > 0 {
		rep.Sessions = rep.Sessions[:len(rep.Sessions)-1]
		pruneMissingParents(rep.Sessions)
		if body, err = encodeNoEscape(rep); err != nil {
			return opapi.HostReport{}, nil, err
		}
	}
	return rep, body, nil
}

// sameReport reports whether a and b agree on everything except Now and each
// session's LastActivity (including order changes caused only by activity times).
// It does not modify a or b.
func sameReport(a, b opapi.HostReport) bool {
	if a.Version != b.Version || a.Label != b.Label || a.Total != b.Total || len(a.Sessions) != len(b.Sessions) {
		return false
	}
	if len(a.Sessions) == 0 {
		return true
	}
	sortByKey := func(s []opapi.HostSession) []opapi.HostSession {
		return slices.SortedStableFunc(slices.Values(s), func(x, y opapi.HostSession) int {
			return cmp.Compare(x.Key, y.Key)
		})
	}
	return slices.EqualFunc(sortByKey(a.Sessions), sortByKey(b.Sessions), sameHostSession)
}

func sameHostSession(x, y opapi.HostSession) bool {
	if (x.Parent == nil) != (y.Parent == nil) || x.Parent != nil && *x.Parent != *y.Parent {
		return false
	}
	x.Parent, x.LastActivity = y.Parent, y.LastActivity
	return x == y
}

func compareActivityDesc(a, b opapi.HostSession) int {
	ta, erra := envelope.ParseTime(a.LastActivity)
	tb, errb := envelope.ParseTime(b.LastActivity)
	if erra == nil && errb == nil {
		if c := tb.Compare(ta); c != 0 {
			return c
		}
	} else if c := cmp.Compare(b.LastActivity, a.LastActivity); c != 0 {
		return c
	}
	return cmp.Compare(b.Key, a.Key)
}

// pruneMissingParents clears Parent on any row whose parent key is absent from
// sessions or points to itself.
func pruneMissingParents(sessions []opapi.HostSession) {
	present := make(map[string]struct{}, len(sessions))
	for _, s := range sessions {
		present[s.Key] = struct{}{}
	}
	for i := range sessions {
		p := sessions[i].Parent
		if p == nil {
			continue
		}
		if *p == "" || *p == sessions[i].Key {
			sessions[i].Parent = nil
			continue
		}
		if _, ok := present[*p]; !ok {
			sessions[i].Parent = nil
		}
	}
}

func encodeNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}
