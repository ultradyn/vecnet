//go:build linux

package agystate

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/localapi"
)

const (
	conversation = "aaaaaaaa-0000-4000-8000-000000000001"

	table = `CREATE TABLE conversation_summaries (conversation_id text, title text NOT NULL DEFAULT "",
		status text NOT NULL DEFAULT "", PRIMARY KEY (conversation_id))`
	row = `INSERT INTO conversation_summaries VALUES ('` + conversation + `', 'a title', 'CASCADE_RUN_STATUS_IDLE')`
)

// summaries is agy's data directory with a database that these statements made,
// and the one connection to it, which stays open as agy's does.
func summaries(t *testing.T, statements ...string) (dir string, db *sql.DB) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "100% of #1?")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn(filepath.Join(dir, "conversation_summaries.db"), ""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	run(t, db, append([]string{`PRAGMA journal_mode = WAL`, `PRAGMA synchronous = OFF`}, statements...)...)
	return dir, db
}

func run(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, s := range statements {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func files(t *testing.T, dir string) (names []string) {
	t.Helper()
	all, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range all {
		names = append(names, f.Name())
	}
	return names
}

// read reads the conversation, which must not change what is in dir.
func read(t *testing.T, dir string) (Row, error) {
	t.Helper()
	before := files(t, dir)
	got, err := Read(t.Context(), dir, conversation)
	if after := files(t, dir); !slices.Equal(after, before) {
		t.Errorf("reading made %q out of %q", after, before)
	}
	return got, err
}

func TestAgyStateRead(t *testing.T) {
	want := func(t *testing.T, dir string, want Row) {
		t.Helper()
		if got, err := read(t, dir); err != nil || got != want {
			t.Errorf("%+v, %v; want %+v", got, err, want)
		}
	}
	idle := Row{Title: "a title", Status: "CASCADE_RUN_STATUS_IDLE"}
	const wal, shm = "conversation_summaries.db-wal", "conversation_summaries.db-shm"

	t.Run("while agy runs", func(t *testing.T) {
		dir, db := summaries(t, table, row)
		if !slices.Contains(files(t, dir), wal) {
			t.Fatalf("no -wal file in %q", files(t, dir))
		}
		want(t, dir, idle)
		run(t, db, `BEGIN IMMEDIATE`, `UPDATE conversation_summaries SET title = 'new', status = 'CASCADE_RUN_STATUS_RUNNING'`)
		want(t, dir, idle)
		run(t, db, `COMMIT`)
		want(t, dir, Row{Title: "new", Status: "CASCADE_RUN_STATUS_RUNNING"})
	})
	t.Run("after agy has ended", func(t *testing.T) {
		dir, db := summaries(t, table, row)
		db.Close()
		if all := files(t, dir); len(all) != 1 {
			t.Fatalf("%q, want the database alone", all)
		}
		want(t, dir, idle)
	})
	t.Run("after agy was killed", func(t *testing.T) {
		dir, _ := summaries(t, table, row)
		left := t.TempDir()
		if err := os.CopyFS(left, os.DirFS(dir)); err != nil {
			t.Fatal(err)
		}
		if all := files(t, left); len(all) != 3 {
			t.Fatalf("%q, want all three files", all)
		}
		want(t, left, idle)
	})
	// Neither a lock nor a missing row or file says that the format is unknown.
	for name, dir := range map[string]func(t *testing.T) string{
		"no such conversation": func(t *testing.T) string { dir, _ := summaries(t, table); return dir },
		"no database":          func(t *testing.T) string { return t.TempDir() },
		"a -wal file without its -shm file": func(t *testing.T) string {
			dir, db := summaries(t, table, row)
			left, err := os.ReadFile(filepath.Join(dir, wal))
			db.Close()
			if err = errors.Join(err, os.WriteFile(filepath.Join(dir, wal), left, 0o600)); err != nil {
				t.Fatal(err)
			}
			if slices.Contains(files(t, dir), shm) {
				t.Fatal("there is a -shm file")
			}
			return dir
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := read(t, dir(t)); err == nil || errors.Is(err, ErrFormat) {
				t.Errorf("%+v, %v; want an error other than ErrFormat", got, err)
			}
		})
	}
	for name, dir := range map[string]func(t *testing.T) string{
		"no table":        func(t *testing.T) string { dir, _ := summaries(t, `CREATE TABLE other (x)`); return dir },
		"a column less":   func(t *testing.T) string { dir, _ := summaries(t, table, row, dropStatus); return dir },
		"not a database":  func(t *testing.T) string { return text(t, "conversations, in some other format") },
		"an empty file":   func(t *testing.T) string { return text(t, "") },
		"less, and ended": func(t *testing.T) string { dir, db := summaries(t, table, row, dropStatus); db.Close(); return dir },
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := read(t, dir(t)); !errors.Is(err, ErrFormat) {
				t.Errorf("%+v, %v; want ErrFormat", got, err)
			}
		})
	}
}

const dropStatus = `ALTER TABLE conversation_summaries DROP COLUMN status`

// text is a data directory whose database file holds s.
func text(t *testing.T, s string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "conversation_summaries.db"), []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A hook waits for this, and has 300 ms for everything.
func TestAgyStateLocked(t *testing.T) {
	dir, db := summaries(t, table, row, `PRAGMA locking_mode = EXCLUSIVE`, `UPDATE conversation_summaries SET title = 'x'`)
	defer db.Close()
	var took time.Duration
	for range 5 { // a busy machine can be slow once
		start := time.Now()
		if got, err := read(t, dir); err == nil || errors.Is(err, ErrFormat) {
			t.Fatalf("%+v, %v; want the error of a locked database", got, err)
		}
		if took = time.Since(start); took < 200*time.Millisecond {
			return
		}
	}
	t.Errorf("an answer took %s, want less than 200ms", took)
}

func TestAgyUpdatedFormats(t *testing.T) {
	const tableWithTime = `CREATE TABLE conversation_summaries (conversation_id text, title text NOT NULL DEFAULT "",
		status text NOT NULL DEFAULT "", last_modified_time text, PRIMARY KEY (conversation_id))`
	for _, tc := range []struct {
		name string
		raw  string
		want time.Time
	}{
		{"utc offset", "'2026-12-24 10:00:00+00:00'", time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)},
		{"fractional non-utc", "'2026-12-24 20:00:00.123456789+10:00'", time.Date(2026, 12, 24, 10, 0, 0, 123456789, time.UTC)},
		{"z suffix", "'2026-12-24 10:00:00Z'", time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)},
		{"empty", "''", time.Time{}},
		{"null", "NULL", time.Time{}},
		{"unparseable", "'not-a-time'", time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			insert := `INSERT INTO conversation_summaries VALUES ('` + conversation + `', 'a title', 'CASCADE_RUN_STATUS_IDLE', ` + tc.raw + `)`
			dir, _ := summaries(t, tableWithTime, insert)
			got, err := read(t, dir)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			if tc.want.IsZero() {
				if !got.Updated.IsZero() {
					t.Errorf("Updated = %v, want zero", got.Updated)
				}
			} else if !got.Updated.Equal(tc.want) || got.Updated.Location() != time.UTC {
				t.Errorf("Updated = %v, want %v UTC", got.Updated, tc.want)
			}
		})
	}
}

func TestAgyStateNames(t *testing.T) {
	for status, want := range map[string]localapi.State{
		"CASCADE_RUN_STATUS_RUNNING": localapi.StateWorking, "CASCADE_RUN_STATUS_IDLE": localapi.StateIdle,
		"X": localapi.StateUnknown, "": localapi.StateUnknown,
	} {
		if got := State(status); got != want {
			t.Errorf("%q: %q, want %q", status, got, want)
		}
	}
}
