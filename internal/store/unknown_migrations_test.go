package store

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestUnknownMigrations(t *testing.T) {
	ctx := context.Background()
	empty := filepath.Join(t.TempDir(), "hub.db")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	unused, err := OpenReadOnly(empty)
	if err != nil {
		t.Fatal(err)
	}
	defer unused.Close()
	if got, err := UnknownMigrations(ctx, unused.DB); err != nil || len(got) != 0 {
		t.Errorf("a database without tables: %v, %v; want none", got, err)
	}
	if _, err := unused.Exec(`CREATE TABLE t(x)`); err == nil {
		t.Error("OpenReadOnly gave a database that can be written")
	}
	db, err := OpenWithSynchronous(filepath.Join(t.TempDir(), "hub.db"), "normal")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got, err := UnknownMigrations(ctx, db.DB); err != nil || len(got) != 0 {
		t.Errorf("a new database: %v, %v; want none", got, err)
	}
	if _, err := db.Exec(`INSERT INTO schema_migrations(name, sha256, applied_at) VALUES ('9999_later.sql', '', ''), ('9998_later.sql', '', '')`); err != nil {
		t.Fatal(err)
	}
	if got, err := UnknownMigrations(ctx, db.DB); err != nil || !slices.Equal(got, []string{"9998_later.sql", "9999_later.sql"}) {
		t.Errorf("%v, %v; want the two later ones", got, err)
	}
}
