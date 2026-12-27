package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/XertroV/vecnet/internal/blob"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hubid"
	"github.com/XertroV/vecnet/internal/hubnotice"
	"github.com/XertroV/vecnet/internal/platform"
)

// Watch timing (PROTOCOL §13.1).
const (
	watchSilence      = 45 * time.Second // reconnect after this long without a byte (the hub sends ": hb" every 15 s)
	watchDefaultRetry = time.Second
	watchPollWait     = 25 // long-poll fallback hold, seconds
	watchSSEFailures  = 3  // consecutive SSE failures before alternating with long-poll
	dedupeWindow      = 1024
	maxSSELine        = 4 << 20
	peerNameRunes     = 32
)

const inboxHeader = "CURSOR TYPE THREAD FROM MSG DELIVERY TEXT"

// spillName is the name the hub gives a spilled message's full-text
// attachment (internal/hub spill.go, PROTOCOL §2.2 step 6).
const spillName = "message.md"

// --- event lines ---

// eventFields are the parts of an Event the line formats print.
type eventFields struct {
	thread, sender, messageID, deliveryID, text string
	attachments                                 int
	// senderName is a delivery's send-time sender_info.name (PROTOCOL §2.2
	// step 12), preferred over the cached directory; "" when absent.
	senderName string
	// cut is a delivery's spillMark: "" unless text is only a preview.
	cut string
}

// nameOf is the display name for f's sender: the delivery's own
// sender_info, else the cached directory, else "".
func (f eventFields) nameOf(names map[string]string) string {
	if f.senderName != "" {
		return f.senderName
	}
	return names[f.sender]
}

// eventFieldsOf extracts eventFields from ev's data by type: a delivery's
// message; a receipt's state (by its "by" peer); a presence state.
func eventFieldsOf(ev envelope.Event) eventFields {
	var f eventFields
	switch ev.Type {
	case "hub_notice":
		return noticeEventFields(ev.Data)
	case "hub_moved", "relocation_unverified":
		var body struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(ev.Data, &body)
		return eventFields{sender: "hub", senderName: "hub", text: body.Text}
	case "delivery":
		var d struct {
			DeliveryID string `json:"delivery_id"`
			Message    struct {
				MessageID   string               `json:"message_id"`
				ThreadID    string               `json:"thread_id"`
				Sender      string               `json:"sender"`
				SenderInfo  *envelope.SenderInfo `json:"sender_info"`
				Content     envelope.Content     `json:"content"`
				Attachments []json.RawMessage    `json:"attachments"`
			} `json:"message"`
		}
		if json.Unmarshal(ev.Data, &d) == nil {
			f = eventFields{thread: d.Message.ThreadID, sender: d.Message.Sender, messageID: d.Message.MessageID,
				deliveryID: d.DeliveryID, text: d.Message.Content.Text, attachments: len(d.Message.Attachments)}
			if d.Message.SenderInfo != nil {
				f.senderName = d.Message.SenderInfo.Name
			}
			atts := make([]envelope.Attachment, len(d.Message.Attachments))
			for i, raw := range d.Message.Attachments {
				_ = json.Unmarshal(raw, &atts[i]) // a malformed one is no spill
			}
			f.cut = spillMark(d.Message.Content, atts)
		}
	case "receipt":
		var r envelope.Receipt
		if json.Unmarshal(ev.Data, &r) == nil {
			f = eventFields{thread: r.ThreadID, sender: r.By, messageID: r.MessageID, deliveryID: r.DeliveryID, text: r.State}
			if r.Note != "" {
				f.text += " " + r.Note
			}
		}
	case "reaction":
		var r envelope.ReactionEvent
		if json.Unmarshal(ev.Data, &r) == nil {
			sign := "+"
			if r.Op == "remove" {
				sign = "-"
			}
			f = eventFields{thread: r.ThreadID, sender: r.PeerID, messageID: r.MessageID, text: sign + r.Emoji}
		}
	case "presence":
		var p envelope.Presence
		if json.Unmarshal(ev.Data, &p) == nil {
			f = eventFields{sender: p.PeerID, text: p.State}
			if p.Note != "" {
				f.text += " " + p.Note
			}
		}
	default:
		var g struct {
			ThreadID string `json:"thread_id"`
		}
		if json.Unmarshal(ev.Data, &g) == nil {
			f.thread = g.ThreadID
		}
	}
	return f
}

// spillMark is the marker for a text the hub spilled (PROTOCOL §2.2 step 6),
// or "" for a whole one. A spilled content.text is a ~4 KiB preview: the
// marker says how many bytes of the full text lie beyond it and names the
// attachment that holds it, which the reader fetches with the same profile
// via `blob get` (the guide's monitor and file sections). The hub appends
// that attachment last, without a blob id. A peer's own message.md is never
// taken for it, and only a valid sha256 is printed; without a usable
// reference the marker still says that the text was cut.
func spillMark(c envelope.Content, atts []envelope.Attachment) string {
	if !c.Truncated {
		return ""
	}
	if n := len(atts); n > 0 {
		a, preview := atts[n-1], int64(len(c.Text))
		if a.Name == spillName && a.BlobID == "" && a.Size > preview && blob.ValidSHA(a.SHA256) {
			return fmt.Sprintf(" …[+%d bytes; full text: blob get %s]", a.Size-preview, a.SHA256)
		}
	}
	return " …[truncated by the hub]"
}

// flatten puts untrusted text on one safe terminal line: CRLF and every
// control character (C0 including ESC, DEL, C1) and the Unicode line and
// paragraph separators become one space each, so a sender cannot inject
// ANSI/OSC escapes or fake lines (PROTOCOL §14 inv. 2).
func flatten(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s)
}

// unbidi removes invisible formatting and Unicode line separators from
// untrusted display text so peers cannot reorder or hide terminal output.
func unbidi(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return ' '
		}
		return r
	}, s)
}

// displayText is untrusted text as terminal output shows it: one line, with
// nothing invisible left in it.
func displayText(s string) string { return unbidi(flatten(s)) }

// firstRunes returns the first n characters of s.
func firstRunes(s string, n int) string {
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// peerName makes an untrusted display name safe for one output column.
func peerName(name string) string {
	return firstRunes(strings.ReplaceAll(displayText(name), " ", "_"), peerNameRunes)
}

// monitorLine is the `watch --for-monitor` line (PROTOCOL §13.7):
// "<cursor> <type> <thread_id> <sender> <text>", with an optional name
// prefix in text: a delivery's sender_info.name, else the cached directory.
// The whole message text is carried, and no line is ever cut locally
// (issue #108): a cut marker's command could not honestly promise the rest
// back — thread history pages from the oldest message, `inbox` reads from
// the acked cursor, the notice listing is active-only, and the event log is
// transient — and a bare or wrongly scoped command would silently run as
// another profile. Protocol-valid mail is bounded anyway (the hub's 64 KiB
// content.text cap, §2.2 step 9, plus the 32-rune name prefix), and
// pathological event sizes are refused outright by the maxSSELine monitor
// guard instead of being printed partially. The one text that is not the
// whole message is a hub-spilled delivery (§2.2 step 6): the hub itself
// replaced content.text with a preview, and that cut is marked by
// spillMark, which names the spill blob the reader can still fetch whole.
func monitorLine(ev envelope.Event, names map[string]string) string {
	f := eventFieldsOf(ev)
	text := displayText(f.text)
	if name := peerName(f.nameOf(names)); name != "" {
		text = name + ": " + text
	}
	return strings.TrimRight(fmt.Sprintf("%s %s %s %s %s", dash(ev.Cursor), ev.Type, dash(f.thread), dash(f.sender), text+f.cut), " ")
}

// inboxLine is the human line of `inbox` and plain `watch`:
// "<cursor> <type> <thread_id> <from> <message_id> <delivery_id> <text>",
// with from rendered as name(peer_id) when known (a delivery's
// sender_info.name, else the cached directory) and text on one line, marked
// by spillMark when it is only the hub's preview.
func inboxLine(ev envelope.Event, names map[string]string) string {
	f := eventFieldsOf(ev)
	from := f.sender
	if name := peerName(f.nameOf(names)); name != "" && f.sender != "hub" {
		from = name + "(" + f.sender + ")"
	}
	text := displayText(f.text) + f.cut
	if labels := eventBlobLabels(ev); labels != "" {
		text += " " + labels
	}
	if f.attachments > 0 {
		text += fmt.Sprintf(" [+%d attachment(s)]", f.attachments)
	}
	return fmt.Sprintf("%s %s %s %s %s %s %s", dash(ev.Cursor), ev.Type, dash(f.thread), dash(from),
		dash(f.messageID), dash(f.deliveryID), dash(text))
}

// --- watch ---

func (a *app) cmdWatch(args []string) error {
	o, err := a.parseIDFlags("watch", args)
	if err != nil {
		return err
	}
	if len(o.pos) != 0 {
		return usageErr("usage: vecnet watch [--for-monitor] [--since CURSOR] [--auto-ack] [--deliveries-only] [--once]")
	}
	if o.has("once") && o.has("auto-ack") {
		return usageErr("--once cannot be combined with --auto-ack: a one-shot idle waiter never acks")
	}
	c, name, ch, err := a.connect()
	if err != nil {
		return err
	}
	w := &watcher{
		a: a, c: c, ch: ch, name: name,
		names:      ch.peerNames(),
		forMonitor: o.has("for-monitor"), autoAck: o.has("auto-ack"), deliveriesOnly: o.has("deliveries-only"),
		once:  o.has("once"),
		retry: watchStartRetry, seen: newDedupe(dedupeWindow),
	}
	if w.forMonitor && !a.json {
		path, err := statePath(a.getenv, name, a.as)
		switch {
		case err == nil:
			w.shown = &stateFile{path: path}
		case unwritable(err):
			w.stateDenied = err
		default:
			config, _ := configPath(a.getenv) // connect has read it
			return fmt.Errorf("watch: cannot keep the delivery state in %s: %w; move that away and start the watch again", filepath.Join(filepath.Dir(config), "state"), err)
		}
	}
	// Without --since the first connect leaves out ?after=, so the hub
	// starts at the stream's shared acked cursor (PROTOCOL §2.3).
	w.cursor = o.str("since")
	return w.run()
}

// monitorDeferred retains only the blocked event, never its transport suffix
// or an unverified page tail. resume is the exact transport position for it.
type monitorDeferred struct {
	kind, data    string
	after, resume string
	hub           string
}

// watcher holds one `watch` session: an SSE stream that reconnects per
// PROTOCOL §13.1, falling back to long-poll after repeated SSE failures.
type watcher struct {
	a     *app
	c     *client
	ch    cache
	names map[string]string

	namesStale  bool // a directory event may have changed a name since the last fetch
	namesFailed bool // the last fetch failed: any directory event asks for another

	forMonitor, autoAck, deliveriesOnly bool

	// once ends the watch (exit 0) right after the first printed delivery
	// whose message priority is wake or wake_idle; hold deliveries and
	// non-delivery events never end it, and it never acks.
	once bool

	// identityOff skips the per-connection hub identity proof and the moving
	// notice refresh. Only unit tests of the reconnect loop set it: they talk
	// to a bare handler with no profile. cmdWatch never does, so a real watch
	// always verifies (zero value: on).
	identityOff bool

	cursor            string        // last event id seen ("" until the hub names one: start at the acked cursor)
	connected         bool          // a stream was open before: resume with Last-Event-ID, not ?after=
	retry             time.Duration // the hub's "retry:" value
	seen              *dedupe
	pendingAck        string
	shown             *stateFile
	identity          *hookIdentity // binds shown to this run's hub and caller
	replayed          bool
	replayBefore      map[string]struct{} // Displayed IDs present before replay() started
	replaySnapshotted bool                // snapshotReplayDisplayed succeeded for this watch
	deferred          *monitorDeferred
	name              string
	profile           Profile
	move              *envelope.HubNotice
	moveTimer         *time.Timer
	moveC             <-chan time.Time
	moveDue           time.Time
	restartUntil      time.Time     // restart grace: failures until then neither back off nor fall back
	restartDelay      time.Duration // the hub's jittered retry_after_ms hint

	bootstrapDisplay      bool // initial absence only; cleared after the first successful locked preparation
	displayStarted        bool // a followed hub cannot renew initial bootstrap permission
	prepareDisplayPending bool
	stateDenied           error     // why display proof cannot be written, as of stateProbed
	stateProbed           time.Time // when probeState last ran
	stateDeniedTold       bool
	heldPin               heldPin
	heldPinTold           bool
	pinsUnreadTold        bool   // cleared once the saved keys can be used again
	pinsBusyTold          bool   // the same for keys that another process has open or locked
	initialized           bool   // names, notices and hook identity fetched from the current hub
	announceMove          bool   // print the hub_moved line after the next verified connection
	pin                   string // the key the current hub last proved ("" while unpinned)
	unverifiedWarned      bool   // the unpinned-identity warning is printed once per watch
	followWarned          string // the notice whose unreachable destination was reported
	unsavedWarned         string // the notice whose move was reported as not saved
	followAttempts        int    // consecutive scheduled follows that found the destination unreachable

	// Reconnect reporting (PROTOCOL §13.1): quiet for brief outages.
	now           func() time.Time
	sleep         func(context.Context, time.Duration) bool
	outage        reconnectStatus
	hadLive       bool
	paceJoinUntil time.Time // lines may join the current batch while clock < paceJoinUntil
	paceUnits     int       // UTF-16 code units written into the current batch
	paceNextAt    time.Time // earliest time the next batch may begin
	ackOutage     bool      // a retryable acknowledgement failure still owes pendingAck
}

// heldPin is a hub key this watch proved but could not save. It stands in for
// the pin until one is stored, so that first use is trusted only once.
type heldPin struct {
	hub, key string
	stored   string // the pin on disk that key was proved against ("" on first use)
	why      string // what kept key from being saved
}

// heldKey returns the key held for hub, or "" when none is held or another pin
// than the one it was proved against is stored by now: a stored pin wins.
func (w *watcher) heldKey(hub, stored string) string {
	if w.heldPin.hub != hub || (stored != "" && stored != w.heldPin.stored) {
		return ""
	}
	return w.heldPin.key
}

// knownKey is the key that hub has to prove: the stored pin, the key held in its
// place, or else the one this watch has proved. A watch never forgets that one.
func (w *watcher) knownKey(hub, stored string) string {
	if held := w.heldKey(hub, stored); held != "" {
		return held
	}
	if stored == "" {
		return w.pin
	}
	return stored
}

func (w *watcher) clock() time.Time {
	if w.now != nil {
		return w.now()
	}
	return time.Now()
}

// pause waits d, returning early (true) when a scheduled move falls due and
// false when the watch is cancelled. Tests replace it with sleep.
func (w *watcher) pause(d time.Duration) bool {
	if w.sleep != nil {
		return w.sleep(w.a.ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-w.a.ctx.Done():
		return false
	case <-w.moveC:
		return true
	case <-timer.C:
		return true
	}
}

// moveJitter spreads a scheduled follow over 0-30 s after the notice's at
// (Task 7); tests replace it to follow without waiting.
var moveJitter = func() time.Duration { return rand.N(30*time.Second + 1) }

// watchStartRetry is the retry before the hub names one; watchMinBackoff is
// where the reconnect backoff and the retries of a held-back delivery start,
// and the floor of a restart-grace retry; stateReprobe is how long a delivery
// state that cannot be written is taken to stay so. Tests shorten all three.
var (
	stateReprobe    = 5 * time.Second
	watchStartRetry = watchDefaultRetry
	watchMinBackoff = time.Second
)

// errPeerDisabled is the 204 answer: stop reconnecting (PROTOCOL §2.3).
var errPeerDisabled = &hubError{Status: http.StatusNoContent, Code: "peer_disabled", Message: "the hub reports this peer disabled; not reconnecting"}

// terminal reports errors that end the watch: 401/403 (re-auth), 204, and
// other 4xx answers except 408, 409 and 429.
func terminal(err error) bool {
	var he *hubError
	if !errors.As(err, &he) {
		return false
	}
	switch {
	case he.Status == http.StatusNoContent:
		return true
	case he.Status == http.StatusRequestTimeout, he.Status == http.StatusConflict, he.Status == http.StatusTooManyRequests:
		return false
	}
	return he.Status >= 400 && he.Status < 500
}

var errRestarting = errors.New("hub restarting")
var errMoveDue = errors.New("moving notice due")
var errMoveUnavailable = errors.New("move destination unavailable")
var errWatchOutput = errors.New("watch output failed")

// errOnceDone ends `watch --once` after its first printed wake delivery.
var errOnceDone = errors.New("one-shot watch woken")

// errPaceRetry signals that a line allowed to join an open Monitor batch was
// delayed past the join window before stdout.Write and must wait outside the
// state lock for the next batch.
var errPaceRetry = errors.New("monitor pace join expired")

func (w *watcher) run() error {
	ctx := w.a.ctx
	defer w.stopMoveTimer()
	defer func() { w.deferred = nil }()
	w.outage = reconnectStatus{out: w.a.stderr, name: "watch", now: w.now}
	if !w.forMonitor && !w.a.json {
		fmt.Fprintln(w.a.stdout, inboxHeader)
	}
	failures, purges := 0, 0
	for {
		if ctx.Err() != nil {
			return nil
		}
		var err error
		polled := false
		w.hadLive = false
		if !w.moveDue.IsZero() && !time.Now().Before(w.moveDue) {
			err = errMoveDue
		}
		if err == nil && !w.identityOff {
			err = w.verifyConnection()
		}
		verified := err == nil
		if verified {
			if w.announceMove {
				w.announceMove = false
				fp, _ := hubid.Fingerprint(w.pin)
				where := "the hub"
				if shown, ok := printableHub(w.c.base, w.profile.AllowInsecureHTTP || w.a.getenv(insecureEnv) == "1"); ok {
					where = shown
				}
				w.systemLine("hub_moved", fmt.Sprintf("profile %s now uses %s (key %s verified)", w.name, where, fp))
			}
			if !w.initialized {
				if w.shown != nil {
					w.startDisplay()
				}
				w.refreshNames()
				if !w.identityOff {
					w.refreshMoving()
				}
				w.initialized = true
			}
			w.probeState()
			if w.forMonitor && !w.a.json && !w.replayed {
				err = w.replay()
				if err == nil {
					err = w.stream()
				}
			} else if failures >= watchSSEFailures && failures%2 == 1 {
				polled = true
				err = w.longPoll()
			} else {
				err = w.stream()
			}
		}
		if verified {
			w.flushAck()
		}
		if errors.Is(err, errDisplayDeferred) {
			err = w.retryDeferred()
			if err == nil {
				failures = 0
				continue
			}
		}
		if errors.Is(err, errOnceDone) {
			return nil // a one-shot waiter ends at its first printed wake (exit 0)
		}
		if errors.Is(err, errWatchOutput) {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, errMoveDue) {
			n := w.move
			w.stopMoveTimer()
			if n != nil {
				if err = w.followNotice(*n, true); err != nil {
					return err
				}
			}
			failures = 0
			continue
		}
		if followed, followErr := w.followError(err); followed {
			switch {
			case errors.Is(followErr, errMoveUnavailable), errors.Is(followErr, errMoveUnsaved):
				err = followErr // back off and retry like any outage
			case followErr != nil:
				return followErr
			default:
				failures = 0
				continue
			}
		}
		if oldest, ok := oldestCursor(err); ok && purges < 2 {
			fmt.Fprintf(w.a.stderr, "cursor_purged: resuming from %s; re-sync threads with `vecnet thread <id>`\n", oldest)
			w.cursor, w.connected = oldest, false
			purges++
			continue
		}
		purges = 0
		if polled && err == nil {
			failures = 0
			continue // a completed long-poll response is a healthy connection
		}
		var identityErr *relocationError
		switch {
		case errors.Is(err, errRestarting):
			// The hub announced a restart (PROTOCOL §21.3): a reconnect hint,
			// not a failure. Wait about the hinted time without a word; the
			// outage clock starts here, so only a restart that stays away
			// past the quiet window is reported.
			failures = 0
			w.outage.failed("")
			if !w.pause(w.restartDelay) {
				return nil
			}
		case errors.As(err, &identityErr):
			return err
		case terminal(err):
			w.stoppedLine(err)
			return err
		case w.clock().Before(w.restartUntil):
			// Within the restart grace, failures neither grow the backoff nor
			// switch to long-poll; they are reported like any outage.
			failures = 0
			w.attemptFailed(err)
			if !w.pause(max(w.restartDelay, watchMinBackoff)) {
				return nil
			}
		default:
			if w.hadLive {
				failures = 0
			}
			failures++
			w.attemptFailed(err)
			if !w.pause(w.backoff(failures)) {
				return nil
			}
		}
	}
}

// errDetail is err's text for reconnect reporting ("" for a clean end).
func errDetail(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// attemptFailed reports a failed connection attempt.
func (w *watcher) attemptFailed(err error) {
	switch {
	case errors.Is(err, errPinsUnreadable):
		w.reachable() // the hub answered, and pinsUnread has named the file
	case errors.Is(err, errMoveUnsaved): // a local file as well, named already
	default:
		w.outage.failed(errDetail(err))
	}
}

// Identity proofs are public and checked before any stream, replay or poll.
// Old hubs with no identity endpoint remain usable only while unpinned.
func (w *watcher) verifyConnection() error {
	_, name, p, err := w.a.profileSelection()
	if err != nil {
		return err
	}
	expected, e := hubid.NormalizeURL(p.Hub)
	connected, ce := hubid.NormalizeURL(w.c.base)
	if e == nil && ce == nil && expected != connected && p.Secret == w.c.secret {
		adopted, err := w.adoptFollowed(nil)
		if heldByOther(err) {
			w.tellPin(&w.pinsBusyTold, err.Error()+"; the watch tries again")
			return fmt.Errorf("%w: %w", errMoveUnsaved, err)
		}
		if err != nil {
			return profileChanged(err)
		}
		if !adopted && w.halfFollowed(p) {
			if err := w.followNotice(*w.move, false); err != nil {
				return err
			}
			adopted = true
		}
		if adopted {
			return w.verifyConnection() // with the profile that was adopted, which may be newer than p
		}
	}
	if e != nil || ce != nil || expected != connected || p.Secret != w.c.secret {
		return profileChanged(nil)
	}
	w.name, w.profile = name, p
	allow := p.AllowInsecureHTTP || w.a.getenv(insecureEnv) == "1"
	records, unread := w.a.savedPins()
	if unread != nil && p.HubPubkey == "" {
		// There may be a pin that this hub does not prove, so the watch waits.
		// The public request only tells whether the hub is away as well.
		if _, _, err := verifyHubAt(w.a.ctx, p.Hub, "", allow, false); identityAway(err) && !w.legacyIdentity(p.Hub) {
			return fmt.Errorf("hub identity unavailable")
		}
		return w.pinsUnread(unread)
	}
	stored, _ := pinFrom(records, name, p)
	pin := w.knownKey(expected, stored)
	// A pinned profile may name an alias of the hub (DEPLOY.md: enrol through
	// vecnet.fly.dev pins the key from the enrol answer): prove the pinned key
	// with a fresh challenge for the served public_url, and exit only on a key
	// mismatch. Unpinned profiles and a just-followed hub keep the strict
	// public_url check; follow targets and repoint always use it.
	matchURL := pin == "" || w.announceMove
	doc, _, err := verifyHubAt(w.a.ctx, p.Hub, pin, allow, matchURL)
	if err != nil {
		var re *relocationError
		if !errors.As(err, &re) {
			return err
		}
		switch re.Reason {
		case "hub key does not match the pin":
			// The only identity change: the bearer never reaches this hub.
			return &relocationError{Code: "hub_identity_changed", Reason: "hub key does not match the pin; verify the fingerprint before reconnecting"}
		case "hub identity unavailable", "hub did not serve an identity":
			if pin == "" && re.Reason == "hub did not serve an identity" && w.legacyIdentity(p.Hub) {
				w.pin = ""
				return nil
			}
			// Proxy 502/503, the unauthenticated limiter's 429 and transport
			// errors are outages: back off and retry (PROTOCOL §13.1).
			return fmt.Errorf("hub identity unavailable")
		}
		if pin != "" {
			if re.Reason == "invalid hub identity response" {
				return fmt.Errorf("hub identity unavailable")
			}
			return &relocationError{Code: "hub_identity_unverified", Reason: re.Reason}
		}
		// Unpinned: as one-shot commands do (ensurePin), keep the legacy
		// behaviour, e.g. a profile on an alias URL the hub's public_url does
		// not name. Nothing is pinned, so nothing can be enforced yet.
		if !w.unverifiedWarned {
			fmt.Fprintf(w.a.stderr, "vecnet: watch: hub identity not verified (%s); continuing unpinned\n", re.Reason)
			w.unverifiedWarned = true
		}
		w.pin = ""
		return nil
	}
	w.pin = doc.Pubkey
	err = w.savePin(name, p, expected, stored, doc.Pubkey)
	if err == nil {
		w.pinsUnreadTold, w.pinsBusyTold = false, false
	}
	return err
}

// profileChanged ends a watch whose profile names another hub or secret. A
// started watch uses the new one. why is what kept this watch from going on.
func profileChanged(why error) error {
	reason := "watch profile changed"
	var re *relocationError
	if errors.As(why, &re) {
		reason += "; " + re.Reason
	} else if why != nil {
		reason += "; " + why.Error()
	}
	return &relocationError{Code: "profile_changed", Reason: reason + "; re-run the command"}
}

// heldByOther reports a file that another process has open or locked. Waiting
// ends that, unlike missing rights or a damaged file.
func heldByOther(err error) bool {
	return errors.Is(err, errStateBusy) || platform.Busy(err)
}

// savePin stores the key that hub just proved, on first use or after an
// endorsed rotation of the stored pin.
func (w *watcher) savePin(name string, p Profile, hub, stored, key string) error {
	if stored == key {
		w.heldPin = heldPin{}
		return nil
	}
	path, err := configPath(w.a.getenv)
	if err != nil {
		return err
	}
	if stored == "" {
		err = w.a.updatePins(func(records map[string]pinRecord) error {
			if left, e := leftHub(path, name, p); e != nil || left {
				return e
			}
			current, _ := pinFrom(records, name, p)
			if current != "" && current != key {
				return fmt.Errorf("pin changed during identity verification")
			}
			r := records[name]
			r.Hub, r.Pubkey, r.How, r.PinnedAt = hub, key, "tofu", time.Now().UTC().Format(time.RFC3339Nano)
			r.TofuTriedAt = ""
			records[name] = r
			return nil
		})
	} else {
		err = w.a.editProfileSnapshot(path, name, p, stored, map[string]string{"hub_pubkey": key}, func(records map[string]pinRecord) {
			r := records[name]
			r.Hub, r.Pubkey, r.How = hub, key, "rotation"
			r.PinnedAt = time.Now().UTC().Format(time.RFC3339Nano)
			r.TofuTriedAt = ""
			records[name] = r
		})
		if err == nil {
			w.profile.HubPubkey = key
		}
	}
	if err == nil {
		w.heldPin = heldPin{}
		return nil
	}
	if _, e := w.a.savedPins(); e != nil && (stored == "" || !unwritable(err)) {
		// A pin that cannot be read is not a missing one: do not trust anew.
		return w.pinsUnread(e)
	}
	why, next := "the config directory is not writable", "Make the config directory writable to save it"
	if platform.Busy(err) {
		why, next = "another program has the config or the saved hub keys open", "It saves the key at a later connection"
	} else if !unwritable(err) {
		return err
	}
	w.heldPin = heldPin{hub: hub, key: key, stored: stored, why: why}
	w.tellPin(&w.heldPinTold, fmt.Sprintf("cannot save the hub's key: %v; this watch goes on with the key it verified. %s", err, next))
	return nil
}

// pinsUnread names the saved keys that err kept from being read, once. The
// watch tries again.
func (w *watcher) pinsUnread(err error) error {
	if platform.Busy(err) {
		w.tellPin(&w.pinsBusyTold, err.Error()+"; another program has that file open, and the watch tries again")
	} else {
		w.tellPin(&w.pinsUnreadTold, err.Error()+"; repair that file or its permissions, and the watch goes on")
	}
	return fmt.Errorf("%w: %v", errPinsUnreadable, err)
}

func (w *watcher) tellPin(told *bool, text string) {
	if !*told {
		*told = true
		fmt.Fprintf(w.a.stderr, "vecnet: watch: %s\n", unbidi(flatten(text)))
	}
}

var errPinsReadOnly = errors.New("pins read only")
var errPinsUnreadable = errors.New("saved hub keys cannot be read")

// adoptFollowed accepts a move another vecnet process already made for this
// profile (Decision 6 rewrites every profile on the hub), for n that very notice,
// if the pin is the one this watch last verified and the secret is unchanged. The
// watch then switches hubs; the next verifyConnection proves the new hub against
// the pin before any bearer use. An error means that the files could not be read.
func (w *watcher) adoptFollowed(n *envelope.HubNotice) (bool, error) {
	p, moved, err := w.a.movedByOther(w.name, w.c.secret, w.c.base, w.pin, n, w.pause)
	if moved {
		w.switchHub(p.Hub)
	}
	return moved, err
}

// switchHub points the watch at a followed hub. Names, notices and the hook
// identity are refetched, and the move announced, only after the next
// verified connection.
func (w *watcher) switchHub(hub string) {
	w.c.base = strings.TrimRight(hub, "/")
	w.stopMoveTimer()
	w.move = nil
	w.initialized = false
	w.namesStale = false
	w.announceMove = true
}

func (w *watcher) legacyIdentity(hub string) bool {
	ctx, cancel := context.WithTimeout(w.a.ctx, 2*time.Second)
	defer cancel()
	c := newClient(hub, "")
	req, err := c.newRequest(ctx, http.MethodGet, "/v1/hub/identity", nil, nil)
	if err != nil {
		return false
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusNotFound
}

func (w *watcher) systemLine(kind, text string) {
	data, _ := json.Marshal(map[string]string{"text": text})
	ev := envelope.Event{Type: kind, Data: data}
	switch {
	case w.a.json:
		_ = w.a.emitValue(ev)
	case w.forMonitor:
		line := monitorLine(ev, nil)
		units := utf16LineUnits(line)
		joined, err := w.paceWait(units, false)
		if err != nil {
			return
		}
		before := w.clock()
		if _, err := fmt.Fprintln(w.a.stdout, line); err == nil {
			w.paceNote(joined, before, units)
		}
	default:
		fmt.Fprintln(w.a.stdout, inboxLine(ev, nil))
	}
}

// stoppedLine ends `watch --json` after a terminal answer with one
// client-made watch_stopped Event, data {text, status}: a machine-readable
// "not reconnecting" for supervisors such as the Codex connector, which must
// stop on 401/403/204 (§13.1) instead of respawning the watch. Only the HTTP
// status is carried; hub-supplied code and message text stay on stderr.
func (w *watcher) stoppedLine(err error) {
	var he *hubError
	if !w.a.json || !errors.As(err, &he) {
		return
	}
	data, _ := json.Marshal(map[string]any{"text": fmt.Sprintf("not reconnecting: hub answered HTTP %d", he.Status), "status": he.Status})
	_ = w.a.emitValue(envelope.Event{Type: "watch_stopped", Data: data})
}

func (w *watcher) restarting(h restartHint) {
	// Bound untrusted transport delays to §21.3's 0-60000 ms before
	// converting milliseconds to a duration.
	d := time.Duration(max(int64(0), min(h.RetryAfterMS, int64(time.Minute/time.Millisecond)))) * time.Millisecond
	w.restartUntil = w.clock().Add(d + time.Minute)
	w.restartDelay = d*8/10 + rand.N(d*4/10+1)
}

func (w *watcher) stopMoveTimer() {
	if w.moveTimer != nil {
		w.moveTimer.Stop()
	}
	w.moveTimer, w.moveC = nil, nil
	w.moveDue = time.Time{}
}

func (w *watcher) refreshMoving() {
	notices, err := w.a.activeNotices(w.c)
	if err != nil {
		if errors.Is(err, hubnotice.ErrInvalidNotice) {
			w.systemLine("relocation_unverified", "not following: invalid hub notice")
		}
		return
	}
	var moving *envelope.HubNotice
	for _, n := range notices {
		if n.Kind == "moving" {
			copy := n
			moving = &copy
		}
	}
	own, _ := hubid.NormalizeURL(w.profile.Hub)
	if moving != nil {
		// The move that brought this watch here, still listed by the new hub
		// (its database was copied from the old one), is already done.
		if next, e := hubid.NormalizeURL(moving.NewURL); e == nil && next == own {
			moving = nil
		}
	}
	if moving == nil {
		w.stopMoveTimer()
		w.move = nil
		return
	}
	if w.move != nil && w.move.NoticeID == moving.NoticeID {
		return
	}
	w.stopMoveTimer()
	w.move = moving
	if w.a.getenv("VECNET_NO_FOLLOW") == "1" {
		fmt.Fprintf(w.a.stderr, "hub moving; run `vecnet --net %s profile follow`\n", peerName(w.name))
		return
	}
	if moving.At == "" {
		return
	}
	// A notice this watch cannot follow is printed once (w.move remembers it)
	// and ignored: the hub still serves, and if it does relocate, the 410
	// runs the full follow checks and a refusal then ends the watch (§13.7).
	stored, _ := w.a.effectivePin(w.name, w.profile)
	pin := w.knownKey(own, stored)
	allow := w.profile.AllowInsecureHTTP || w.a.getenv(insecureEnv) == "1"
	if w.heldKey(own, stored) != "" {
		// The key could not be saved, and a follow has to save the new hub.
		w.systemLine("relocation_unverified", relocationLine(moving.NoticeID, moving.NewURL, w.heldPin.why, allow))
		return
	}
	if pin == "" {
		// verifyConnection pins every hub that first use can pin, so an
		// unpinned profile here names an alias or a pre-§21 hub: follow
		// could not pin the old hub either (§21.5 step 2).
		w.systemLine("relocation_unverified", relocationLine(moving.NoticeID, moving.NewURL, "this hub is not pinned", allow))
		return
	}
	if hubid.VerifyNotice(pin, *moving) != nil {
		w.systemLine("relocation_unverified", relocationLine(moving.NoticeID, moving.NewURL, "invalid moving notice signature", allow))
		return
	}
	source, e := hubid.NormalizeURL(moving.Hub)
	if e != nil || source != own {
		if e != nil {
			w.systemLine("relocation_unverified", relocationLine(moving.NoticeID, moving.NewURL, "notice does not describe this hub moving", allow))
			return
		}
		// Signed by the pinned key: the profile names an alias of the hub's
		// public_url (DEPLOY.md), which a follow never accepts. The hint
		// names the URL only after CheckHubURL accepts it.
		shown, ok := printableHub(source, allow)
		if !ok {
			shown = "the hub"
		}
		w.systemLine("relocation_unverified", relocationLine(moving.NoticeID, moving.NewURL, "notice names hub "+shown, allow))
		if ok {
			fmt.Fprintf(w.a.stderr, "vecnet: watch: profile %s uses an alias of %s; run `vecnet --net %s profile repoint %s` to follow its moves\n",
				peerName(w.name), shown, peerName(w.name), shown)
		} else {
			fmt.Fprintf(w.a.stderr, "vecnet: watch: profile %s uses an alias of its hub; run `vecnet --net %s profile repoint` to follow its moves\n",
				peerName(w.name), peerName(w.name))
		}
		return
	}
	at, e := envelope.ParseTime(moving.At)
	if e != nil {
		return
	}
	expiry, e := envelope.ParseTime(moving.ExpiresAt)
	if e != nil || !expiry.After(time.Now()) || moving.ClearedAt != "" {
		return
	}
	w.moveDue = at.Add(moveJitter())
	w.moveTimer = time.NewTimer(max(time.Duration(0), time.Until(w.moveDue)))
	w.moveC = w.moveTimer.C
}

// followNotice follows n (scheduled: its timer fired; otherwise a 410). A
// destination that is not reachable yet (DNS lag on a domain move, a proxy
// 502) is an outage, not a refusal: the line prints once per notice and the
// follow retries with backoff (PROTOCOL §13.1), a scheduled one while the
// watch stays on the current hub. So does a move that a local file kept from
// being saved. Refusals (signature, key, public_url, replay) end the watch.
func (w *watcher) followNotice(n envelope.HubNotice, scheduled bool) error {
	var next string
	var err error
	own, _ := hubid.NormalizeURL(w.profile.Hub)
	records, unread := w.a.savedPins()
	stored, _ := pinFrom(records, w.name, w.profile)
	known := w.knownKey(own, stored)
	switch {
	case unread != nil:
		err = moveUnsaved("the move was not saved: "+unread.Error(), unread)
	case known != stored && hubid.VerifyNotice(known, n) != nil:
		// follow knows only the stored pin, and without one would trust the
		// old hub's key anew.
		err = &relocationError{Code: "relocation_unverified", Reason: "invalid moving notice signature"}
	default:
		next, err = w.a.follow(w.a.ctx, w.name, w.profile, n)
	}
	if err != nil {
		// Another watch or command on this hub may already have followed it
		// for every profile there (Decision 6): adopt that move.
		adopted, adoptErr := w.adoptFollowed(&n)
		if adopted {
			w.followAttempts = 0
			return nil
		}
		undecided := adoptErr != nil && errors.Is(err, errMoveOvertaken)
		if undecided && !heldByOther(adoptErr) {
			return profileChanged(adoptErr)
		}
		if _, _, p, e := w.a.profileSelection(); e == nil && normalizeHub(p.Hub) != normalizeHub(w.c.base) && localFileError(err) && !heldByOther(err) {
			return profileChanged(err) // half followed, and this watch may not write the record
		}
		reason := err.Error()
		var re *relocationError
		if errors.As(err, &re) {
			reason = re.Reason
		}
		later, warned := errMoveUnavailable, &w.followWarned
		if undecided {
			reason = adoptErr.Error()
		}
		if undecided || errors.Is(err, errMoveUnsaved) {
			later, warned = errMoveUnsaved, &w.unsavedWarned
			reason += "; the watch tries again"
		}
		transient := later == errMoveUnsaved || identityAway(err)
		if !transient || *warned != n.NoticeID {
			allow := w.profile.AllowInsecureHTTP || w.a.getenv(insecureEnv) == "1"
			w.systemLine("relocation_unverified", relocationLine(n.NoticeID, n.NewURL, reason, allow))
		}
		if !transient {
			return err
		}
		*warned = n.NoticeID
		copy := n
		if !scheduled {
			if later == errMoveUnsaved {
				w.move = &copy // halfFollowed needs it
			}
			return later
		}
		w.followAttempts++
		w.move = &copy
		w.moveDue = time.Now().Add(w.backoff(w.followAttempts))
		w.moveTimer = time.NewTimer(time.Until(w.moveDue))
		w.moveC = w.moveTimer.C
		return nil
	}
	w.followAttempts = 0
	w.switchHub(next)
	return nil
}

func (w *watcher) followError(err error) (bool, error) {
	var he *hubError
	if !errors.As(err, &he) || he.Status != http.StatusGone || he.Code != "hub_moved" {
		return false, err
	}
	if w.a.getenv("VECNET_NO_FOLLOW") == "1" {
		return true, &relocationError{Code: "relocation_unverified", Reason: fmt.Sprintf("hub moved; run `vecnet --net %s profile follow`", peerName(w.name))}
	}
	n, ok := movedNotice(err)
	if !ok {
		return true, &relocationError{Code: "relocation_unverified", Reason: "hub returned an invalid moving notice"}
	}
	w.stopMoveTimer()
	return true, w.followNotice(n, false)
}

// refreshNames keeps the previous directory if fetching or decoding fails.
// Display names are optional: a directory outage must never end the watch.
func (w *watcher) refreshNames() {
	w.namesStale, w.namesFailed = false, true
	var body struct {
		Peers []struct {
			PeerID string `json:"peer_id"`
			Name   string `json:"name"`
		} `json:"peers"`
	}
	if err := w.c.do(w.a.ctx, http.MethodGet, "/v1/peers", nil, nil, &body); err != nil {
		return
	}
	w.namesFailed = false
	names := make(map[string]string, len(body.Peers))
	for _, p := range body.Peers {
		if p.PeerID != "" {
			names[p.PeerID] = peerName(p.Name)
		}
	}
	w.names = names
	if w.ch.dir != "" {
		if err := w.ch.writeJSON("peers.json", names); err != nil {
			w.a.warn("could not cache peer names: %v", err)
		}
	}
}

// flushNames fetches the directory once for a batch of events that may have
// changed names.
func (w *watcher) flushNames() {
	if w.namesStale {
		w.refreshNames()
	}
}

// changesNames reports whether a directory_updated event can change a display
// name. Most report runtime status, presence fields or avatars.
func changesNames(data json.RawMessage) bool {
	var d struct {
		Change string   `json:"change"`
		Fields []string `json:"fields"`
	}
	return json.Unmarshal(data, &d) != nil || d.Change != "updated" || slices.Contains(d.Fields, "name")
}

// backoff uses the same short restart policy for EOF and transport failures;
// the hub's ordinary retry preface must not make the first attempt slow.
func (w *watcher) backoff(failures int) time.Duration {
	return reconnectDelayFrom(watchMinBackoff, failures)
}

// live records a healthy frame: it ends an outage (unless an acknowledgement
// is still owed) and any restart grace, since the hub is back.
func (w *watcher) live() {
	w.hadLive = true
	w.restartUntil = time.Time{}
	w.reachable()
}

func (w *watcher) reachable() {
	if !w.ackOutage {
		w.outage.live()
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// stream holds one SSE connection until it ends: nil when it closed or
// went silent after opening (reconnect), an error otherwise.
func (w *watcher) stream() error {
	ctx, cancel := context.WithCancel(w.a.ctx)
	defer cancel()
	q := w.a.peerQuery()
	resume := w.connected && w.cursor != ""
	if !resume && w.cursor != "" {
		q.Set("after", w.cursor)
	}
	req, err := w.c.newRequest(ctx, http.MethodGet, "/v1/events", q, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	if resume {
		req.Header.Set("Last-Event-ID", w.cursor)
	}
	// The silence limit covers the wait for headers too: a proxy can hold the
	// request without answering it. The client has no timeout of its own,
	// because that would also cut a live stream.
	headers := time.AfterFunc(watchSilence, cancel)
	resp, err := w.c.send(req)
	headers.Stop()
	if err != nil {
		if ctx.Err() != nil && w.a.ctx.Err() == nil {
			return fmt.Errorf("the hub did not answer the event stream request within %v", watchSilence)
		}
		return err
	}
	defer func() { cancel(); resp.Body.Close() }()
	if resp.StatusCode == http.StatusNoContent {
		return errPeerDisabled
	}
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt != "text/event-stream" {
		return fmt.Errorf("events: unexpected content type %q", resp.Header.Get("Content-Type"))
	}
	w.connected = true

	lines := make(chan string, 64)
	readErr := make(chan error, 1)
	go readLines(ctx, resp.Body, lines, readErr)

	idle := time.NewTimer(watchSilence)
	defer idle.Stop()
	var (
		data      []string
		hasData   bool
		idBuf     = w.cursor
		evType    string
		dataBytes int
	)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-w.moveC:
			return errMoveDue
		case <-idle.C:
			return nil // silence: reconnect
		case line, ok := <-lines:
			if !ok {
				err := <-readErr // all queued lines precede their terminal read error
				if ctx.Err() != nil || errors.Is(err, io.EOF) {
					return nil
				}
				return &netError{err: err}
			}
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(watchSilence)
			if line == "" { // dispatch
				if evType == "hub_restarting" {
					// Transport control (PROTOCOL §21.3): no event,
					// acknowledgement or cursor, and never printed. A
					// retry_after_ms hint is honoured; without one the
					// ordinary reconnect policy applies.
					var h struct {
						RetryAfterMS *int64 `json:"retry_after_ms"`
					}
					if json.Unmarshal([]byte(strings.Join(data, "\n")), &h) == nil && h.RetryAfterMS != nil {
						w.restarting(restartHint{RetryAfterMS: *h.RetryAfterMS})
						return errRestarting
					}
					return nil
				}
				// Empty data (the hub's priming event) only moves the
				// cursor; it is not an event (PROTOCOL §13.1).
				if joined := strings.Join(data, "\n"); hasData && joined != "" {
					if err := w.handle(evType, joined, false); err != nil {
						if errors.Is(err, errDisplayDeferred) && w.deferred != nil {
							w.deferred.resume = idBuf
						}
						return err
					}
				}
				if hasData {
					w.live()
				}
				w.cursor = idBuf
				data, hasData, evType = nil, false, ""
				dataBytes = 0
				if len(lines) == 0 {
					w.flushAck()
					w.flushNames()
				}
				continue
			}
			if strings.HasPrefix(line, ":") {
				w.live()
				continue // comment, e.g. ": hb"
			}
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				evType = value
			case "data":
				dataBytes += len(value) + 1
				if w.sharedDisplay() && dataBytes > maxSSELine {
					return fmt.Errorf("%w: monitor event exceeds size limit", errWatchOutput)
				}
				data, hasData = append(data, value), true
			case "id":
				if !strings.ContainsRune(value, 0) {
					idBuf = value
				}
			case "retry":
				if ms, err := strconv.ParseInt(value, 10, 64); err == nil && ms >= 0 && strings.Trim(value, "0123456789") == "" {
					w.retry = time.Duration(ms) * time.Millisecond
				}
			}
		}
	}
}

// readLines splits r into SSE lines (CR, LF or CRLF terminated) onto out,
// then reports the read error (io.EOF at the end).
func readLines(ctx context.Context, r io.Reader, out chan<- string, errc chan<- error) {
	var terminal error
	defer func() {
		if terminal == nil {
			terminal = ctx.Err()
			if terminal == nil {
				terminal = io.EOF
			}
		}
		errc <- terminal // every exit publishes its result before closing lines
		close(out)
	}()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxSSELine)
	sc.Split(splitSSELines)
	for sc.Scan() {
		select {
		case out <- sc.Text():
		case <-ctx.Done():
			return
		}
	}
	terminal = sc.Err()
}

// splitSSELines is a bufio.SplitFunc for CR, LF and CRLF line ends.
func splitSSELines(data []byte, atEOF bool) (int, []byte, error) {
	i := bytes.IndexAny(data, "\r\n")
	if i < 0 {
		if atEOF && len(data) > 0 {
			return len(data), data, nil
		}
		return 0, nil, nil
	}
	if data[i] == '\n' {
		return i + 1, data[:i], nil
	}
	// CR: swallow a following LF; wait for more input to know.
	if i+1 < len(data) {
		if data[i+1] == '\n' {
			return i + 2, data[:i], nil
		}
		return i + 1, data[:i], nil
	}
	if atEOF {
		return i + 1, data[:i], nil
	}
	return 0, nil, nil
}

// longPoll is the fallback after repeated SSE failures: one long-poll read.
func (w *watcher) longPoll() error {
	body, err := w.poll(watchPollWait)
	if err != nil {
		return err
	}
	w.live()
	w.a.rememberEvents(w.ch, body.Events)
	for _, ev := range body.Events {
		raw, err := json.Marshal(ev)
		if err != nil {
			continue
		}
		if err := w.handleEvent(ev.Type, string(raw), false, true); err != nil {
			return err
		}
		w.cursor = ev.Cursor
	}
	w.flushNames()
	if body.NextCursor != "" {
		w.cursor = body.NextCursor
	}
	if body.HubRestarting != nil {
		w.restarting(*body.HubRestarting)
		return errRestarting
	}
	return nil
}

// snapshotReplayDisplayed records the delivery IDs already in state.Displayed
// before replay() starts. Those pre-existing displays are still replayed on
// watch start (PROTOCOL §13.7), while deliveries newly displayed by a concurrent
// hook while replay() waits in paceWait are skipped.
func (w *watcher) snapshotReplayDisplayed() {
	if w.replaySnapshotted || !w.sharedDisplay() || w.shown == nil || !w.identity.confirmed() {
		return
	}
	ctx, cancel := context.WithTimeout(w.a.ctx, 250*time.Millisecond)
	defer cancel()
	unavailable := func(err error) bool { return unwritable(err) || errors.Is(err, os.ErrNotExist) }
	unlock, err := lockPath(ctx, w.shown.path+".lock")
	if err == nil {
		defer unlock()
	} else if !unavailable(err) {
		return // busy or cancelled: keep replayBefore nil so pre-watch items are never skipped
	}
	raw, err := platform.ReadFile(w.shown.path)
	if errors.Is(err, os.ErrNotExist) {
		w.replayBefore = map[string]struct{}{}
		w.replaySnapshotted = true
		return
	}
	if err != nil {
		return
	}
	var s hookState
	if validateCodexStateJSON(raw) != nil || json.Unmarshal(raw, &s) != nil {
		return
	}
	if err := s.displayScope(*w.identity); err != nil && !errors.Is(err, errStateOtherHub) {
		return
	}
	before := make(map[string]struct{}, len(s.Displayed))
	for _, id := range s.Displayed {
		before[id] = struct{}{}
	}
	w.replayBefore = before
	w.replaySnapshotted = true
}

// replay prints the unacked backlog, replaying deliveries shown before the
// watch started (PROTOCOL §13.7) while skipping any newly displayed by a
// concurrent hook during paced replay waits. Only the subsequent live stream
// skips all shared display proof.
func (w *watcher) replay() error {
	w.snapshotReplayDisplayed()
	for {
		if err := w.a.ctx.Err(); err != nil {
			return err
		}
		body, err := w.poll(0)
		if err != nil {
			return err
		}
		// Before the loop, which can stop partway: every printed id is cached.
		w.a.rememberEvents(w.ch, body.Events)
		for _, ev := range body.Events {
			raw, err := json.Marshal(ev)
			if err != nil {
				return err
			}
			if err := w.handleEvent(ev.Type, string(raw), true, true); err != nil {
				return err
			}
			w.cursor = ev.Cursor
		}
		w.flushNames()
		w.cursor = body.NextCursor
		if body.HubRestarting != nil {
			w.restarting(*body.HubRestarting)
			return errRestarting
		}
		if len(body.Events) == 0 {
			break
		}
	}
	w.replayed = true
	w.replayBefore = nil
	w.connected = false
	return nil
}

// resolveDisplayIdentity asks the hub who the monitor reads as, by the same
// rules as whoami for the hook: the operator, who has no id, gets a reserved
// caller that no peer or principal id can equal. Unlike resolveIdentity it
// never takes the caller from the stored state.
func (w *watcher) resolveDisplayIdentity() hookIdentity {
	id := hookIdentity{Hub: normalizeHub(w.c.base), As: w.a.as, Cred: hookCredential(w.c.secret)}
	ctx, cancel := context.WithTimeout(w.a.ctx, 2*time.Second)
	defer cancel()
	var me struct {
		Kind        string `json:"kind"`
		PeerID      string `json:"peer_id"`
		PrincipalID string `json:"principal_id"`
	}
	if w.c.do(ctx, http.MethodGet, "/v1/peers/me", nil, nil, &me) != nil {
		return id
	}
	switch me.Kind {
	case "operator":
		id.Caller = monitorOperatorCaller
	case "peer":
		if hookID.MatchString(me.PeerID) {
			id.Caller = me.PeerID
		}
	case "principal":
		if hookID.MatchString(me.PrincipalID) {
			id.Caller = me.PrincipalID
		}
	}
	return id
}

// startDisplay takes the identity the current hub confirms; probeState then
// binds the shared state to it.
func (w *watcher) startDisplay() {
	id := w.resolveDisplayIdentity()
	w.identity = &id
	if !w.displayStarted {
		_, stateErr := os.Stat(w.shown.path)
		w.bootstrapDisplay = errors.Is(stateErr, os.ErrNotExist)
		w.displayStarted = true
	}
	w.prepareDisplayPending = true
}

func (w *watcher) prepareDisplayState() {
	if !w.prepareDisplayPending || w.shown == nil {
		return
	}
	ctx, cancel := context.WithTimeout(w.a.ctx, 250*time.Millisecond)
	defer cancel()
	if w.shown.prepareDisplay(ctx, w.identity, w.bootstrapDisplay) == nil {
		w.prepareDisplayPending, w.bootstrapDisplay = false, false
	}
}

// probeState notes whether display proof can be written, before any output
// depends on it, and finishes the preparation of a state that can.
func (w *watcher) probeState() {
	w.stateProbed = w.clock()
	if w.shown == nil {
		if w.stateDenied == nil {
			return // no shared state in this mode
		}
		// Not even the path could be resolved when the watch started.
		path, err := statePath(w.a.getenv, w.name, w.a.as)
		if err != nil {
			return
		}
		w.shown = &stateFile{path: path}
		w.startDisplay()
	}
	w.stateDenied = nil
	if err := w.shown.probe(); unwritable(err) {
		w.stateDenied = err
		return
	}
	w.prepareDisplayState()
}

// displayShared prints a delivery under the state shared with the hook, or
// without a record of it where that state cannot be written.
func (w *watcher) displayShared(deliveryID string, replay bool, display func() error) error {
	// After a repoint the state may already belong to the new hub's watch or
	// hook. The next connection ends this watch; until then it only reads.
	if w.stateDenied != nil && w.clock().Sub(w.stateProbed) >= stateReprobe && (w.identityOff || w.sameProfile()) {
		w.probeState()
	}
	try := func(show func(context.Context) error) error {
		ctx, cancel := context.WithTimeout(w.a.ctx, 250*time.Millisecond)
		defer cancel()
		return show(ctx)
	}
	denied := w.stateDenied
	if denied == nil {
		if w.shown == nil {
			return errDisplayDeferred
		}
		err := try(func(ctx context.Context) error {
			return w.shown.displayFor(ctx, w.identity, deliveryID, replay, display, w.replaceRecord)
		})
		if !errors.Is(err, errDisplayDeferred) || !unwritable(err) {
			return err
		}
		denied = err
	}
	// Told only with a line that is printed: a readable claim or a damaged file
	// holds the delivery back instead, for a reason of its own.
	unrecorded := func() error {
		if err := display(); err != nil {
			return err
		}
		if !w.stateDeniedTold {
			w.stateDeniedTold = true
			fmt.Fprintln(w.a.stderr, unbidi(flatten(fmt.Sprintf("vecnet: watch: the delivery state is not writable (%s), so messages are shown without a record and can be shown again; fix the access to %s to end that",
				strings.TrimPrefix(denied.Error(), errDisplayDeferred.Error()+": "), deniedPath(denied, "the config directory")))))
		}
		return nil
	}
	if w.shown == nil {
		return unrecorded()
	}
	return try(func(ctx context.Context) error {
		return w.shown.displayUnrecorded(ctx, w.identity, deliveryID, replay, unrecorded)
	})
}

// recordWait is how long a watch tries to record a line that it has printed while
// another program has the state file open. The state lock is held meanwhile: no
// other vecnet process could save that file either, only print the line again.
const recordWait = 30 * time.Second

// replaceState is platform.ReplaceIf; tests replace it.
var replaceState = platform.ReplaceIf

// replaceRecord puts the record of a printed line in place. Only the end of the
// watch calls the longer wait off, and then the file may just have become free.
func (w *watcher) replaceRecord(old, new string) error {
	err := replaceState(old, new, platform.BusyLimit, nil)
	if !heldByOther(err) {
		return err
	}
	err = replaceState(old, new, recordWait-platform.BusyLimit, w.a.ctx.Err)
	if stopped := w.a.ctx.Err(); stopped != nil && errors.Is(err, stopped) {
		if err = replaceState(old, new, 0, nil); heldByOther(err) {
			return stopped
		}
	}
	return err
}

// sameProfile reports whether the config still names the hub and credential
// that this watch is connected with.
func (w *watcher) sameProfile() bool {
	_, _, p, err := w.a.profileSelection()
	return err == nil && p.Secret == w.c.secret && normalizeHub(p.Hub) == normalizeHub(w.c.base)
}

func (w *watcher) sharedDisplay() bool {
	return w.forMonitor && !w.a.json && (w.shown != nil || w.identity != nil || w.name != "")
}

// retryDeferred runs without a transport. It never releases ownership and
// always rechecks shared state, so receipt, release and reclaim races serialize
// with the eventual print. A replay that waited must honor subsequent proof.
func (w *watcher) retryDeferred() error {
	d := w.deferred
	if d == nil {
		return errDisplayDeferred
	}
	var told []error
	for delay := watchMinBackoff; ; delay = min(delay*2, 15*time.Second) {
		if !w.pause(delay) {
			return w.a.ctx.Err()
		}
		if !w.moveDue.IsZero() && !time.Now().Before(w.moveDue) {
			return &relocationError{Code: "display_pending_move", Reason: "monitor delivery pending during hub move; re-run the command"}
		}
		if !w.identityOff {
			if err := w.verifyConnection(); err != nil {
				var identityErr *relocationError
				if errors.As(err, &identityErr) {
					return err
				}
				w.attemptFailed(err)
				continue // identity/network uncertainty retains the envelope
			}
			w.reachable()
		}
		if normalizeHub(w.c.base) != d.hub {
			return &relocationError{Code: "profile_changed", Reason: "monitor delivery belongs to the previous hub; re-run the command"}
		}
		if w.identity == nil || w.identity.Caller == "" {
			id := w.resolveDisplayIdentity()
			w.identity = &id
		}
		w.probeState()
		if err := w.handle(d.kind, d.data, false); err != nil {
			if errors.Is(err, errDisplayDeferred) {
				if cause := deferralCause(err); w.a.ctx.Err() == nil && !slices.Contains(told, cause) {
					fmt.Fprintln(w.a.stderr, w.heldBack(d, cause, err))
					told = append(told, cause)
				}
				continue
			}
			if errors.Is(err, errMoveDue) {
				return &relocationError{Code: "display_pending_move", Reason: "monitor delivery pending during hub move; re-run the command"}
			}
			return err
		}
		w.cursor = d.resume
		w.deferred = nil
		w.flushAck()
		return nil
	}
}

// deferralCause sorts a deferral by what ends it, so that each cause is told
// once; errDisplayDeferred stands for any other failure.
func deferralCause(err error) error {
	for _, cause := range []error{errStateClaimed, errStateBusy, errStateUnverified, errStateOtherPeer,
		errStateOtherHub, errStateUnnamed, errStateDamaged, os.ErrNotExist} {
		if errors.Is(err, cause) {
			return cause
		}
	}
	var corrupt *usageError // updateMode's refusal of a file it cannot parse
	if errors.As(err, &corrupt) {
		return errStateDamaged
	}
	return errDisplayDeferred
}

// heldBack is the stderr line for a delivery that a retry could not print: why
// it waits, and what ends the wait.
func (w *watcher) heldBack(d *monitorDeferred, cause, err error) string {
	const moveAway = "move that file to another directory and start the watch again"
	path := "the delivery state"
	if w.shown != nil {
		path = w.shown.path
	}
	var why string
	switch cause {
	case errStateClaimed:
		why = "it is still claimed for Codex and its receipt is not recorded; if it stays claimed, see \"Ownership and recovery\" in docs/connectors/codex.md"
	case errStateBusy:
		why = fmt.Sprintf("another vecnet process holds %s.lock; the watch goes on when that process finishes", path)
	case errStateUnverified:
		why = "the hub could not confirm which peer this profile is; the watch goes on when it does"
	case errStateOtherPeer:
		why = fmt.Sprintf("%s belongs to another peer; if this profile has the right credential, %s", path, moveAway)
	case errStateOtherHub:
		why = fmt.Sprintf("%s was saved for another hub or credential; start the watch again", path)
	case errStateUnnamed:
		why = fmt.Sprintf("%s does not say which hub and peer it belongs to; %s", path, moveAway)
	case errStateDamaged:
		why = fmt.Sprintf("%s cannot be read as vecnet state; %s", damagedStateFile(path), moveAway)
	case os.ErrNotExist:
		why = fmt.Sprintf("%s was removed while the watch ran; start the watch again", path)
	default:
		why = fmt.Sprintf("%s cannot be updated (%s); the watch goes on when it can", path,
			strings.TrimPrefix(err.Error(), errDisplayDeferred.Error()+": "))
	}
	var ev envelope.Event
	_ = json.Unmarshal([]byte(d.data), &ev)
	hint := newHookHint(w.name, w.a.as, w.a.getenv("VECNET_CONFIG"))
	return unbidi(flatten(fmt.Sprintf("vecnet: watch: delivery %s is held back: %s. Until then, read new messages with `%s inbox`.%s",
		hookSafeID(eventFieldsOf(ev).deliveryID), why, hint.cmd, hint.config)))
}

// damagedStateFile is the file to blame when the state at path is refused as
// damaged: the hook binding beside it when that does not parse, else path.
func damagedStateFile(path string) string {
	var b hookBinding
	raw, err := platform.ReadFile(bindingPath(path))
	if err == nil && (validateCodexStateJSON(raw) != nil || json.Unmarshal(raw, &b) != nil) {
		return bindingPath(path)
	}
	return path
}

// wakePriority reports whether a delivery's message priority (wake or
// wake_idle) wakes a one-shot `watch --once` waiter; hold never does, and an
// undecodable payload is treated as not worth waking for.
func wakePriority(data json.RawMessage) bool {
	var d struct {
		Message struct {
			Priority string `json:"priority"`
		} `json:"message"`
	}
	return json.Unmarshal(data, &d) == nil && (d.Message.Priority == "wake" || d.Message.Priority == "wake_idle")
}

// handle prints one event (deduped on delivery_id), caches its message
// thread and queues its cursor for --auto-ack.
func (w *watcher) handle(evType, data string, replay bool) error {
	return w.handleEvent(evType, data, replay, false)
}

// handleEvent is handle for an event whose page may already be in the message
// cache: each update rewrites that whole file.
func (w *watcher) handleEvent(evType, data string, replay, cached bool) error {
	if w.sharedDisplay() && len(data) > maxSSELine {
		return fmt.Errorf("%w: monitor event exceeds size limit", errWatchOutput)
	}
	var ev envelope.Event
	if err := json.Unmarshal([]byte(data), &ev); err != nil {
		fmt.Fprintf(w.a.stderr, "vecnet: watch: undecodable %s event: %v\n", evType, err)
		return nil
	}
	if ev.Type == "" {
		ev.Type = evType
	}
	if err := hubnotice.ValidateEvent(ev, w.a.receivedHTTP(w.c) || w.profile.AllowInsecureHTTP); err != nil {
		return err
	}
	if ev.Type == "hub_notice" {
		var n envelope.HubNoticeEvent
		if json.Unmarshal(ev.Data, &n) == nil && n.Notice.Kind == "moving" {
			w.refreshMoving()
		}
	}
	if ev.Type == "directory_updated" && (w.namesFailed || changesNames(ev.Data)) {
		w.namesStale = true
	}
	if w.namesStale && !w.a.json && (ev.Type == "delivery" || !w.deliveriesOnly) {
		// This line may name a peer that enrolled earlier in the same batch.
		if f := eventFieldsOf(ev); f.sender != "" && f.senderName == "" {
			w.flushNames()
		}
	}
	queueAck := func() {
		if w.autoAck && ev.Cursor != "" {
			w.pendingAck = ev.Cursor
		}
	}
	var monLine string
	var monUnits int
	if w.forMonitor && !w.a.json && (ev.Type == "delivery" || !w.deliveriesOnly) {
		monLine = monitorLine(ev, w.names)
		monUnits = utf16LineUnits(monLine)
	}
	printed := false
	var paceJoined bool
	printEvent := func() error {
		if w.deferred != nil {
			// Not at each retry, but once more here: the first attempt may have
			// met a busy cache.
			w.a.rememberEvents(w.ch, []envelope.Event{ev})
		}
		if w.pacing() {
			if err := w.a.ctx.Err(); err != nil {
				return err
			}
			if paceJoined && !w.canPaceJoin(w.clock(), monUnits) {
				return errPaceRetry
			}
		}
		var line []byte
		switch {
		case w.a.json:
			raw, err := json.Marshal(ev)
			if err != nil {
				return fmt.Errorf("%w: %v", errWatchOutput, err)
			}
			line = append(raw, '\n')
		case w.forMonitor:
			line = []byte(monLine + "\n")
		default:
			line = []byte(inboxLine(ev, w.names) + "\n")
		}
		before := w.clock()
		n, err := w.a.stdout.Write(line)
		if err == nil && n != len(line) {
			err = io.ErrShortWrite
		}
		if err != nil {
			return fmt.Errorf("%w: %v", errWatchOutput, err)
		}
		printed = true
		w.paceNote(paceJoined, before, monUnits)
		return nil
	}
	if ev.Type == "delivery" {
		f := eventFieldsOf(ev)
		if _, seen := w.seen.set[f.deliveryID]; f.deliveryID != "" && seen {
			queueAck() // this watch already successfully handled the delivery
			return nil
		}
		cachedNow := cached
		for {
			// Pace outside the state lock so a concurrent hook never waits on it.
			var err error
			paceJoined, err = w.paceWait(monUnits, true)
			if err != nil {
				return err
			}
			// Before the line, as for a page: a reader can answer it at once, while the
			// record of the line can take long to save.
			if !cachedNow && w.deferred == nil {
				w.a.rememberEvents(w.ch, []envelope.Event{ev})
				cachedNow = true
			}
			if w.pacing() && paceJoined && !w.canPaceJoin(w.clock(), monUnits) {
				continue
			}
			if w.sharedDisplay() && f.deliveryID != "" {
				replayDelivery := replay
				if replayDelivery && w.replayBefore != nil {
					_, replayDelivery = w.replayBefore[f.deliveryID]
				}
				err = w.displayShared(f.deliveryID, replayDelivery, printEvent)
				if errors.Is(err, errPaceRetry) {
					continue
				}
				if err != nil {
					if errors.Is(err, errDisplayDeferred) && w.deferred == nil {
						w.deferred = &monitorDeferred{kind: evType, data: data,
							after: w.cursor, resume: ev.Cursor, hub: normalizeHub(w.c.base)}
					}
					return err
				}
			} else {
				err = printEvent()
				if errors.Is(err, errPaceRetry) {
					continue
				}
				if err != nil {
					return err
				}
			}
			break
		}
		if f.deliveryID != "" {
			w.seen.add(f.deliveryID)
		}
		if w.once && printed && wakePriority(ev.Data) {
			// The first printed wake delivery ends a one-shot waiter. One that
			// another consumer displayed was not printed here and does not.
			return errOnceDone
		}
	} else if !w.deliveriesOnly {
		for {
			var err error
			paceJoined, err = w.paceWait(monUnits, true)
			if err != nil {
				return err
			}
			err = printEvent()
			if errors.Is(err, errPaceRetry) {
				continue
			}
			if err != nil {
				return err
			}
			break
		}
	}
	queueAck()
	return nil
}

// Claude Code's Monitor joins lines printed within 200 ms into one notification,
// cuts that at 3,000 UTF-16 code units, and drops notifications past a burst of
// about 10 refilled at one per 2 s. 2.05 s leaves headroom above 2 s for timer
// jitter and Windows's ~15.6 ms clock ticks.
const (
	monitorBatchUnits = 2900
	monitorBatchJoin  = 150 * time.Millisecond
	monitorBatchEvery = 2050 * time.Millisecond
)

// utf16LineUnits is the UTF-16 code unit length of line plus its trailing
// newline, matching how Claude Code's Monitor counts notification size.
func utf16LineUnits(line string) int {
	units := 1
	for _, r := range line {
		units++
		if r >= 0x10000 {
			units++
		}
	}
	return units
}

// pacing reports whether this watch paces stdout lines for Claude Code's Monitor.
// One-shot waiters (--once) and non-Monitor modes keep immediate output.
func (w *watcher) pacing() bool {
	return w.forMonitor && !w.a.json && !w.once
}

// canPaceJoin reports whether a line of units UTF-16 code units may join the
// currently open Monitor batch at now. Checking rem <= monitorBatchJoin also
// rejects joining across a backward clock step.
func (w *watcher) canPaceJoin(now time.Time, units int) bool {
	if w.paceJoinUntil.IsZero() || w.paceUnits+units > monitorBatchUnits {
		return false
	}
	rem := w.paceJoinUntil.Sub(now)
	return rem > 0 && rem <= monitorBatchJoin
}

// paceWaitDuration returns how long to wait from now until w.paceNextAt,
// capping waits to two periods if the clock was set backwards.
func (w *watcher) paceWaitDuration(now time.Time) time.Duration {
	wait := w.paceNextAt.Sub(now)
	if wait > 2*monitorBatchEvery {
		w.paceJoinUntil = time.Time{}
		wait = 2 * monitorBatchEvery
		w.paceNextAt = now.Add(wait)
	}
	return wait
}

// paceAborted reports whether context cancellation or (when honorMove is true)
// a due hub move stops a paced line from going out. Context cancellation takes
// precedence so a due move is not consumed after Ctrl-C. Callers that cannot
// propagate errMoveDue (systemLine) pass honorMove=false so the loop owning
// w.moveC still receives the one-shot timer signal.
func (w *watcher) paceAborted(honorMove bool) error {
	if err := w.a.ctx.Err(); err != nil {
		return err
	}
	if honorMove {
		select {
		case <-w.moveC:
			return errMoveDue
		default:
		}
	}
	return nil
}

// paceWait waits outside any state lock until printing a line of units UTF-16
// code units fits within Claude Code's Monitor batching and rate limits. It
// reports whether the line is joining the open batch (true) or beginning a
// new batch (false).
func (w *watcher) paceWait(units int, honorMove bool) (bool, error) {
	if !w.pacing() {
		return false, nil
	}
	if err := w.paceAborted(honorMove); err != nil {
		return false, err
	}
	if w.paceNextAt.IsZero() {
		return false, nil
	}
	now := w.clock()
	if w.canPaceJoin(now, units) {
		return true, nil
	}
	wait := w.paceWaitDuration(now)
	if wait <= 0 {
		return false, nil
	}
	// Ack already-printed batches before blocking; the current event is not
	// queued yet, so nothing is acknowledged before it is printed.
	if w.pendingAck != "" && w.c != nil {
		w.flushAck()
		if err := w.paceAborted(honorMove); err != nil {
			return false, err
		}
		now = w.clock()
		wait = w.paceWaitDuration(now)
		if wait <= 0 {
			return false, nil
		}
	}
	if w.sleep != nil {
		if !w.sleep(w.a.ctx, wait) {
			if err := w.a.ctx.Err(); err != nil {
				return false, err
			}
			return false, context.Canceled
		}
		if err := w.paceAborted(honorMove); err != nil {
			return false, err
		}
		return false, nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	if honorMove {
		select {
		case <-w.a.ctx.Done():
			return false, w.a.ctx.Err()
		case <-w.moveC:
			return false, errMoveDue
		case <-timer.C:
		}
	} else {
		select {
		case <-w.a.ctx.Done():
			return false, w.a.ctx.Err()
		case <-timer.C:
		}
	}
	if err := w.paceAborted(honorMove); err != nil {
		return false, err
	}
	return false, nil
}

// paceNote records a Monitor line that was actually written to stdout.
// before is the clock reading taken immediately before stdout.Write.
func (w *watcher) paceNote(joined bool, before time.Time, units int) {
	if !w.pacing() {
		return
	}
	after := w.clock()
	if !joined {
		w.paceUnits = units
		w.paceNextAt = after.Add(monitorBatchEvery)
		joinUntil := before.Add(monitorBatchJoin)
		if after.Before(before) || !after.Before(joinUntil) {
			w.paceJoinUntil = time.Time{}
		} else {
			w.paceJoinUntil = joinUntil
		}
		return
	}
	w.paceUnits += units
	rem := w.paceJoinUntil.Sub(after)
	if !w.paceJoinUntil.IsZero() && rem > 0 && rem <= monitorBatchJoin {
		// Keep the join window anchored to the batch's start while advancing
		// paceNextAt so a debounce Monitor still sees a full period after this line.
		if next := after.Add(monitorBatchEvery); next.After(w.paceNextAt) {
			w.paceNextAt = next
		}
		return
	}
	// The write ended past the join window, so the Monitor may have emitted a
	// separate notification for this line: close the batch and add one period.
	w.paceJoinUntil = time.Time{}
	next := w.paceNextAt.Add(monitorBatchEvery)
	if afterNext := after.Add(monitorBatchEvery); afterNext.After(next) {
		next = afterNext
	}
	if maxNext := after.Add(2 * monitorBatchEvery); next.After(maxNext) {
		next = maxNext
	}
	w.paceNextAt = next
}

// flushAck acks the newest handled cursor (one ack per batch).
func (w *watcher) flushAck() {
	if w.pendingAck == "" {
		return
	}
	cur := w.pendingAck
	if err := w.a.ack(w.c, cur); err != nil {
		if w.a.ctx.Err() == nil {
			var network *netError
			var hub *hubError
			if errors.As(err, &network) || (errors.As(err, &hub) && (hub.Status == 502 || hub.Status == 503 || hub.Status == 504)) {
				w.ackOutage = true
				w.outage.failed(fmt.Sprintf("ack %s: %v", cur, err))
			} else {
				fmt.Fprintf(w.a.stderr, "vecnet: watch: ack %s: %v\n", cur, err)
			}
		}
		return
	}
	w.pendingAck = ""
	if w.ackOutage {
		w.ackOutage = false
		// Ack success alone cannot establish recovery while the stream is
		// still unavailable. Conversely, live frames must not announce a
		// recovery followed by another outage while this ack remains owed.
		if w.hadLive {
			w.outage.live()
		}
	}
}

// dedupe remembers the last n delivery ids.
type dedupe struct {
	ring []string
	next int
	set  map[string]struct{}
}

func newDedupe(n int) *dedupe {
	return &dedupe{ring: make([]string, n), set: make(map[string]struct{}, n)}
}

// add reports whether id is new, remembering it.
func (d *dedupe) add(id string) bool {
	if _, ok := d.set[id]; ok {
		return false
	}
	if old := d.ring[d.next]; old != "" {
		delete(d.set, old)
	}
	d.ring[d.next] = id
	d.next = (d.next + 1) % len(d.ring)
	d.set[id] = struct{}{}
	return true
}

// poll also lets a scheduled move interrupt a fallback's held request.
func (w *watcher) poll(wait int) (pollBody, error) {
	worker := *w.a
	if !w.moveDue.IsZero() {
		ctx, cancel := context.WithDeadline(w.a.ctx, w.moveDue)
		defer cancel()
		worker.ctx = ctx
	}
	body, err := worker.poll(w.c, w.cursor, wait, 0)
	if err != nil && !w.moveDue.IsZero() && !time.Now().Before(w.moveDue) {
		return body, errMoveDue
	}
	return body, err
}

type restartHint struct {
	RetryAfterMS int64 `json:"retry_after_ms"`
}
