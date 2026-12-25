package blob

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/store"
)

// Every cleanup round runs these while it holds the write lock, also when
// nothing is due, so they must not read the whole ledger.
func TestR2HousekeepingSeeksByDay(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tc := range []struct{ stmt, want string }{
		{deleteOldUsageEvents, "SEARCH blob_usage_events USING INDEX blob_usage_events_day (day<?)"},
		{deleteOldUploadRequests, "SEARCH blob_upload_requests USING INDEX blob_upload_requests_issue_day (issue_day<?)"},
	} {
		rows, err := db.Query(`EXPLAIN QUERY PLAN `+tc.stmt, r2Time(time.Now()))
		if err != nil {
			t.Fatal(err)
		}
		plan := ""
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
		rows.Close()
		if !strings.Contains(plan, tc.want) || strings.Contains(plan, "SCAN ") {
			t.Errorf("%s\nplan:\n%swant %q and no scan", tc.stmt, plan, tc.want)
		}
	}
}
