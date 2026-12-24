package opview

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/store"
)

// These explain the production queries through the hub's own driver: the
// sqlite3 command line can choose another plan for the same text.
func TestThreadAndInboxQueryPlans(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tc := range []struct {
		name, query  string
		args         []any
		want, refuse string
	}{
		{"inbox unread", inboxUnreadQuery, []any{"peer_a", "2026-11-10T00:00:00.000Z"},
			"SEARCH d USING INDEX deliveries_unread (recipient=?)", "deliveries_recipient_thr"},
		// A list subquery holds every message of the thread, once per participant.
		{"matrix recipients", matrixRecipientsQuery, []any{"thr_a"},
			"SEARCH m USING INDEX sqlite_autoindex_messages_1 (msg_id=?)", "LIST SUBQUERY"},
		// The index gives the order, so a long window needs no sort.
		{"page cuts", pageCutsQuery, []any{"2026-11-10T00:00:00.000Z", `["thr_a","thr_b"]`},
			"SEARCH a USING INDEX audit_action_at (action=? AND at>?)", "TEMP B-TREE FOR ORDER BY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := db.Query(`EXPLAIN QUERY PLAN `+tc.query, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var plan string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					t.Fatal(err)
				}
				plan += detail + "\n"
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(plan, tc.want) || strings.Contains(plan, tc.refuse) {
				t.Fatalf("plan must contain %q and not %q:\n%s", tc.want, tc.refuse, plan)
			}
		})
	}
}
