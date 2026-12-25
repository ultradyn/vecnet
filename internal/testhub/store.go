package testhub

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/store"
)

// The template is a closed, checkpointed, fully migrated empty database, not a
// live shared store. Keep only its bytes, so no temporary directory outlives
// setup. Each fixture gets its own file, pool, transactions and identity.
var emptyStoreImage = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "vecnet-test-schema-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "hub.db")
	db, err := store.OpenWithSynchronous(path, "normal")
	if err != nil {
		return nil, err
	}
	if err := db.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
})

// FreshStore opens an independent disposable store without reapplying every
// migration for every fixture. Disposable logical fixtures explicitly use
// NORMAL; production defaults, migrations and power-loss/durability contracts
// use store.Open directly (FULL by default).
// The caller owns the path; the handle is closed at test cleanup.
func FreshStore(t *testing.T, path string) *store.DB {
	t.Helper()
	image, err := emptyStoreImage()
	if err != nil {
		t.Fatal(err)
	}
	// Never overwrite an existing database or silently discard its WAL.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := file.Write(image)
	closeErr := file.Close()
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	db := OpenFixtureStore(t, path)
	// These normally come from migrations. Never share signing/sealing material
	// between independent hubs just because they share a schema image.
	if err := db.Tx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE meta SET value=lower(hex(randomblob(32))) WHERE key IN ('hub_key','hub_identity_seed')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return db
}

// OpenFixtureStore opens or reopens an existing disposable logical fixture with
// per-database NORMAL policy. It must not be used for fsync/power-loss contract
// tests; those use store.Open. Every pooled connection gets the same explicit
// policy without modifying the process environment, including parallel tests.
func OpenFixtureStore(t *testing.T, path string) *store.DB {
	t.Helper()
	db, err := store.OpenWithSynchronous(path, "normal")
	if err != nil {
		t.Fatal(err)
	}
	db.CheckNesting()
	t.Cleanup(func() { closeUnsynced(db) })
	return db
}

// LockElsewhere takes the hub's write lock as another process would, until
// release is called, and makes the hub wait for it for 50 ms only.
func (e *Env) LockElsewhere(t *testing.T) (release func()) {
	t.Helper()
	if _, err := e.Hub.DB.Writer.Exec(`PRAGMA busy_timeout=50`); err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(e.Hub.Cfg.DataDir, "hub.db"))+"?_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(func() { tx.Rollback(); other.Close() })
	t.Cleanup(release)
	return release
}

// OneConnection leaves the hub a single connection for reads and writes, so that a
// read outside the transaction it belongs to waits for itself.
func (e *Env) OneConnection(t *testing.T) {
	t.Helper()
	writer := e.Hub.DB.Writer
	e.Hub.DB.Writer = nil
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	e.Hub.DB.SetMaxOpenConns(1)
}

// closeUnsynced closes a finished fixture. The last connection to close, which is
// one for reads, checkpoints, and under NORMAL that flushes the whole file to disk
// just before the test directory is deleted. A leaked connection costs one second
// here and loses the saving, nothing else.
func closeUnsynced(db *store.DB) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	db.SetMaxOpenConns(1)
	_, _ = db.DB.ExecContext(ctx, `PRAGMA synchronous=OFF`) // does nothing in a transaction
	db.Close()
}
