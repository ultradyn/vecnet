package testhub

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// Commits runs f and returns how many transactions the hub's database
// committed meanwhile, read from the write-ahead log: one commit is one fsync
// on a FULL store. It empties the log first, so f must stay below an
// automatic checkpoint (1000 pages) and no other work may run beside it.
func (e *Env) Commits(t *testing.T, f func()) int {
	t.Helper()
	var busy, frames, moved int
	if err := e.Hub.DB.QueryRowContext(context.Background(), `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &moved); err != nil || busy != 0 {
		t.Fatalf("testhub: empty the write-ahead log: busy=%d %v", busy, err)
	}
	f()
	wal, err := os.ReadFile(filepath.Join(e.Hub.Cfg.DataDir, "hub.db-wal"))
	if err != nil {
		t.Fatalf("testhub: read the write-ahead log: %v", err)
	}
	const header, frameHeader = 32, 24
	if len(wal) < header {
		return 0
	}
	frame := frameHeader + int(binary.BigEndian.Uint32(wal[8:]))
	n := 0
	for at := header; at+frame <= len(wal); at += frame {
		// A commit frame records the database size; every other frame has 0.
		if binary.BigEndian.Uint32(wal[at+4:]) != 0 {
			n++
		}
	}
	return n
}
