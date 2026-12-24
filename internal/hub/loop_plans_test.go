package hub

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/ids"
)

// The lookup runs on every refused send, inside the write transaction: it may
// walk only the audit rows of its two actions since the thread's last message.
func TestBudgetCutLookupUsesAuditIndex(t *testing.T) {
	f := newPlanFixture(t)
	at := envelope.FormatTime(f.now)
	f.exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<8000)
 INSERT INTO audit(at,actor,action,target_ids,detail) SELECT ?1,'peer_1',CASE i%4 WHEN 0 THEN 'loop_cut' WHEN 1 THEN 'thread_patch' ELSE 'send' END,
  json_array('thr_'||(i%400+1)),json_object('reason','thread_budget_exhausted','message_count',0) FROM n`, at)
	// thr_1's latest message, which bounds the walk.
	f.exec(`UPDATE messages SET msg_id=?,body='{"loop":{}}' WHERE thr_id='thr_1' AND seq=(SELECT max(seq) FROM messages WHERE thr_id='thr_1')`, ids.New(ids.Msg))
	f.bothPlans(func(t *testing.T) {
		f.rolledBack(func(tx *sql.Tx) error {
			_, err := budgetCutAnnounced(context.Background(), tx, &threadRow{ID: "thr_1"})
			return err
		})
		plan := f.explain(f.probe.find(t, "thread_patch"))
		wantPlan(t, "last budget cut", plan,
			"SEARCH audit USING INDEX audit_action_at (action=? AND at>?)",
			"SEARCH p USING INDEX audit_action_at (action=? AND at>?)")
		if strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("the lookup sorts:\n%s", plan)
		}
	})
}
