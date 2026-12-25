package tui

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/opclient"
)

// pageAPI is chatAPI that pages history and matrix as the hub does: limit rows
// after a message, and next_after only while more remain. A mark reports what
// was unread, once.
type pageAPI struct {
	*chatAPI
	unread     map[string]int
	history    []pageQuery
	matrix     []pageQuery
	badHistory bool // every page is the first one again
	// gates holds the history page after a message until its channel closes.
	gates map[string]chan struct{}
	marks []opapi.ReadThreadQuery
	// onRead runs as a mark reaches the hub, before it is handled.
	onRead func()
}

type pageQuery struct {
	thread, after string
	limit         int
}

func pageID(i int) string { return fmt.Sprintf("msg_%06d", i) }

// pageSeed gives the hark thread n messages, msg_000001 on, each with one
// receipt, and unread of them unread.
func pageSeed(n, unread int) *pageAPI {
	a := &pageAPI{chatAPI: chatSeed(), unread: map[string]int{chatHark: unread, chatOther: 1}}
	th := a.byID[chatHark]
	th.messages, th.matrix.Rows, th.detail.OpenApprovals = nil, nil, nil
	for i := 1; i <= n; i++ {
		a.append(chatHark, i)
	}
	return a
}

// append adds message i and its row, as a delivery would.
func (a *pageAPI) append(id string, i int) {
	a.cmu.Lock()
	defer a.cmu.Unlock()
	msg := chatMsg(pageID(i), chatCodex, "hold", chatAt(6, 12), fmt.Sprintf("body-%06d", i))
	msg.ThreadID = id
	th := a.byID[id]
	th.messages = append(th.messages, msg)
	th.matrix.Rows = append(th.matrix.Rows, opapi.MatrixRow{MessageID: msg.MessageID, CreatedAt: msg.CreatedAt, Sender: msg.Sender, Cells: chatCells(chatGrok, "queued")})
}

// arrive is append for a message the operator has not read.
func (a *pageAPI) arrive(id string, i int) {
	a.append(id, i)
	a.cmu.Lock()
	defer a.cmu.Unlock()
	a.unread[id]++
}

// expire drops a thread's n oldest messages and their rows, as the hub's
// history retention does. A page after one of them starts at the oldest left.
func (a *pageAPI) expire(id string, n int) {
	a.cmu.Lock()
	defer a.cmu.Unlock()
	th := a.byID[id]
	th.messages, th.matrix.Rows = th.messages[n:], th.matrix.Rows[n:]
}

// receipt changes message i's one receipt on the hub.
func (a *pageAPI) receipt(id string, i int, state string) {
	a.cmu.Lock()
	defer a.cmu.Unlock()
	rows := a.byID[id].matrix.Rows
	at := slices.IndexFunc(rows, func(r opapi.MatrixRow) bool { return r.MessageID == pageID(i) })
	rows[at].Cells = chatCells(chatGrok, state)
}

// pageOf is the hub's page of all: from the row after the named one, limit
// rows, and the last one's id when more remain.
func pageOf[T any](all []T, id func(T) string, after string, limit int) ([]T, *string) {
	from := slices.IndexFunc(all, func(v T) bool { return id(v) == after }) + 1
	page := slices.Clone(all[from:min(from+limit, len(all))])
	if from+len(page) < len(all) {
		last := id(page[len(page)-1])
		return page, &last
	}
	return page, nil
}

func (a *pageAPI) History(ctx context.Context, id, after string, limit int) (opapi.History, error) {
	a.cmu.Lock()
	a.history = append(a.history, pageQuery{id, after, limit})
	gate := a.gates[after]
	a.cmu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return opapi.History{}, ctx.Err()
		}
	}
	if err := a.hit(ctx, "History"); err != nil {
		return opapi.History{}, err
	}
	th, err := a.thread(id)
	if err != nil {
		return opapi.History{}, err
	}
	a.cmu.Lock()
	defer a.cmu.Unlock()
	if a.badHistory {
		after = ""
	}
	var out opapi.History
	out.Messages, out.NextAfter = pageOf(th.messages, func(m envelope.Message) string { return m.MessageID }, after, limit)
	return out, nil
}

func (a *pageAPI) Matrix(ctx context.Context, id, after string, limit int) (opapi.Matrix, error) {
	a.cmu.Lock()
	a.matrix = append(a.matrix, pageQuery{id, after, limit})
	a.cmu.Unlock()
	if err := a.hit(ctx, "Matrix"); err != nil {
		return opapi.Matrix{}, err
	}
	th, err := a.thread(id)
	if err != nil {
		return opapi.Matrix{}, err
	}
	a.cmu.Lock()
	defer a.cmu.Unlock()
	out := opapi.Matrix{Recipients: slices.Clone(th.matrix.Recipients)}
	out.Rows, out.NextAfter = pageOf(th.matrix.Rows, func(r opapi.MatrixRow) string { return r.MessageID }, after, limit)
	return out, nil
}

// Inbox counts the unread messages of each thread, as the hub does. A held one
// answers with what the hub has when it is released.
func (a *pageAPI) Inbox(ctx context.Context, _ opapi.InboxQuery) (opapi.Inbox, error) {
	err := a.hit(ctx, "Inbox")
	a.cmu.Lock()
	defer a.cmu.Unlock()
	out := a.inbox
	out.UnreadByThread = map[string]int{}
	for id, n := range a.unread {
		if n > 0 {
			out.UnreadByThread[id] = n
		}
	}
	return out, err
}

// list puts a reaction that woke the operator at the top of the inbox.
func (a *pageAPI) list(delivery string) {
	a.cmu.Lock()
	defer a.cmu.Unlock()
	a.inbox.Deliveries = append([]opapi.InboxDelivery{{DeliveryID: delivery, MessageID: "msg_reaction", ThreadID: chatHark, Sender: chatCodex, Kind: "reaction", Priority: "wake", Section: "woke", State: "accepted", CreatedAt: chatAt(7, 0)}}, a.inbox.Deliveries...)
}

// unreadListed is the deliveries that the inbox lists as unread, newest first.
func (a *pageAPI) unreadListed() (ids []string) {
	a.cmu.Lock()
	defer a.cmu.Unlock()
	for _, d := range a.inbox.Deliveries {
		if d.ReadAt == nil {
			ids = append(ids, d.DeliveryID)
		}
	}
	return ids
}

// ReadThread leaves unread, as the hub does, what came after the newest message
// that the mark names, and the reactions after the delivery that it names.
func (a *pageAPI) ReadThread(ctx context.Context, id string, q opapi.ReadThreadQuery) (opapi.ReadResult, error) {
	if a.onRead != nil {
		a.onRead()
	}
	a.cmu.Lock()
	a.readIDs = append(a.readIDs, id)
	a.marks = append(a.marks, q)
	a.cmu.Unlock()
	if err := a.hit(ctx, "ReadThread"); err != nil {
		return opapi.ReadResult{}, err
	}
	a.cmu.Lock()
	defer a.cmu.Unlock()
	later := 0
	if q.Through != "" {
		msgs := a.byID[id].messages
		later = len(msgs) - 1 - slices.IndexFunc(msgs, func(m envelope.Message) bool { return m.MessageID == q.Through })
	}
	marked := max(a.unread[id]-later, 0)
	a.unread[id] -= marked
	a.inbox.Deliveries = slices.Clone(a.inbox.Deliveries) // an answer under way has the old ones
	for i, d := range a.inbox.Deliveries {
		if d.ThreadID == id && d.Kind == "reaction" && d.ReadAt == nil && d.DeliveryID <= q.UnlistedThrough {
			a.inbox.Deliveries[i].ReadAt = new(chatAt(7, 30))
			marked++
		}
	}
	return opapi.ReadResult{Marked: marked}, nil
}

// requests is what the hub was asked since the last reset, and the matrix
// pages among them.
func (a *pageAPI) requests() (map[string]int, []pageQuery) {
	a.cmu.Lock()
	defer a.cmu.Unlock()
	return a.counts(), slices.Clone(a.matrix)
}

func (a *pageAPI) reset() {
	a.cmu.Lock()
	a.history, a.matrix, a.readIDs, a.marks = nil, nil, nil, nil
	a.cmu.Unlock()
	a.fakeAPI.reset()
}

// holdPage holds the history page after message i.
func (a *pageAPI) holdPage(i int) (release func()) {
	gate := make(chan struct{})
	a.cmu.Lock()
	defer a.cmu.Unlock()
	a.gates = map[string]chan struct{}{pageID(i): gate}
	return func() { close(gate) }
}

// asked reports whether the page after message i has been asked for.
func (a *pageAPI) asked(i int) bool {
	a.cmu.Lock()
	defer a.cmu.Unlock()
	return slices.ContainsFunc(a.history, func(q pageQuery) bool { return q.after == pageID(i) })
}

// newestHeld is the last message the model holds of a thread.
func newestHeld(m *Model, id string) string {
	msgs := m.Data.Thread[id].Messages
	return msgs[len(msgs)-1].MessageID
}

// pageTail opens the chat on a with a tail the test feeds. batch hands the
// model one batch and returns once the tail may ack it, with what the hub had
// been asked for by then.
func pageTail(t *testing.T, a *pageAPI) (*Model, *pump, func(opclient.Batch) (map[string]int, []pageQuery)) {
	t.Helper()
	next := make(chan opclient.Batch)
	type result struct {
		err    error
		counts map[string]int
		matrix []pageQuery
	}
	acked := make(chan result, 1)
	a.tail = func(ctx context.Context, handle func(opclient.Batch) error, status func(string)) error {
		status("live")
		for {
			select {
			case b := <-next:
				err := handle(b)
				counts, matrix := a.requests()
				acked <- result{err, counts, matrix}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	m, p := newPageModel(t, a, newClock())
	return m, p, func(b opclient.Batch) (map[string]int, []pageQuery) {
		t.Helper()
		p.settled()
		a.reset()
		go func() {
			select {
			case next <- b:
			case <-m.ctx.Done():
			}
		}()
		var got result
		p.until("the batch to be handled", func() bool {
			select {
			case got = <-acked:
				return true
			default:
				return false
			}
		})
		if got.err != nil {
			t.Fatal(got.err)
		}
		return got.counts, got.matrix
	}
}

// newPageModel opens the chat tab on a and waits for its first thread.
func newPageModel(t *testing.T, a *pageAPI, clock *testClock) (*Model, *pump) {
	t.Helper()
	m, p := chatStart(t, a, clock, a.threads.Threads[0].Thread.ThreadID)
	p.settled()
	return m, p
}
