package store

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// peerLifecycleOld is a database as the migration finds it, with one principal.
func peerLifecycleOld(t *testing.T) *sql.DB {
	t.Helper()
	db := a1Raw(t)
	a1Exec(t, db, `CREATE TABLE schema_migrations(name TEXT PRIMARY KEY,sha256 TEXT NOT NULL,applied_at TEXT NOT NULL) STRICT`)
	migs, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migs {
		if m.name >= "0043" {
			continue
		}
		if _, err := applyOne(context.Background(), db, m); err != nil {
			t.Fatal(err)
		}
	}
	a1Exec(t, db, `INSERT INTO principals(prn_id,name,created_at) VALUES ('prn_a','a','2026-11-01T00:00:00.000Z')`)
	return db
}

func peerLifecycleMigrate(t *testing.T, db *sql.DB) {
	t.Helper()
	applied, err := Migrate(context.Background(), db)
	if err != nil || len(applied) == 0 || applied[0] != "0043_peer_lifecycle.sql" {
		t.Fatalf("applied=%v err=%v", applied, err)
	}
	if applied, err := Migrate(context.Background(), db); err != nil || len(applied) != 0 {
		t.Fatalf("reapply=%v err=%v", applied, err)
	}
}

// The unarchive of older hubs blanked enrolled_at. The date comes back from the
// audit log, and no peer becomes idle by that.
func TestPeerLifecycleMigrationRestoresEnrolledAt(t *testing.T) {
	db := peerLifecycleOld(t)
	for _, q := range []string{
		`INSERT INTO peers(peer_id,prn_id,name,kind,enrolled_at,last_seen,unarchived_at) VALUES
			('peer_added','prn_a','added','session','','2026-11-12T00:00:00.000Z',NULL),
			('peer_created','prn_a','created','session','','2026-11-12T00:00:00.000Z','2026-11-20T00:00:00.000Z'),
			('peer_unseen','prn_a','unseen','session','',NULL,NULL),
			('peer_no_unarchive','prn_a','no unarchive row','session','','2026-11-12T00:00:00.000Z',NULL),
			('peer_unknown','prn_a','unknown','session','',NULL,NULL),
			('peer_kept','prn_a','kept','session','2026-11-02T00:00:00.000Z',NULL,NULL)`,
		`INSERT INTO audit(at,actor,action,target_ids) VALUES
			('2026-11-03T00:00:00.000Z','operator','peer_add','["peer_added","prn_a"]'),
			('2026-11-04T00:00:00.000Z','operator','peer_add','["peer_added","prn_a"]'),
			('2026-11-05T00:00:00.000Z','prn_a','peer_create','["peer_created","prn_a"]'),
			('2026-11-03T00:00:00.000Z','operator','peer_add','["peer_unseen","prn_a"]'),
			('2026-11-03T00:00:00.000Z','operator','peer_add','["peer_no_unarchive","prn_a"]'),
			('2026-11-09T00:00:00.000Z','operator','peer_add','["peer_kept","prn_a"]'),
			('2026-11-10T00:00:00.000Z','operator','peer_unarchive','["peer_added"]'),
			('2026-11-11T00:00:00.000Z','operator','peer_unarchive','["peer_added"]'),
			('2026-11-10T00:00:00.000Z','operator','peer_unarchive','["peer_unseen"]'),
			('2026-11-10T00:00:00.000Z','operator','peer_unarchive','["peer_unknown"]'),
			('2026-11-01T00:00:00.000Z','operator','peer_move','["peer_unknown","prn_a"]'),
			('2026-11-01T00:00:00.000Z','operator','peer_add','[]')`,
	} {
		a1Exec(t, db, q)
	}
	before := time.Now().UTC().Add(-time.Minute).Format(routeAttemptTimeFormat)
	peerLifecycleMigrate(t, db)
	const now = "the time of the migration"
	for peer, want := range map[string][2]string{
		"peer_added":   {"2026-11-03T00:00:00.000Z", "2026-11-11T00:00:00.000Z"},
		"peer_created": {"2026-11-05T00:00:00.000Z", "2026-11-20T00:00:00.000Z"},
		// Never seen, so its age was unknown and the sweep left it alone. The old
		// date of its unarchive would have it archived within the hour.
		"peer_unseen":       {"2026-11-03T00:00:00.000Z", now},
		"peer_no_unarchive": {"2026-11-03T00:00:00.000Z", now},
		"peer_unknown":      {"", ""},
		"peer_kept":         {"2026-11-02T00:00:00.000Z", ""},
	} {
		var got [2]string
		if err := db.QueryRow(`SELECT enrolled_at, coalesce(unarchived_at,'') FROM peers WHERE peer_id=?`, peer).Scan(&got[0], &got[1]); err != nil {
			t.Fatal(err)
		}
		if want[1] == now {
			if _, err := time.Parse(routeAttemptTimeFormat, got[1]); err != nil || len(got[1]) != 24 || got[1] < before {
				t.Errorf("%s: unarchived_at = %q, want the time of the migration", peer, got[1])
			}
			got[1] = now
		}
		if got != want {
			t.Errorf("%s: enrolled_at, unarchived_at = %q, want %q", peer, got, want)
		}
	}
}

// Who stopped a peer comes from its latest change. What the log does not tell
// counts as the operator.
func TestPeerLifecycleMigrationBackfillsDisabledBy(t *testing.T) {
	db := peerLifecycleOld(t)
	for _, q := range []string{
		`INSERT INTO peers(peer_id,prn_id,name,kind,enrolled_at,created_by,disabled,archived_at) VALUES
			('peer_own','prn_a','own','session','2026-11-02T00:00:00.000Z','prn_a',1,NULL),
			('peer_operator','prn_a','operator','session','2026-11-02T00:00:00.000Z','prn_a',1,NULL),
			('peer_archived','prn_a','archived','session','2026-11-02T00:00:00.000Z','prn_a',1,'2026-11-05T00:00:00.000Z'),
			('peer_unarchived','prn_a','unarchived','session','2026-11-02T00:00:00.000Z','prn_a',1,NULL),
			('peer_silent','prn_a','no rows','session','2026-11-02T00:00:00.000Z','prn_a',1,NULL),
			('peer_by_hand','prn_a','disabled by hand','session','2026-11-02T00:00:00.000Z','prn_a',1,NULL),
			('peer_enrolled','prn_a','enrolled','session','2026-11-02T00:00:00.000Z',NULL,1,NULL),
			('peer_enabled','prn_a','enabled','session','2026-11-02T00:00:00.000Z','prn_a',0,NULL)`,
		`INSERT INTO audit(at,actor,action,target_ids) VALUES
			('2026-11-03T00:00:00.000Z','operator','peer_disable','["peer_own"]'),
			('2026-11-03T00:00:01.000Z','prn_a','peer_enable','["peer_own"]'),
			('2026-11-03T00:00:02.000Z','prn_a','peer_disable','["peer_own"]'),
			('2026-11-03T00:00:00.000Z','prn_a','peer_disable','["peer_operator"]'),
			('2026-11-03T00:00:01.000Z','prn_a','peer_enable','["peer_operator"]'),
			('2026-11-03T00:00:02.000Z','operator','peer_disable','["peer_operator"]'),
			('2026-11-03T00:00:00.000Z','prn_a','peer_disable','["peer_archived"]'),
			('2026-11-05T00:00:00.000Z','hub','peer_archive','["peer_archived"]'),
			('2026-11-03T00:00:00.000Z','prn_a','peer_disable','["peer_unarchived"]'),
			('2026-11-05T00:00:00.000Z','operator','peer_archive','["peer_unarchived"]'),
			('2026-11-06T00:00:00.000Z','operator','peer_unarchive','["peer_unarchived"]'),
			('2026-11-03T00:00:00.000Z','prn_a','peer_disable','["peer_by_hand"]'),
			('2026-11-04T00:00:00.000Z','prn_a','peer_enable','["peer_by_hand"]'),
			('2026-11-03T00:00:00.000Z','operator','peer_disable','["peer_enrolled"]'),
			('2026-11-03T00:00:00.000Z','prn_a','peer_disable','["peer_enabled"]'),
			('2026-11-04T00:00:00.000Z','prn_a','peer_enable','["peer_enabled"]')`,
	} {
		a1Exec(t, db, q)
	}
	peerLifecycleMigrate(t, db)
	for peer, want := range map[string]string{
		"peer_own": "prn_a", "peer_operator": "operator", "peer_archived": "operator", "peer_unarchived": "operator",
		"peer_silent": "operator", "peer_by_hand": "operator", "peer_enrolled": "operator", "peer_enabled": "",
	} {
		var got string
		if err := db.QueryRow(`SELECT coalesce(disabled_by,'') FROM peers WHERE peer_id=?`, peer).Scan(&got); err != nil || got != want {
			t.Errorf("%s: disabled_by = %q, %v; want %q", peer, got, err, want)
		}
	}
}

// A peer that is archived, or was and is still stopped, loses what its archive
// left of an OAuth login. A login of a peer in use, or one made after the archive,
// is not touched.
func TestPeerLifecycleMigrationEndsArchivedLogins(t *testing.T) {
	db := peerLifecycleOld(t)
	for _, q := range []string{
		`INSERT INTO principals(prn_id,name,created_at) VALUES ('prn_live','l','2026-11-01T00:00:00.000Z'),('prn_gone','g','2026-11-01T00:00:00.000Z'),
			('prn_back','b','2026-11-01T00:00:00.000Z'),('prn_used','u','2026-11-01T00:00:00.000Z'),('prn_again','n','2026-11-01T00:00:00.000Z'),
			('prn_both','o','2026-11-01T00:00:00.000Z'),('prn_stale','t','2026-11-01T00:00:00.000Z')`,
		`INSERT INTO peers(peer_id,prn_id,name,kind,enrolled_at,disabled,archived_at) VALUES
			('peer_live','prn_live','live','dot','2026-11-02T00:00:00.000Z',0,NULL),
			('peer_gone','prn_gone','gone','dot','2026-11-02T00:00:00.000Z',1,'2026-11-05T00:00:00.000Z'),
			('peer_back','prn_back','unarchived','dot','2026-11-02T00:00:00.000Z',1,NULL),
			('peer_used','prn_used','unarchived and enabled','dot','2026-11-02T00:00:00.000Z',0,NULL),
			('peer_again','prn_again','linked again, then disabled','dot','2026-11-02T00:00:00.000Z',1,NULL),
			('peer_both','prn_both','archived, enabled, linked','dot','2026-11-02T00:00:00.000Z',0,'2026-11-05T00:00:00.000Z'),
			('peer_stale','prn_stale','archived, enabled','dot','2026-11-02T00:00:00.000Z',0,'2026-11-05T00:00:00.000Z')`,
		`INSERT INTO audit(at,actor,action,target_ids) VALUES
			('2026-11-05T00:00:00.000Z','operator','peer_archive','["peer_gone"]'),('2026-11-05T00:00:00.000Z','operator','peer_archive','["peer_back"]'),
			('2026-11-05T00:00:00.000Z','operator','peer_archive','["peer_used"]'),('2026-11-05T00:00:00.000Z','operator','peer_archive','["peer_again"]')`,
		`INSERT INTO oauth_principals(prn_id,subject,peer_id,created_at) VALUES ('prn_live','s1','peer_live','2026-11-02T00:00:00.000Z'),('prn_gone','s2','peer_gone','2026-11-02T00:00:00.000Z'),
			('prn_back','s3','peer_back','2026-11-02T00:00:00.000Z'),('prn_used','s4','peer_used','2026-11-02T00:00:00.000Z'),('prn_again','s5','peer_again','2026-11-07T00:00:00.000Z'),
			('prn_both','s6','peer_both','2026-11-07T00:00:00.000Z'),('prn_stale','s7','peer_stale','2026-11-02T00:00:00.000Z')`,
		`INSERT INTO oauth_tokens(token_hash,kind,client_id,principal_id,scope,resource,expires_at,revoked_at,created_at) VALUES
			('t_live','refresh','c','prn_live','s','r','2099-01-01T00:00:00.000Z',NULL,'2026-11-02T00:00:00.000Z'),
			('t_gone','refresh','c','prn_gone','s','r','2099-01-01T00:00:00.000Z',NULL,'2026-11-02T00:00:00.000Z'),
			('t_before','refresh','c','prn_gone','s','r','2099-01-01T00:00:00.000Z','2026-11-05T00:00:00.000Z','2026-11-02T00:00:00.000Z')`,
		`INSERT INTO oauth_codes(code_hash,client_id,redirect_uri,scope,code_challenge,resource,principal_id,expires_at) VALUES
			('c_live','c','u','s','h','r','prn_live','2099-01-01T00:00:00.000Z'),('c_gone','c','u','s','h','r','prn_gone','2099-01-01T00:00:00.000Z')`,
	} {
		a1Exec(t, db, q)
	}
	peerLifecycleMigrate(t, db)
	for q, want := range map[string]int{
		`SELECT count(*) FROM oauth_principals WHERE prn_id='prn_back' AND peer_id IS NULL`:                                                                  1,
		`SELECT count(*) FROM oauth_principals WHERE peer_id IN ('peer_used','peer_again','peer_both')`:                                                      3,
		`SELECT count(*) FROM oauth_principals WHERE prn_id='prn_stale' AND peer_id IS NULL`:                                                                 1,
		`SELECT count(*) FROM audit WHERE target_ids='["peer_back","prn_back"]' AND actor='hub'`:                                                             1,
		`SELECT count(*) FROM sqlite_schema WHERE name LIKE '%0043%'`:                                                                                        0,
		`SELECT count(*) FROM oauth_principals WHERE peer_id='peer_live'`:                                                                                    1,
		`SELECT count(*) FROM oauth_principals WHERE prn_id='prn_gone' AND peer_id IS NULL`:                                                                  1,
		`SELECT count(*) FROM oauth_tokens WHERE token_hash='t_live' AND revoked_at IS NULL`:                                                                 1,
		`SELECT count(*) FROM oauth_tokens WHERE token_hash='t_gone' AND length(revoked_at)=24`:                                                              1,
		`SELECT count(*) FROM oauth_tokens WHERE token_hash='t_before' AND revoked_at='2026-11-05T00:00:00.000Z'`:                                            1,
		`SELECT count(*) FROM oauth_codes WHERE code_hash='c_live' AND used_at IS NULL`:                                                                      1,
		`SELECT count(*) FROM oauth_codes WHERE code_hash='c_gone' AND length(used_at)=24`:                                                                   1,
		`SELECT count(*) FROM audit WHERE action='oauth_principal_retire' AND target_ids LIKE '%gone%'`:                                                      1,
		`SELECT count(*) FROM audit WHERE actor='hub' AND target_ids='["peer_gone","prn_gone"]' AND detail='{}' AND length(at)=24 AND at>'2026-11-05T00:00'`: 1,
	} {
		a1Count(t, db, q, want)
	}
}
