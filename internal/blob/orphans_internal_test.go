package blob

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/store"
)

func newOrphanStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s, err := Open(filepath.Join(dir, "blobs"), db, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func putText(t *testing.T, s *Store, text string) string {
	t.Helper()
	m, err := s.Put(context.Background(), "peer_A", strings.NewReader(text), "text/plain", 0)
	if err != nil {
		t.Fatal(err)
	}
	return m.SHA256
}

// leave makes sha's file what a stop inside GC leaves behind: no row, and last
// written age ago.
func leave(t *testing.T, s *Store, sha string, age time.Duration) {
	t.Helper()
	if _, err := s.DB.Exec(`DELETE FROM blobs WHERE sha256=?`, sha); err != nil {
		t.Fatal(err)
	}
	backdate(t, s.path(sha), age)
}

func backdate(t *testing.T, path string, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func stored(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

func TestGCRemovesFilesWithoutRow(t *testing.T) {
	s := newOrphanStore(t)
	left, fresh, kept := putText(t, s, "left behind"), putText(t, s, "just written"), putText(t, s, "has a row")
	leave(t, s, left, UnreferencedGrace+time.Hour)
	leave(t, s, fresh, UnreferencedGrace-time.Hour)
	backdate(t, s.path(kept), 1000*time.Hour)
	// Nothing the store wrote: not a hash, and a hash in another one's place.
	notes := filepath.Join(filepath.Dir(s.path(kept)), "notes.txt")
	misplaced := filepath.Join(filepath.Dir(s.path(kept)), strings.Repeat("0", 64))
	for _, path := range []string{notes, misplaced} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		backdate(t, path, 1000*time.Hour)
	}

	n, err := s.GC(context.Background())
	if err != nil || n != 0 {
		t.Fatalf("GC = %d, %v; want no blob removed", n, err)
	}
	if stored(t, s.path(left)) {
		t.Error("a file without a row survived")
	}
	for name, path := range map[string]string{"fresh": s.path(fresh), "with a row": s.path(kept), "with another name": notes, "in another place": misplaced} {
		if !stored(t, path) {
			t.Errorf("the file %s is gone", name)
		}
	}
}

func TestGCFileSweepIsBoundedAndResumes(t *testing.T) {
	old := orphanEntries
	orphanEntries = 5
	t.Cleanup(func() { orphanEntries = old })
	s := newOrphanStore(t)
	var left []string
	for i := range 12 {
		sha := putText(t, s, fmt.Sprint("text ", i))
		if i%2 == 0 {
			leave(t, s, sha, UnreferencedGrace+time.Hour)
			left = append(left, sha)
		}
	}
	count := func() (n int) {
		for _, sha := range left {
			if stored(t, s.path(sha)) {
				n++
			}
		}
		return n
	}
	for calls := 1; ; calls++ {
		before := count()
		if _, err := s.GC(context.Background()); err != nil {
			t.Fatal(err)
		}
		now := count()
		if before-now > orphanEntries {
			t.Fatalf("one call removed %d files, over its limit of %d entries", before-now, orphanEntries)
		}
		if now == 0 {
			if calls == 1 {
				t.Fatal("one call looked at every file")
			}
			break
		}
		if calls == 20 {
			t.Fatalf("%d files are left after %d calls", now, calls)
		}
	}
	// The next round starts over.
	again := putText(t, s, "text 0")
	leave(t, s, again, UnreferencedGrace+time.Hour)
	for calls := 0; stored(t, s.path(again)); calls++ {
		if calls == 20 {
			t.Fatal("a file left behind after the first round is never found")
		}
		if _, err := s.GC(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

// An upload of the same bytes keeps a file left behind and commits its row only
// afterwards. The file is old, so only the lock and the second look at the row
// keep the sweep off it.
func TestGCFileSweepBesideUpload(t *testing.T) {
	s := newOrphanStore(t)
	t.Cleanup(func() { removeFile = os.Remove })
	removed := 0
	removeFile = func(path string) error {
		if removed++; s.mu.TryLock() {
			s.mu.Unlock()
			t.Error("the sweep removes a file while an upload may be keeping it")
		}
		return os.Remove(path)
	}
	sha := putText(t, s, "shared")
	leave(t, s, sha, UnreferencedGrace+time.Hour)
	if err := s.removeOrphan(context.Background(), sha); err != nil || removed != 1 {
		t.Fatalf("removals = %d, %v; want 1", removed, err)
	}
	// The row came between the sweep's first look and its removal.
	sha = putText(t, s, "shared")
	backdate(t, s.path(sha), UnreferencedGrace+time.Hour)
	if err := s.removeOrphan(context.Background(), sha); err != nil || removed != 1 {
		t.Fatalf("removals = %d, %v; want none for a file whose row has come", removed-1, err)
	}

	for i := range 20 {
		text := fmt.Sprint("shared ", i)
		sha := putText(t, s, text)
		leave(t, s, sha, UnreferencedGrace+time.Hour)
		var wg sync.WaitGroup
		wg.Go(func() {
			if err := s.sweepOrphans(context.Background()); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if _, err := s.Put(context.Background(), "peer_A", strings.NewReader(text), "text/plain", 0); err != nil {
				t.Error(err)
			}
		})
		wg.Wait()
		if !stored(t, s.path(sha)) {
			t.Fatalf("round %d: the upload has a row but its file is gone", i)
		}
	}
}

func TestGCFileSweepKeepsFilesWhenLookupFails(t *testing.T) {
	s := newOrphanStore(t)
	left := putText(t, s, "left behind")
	leave(t, s, left, UnreferencedGrace+time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.sweepOrphans(ctx); err == nil {
		t.Error("the sweep hid a failed lookup")
	}
	if !stored(t, s.path(left)) {
		t.Error("a file went without its row being looked up")
	}
}
