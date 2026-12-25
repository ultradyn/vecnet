package blob_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/blob"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/ids"
)

func TestR2UsageOccupancyThroughConfirmedDelete(t *testing.T) {
	f := newTransfers(t)
	var operations []blob.TransferOperation
	f.cfg.ObserveOperation = func(event blob.TransferOperation) { operations = append(operations, event) }
	f.restart(t)
	g := f.reserve(t, "usage", 3)
	f.complete(t, g)
	f.complete(t, g)
	f.env.Now.Advance(time.Hour)
	if err := f.s.PurgeHash(context.Background(), g.SHA256); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.deleteDown = true
	f.mu.Unlock()
	f.tick(t)
	usage, err := f.s.Usage(context.Background())
	if err != nil || usage.RequestedBytes != 3 || usage.VerifiedBytes != 3 || usage.OccupiedByteSeconds != 10800 || usage.DurableBytes != 0 {
		t.Fatal("usage lost separate requested, accepted, occupied or database bytes")
	}
	if f.number(t, `SELECT count(*) FROM blob_usage_events WHERE kind='delete_confirmed'`) != 0 {
		t.Fatal("failed delete counted as confirmation")
	}
	f.env.Now.Advance(time.Hour)
	f.mu.Lock()
	f.deleteDown = false
	f.mu.Unlock()
	f.tick(t)
	usage, err = f.s.Usage(context.Background())
	if err != nil || usage.OccupiedByteSeconds != 21600 {
		t.Fatal("logical purge ended physical occupancy early")
	}
	f.env.Now.Advance(time.Hour)
	f.tick(t)
	usage, err = f.s.Usage(context.Background())
	if err != nil || usage.OccupiedByteSeconds != 21600 {
		t.Fatal("confirmed deletion kept accumulating occupancy")
	}
	heads, deletes, failed := 0, 0, 0
	for _, event := range operations {
		if event.BlobID != g.BlobID || event.EventID == "" || event.At.IsZero() {
			t.Fatal("operation hook missing sanitized identity")
		}
		switch event.Method {
		case "HEAD":
			heads++
		case "DELETE":
			deletes++
		default:
			t.Fatal("invented object operation")
		}
		if event.Status == "unavailable" {
			failed++
		}
	}
	if heads != 1 || deletes != 2 || failed != 1 {
		t.Fatalf("observed operations HEAD=%d DELETE=%d failed=%d", heads, deletes, failed)
	}
}

func TestR2UsageRetryAfterStubCollection(t *testing.T) {
	f := newTransfers(t)
	g := f.reserve(t, "retry-collected", 3)
	f.complete(t, g)
	event := blob.DownloadGrantEvent{EventID: ids.New(ids.Blo), BlobID: g.BlobID, CallerIdentity: f.env.OperatorPeer, Kind: "download_grant_issued", At: f.env.Now.Now()}
	inserted, err := f.s.RecordDownloadGrant(context.Background(), event)
	if err != nil || !inserted {
		t.Fatal("first issuance write failed")
	}
	f.env.Now.Advance(8 * 24 * time.Hour)
	f.tick(t)
	if f.number(t, `SELECT count(*) FROM blob_objects WHERE blob_id=?`, g.BlobID) != 0 {
		t.Fatal("stub was not collected")
	}
	f.restart(t)
	inserted, err = f.s.RecordDownloadGrant(context.Background(), event)
	if err != nil || inserted {
		t.Fatal("retry after restart and GC lost deduplication")
	}
	if f.number(t, `SELECT count(*) FROM blob_usage_events WHERE event_id=?`, event.EventID) != 1 {
		t.Fatal("retry duplicated metering")
	}
}

func TestR2UsageDurableBytesRemainSeparate(t *testing.T) {
	f := newTransfers(t)
	f.reserve(t, "requested-only", 3)
	err := f.env.Hub.DB.Tx(context.Background(), func(tx *sql.Tx) error {
		return blob.PutDurable(context.Background(), tx, "spill", hexSHA([]byte("durable")), "text/markdown", []byte("durable"))
	})
	if err != nil {
		t.Fatal(err)
	}
	usage, err := f.s.Usage(context.Background())
	if err != nil || usage.DurableBytes != 7 || usage.RequestedBytes != 3 || usage.VerifiedBytes != 0 || usage.OccupiedByteSeconds != 0 {
		t.Fatal("durable content or pending requests charged as accepted R2 bytes")
	}
}

// The day columns only narrow the search: the exact times decide, also for a
// row whose day is the cutoff's own and for one whose day is much older.
func TestR2HousekeepingAgeBoundaries(t *testing.T) {
	for _, hour := range []time.Duration{0, 12 * time.Hour, 24*time.Hour - time.Second} {
		t.Run(hour.String(), func(t *testing.T) {
			f := newTransfers(t)
			ctx := context.Background()
			move := func(to time.Time) { f.env.Now.Advance(to.Sub(f.env.Now.Now())) }
			start := f.env.Now.Now().Truncate(24 * time.Hour).Add(48*time.Hour + hour)
			move(start)

			// One reservation each side of the 7-day cutoff and one on it.
			var requests []string
			for i, at := range []time.Duration{0, time.Second, 2 * time.Second} {
				move(start.Add(at))
				requests = append(requests, f.reserve(t, fmt.Sprint("request-", i), 1).BlobID)
			}
			grants := map[string]string{}
			grant := func(name string, at time.Time) {
				e := blob.DownloadGrantEvent{EventID: ids.New(ids.Blo), BlobID: requests[2], CallerIdentity: f.env.OperatorPeer, Kind: "download_grant_issued", At: at}
				if _, err := f.s.RecordDownloadGrant(ctx, e); err != nil {
					t.Fatal(err)
				}
				grants[name] = e.EventID
			}
			now := start.Add(time.Second)
			grant("before", now.Add(-time.Second))
			grant("at", now)
			grant("after", now.Add(time.Second))
			// A transition carries the day its object was issued, not its own.
			late := ids.New(ids.Blo)
			if _, err := f.env.Hub.DB.Exec(`INSERT INTO blob_usage_events(event_id,blob_id,uploader,day,kind,byte_count,at) VALUES(?,?,?,date(?,'-20 days'),'expired',1,?)`,
				late, ids.New(ids.Blo), f.env.OperatorPeer, envelope.FormatTime(now), envelope.FormatTime(now.Add(time.Second))); err != nil {
				t.Fatal(err)
			}

			has := func(table, column, id string) bool {
				return f.number(t, `SELECT count(*) FROM `+table+` WHERE `+column+`=?`, id) == 1
			}
			move(now.Add(7 * 24 * time.Hour))
			f.tick(t)
			for i, want := range []bool{false, true, true} {
				if got := has("blob_upload_requests", "blob_id", requests[i]); got != want {
					t.Errorf("request %d s from the 7-day cutoff kept = %v, want %v", i-1, got, want)
				}
			}
			move(now.Add(90 * 24 * time.Hour))
			f.tick(t)
			for name, want := range map[string]bool{"before": false, "at": true, "after": true} {
				if got := has("blob_usage_events", "event_id", grants[name]); got != want {
					t.Errorf("usage event %s the 90-day cutoff kept = %v, want %v", name, got, want)
				}
			}
			if !has("blob_usage_events", "event_id", late) {
				t.Error("a transition younger than 90 days went because its object is older")
			}
			move(now.Add(90*24*time.Hour + 2*time.Second))
			f.tick(t)
			if n := f.number(t, `SELECT count(*) FROM blob_usage_events WHERE julianday(at)<=julianday(?)`, envelope.FormatTime(now.Add(time.Second))); n != 0 {
				t.Errorf("%d usage events are left past 90 days", n)
			}
			if n := f.number(t, `SELECT count(*) FROM blob_upload_requests`); n != 0 {
				t.Errorf("%d upload requests are left past 7 days", n)
			}
		})
	}
}
