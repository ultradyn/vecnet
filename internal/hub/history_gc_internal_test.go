package hub

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

// Cleanup runs historyPin for every candidate while it holds the write lock,
// so none of its statements may read a whole table or index.
func TestHistoryPinStatementsSeek(t *testing.T) {
	f := newPlanFixture(t)
	pin := func(id string) (reason string) {
		f.rolledBack(func(tx *sql.Tx) (err error) {
			reason, err = historyPin(context.Background(), tx, id, "thr_none", 100)
			return err
		})
		return reason
	}
	f.exec(`DELETE FROM events WHERE seq=2`)
	f.bothPlans(func(t *testing.T) {
		if got := pin("msg_1"); got != "receipt_event" {
			t.Errorf("pin of a message whose delivery an event names = %q, want receipt_event", got)
		}
		f.probe.stmts = nil
		if got := pin("msg_2"); got != "" {
			t.Fatalf("pin of a message no event names = %q, want none", got)
		}
		wantPlan(t, "receipt_event", f.explain(f.probe.find(t, "$.delivery_id")), "USING INDEX events_history_delivery (<expr>=?)")
		for _, s := range f.probe.stmts {
			for _, step := range strings.Split(f.explain(s), "\n") {
				if strings.HasPrefix(step, "SCAN ") && step != "SCAN CONSTANT ROW" && !strings.HasPrefix(step, "SCAN (subquery") {
					t.Errorf("%s\nreads all of it: %s", s.sql, step)
				}
			}
		}
	})
}
