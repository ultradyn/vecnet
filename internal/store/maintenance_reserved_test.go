package store_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/XertroV/vecnet/internal/store"
)

// Reserved bytes shrink the usable page, so pointer maps sit closer together.
// A slice that takes the count for zero looks for them on the wrong pages.
func TestMaintainReadsReservedBytesFromHeader(t *testing.T) {
	const pageSize, reserved = 4096, 32
	path := filepath.Join(t.TempDir(), "hub.db")
	open := func(params string) *store.DB {
		t.Helper()
		pool, err := sql.Open("sqlite", "file:"+path+params)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pool.Close() })
		return &store.DB{DB: pool}
	}
	seed := open("?_pragma=page_size(4096)&_pragma=auto_vacuum(INCREMENTAL)")
	if _, err := seed.Exec("PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	// The driver cannot set reserved bytes, so edit the only page while the file
	// is closed: the count, then the start of the empty schema's cell area.
	image, err := os.ReadFile(path)
	if err != nil || len(image) != pageSize {
		t.Fatalf("seed file has %d bytes, want one page: %v", len(image), err)
	}
	image[20] = reserved
	image[105], image[106] = (pageSize-reserved)>>8, (pageSize-reserved)&0xff
	if err := os.WriteFile(path, image, 0o600); err != nil {
		t.Fatal(err)
	}

	db := open(unsyncedParams)
	freedPages(t, db)
	var check string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&check); err != nil || check != "ok" {
		t.Fatalf("edited fixture is not a sound database: %s %v", check, err)
	}
	stride := int64(pageSize-reserved)/5 + 1
	boundary := 2 + stride
	pages := pragmaInt(t, db, "page_count")
	if pages < boundary+2 || pages >= boundary+stride {
		t.Fatalf("fixture must end just past pointer map %d: pages=%d", boundary, pages)
	}
	opts := store.MaintenanceOptions{
		ReclaimPages: 1, Target: maintenanceUntimed,
		AvailableBytes: func(context.Context) (int64, error) { return 1 << 40, nil },
	}
	for ; pages > boundary+1; pages-- {
		r, err := db.Maintain(context.Background(), opts)
		if err != nil || r.ReclaimedPages != 1 {
			t.Fatalf("one-page slice at %d pages: %+v %v", pages, r, err)
		}
	}
	r, err := db.Maintain(context.Background(), opts)
	if err != nil || r.ReclaimedPages != 0 || r.After.PageCount != boundary+1 {
		t.Fatalf("one-page slice did not stop at pointer map %d: %+v %v", boundary, r, err)
	}
}
