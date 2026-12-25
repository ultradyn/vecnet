package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
)

// Upgrading an existing hub must neither invent runtime status nor modify
// manual presence/quota; the new table must reject orphans and duplicate peers.
func TestRuntimeStatusMigrationUpgrade(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "upgrade.db")+"?"+dsnParams)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE schema_migrations(name TEXT PRIMARY KEY,sha256 TEXT NOT NULL,applied_at TEXT NOT NULL) STRICT`); err != nil {
		t.Fatal(err)
	}
	migs, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	var pending []string
	for _, m := range migs {
		if m.name >= "0037" {
			pending = append(pending, m.name)
			continue
		}
		if _, err := applyOne(ctx, db, m); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`INSERT INTO principals(prn_id,name,created_at) VALUES ('prn_runtime','runtime principal','2026-11-15T00:00:00.000Z')`,
		`INSERT INTO peers(peer_id,prn_id,name,kind,enrolled_at,presence_state,presence_at,capabilities,quota,note) VALUES ('peer_runtime','prn_runtime','runtime peer','session','2026-11-15T00:00:00.000Z','working','2026-11-15T00:00:00.000Z','["manual"]','{"weekly_remaining_pct":42}','manual note')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	var prior string
	if err := db.QueryRow(`SELECT max(name) FROM schema_migrations`).Scan(&prior); err != nil || prior != "0036_thread_archive.sql" {
		t.Fatalf("fixture must match deployed migration 0036: %s, %v", prior, err)
	}
	if applied, err := Migrate(ctx, db); err != nil || !reflect.DeepEqual(applied, pending) {
		t.Fatalf("runtime upgrade=%v err=%v", applied, err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM peer_runtime_status`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("upgrade should not invent status: rows=%d err=%v", n, err)
	}
	var state, caps, quota, note string
	if err := db.QueryRow(`SELECT presence_state,capabilities,quota,note FROM peers WHERE peer_id='peer_runtime'`).Scan(&state, &caps, &quota, &note); err != nil {
		t.Fatal(err)
	}
	if state != "working" || caps != `["manual"]` || quota != `{"weekly_remaining_pct":42}` || note != "manual note" {
		t.Fatalf("manual fields changed: %q %q %q %q", state, caps, quota, note)
	}
	insert := `INSERT INTO peer_runtime_status(peer_id,runtime,state,delivery,updated_at,expires_at) VALUES (?,'codex','idle','ready','2026-11-15T00:00:00.000Z','2026-11-15T00:01:00.000Z')`
	if _, err := db.Exec(insert, "peer_missing"); err == nil {
		t.Fatal("orphan status accepted")
	}
	if _, err := db.Exec(insert, "peer_runtime"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(insert, "peer_runtime"); err == nil {
		t.Fatal("duplicate status accepted")
	}
	for _, q := range []string{`UPDATE peer_runtime_status SET state='unknown'`, `UPDATE peer_runtime_status SET state='offline'`, `UPDATE peer_runtime_status SET reason='stale'`, `UPDATE peer_runtime_status SET version=''`, `UPDATE peer_runtime_status SET expires_at=updated_at`} {
		if _, err := db.Exec(q); err == nil {
			t.Fatalf("invalid stored status accepted: %s", q)
		}
	}
	if applied, err := Migrate(ctx, db); err != nil || len(applied) != 0 {
		t.Fatalf("reapply=%v err=%v", applied, err)
	}
}

// 0042 widens the reason list by rebuilding the table. Every stored report must
// survive with its columns, and the table must keep its key and its other checks.
func TestRuntimeStatusSystemErrorMigrationKeepsReports(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "upgrade.db")+"?"+dsnParams)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE schema_migrations(name TEXT PRIMARY KEY,sha256 TEXT NOT NULL,applied_at TEXT NOT NULL) STRICT`); err != nil {
		t.Fatal(err)
	}
	migs, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migs {
		if m.name >= "0042" {
			continue
		}
		if _, err := applyOne(ctx, db, m); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`INSERT INTO principals(prn_id,name,created_at) VALUES ('prn_a','a','2026-11-15T00:00:00.000Z')`,
		`INSERT INTO peers(peer_id,prn_id,name,kind,enrolled_at) VALUES ('peer_a','prn_a','a','session','2026-11-15T00:00:00.000Z'),('peer_b','prn_a','b','session','2026-11-15T00:00:00.000Z'),('peer_c','prn_a','c','session','2026-11-15T00:00:00.000Z')`,
		`INSERT INTO peer_runtime_status(peer_id,runtime,state,delivery,reason,version,updated_at,expires_at) VALUES
			('peer_a','codex','working','ready',NULL,'0.170.0','2026-11-15T00:00:00.000Z','2026-11-15T00:01:00.000Z'),
			('peer_b','codex','offline','unavailable','not_loaded',NULL,'2026-11-15T00:00:01.500Z','2026-11-15T00:01:01.500Z')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// The table definition without its name and reason list, its indexes, columns
	// and foreign keys, and every row.
	describe := func() []string {
		t.Helper()
		var out []string
		for _, q := range []string{
			`SELECT replace(replace(replace(sql,'"',''),' ',''),',''system_error''','') FROM sqlite_schema WHERE name='peer_runtime_status'`,
			`SELECT name||':'||"unique"||':'||origin FROM pragma_index_list('peer_runtime_status') ORDER BY name`,
			`SELECT name||':'||type||':'||"notnull"||':'||pk FROM pragma_table_info('peer_runtime_status') ORDER BY cid`,
			`SELECT "table"||':'||"from"||':'||"to"||':'||on_delete FROM pragma_foreign_key_list('peer_runtime_status')`,
			`SELECT json_array(rowid,peer_id,runtime,state,delivery,reason,version,updated_at,expires_at) FROM peer_runtime_status ORDER BY peer_id`,
		} {
			rows, err := db.Query(q)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var s string
				if err := rows.Scan(&s); err != nil {
					t.Fatal(err)
				}
				out = append(out, s)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	before := describe()
	if applied, err := Migrate(ctx, db); err != nil || len(applied) == 0 || applied[0] != "0042_runtime_status_system_error.sql" {
		t.Fatalf("applied=%v err=%v", applied, err)
	}
	if after := describe(); !reflect.DeepEqual(before, after) {
		t.Fatalf("the rebuild changed the table:\nbefore %q\nafter  %q", before, after)
	}
	insert := `INSERT INTO peer_runtime_status(peer_id,runtime,state,delivery,reason,updated_at,expires_at) VALUES (?,'codex','blocked','unavailable',?,'2026-11-15T00:00:00.000Z','2026-11-15T00:01:00.000Z')`
	if _, err := db.Exec(insert, "peer_c", "system_error"); err != nil {
		t.Fatalf("the new reason is refused: %v", err)
	}
	if _, err := db.Exec(insert, "peer_missing", "system_error"); err == nil {
		t.Fatal("orphan status accepted")
	}
	if _, err := db.Exec(`UPDATE peer_runtime_status SET reason='anything'`); err == nil {
		t.Fatal("unknown reason accepted")
	}
	if _, err := db.Exec(`DELETE FROM peers WHERE peer_id='peer_c'`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM peer_runtime_status`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("a deleted peer must take its report along: rows=%d err=%v", n, err)
	}
}
