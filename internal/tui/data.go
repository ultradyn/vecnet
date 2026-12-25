package tui

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/XertroV/vecnet/internal/blobwire"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hubnotice"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/opclient"
)

// Data is the last snapshot of everything the hub showed this client. A failed
// load keeps the old value and records the error under its resource key.
type Data struct {
	Inbox   opapi.Inbox
	Threads opapi.ThreadPage
	// Mine is GET /v1/admin/threads?archived=false&participant=<me> (Your
	// Threads). Others is the same list with exclude_participant=<me> (Other
	// Threads). ThreadsKnown is set only after a successful unfiltered page,
	// and that page is a fallback only once the operator's identity is known.
	// The dashboard keeps Threads, which holds archived threads too.
	Mine, Others                         opapi.ThreadPage
	MineKnown, OthersKnown, ThreadsKnown bool
	Peers                                []opapi.PeerRow
	Subs                                 []opapi.Subscription
	Cuts                                 opapi.LoopCuts
	Health                               opapi.DeliveryHealth
	Audit                                opapi.AuditPage
	Counters                             map[string]int
	Notices                              []envelope.HubNotice // the hub's active notices, oldest first
	// Prefs is the last successful preferences snapshot. PrefsKnown is set
	// once a GET has been applied. PrefsNote explains a 404 or 403, which the
	// preferences screen shows as unavailable rather than as a failed load.
	Prefs      opapi.Preferences
	PrefsKnown bool
	PrefsNote  string
	Thread     map[string]*ThreadState
	Events     []envelope.Event // newest 200, oldest first, for the raw log
	Errs       map[string]error
}

// ThreadState is one opened thread.
type ThreadState struct {
	BlobStates map[string]blobwire.State
	Detail     opapi.ThreadDetail
	Messages   []envelope.Message
	Matrix     opapi.Matrix
	Loading    bool

	// rewind is one past the oldest message to fetch again, because its
	// reactions changed (0: none). A load takes it into taken when it starts,
	// so what a newer event sets is left for the next load, and gives it back
	// if it fails.
	rewind, taken int
	// unheld holds the messages whose reactions changed before they were held.
	// The load running at that moment may bring one as it was, and then has it
	// fetched again. A load that starts later reads it as it is.
	unheld map[string]bool
	// more is set while the hub has messages after the last load's: it stopped
	// at maxPages, and the load that goes on from there has not finished.
	more bool
	// fresh holds the messages whose receipts were fetched since the last
	// change that did not say whose receipts it touched. Such a change
	// replaces the map, so a load from before it cannot call its rows fresh.
	fresh map[string]bool
	// ask holds the messages whose receipts the next load must fetch. A load
	// takes it into asked when it starts, and gives it back if it fails.
	ask, asked map[string]bool
}

// TagAll asks Reload for every resource and the current thread. Another opened
// thread is loaded again when it is next opened. The other tags are resource
// keys: opapi.Tags' "inbox", "threads", "peers", "notices" and "thread:<id>",
// and the untagged "subs", "cuts", "health", "audit" and "counters".
const TagAll = "all"

const (
	threadPrefix = "thread:"
	// blobsPrefix keys the refresh of a held thread's attachment states. No
	// event waits for it: it is one request per hosted attachment.
	blobsPrefix = "blobs:"
	blobWorkers = 8
	// rowsPrefix is a tag, not a key: the thread's load, for the receipts in
	// ask, where thread:<id> also counts every other row as stale.
	rowsPrefix = "rows:"
	maxEvents  = 200
	pageLimit  = 200 // the hub's cap on limit
	auditLimit = 50
	// maxPages bounds one thread load, so a long history shows as it comes in.
	// Another load goes on from there at once.
	maxPages = 10
	// slowEvery refreshes what no event invalidates, and retries failed loads.
	slowEvery = time.Minute
	quitGrace = 100 * time.Millisecond
)

var (
	allKeys = []string{"inbox", "threads", "peers", "subs", "cuts", "health", "audit", "counters", "notices"}
	// The inbox is event-tagged, but its snapshot also carries the hub's
	// clock: a minute's reload keeps HubNow right across a quiet spell in
	// which this client's clock steps (Review Focus 3).
	slowKeys = []string{"inbox", "subs", "cuts", "health", "audit", "counters"}
)

type (
	tickMsg   struct{}
	reloadMsg struct{ tags []string }
	// loadMsg is one finished load. apply runs on the program's goroutine. at
	// is the client's clock when the response arrived.
	loadMsg struct {
		key, hubNow string
		at          time.Time
		err         error
		apply       func(*Model)
	}
	tailStatusMsg struct{ status string }
	tailBatchMsg  struct {
		batch opclient.Batch
		ack   chan<- error
	}
	tailAckMsg  struct{}
	tailDoneMsg struct{ err error }
)

// waiter is one tail batch waiting for its loads, so its cursor is acked only
// after the views have seen what it announced.
type waiter struct {
	pending map[string]bool
	ack     chan<- error
	err     error
}

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return tickMsg{} })
}

// Reload loads the resources for tags, then updates Data. Tags for one resource
// fold together: a request made while its load runs becomes one more load after
// it, however many there were. An unopened thread's tag loads nothing.
func (m *Model) Reload(tags ...string) tea.Cmd {
	if len(tags) == 0 {
		return nil
	}
	return func() tea.Msg { return reloadMsg{tags: tags} }
}

// upToDate reports whether an opened thread holds everything the hub has told
// this client of: its last load landed, no other is running, and the tail is
// live. The read mark waits for this: it says that the newest message was shown.
func (m *Model) upToDate(id string) bool {
	key := threadPrefix + id
	st := m.Data.Thread[id]
	return m.Conn == ConnLive && st != nil && !st.more && !m.inflight[key] && m.Data.Errs[key] == nil
}

// firstLoading reports whether the first load is still open.
func (m *Model) firstLoading() bool { return len(m.first) > 0 }

// stopped reports whether the hub has refused this client for good.
func (m *Model) stopped() bool {
	return m.Conn == ConnRejected || m.Conn == ConnDisabled || m.Conn == ConnMoved
}

// restartHow is what the operator has to do about a stopped client. It is short
// because it has to fit an 80-column row with the profile's name in it.
func (m *Model) restartHow() string {
	if m.Conn == ConnMoved {
		return "`vecnet --net " + m.Profile + " profile follow`, then restart"
	}
	return "restart with a valid profile"
}

// expand turns tags into resource keys, without duplicates.
func (m *Model) expand(tags []string) []string {
	keys := []string{}
	add := func(key string) {
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	for _, tag := range tags {
		switch {
		case tag == TagAll:
			for _, key := range allKeys {
				add(key)
			}
			if m.Data.Inbox.Me.PeerID != "" {
				add("mine")
				add("other")
			}
			if m.Data.Thread[m.CurrentThread] != nil {
				add(threadPrefix + m.CurrentThread)
			}
		case strings.HasPrefix(tag, threadPrefix):
			if m.Data.Thread[strings.TrimPrefix(tag, threadPrefix)] != nil {
				add(tag)
			}
		case strings.HasPrefix(tag, rowsPrefix):
			if id := strings.TrimPrefix(tag, rowsPrefix); m.Data.Thread[id] != nil {
				add(threadPrefix + id)
			}
		default:
			add(tag)
			// Your Threads and Other Threads ride with the unfiltered page once
			// the inbox has named the operator. Before that, the inbox load
			// starts them once.
			if tag == "threads" && m.Data.Inbox.Me.PeerID != "" {
				add("mine")
				add("other")
			}
		}
	}
	return keys
}

func (m *Model) startLoads(tags []string, ack chan<- error) tea.Cmd {
	keys := m.expand(tags)
	for _, tag := range tags {
		if tag == TagAll {
			tag = threadPrefix + m.CurrentThread
		}
		if id, ok := strings.CutPrefix(tag, threadPrefix); ok && m.Data.Thread[id] != nil {
			m.Data.Thread[id].fresh = nil
		}
	}
	if m.stopped() {
		// A stop can land before the first reload runs; the suppressed keys
		// will never load, so the first load must not wait on them, nor a
		// thread say it is loading. A load still running says so itself.
		for _, key := range keys {
			delete(m.first, key)
			if id, ok := strings.CutPrefix(key, threadPrefix); ok && !m.inflight[key] {
				m.Data.Thread[id].Loading = false
			}
		}
		keys = nil
	}
	var cmds []tea.Cmd
	pending := map[string]bool{}
	for _, key := range keys {
		if m.inflight[key] {
			pending[key], m.dirty[key] = true, true
			continue
		}
		cmd := m.fetch(key)
		if cmd == nil {
			continue
		}
		pending[key], m.inflight[key] = true, true
		cmds = append(cmds, cmd)
	}
	if ack != nil {
		if len(pending) == 0 {
			ack <- nil
		} else {
			m.waiters = append(m.waiters, &waiter{pending: pending, ack: ack})
		}
	}
	return tea.Batch(cmds...)
}

// receivedHubError exposes checked recovery fields while keeping the original
// typed chain for classification. Callers must never unwrap for presentation.
type receivedHubError struct {
	checked *opclient.Error
	cause   error
}

func (e *receivedHubError) Error() string { return e.checked.Error() }
func (e *receivedHubError) Unwrap() error { return e.cause }
func (e *receivedHubError) As(target any) bool {
	p, ok := target.(**opclient.Error)
	if ok {
		*p = e.checked
	}
	return ok
}

// onLoad applies a finished load, runs the one load folded behind it if there
// is one, and otherwise settles whatever waits on this key.
func (m *Model) onLoad(msg loadMsg) tea.Cmd {
	var received *opclient.Error
	if errors.As(msg.err, &received) && received.Status == http.StatusGone && received.Code == "hub_moved" {
		checked := *received
		checked.Message, checked.Details = hubnotice.ProjectRelocation(received.Details, true)
		// A prior admission boundary may already have omitted rejected fields.
		// Preserve only its fixed refusal marker; never forward supplied prose.
		if received.Message == "invalid hub relocation" {
			checked.Message = "invalid hub relocation"
		}
		msg.err = &receivedHubError{checked: &checked, cause: msg.err}
	}
	delete(m.inflight, msg.key)
	heard := m.heard
	if msg.err == nil {
		delete(m.Data.Errs, msg.key)
		msg.apply(m)
		m.noteHubNow(msg.hubNow, msg.at)
	} else {
		m.Data.Errs[msg.key] = msg.err
		if id, ok := strings.CutPrefix(msg.key, threadPrefix); ok && m.Data.Thread[id] != nil {
			st := m.Data.Thread[id]
			st.Loading = false
			st.rewindFrom(st.taken)
			st.askRows(slices.Collect(maps.Keys(st.asked))...)
		}
	}
	first := m.first[msg.key]
	delete(m.first, msg.key)
	switch {
	case isStatus(msg.err, 401):
		m.reject(msg.err)
	case first && isStatus(msg.err, 403):
		return m.notOperator()
	case first && m.Conn == ConnLive && replayable(msg.err):
		// Too late for the retry that going live starts (onTailStatus).
		m.dirty[msg.key] = true
	case msg.err != nil && msg.key != "prefs" && m.Conn == ConnLive && !errors.Is(msg.err, context.Canceled):
		m.Toast("reload "+msg.key+": "+msg.err.Error(), true)
	}
	var again tea.Cmd
	if m.dirty[msg.key] && !m.stopped() {
		again = m.fetch(msg.key)
	}
	delete(m.dirty, msg.key)
	if again != nil {
		m.inflight[msg.key] = true
	} else {
		m.settle(msg.key, msg.err)
	}
	// The first inbox names the operator after the opening thread page was
	// already requested. One participant-page load follows it. Later thread
	// reloads include those pages themselves.
	var follow tea.Cmd
	if msg.key == "inbox" && msg.err == nil && m.Data.Inbox.Me.PeerID != "" && !m.Data.MineKnown && !m.inflight["mine"] && !m.stopped() {
		follow = m.Reload("mine", "other")
	}
	if m.heard != heard {
		// This inbox stood in for events (Model.heard). A log that was read
		// before it may be missing a reaction that it lists.
		for id := range m.Data.Thread {
			m.rewindAll(id)
		}
		follow = tea.Batch(follow, m.startLoads([]string{threadPrefix + m.CurrentThread}, nil))
	}
	return tea.Batch(again, follow, m.broadcast(Loaded{Key: msg.key, Err: msg.err}))
}

// Loaded reaches every screen after a resource's Data changed or failed.
type Loaded struct {
	Key string
	Err error
}

func (m *Model) settle(key string, err error) {
	kept := m.waiters[:0]
	for _, w := range m.waiters {
		if w.pending[key] {
			delete(w.pending, key)
			if w.err == nil && replayable(err) {
				w.err = err
			}
			if len(w.pending) == 0 {
				w.ack <- w.err
				continue
			}
		}
		kept = append(kept, w)
	}
	m.waiters = kept
}

// replayable reports whether a failed load should keep the tail's cursor: the
// next attempt may succeed. A refusal such as 404 never will, and replaying it
// would wedge the tail, so it stays in Data.Errs and the cursor moves on. 401
// and 403 return to the tail too, which stops on them.
func replayable(err error) bool {
	if err == nil {
		return false
	}
	var e *opclient.Error
	if errors.As(err, &e) {
		return e.Status >= 500 || e.Status == 429 || e.Status == 401 || e.Status == 403
	}
	return true
}

func isStatus(err error, status int) bool {
	var e *opclient.Error
	switch {
	case errors.As(err, &e):
		return e.Status == status
	case status == 401:
		return errors.Is(err, opclient.ErrUnauthorized)
	case status == 403:
		return errors.Is(err, opclient.ErrForbidden)
	}
	return false
}

// reject stops all traffic: a rejected credential gets no retries, and the last
// data stays on screen.
func (m *Model) reject(err error) {
	m.Conn = ConnRejected
	m.halt(err)
}

// halt ends the tail and releases its handler with err.
func (m *Model) halt(err error) {
	for _, w := range m.waiters {
		w.ack <- err
	}
	m.waiters = nil
	clear(m.dirty)
	m.stopTail()
}

// notOperator ends the program with the profile error. On a fast hub this can
// land inside the first frame, before Bubble Tea has flushed its terminal
// queries; exiting then would leave the replies on the operator's shell prompt,
// so it gives them quitGrace to come back.
func (m *Model) notOperator() tea.Cmd {
	m.fatal = notOperatorError{profile: m.Profile}
	m.cancel()
	return tea.Tick(quitGrace, func(time.Time) tea.Msg { return tea.Quit() })
}

// onTick expires the toast and refreshes what no event invalidates.
func (m *Model) onTick() tea.Cmd {
	now := m.Now()
	if m.toast.text != "" && !now.Before(m.toast.until) {
		m.toast = toast{}
		// Another toast during a long command must not lose its progress line.
		if m.progress != "" && m.inflight[retryKey] {
			m.toast = toast{text: m.progress, until: now.Add(retryShown)}
		}
	}
	cmds := []tea.Cmd{tick()}
	if now.Sub(m.lastSlow) >= m.slowEvery && m.Conn == ConnLive {
		m.lastSlow = now
		tags := append(slices.Clone(slowKeys), blobsPrefix+m.CurrentThread)
		for key := range m.Data.Errs {
			tags = append(tags, key)
		}
		cmds = append(cmds, m.Reload(tags...))
	}
	return tea.Batch(cmds...)
}

// fetch is the command for one resource key, nil for a key that names nothing.
func (m *Model) fetch(key string) tea.Cmd {
	api, ctx, now := m.API, m.ctx, m.Now
	switch key {
	case "inbox":
		gaps := m.gaps
		return func() tea.Msg {
			v, err := api.Inbox(ctx, opapi.InboxQuery{Limit: pageLimit})
			return loadMsg{key: key, err: err, hubNow: v.Now, at: now(), apply: func(m *Model) {
				m.Data.Inbox = v
				if gaps == m.gaps && gaps != m.heardGaps {
					m.heardGaps = gaps
					if len(v.Deliveries) > 0 { // newest first
						m.heard = max(m.heard, v.Deliveries[0].DeliveryID)
					}
				}
				for _, st := range m.Data.Thread {
					if st.BlobStates == nil {
						st.BlobStates = map[string]blobwire.State{}
					}
					for id, state := range v.BlobStates {
						st.BlobStates[id] = state
					}
				}
			}}
		}
	case "threads":
		return func() tea.Msg {
			v, err := api.Threads(ctx, opapi.ThreadQuery{Limit: pageLimit})
			return loadMsg{key: key, err: err, apply: func(m *Model) {
				m.Data.Threads = v
				m.Data.ThreadsKnown = true
			}}
		}
	case "mine":
		me := m.Data.Inbox.Me.PeerID
		if me == "" {
			return nil
		}
		return func() tea.Msg {
			v, err := api.Threads(ctx, opapi.ThreadQuery{Archived: new(bool), Participant: me, Limit: pageLimit})
			return loadMsg{key: key, err: err, apply: func(m *Model) {
				m.Data.Mine = v
				m.Data.MineKnown = true
			}}
		}
	case "other":
		me := m.Data.Inbox.Me.PeerID
		if me == "" {
			return nil
		}
		limit := m.OtherLimit
		if limit <= 0 {
			limit = otherPage
		}
		return func() tea.Msg {
			v, err := api.Threads(ctx, opapi.ThreadQuery{Archived: new(bool), ExcludeParticipant: me, Limit: limit})
			return loadMsg{key: key, err: err, apply: func(m *Model) {
				m.Data.Others = v
				m.Data.OthersKnown = true
			}}
		}
	case "peers":
		return func() tea.Msg {
			v, err := api.Peers(ctx)
			return loadMsg{key: key, err: err, apply: func(m *Model) { m.Data.Peers = v }}
		}
	case "subs":
		return func() tea.Msg {
			v, err := api.Subscriptions(ctx)
			return loadMsg{key: key, err: err, apply: func(m *Model) { m.Data.Subs = v }}
		}
	case "cuts":
		return func() tea.Msg {
			v, err := api.LoopCuts(ctx, 24)
			return loadMsg{key: key, err: err, apply: func(m *Model) { m.Data.Cuts = v }}
		}
	case "health":
		return func() tea.Msg {
			v, err := api.DeliveryHealth(ctx)
			return loadMsg{key: key, err: err, apply: func(m *Model) { m.Data.Health = v }}
		}
	case "audit":
		return func() tea.Msg {
			v, err := api.Audit(ctx, auditLimit, "")
			return loadMsg{key: key, err: err, apply: func(m *Model) { m.Data.Audit = v }}
		}
	case "counters":
		return func() tea.Msg {
			v, err := api.Counters(ctx)
			return loadMsg{key: key, err: err, apply: func(m *Model) { m.Data.Counters = v }}
		}
	case "notices":
		return func() tea.Msg {
			v, err := api.Notices(ctx)
			// Non-HTTP APIs must meet the same URL contract as opclient.
			if err == nil {
				for _, n := range v {
					if err = hubnotice.ValidateNotice(n, true); err != nil {
						break
					}
				}
			}
			// A hub from before notices has none to show; that is not an error.
			if isStatus(err, 404) {
				v, err = nil, nil
			}
			return loadMsg{key: key, err: err, apply: func(m *Model) { m.Data.Notices = v }}
		}
	case "prefs":
		return func() tea.Msg {
			v, err := api.Preferences(ctx)
			// Forbidden and older hubs have no preferences view to edit. Say so
			// without a reload error, and do not PATCH.
			switch {
			case isStatus(err, 404):
				return loadMsg{key: key, apply: func(m *Model) {
					m.Data.Prefs = opapi.Preferences{}
					m.Data.PrefsKnown = true
					m.Data.PrefsNote = "This hub has no preferences API."
				}}
			case isStatus(err, 403):
				return loadMsg{key: key, apply: func(m *Model) {
					m.Data.Prefs = opapi.Preferences{}
					m.Data.PrefsKnown = true
					m.Data.PrefsNote = "This credential cannot read preferences."
				}}
			}
			return loadMsg{key: key, err: err, apply: func(m *Model) {
				m.Data.Prefs = v
				m.Data.PrefsKnown = true
				m.Data.PrefsNote = ""
			}}
		}
	}
	if id, ok := strings.CutPrefix(key, threadPrefix); ok {
		return m.fetchThread(key, id)
	}
	if id, ok := strings.CutPrefix(key, blobsPrefix); ok {
		return m.fetchBlobs(key, id)
	}
	return nil
}

// fetchBlobs asks again for the state of a held thread's hosted attachments,
// blobWorkers at a time. A purged one is final. It is nil when none is left.
func (m *Model) fetchBlobs(key, id string) tea.Cmd {
	st := m.Data.Thread[id]
	if st == nil {
		return nil
	}
	type ref struct {
		id, sha string
		was     blobwire.State
	}
	var refs []ref
	seen := map[string]bool{}
	for _, msg := range st.Messages {
		for _, att := range msg.Attachments {
			was := st.BlobStates[att.BlobID]
			if att.BlobID == "" || seen[att.BlobID] || was.State == "purged" {
				continue
			}
			seen[att.BlobID] = true
			refs = append(refs, ref{id: att.BlobID, sha: att.SHA256, was: was})
		}
	}
	if len(refs) == 0 {
		return nil
	}
	api, ctx := m.API, m.ctx
	return func() tea.Msg {
		states := make([]blobwire.State, len(refs))
		next := make(chan int)
		var wg sync.WaitGroup
		for range min(blobWorkers, len(refs)) {
			wg.Go(func() {
				for i := range next {
					state, err := api.BlobStatus(ctx, refs[i].sha, refs[i].id)
					if err != nil {
						// One status blip must not drop the others, nor what
						// is known of this one.
						state = refs[i].was
						if state.State == "" {
							state.State = "unknown"
						}
					}
					states[i] = state
				}
			})
		}
		for i := range refs {
			next <- i
		}
		close(next)
		wg.Wait()
		return loadMsg{key: key, apply: func(m *Model) {
			st := m.Data.Thread[id]
			if st.BlobStates == nil {
				st.BlobStates = map[string]blobwire.State{}
			}
			for i, ref := range refs {
				// An event or another load may have brought a newer state.
				if st.BlobStates[ref.id] == ref.was {
					st.BlobStates[ref.id] = states[i]
				}
			}
		}}
	}
}

// fetchThread loads a thread in one step, so a screen never sees its detail,
// messages and matrix from different moments. Messages continue after the last
// one held. Receipts change old rows, so besides the new messages' rows it
// fetches those asked for and the stale ones on screen; the rest wait until
// they are shown (loadShownRows). Calling it starts the load: it takes what the
// thread has waiting.
func (m *Model) fetchThread(key, id string) tea.Cmd {
	st := m.Data.Thread[id]
	if st == nil {
		return nil
	}
	// A held message's reactions change in place (PROTOCOL §17.3), so a load
	// after a reaction event goes back to that message.
	from := len(st.Messages)
	if st.rewind > 0 {
		from = st.rewind - 1
	}
	st.taken, st.rewind, st.unheld = st.rewind, 0, nil
	st.asked, st.ask = st.ask, nil
	if st.fresh == nil {
		st.fresh = map[string]bool{}
	}
	fresh, ids, want := st.fresh, make([]string, len(st.Messages)), map[string]bool{}
	for id := range st.asked {
		want[id] = true
	}
	shownFrom, shownTo := m.shownRows(id)
	for i, msg := range st.Messages {
		ids[i] = msg.MessageID
		if i >= shownFrom && i <= shownTo && !fresh[msg.MessageID] {
			want[msg.MessageID] = true
		}
	}
	after := ""
	if from > 0 {
		after = st.Messages[from-1].MessageID
	}
	api, ctx, now := m.API, m.ctx, m.Now
	return func() tea.Msg {
		detail, err := api.Thread(ctx, id)
		if err != nil {
			return loadMsg{key: key, err: err}
		}
		states := map[string]blobwire.State{}
		var messages []envelope.Message
		cursor, more := after, true
		for page := 0; more && page < maxPages; page++ {
			h, err := api.History(ctx, id, cursor, pageLimit)
			if err != nil {
				return loadMsg{key: key, err: err}
			}
			for id, state := range h.BlobStates {
				states[id] = state
			}
			messages = append(messages, h.Messages...)
			if more = h.NextAfter != nil && *h.NextAfter != ""; more {
				if *h.NextAfter == cursor {
					break
				}
				cursor = *h.NextAfter
			}
		}
		held := make(map[string]bool, len(ids))
		for _, id := range ids {
			held[id] = true
		}
		for _, msg := range messages {
			if !held[msg.MessageID] {
				held[msg.MessageID], want[msg.MessageID] = true, true
				ids = append(ids, msg.MessageID)
			}
		}
		matrix, err := fetchRows(ctx, api, id, ids, want)
		if err != nil {
			return loadMsg{key: key, err: err}
		}
		return loadMsg{key: key, hubNow: detail.Now, at: now(), apply: func(m *Model) {
			st := m.Data.Thread[id]
			st.Detail, st.Loading = detail, false
			if st.BlobStates == nil {
				st.BlobStates = map[string]blobwire.State{}
			}
			for id, state := range states {
				st.BlobStates[id] = state
			}
			held := make(map[string]int, len(st.Messages))
			for i, msg := range st.Messages {
				held[msg.MessageID] = i
			}
			for _, msg := range messages {
				if i, ok := held[msg.MessageID]; ok {
					st.Messages[i] = msg
					continue
				}
				held[msg.MessageID] = len(st.Messages)
				st.Messages = append(st.Messages, msg)
				if st.unheld[msg.MessageID] {
					st.rewindFrom(len(st.Messages))
				}
			}
			st.mergeRows(matrix)
			for id := range want { // also one the hub has no row for
				fresh[id] = true
			}
			if st.more = more; !more {
				return
			}
			// The rest is another load, which whatever waits on this one waits
			// for too. It starts after cursor: held messages past that one are
			// still to be fetched again. A cursor that got no further than this
			// load's start would come back for ever, so then nothing follows.
			at, ok := held[cursor]
			if !ok || at < from {
				st.rewindFrom(st.taken)
				return
			}
			if at+1 < len(st.Messages) {
				st.rewindFrom(at + 2)
			}
			m.dirty[key] = true
		}}
	}
}

// fetchRows fetches the matrix rows of the messages in want. ids is the whole
// thread in order: a page is the rows after a message, so rows close together
// share one. A thread with no messages is asked for its first page.
func fetchRows(ctx context.Context, api API, thread string, ids []string, want map[string]bool) (opapi.Matrix, error) {
	if len(ids) == 0 {
		return api.Matrix(ctx, thread, "", pageLimit)
	}
	var out opapi.Matrix
	for i := 0; i < len(ids); i++ {
		if !want[ids[i]] {
			continue
		}
		last := i
		for j := i; j < min(i+pageLimit, len(ids)); j++ {
			if want[ids[j]] {
				last = j
			}
		}
		after := ""
		if i > 0 {
			after = ids[i-1]
		}
		page, err := api.Matrix(ctx, thread, after, last-i+1)
		if err != nil {
			return out, err
		}
		out.Recipients = page.Recipients // every page has the full list
		out.Rows = append(out.Rows, page.Rows...)
		i = last
	}
	return out, nil
}

// mergeRows puts fetched rows in place of the held ones, in message order. A
// row whose message has not loaded yet stays at the end. A row can come twice:
// the hub fills a page past the span asked for when it has expired messages
// held here, and the next page brings those rows again. The last one is kept.
func (st *ThreadState) mergeRows(got opapi.Matrix) {
	if got.Recipients != nil {
		st.Matrix.Recipients = got.Recipients
	}
	if len(got.Rows) == 0 {
		return
	}
	at := make(map[string]int, len(st.Messages))
	for i, msg := range st.Messages {
		at[msg.MessageID] = i
	}
	place := func(row opapi.MatrixRow) int {
		if i, ok := at[row.MessageID]; ok {
			return i
		}
		return len(st.Messages)
	}
	last := make(map[string]int, len(got.Rows))
	for i, row := range got.Rows {
		last[row.MessageID] = i
	}
	rows := slices.DeleteFunc(slices.Clone(st.Matrix.Rows), func(row opapi.MatrixRow) bool {
		_, newer := last[row.MessageID]
		return newer
	})
	for i, row := range got.Rows {
		if last[row.MessageID] == i {
			rows = append(rows, row)
		}
	}
	slices.SortStableFunc(rows, func(a, b opapi.MatrixRow) int { return cmp.Compare(place(a), place(b)) })
	st.Matrix.Rows = rows
}

func (st *ThreadState) askRows(ids ...string) {
	if st.ask == nil {
		st.ask = map[string]bool{}
	}
	for _, id := range ids {
		st.ask[id] = true
	}
}

// shownRows is the span of an opened thread's messages, by index, that may be
// on screen. For a thread the chat screen does not show it is the newest ones.
func (m *Model) shownRows(id string) (from, to int) {
	st := m.Data.Thread[id]
	for _, screen := range m.screens {
		if s, ok := screen.(*chatScreen); ok && s.thread == id {
			return s.shownRows(st, m.H)
		}
	}
	return len(st.Messages) - 1 - m.H, len(st.Messages) - 1
}

// loadShownRows fetches the receipts that went stale off screen and are on it
// now, with their neighbours, so that scrolling on does not ask for each row.
func (m *Model) loadShownRows() tea.Cmd {
	id := m.CurrentThread
	if s, ok := m.active().(*chatScreen); !ok || s.thread != id || m.Help || !m.upToDate(id) {
		return nil
	}
	st := m.Data.Thread[id]
	stale := func(from, to int) (ids []string) {
		for i := max(from, 0); i <= min(to, len(st.Messages)-1); i++ {
			if msg := st.Messages[i].MessageID; !st.fresh[msg] {
				ids = append(ids, msg)
			}
		}
		return ids
	}
	from, to := m.shownRows(id)
	if len(stale(from, to)) == 0 {
		return nil
	}
	st.askRows(stale(from-pageLimit/2, to+pageLimit/2)...)
	return m.startLoads([]string{rowsPrefix + id}, nil)
}

// startTail runs the event tail for the life of the program. Its callbacks hand
// everything to the program through tailCh, in order.
func (m *Model) startTail() tea.Cmd {
	ctx, cancel := context.WithCancel(m.ctx)
	m.stopTail = cancel
	api, ch := m.API, m.tailCh
	send := func(msg tea.Msg) bool {
		select {
		case ch <- msg:
			return true
		case <-ctx.Done():
			return false
		}
	}
	return func() tea.Msg {
		// Each handler call waits for its reload, so the tail acks only what
		// the views already show, and a failed reload replays.
		handle := func(b opclient.Batch) error {
			if err := hubnotice.ValidateBatch(b.Events, true); err != nil {
				return err
			}
			if len(b.Events) == 0 && !b.Reset {
				return nil
			}
			ack := make(chan error, 1)
			if !send(tailBatchMsg{batch: b, ack: ack}) {
				return ctx.Err()
			}
			select {
			case err := <-ack:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		status := func(s string) { send(tailStatusMsg{status: s}) }
		accepted := func(string) { send(tailAckMsg{}) }
		return tailDoneMsg{err: api.TailWithAck(ctx, handle, status, accepted)}
	}
}

// listenTail waits for the tail's next message. Update re-arms it.
func (m *Model) listenTail() tea.Cmd {
	ctx, ch := m.ctx, m.tailCh
	return func() tea.Msg {
		select {
		case msg := <-ch:
			return msg
		case <-ctx.Done():
			return nil
		}
	}
}

func (m *Model) onTailStatus(status string) tea.Cmd {
	if m.stopped() {
		return nil
	}
	prev := m.Conn
	switch status {
	case "connecting":
		m.Conn = ConnConnecting
	case "live":
		m.Conn = ConnLive
	case "offline":
		m.Conn = ConnOffline
	case "restarting":
		m.Conn = ConnRestarting
	}
	// Coming back refetches what the outage or restart may have hidden. The
	// loads start here, so upToDate is false from the moment the tail is live.
	if (prev == ConnOffline || prev == ConnRestarting) && m.Conn == ConnLive {
		return m.startLoads([]string{TagAll, blobsPrefix + m.CurrentThread}, nil)
	}
	// The first loads run while the tail connects. One that failed then gets
	// its retry here, not at the next slow refresh.
	if prev == ConnConnecting && m.Conn == ConnLive {
		return m.startLoads(slices.Collect(maps.Keys(m.Data.Errs)), nil)
	}
	return nil
}

func (m *Model) onTailBatch(msg tailBatchMsg) tea.Cmd {
	if err := hubnotice.ValidateBatch(msg.batch.Events, true); err != nil {
		if msg.ack != nil {
			msg.ack <- err
		}
		return nil
	}
	tags := []string{}
	for _, ev := range msg.batch.Events {
		eventTags := opapi.Tags(ev)
		if ev.Type == "receipt" {
			// It names its message, so only that row is out of date.
			var r envelope.Receipt
			if json.Unmarshal(ev.Data, &r) == nil && r.MessageID != "" {
				if st := m.Data.Thread[r.ThreadID]; st != nil {
					st.askRows(r.MessageID)
				}
				for i, tag := range eventTags {
					if id, ok := strings.CutPrefix(tag, threadPrefix); ok {
						eventTags[i] = rowsPrefix + id
					}
				}
			}
		}
		tags = append(tags, eventTags...)
		if ev.Type == "delivery" {
			var d envelope.Delivery
			if json.Unmarshal(ev.Data, &d) == nil {
				m.heard = max(m.heard, d.DeliveryID)
				if d.Message.Reaction != nil {
					// The reaction event, which does this too, comes after it and
					// so may be in the next batch.
					m.rewindTo(d.Message.ThreadID, d.Message.Reaction.Target)
				}
			}
			for _, tag := range eventTags {
				if strings.HasPrefix(tag, threadPrefix) {
					m.accepting[tag] = true
				}
			}
		}
		m.remember(ev)
		switch ev.Type {
		case "reaction":
			var r envelope.ReactionEvent
			if json.Unmarshal(ev.Data, &r) == nil {
				m.rewindTo(r.ThreadID, r.MessageID)
			}
		case "operator_view":
			// A non-participant operator learns of a reaction without the
			// message it changed (PROTOCOL §17.3): refetch every held one.
			var v struct {
				Reason   string `json:"reason"`
				ThreadID string `json:"thread_id"`
			}
			if json.Unmarshal(ev.Data, &v) == nil && v.Reason == "reaction" {
				m.rewindAll(v.ThreadID)
			}
		}
	}
	if msg.batch.Reset {
		m.gaps++
		// A purged cursor skipped events, reactions among them, which change
		// held messages in place: every held thread's next load fetches it
		// again whole.
		for id := range m.Data.Thread {
			m.rewindAll(id)
		}
		tags = append(tags, TagAll)
	}
	return m.startLoads(tags, msg.ack)
}

// onTailAck corrects snapshots loaded before the ack accepted our deliveries.
// The hub sends us no event for our own ack. Keep tags across refused acks:
// the next successful one covers all earlier deliveries too.
func (m *Model) onTailAck() tea.Cmd {
	tags := make([]string, 0, len(m.accepting))
	for tag := range m.accepting {
		tags = append(tags, tag)
	}
	clear(m.accepting)
	return m.startLoads(tags, nil)
}

// rewindTo marks a message whose reactions changed, so the thread's next load
// fetches it again with its new reactions.
func (m *Model) rewindTo(threadID, messageID string) {
	st := m.Data.Thread[threadID]
	if st == nil {
		return
	}
	i := slices.IndexFunc(st.Messages, func(msg envelope.Message) bool { return msg.MessageID == messageID })
	if i < 0 {
		if st.unheld == nil {
			st.unheld = map[string]bool{}
		}
		st.unheld[messageID] = true
		return
	}
	st.rewindFrom(i + 1)
}

// rewindAll marks every message of a thread, for a change that does not say
// which message it touched. That includes those a running load is bringing, so
// it marks a thread that holds none yet too.
func (m *Model) rewindAll(threadID string) {
	if st := m.Data.Thread[threadID]; st != nil {
		st.rewindFrom(1)
	}
}

func (st *ThreadState) rewindFrom(i int) {
	if i > 0 && (st.rewind == 0 || i < st.rewind) {
		st.rewind = i
	}
}

// remember keeps the newest events. A replay after a failed ack is not news.
func (m *Model) remember(ev envelope.Event) {
	if hubnotice.ValidateEvent(ev, true) != nil {
		return
	}
	for _, st := range m.Data.Thread {
		if st.BlobStates == nil {
			st.BlobStates = map[string]blobwire.State{}
		}
		for id, state := range ev.BlobStates {
			st.BlobStates[id] = state
		}
	}
	if slices.ContainsFunc(m.Data.Events, func(have envelope.Event) bool { return have.Cursor == ev.Cursor }) {
		return
	}
	m.Data.Events = append(m.Data.Events, ev)
	if extra := len(m.Data.Events) - maxEvents; extra > 0 {
		m.Data.Events = slices.Delete(m.Data.Events, 0, extra)
	}
}

func (m *Model) onTailDone(err error) tea.Cmd {
	switch {
	case errors.Is(err, opclient.ErrForbidden) && m.firstLoading():
		return m.notOperator()
	case errors.Is(err, opclient.ErrUnauthorized), errors.Is(err, opclient.ErrForbidden):
		m.reject(err)
	case errors.Is(err, opclient.ErrDisabled):
		m.Conn = ConnDisabled
		m.halt(err)
	case errors.Is(err, opclient.ErrMoved):
		m.Conn = ConnMoved
		m.moved = m.movedNotice(err)
		m.toast = toast{} // a load's refusal would hide what to run
		m.halt(err)
	}
	return nil
}

// movedNotice is the banner for the move err reports: the hub's own notice, or
// one made from new_url alone. It is empty when neither is usable.
func (m *Model) movedNotice(err error) envelope.HubNotice {
	var e *opclient.Error
	if !errors.As(err, &e) {
		return envelope.HubNotice{}
	}
	_, details := hubnotice.ProjectRelocation(e.Details, true)
	n, _ := details["notice"].(envelope.HubNotice)
	if n.Kind != "moving" || n.NewURL == "" {
		target, _ := details["new_url"].(string)
		if target == "" {
			return envelope.HubNotice{}
		}
		n = envelope.HubNotice{Kind: "moving", Hub: m.Hub, NewURL: target, Message: "This hub has moved"}
	}
	n.ExpiresAt, n.ClearedAt = "", "" // the hub has moved, whatever the notice's age
	return n
}

// notices is what the banner chooses from: the hub's list, with the move that
// stopped this client first unless the list still shows it.
func (m *Model) notices() []envelope.HubNotice {
	if m.moved.Kind == "" || slices.ContainsFunc(m.Data.Notices, func(n envelope.HubNotice) bool {
		return n.NoticeID == m.moved.NoticeID && activeNotice(n, m.HubNow())
	}) {
		return m.Data.Notices
	}
	return append([]envelope.HubNotice{m.moved}, m.Data.Notices...)
}
