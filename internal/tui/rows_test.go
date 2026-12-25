package tui

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/opclient"
)

// rowState is the receipt the model shows for message i of the hark thread.
func rowState(m *Model, i int) string {
	rows := m.Data.Thread[chatHark].Matrix.Rows
	at := slices.IndexFunc(rows, func(r opapi.MatrixRow) bool { return r.MessageID == pageID(i) })
	if at < 0 {
		return ""
	}
	return rows[at].Cells[0].Display
}

func receiptBatch(t *testing.T, messages ...int) opclient.Batch {
	t.Helper()
	b := opclient.Batch{Cursor: "e8"}
	for i, msg := range messages {
		b.Events = append(b.Events, event(t, fmt.Sprintf("e8.%d", i), "receipt", map[string]any{"thread_id": chatHark, "message_id": pageID(msg), "state": "read"}))
	}
	return b
}

func viewBatch(reason string) opclient.Batch {
	return opclient.Batch{Cursor: "e9", Events: []envelope.Event{{Cursor: "e9", Type: "operator_view", Data: json.RawMessage(`{"reason":"` + reason + `","thread_id":"` + chatHark + `"}`)}}}
}

// Every row of a long thread loads, and an event then fetches only the rows it
// may have changed: the named message's, or, when it names none, those within
// a screen of the selection. They are in before the event is acked.
func TestEventLoadsOnlyItsRows(t *testing.T) {
	const n = 2500
	a := pageSeed(n, 0)
	m, p, batch := pageTail(t, a)
	st := m.Data.Thread[chatHark]
	inOrder := func() {
		t.Helper()
		if len(st.Matrix.Rows) != len(st.Messages) {
			t.Fatalf("%d rows for %d messages", len(st.Matrix.Rows), len(st.Messages))
		}
		for i, row := range st.Matrix.Rows {
			if row.MessageID != st.Messages[i].MessageID {
				t.Fatalf("row %d is %s's, want %s's", i, row.MessageID, st.Messages[i].MessageID)
			}
		}
	}
	inOrder()
	one := func(what string, matrix []pageQuery, want ...pageQuery) {
		t.Helper()
		if !slices.Equal(matrix, want) {
			t.Fatalf("%s asked for rows %v, want %v", what, matrix, want)
		}
	}

	a.receipt(chatHark, 1200, "read")
	counts, matrix := batch(receiptBatch(t, 1200))
	one("a receipt", matrix, pageQuery{chatHark, pageID(1199), 1})
	if rowState(m, 1200) != "read" || counts["Thread"] != 1 || counts["History"] != 1 {
		t.Fatalf("acked with the receipt %q after %v", rowState(m, 1200), counts)
	}
	for _, i := range []int{1, 1200, 1201, 1300, 1301} {
		a.receipt(chatHark, i, "processed")
	}
	_, matrix = batch(receiptBatch(t, 1300, 1, 1200, 1201, 9999, 1301))
	one("a page of receipts", matrix, pageQuery{chatHark, "", 1}, pageQuery{chatHark, pageID(1199), 102})
	for _, i := range []int{1, 1200, 1201, 1300, 1301} {
		if rowState(m, i) != "processed" {
			t.Errorf("acked with the receipt of %d %q", i, rowState(m, i))
		}
	}

	a.receipt(chatHark, n, "dead_letter")
	a.receipt(chatHark, 2000, "dead_letter")
	_, matrix = batch(viewBatch("dead_letter"))
	one("an event without a message", matrix, pageQuery{chatHark, pageID(n - 1 - m.H), m.H + 1})
	if rowState(m, n) != "dead_letter" {
		t.Fatalf("acked with %q on screen", rowState(m, n))
	}
	wantFrame(t, chatFrame(t, m), "grok✗")

	a.append(chatHark, n+1)
	a.receipt(chatHark, n+1, "accepted")
	_, matrix = batch(opclient.Batch{Cursor: "e10", Events: []envelope.Event{deliveryEvent(t, "e10", chatHark)}})
	if len(matrix) != 1 || rowState(m, n+1) != "accepted" || newestHeld(m, chatHark) != pageID(n+1) {
		t.Fatalf("a delivery asked for rows %v and was acked with %q", matrix, rowState(m, n+1))
	}
	p.settled()
	inOrder()

	// A reaction that names no message has every message fetched again, not
	// every row.
	counts, matrix = batch(viewBatch("reaction"))
	if counts["History"] < maxPages || len(matrix) > 2 {
		t.Fatalf("a reaction made %v and asked for rows %v", counts, matrix)
	}
	p.settled()
	inOrder()
}

// A row the last event may have changed is not left stale on screen: it is
// fetched when it comes into view, by key, by wheel or in the matrix.
func TestStaleRowsLoadWhenShown(t *testing.T) {
	const n = 900
	for _, how := range []string{"k", "wheel", "matrix"} {
		t.Run(how, func(t *testing.T) {
			a := pageSeed(n, 0)
			m, p, batch := pageTail(t, a)
			for i := 1; i <= n; i++ {
				a.receipt(chatHark, i, "read")
			}
			batch(viewBatch("read"))
			p.settled()
			if rowState(m, n) != "read" || rowState(m, 300) != "queued" {
				t.Fatalf("on screen %q, off screen %q", rowState(m, n), rowState(m, 300))
			}
			a.reset()
			switch how {
			case "matrix":
				p.press("m")
				p.settled()
				for i := 1; i <= n; i++ {
					if rowState(m, i) != "read" {
						t.Fatalf("the matrix opened with row %d %q", i, rowState(m, i))
					}
				}
				if _, matrix := a.requests(); len(matrix) > n/pageLimit+1 {
					t.Errorf("%d requests for %d rows", len(matrix), n)
				}
				// While it is open, an event refreshes the rows it shows.
				p.press("k")
				chatFrame(t, m)
				a.receipt(chatHark, n-5, "failed")
				batch(viewBatch("read"))
				if rowState(m, n-5) != "failed" {
					t.Fatalf("acked with %q in the open matrix", rowState(m, n-5))
				}
				return
			case "k":
				for range n - 300 {
					p.press("k")
				}
			case "wheel":
				chatFrame(t, m)
				h, ok := hitByID(m, "chat.log")
				if !ok {
					t.Fatal("no log to scroll")
				}
				for range n - 300 {
					p.send(tea.MouseWheelMsg{X: h.x + 1, Y: h.y + 1, Button: tea.MouseWheelUp})
				}
			}
			chatFrame(t, m)
			p.settled()
			for i := 300 - m.H; i <= 300+m.H; i++ {
				if rowState(m, i) != "read" {
					t.Fatalf("row %d is %q with message 300 selected", i, rowState(m, i))
				}
			}
			a.reset()
			p.send(chatWakeMsg{})
			p.settled()
			if counts, _ := a.requests(); len(counts) != 0 {
				t.Fatalf("an unchanged view asked for %v", counts)
			}
		})
	}
}

// The hub may have expired messages this client still holds. The page of rows
// for them then runs on into the next one's, and each message keeps one row.
func TestExpiredMessagesKeepOneRowEach(t *testing.T) {
	const n = 600
	a := pageSeed(n, 0)
	m, p := newPageModel(t, a, newClock())
	a.expire(chatHark, 50)
	p.press("m")
	p.settled()
	st := m.Data.Thread[chatHark]
	rows := st.Matrix.Rows
	if len(rows) != n {
		t.Fatalf("%d rows for %d messages", len(rows), n)
	}
	for i, row := range rows {
		if row.MessageID != pageID(i+1) {
			t.Fatalf("row %d is %s's", i+1, row.MessageID)
		}
	}
	wantFrame(t, chatFrame(t, m), "of 600")
	// The receipt can change between the two pages.
	twice := []opapi.MatrixRow{{MessageID: pageID(220), Cells: chatCells(chatGrok, "queued")}, {MessageID: pageID(220), Cells: chatCells(chatGrok, "read")}}
	if st.mergeRows(opapi.Matrix{Rows: twice}); len(st.Matrix.Rows) != n || rowState(m, 220) != "read" {
		t.Fatalf("%d rows, the receipt of 220 %q", len(st.Matrix.Rows), rowState(m, 220))
	}
}

// No terminal reports a height of 0, but the matrix must not end the program
// if one does.
func TestMatrixWithoutHeight(t *testing.T) {
	m, p := newPageModel(t, pageSeed(5, 0), newClock())
	p.send(tea.WindowSizeMsg{})
	p.press("m")
	p.settled()
	if chatOf(m).overlay != chatMatrix {
		t.Fatal("the matrix is not open")
	}
}

// A message whose row the hub does not send is asked for once, not for ever.
func TestMissingRowsAskedOnce(t *testing.T) {
	a := pageSeed(50, 0)
	a.byID[chatHark].matrix.Rows = nil
	m, p := newPageModel(t, a, newClock())
	a.reset()
	p.run(m.startLoads([]string{threadPrefix + chatHark}, nil))
	p.settled()
	if _, matrix := a.requests(); len(matrix) != 1 {
		t.Fatalf("asked %d times", len(matrix))
	}
}

// A receipt is not lost when the load that takes it fails, or when it comes
// while a load that has already read its row is running.
func TestReceiptRowsSurviveFailureAndRace(t *testing.T) {
	t.Run("failure", func(t *testing.T) {
		a := pageSeed(600, 0)
		m, p := newPageModel(t, a, newClock())
		a.receipt(chatHark, 20, "read")
		a.fail("Matrix", &opclient.Error{Status: 500, Code: "internal", Message: "no"})
		ack := make(chan error, 1)
		p.run(m.onTailBatch(tailBatchMsg{batch: receiptBatch(t, 20), ack: ack}))
		p.settled()
		if err := <-ack; err == nil || rowState(m, 20) != "queued" {
			t.Fatalf("ack %v with the receipt %q", err, rowState(m, 20))
		}
		a.fail("Matrix", nil)
		p.send(reloadMsg{tags: []string{threadPrefix + chatHark}})
		p.settled()
		if rowState(m, 20) != "read" {
			t.Fatalf("the next load left the receipt %q", rowState(m, 20))
		}
	})
	// The running load has read the rows on screen when the change comes: they
	// are not fresh for it, whatever that load brings.
	t.Run("race with a change that names no message", func(t *testing.T) {
		a := pageSeed(600, 0)
		m, p := newPageModel(t, a, newClock())
		a.reset()
		first, second := make(chan error, 1), make(chan error, 1)
		p.run(m.onTailBatch(tailBatchMsg{batch: viewBatch("read"), ack: first}))
		old := m.Data.Thread[chatHark].fresh
		p.run(m.onTailBatch(tailBatchMsg{batch: viewBatch("read"), ack: second}))
		p.settled()
		if err := <-second; err != nil {
			t.Fatal(err)
		}
		st := m.Data.Thread[chatHark]
		if len(old) == 0 || len(st.fresh) == 0 || a.count("Matrix") != 2 {
			t.Fatalf("%d rows fresh before, %d after, %d row requests; want each load to fetch the rows on screen", len(old), len(st.fresh), a.count("Matrix"))
		}
		if st.fresh[pageID(1)] {
			t.Fatal("a row nobody fetched since the change is called fresh")
		}
	})
	t.Run("race", func(t *testing.T) {
		a := pageSeed(600, 0)
		m, p := newPageModel(t, a, newClock())
		a.reset()
		release := a.hold("Matrix")
		first, second := make(chan error, 1), make(chan error, 1)
		p.run(m.onTailBatch(tailBatchMsg{batch: receiptBatch(t, 20), ack: first}))
		p.until("the first row request", func() bool { return a.count("Matrix") == 1 })
		p.run(m.onTailBatch(tailBatchMsg{batch: receiptBatch(t, 30), ack: second}))
		a.receipt(chatHark, 20, "read")
		a.receipt(chatHark, 30, "read")
		if len(first) != 0 || len(second) != 0 {
			t.Fatal("acked before the rows were in")
		}
		release()
		p.settled()
		if err := <-second; err != nil || rowState(m, 20) != "read" || rowState(m, 30) != "read" {
			t.Fatalf("ack %v with receipts %q and %q", err, rowState(m, 20), rowState(m, 30))
		}
	})
}
