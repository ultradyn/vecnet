package store

import (
	"context"
	"database/sql"
	"fmt"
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
// audit log, and no peer becomes idle by that: one without any known time, which
// the idle sweep leaves alone, gets none.
func TestPeerLifecycleMigrationRestoresEnrolledAt(t *testing.T) {
	db := peerLifecycleOld(t)
	for _, q := range []string{
		`INSERT INTO peers(peer_id,prn_id,name,kind,enrolled_at,last_seen,unarchived_at) VALUES
			('peer_added','prn_a','added','session','','2026-11-12T00:00:00.000Z',NULL),
			('peer_created','prn_a','created','session','','2026-11-12T00:00:00.000Z','2026-11-20T00:00:00.000Z'),
			('peer_unseen','prn_a','unseen','session','',NULL,NULL),
			('peer_unseen_since','prn_a','unseen since','session','','','2026-11-20T00:00:00.000Z'),
			('peer_no_unarchive','prn_a','no unarchive row','session','','2026-11-12T00:00:00.000Z',NULL),
			('peer_unknown','prn_a','unknown','session','',NULL,NULL),
			('peer_kept','prn_a','kept','session','2026-11-02T00:00:00.000Z',NULL,NULL)`,
		`INSERT INTO audit(at,actor,action,target_ids) VALUES
			('2026-11-03T00:00:00.000Z','operator','peer_add','["peer_added","prn_a"]'),
			('2026-11-04T00:00:00.000Z','operator','peer_add','["peer_added","prn_a"]'),
			('2026-11-05T00:00:00.000Z','prn_a','peer_create','["peer_created","prn_a"]'),
			('2026-11-03T00:00:00.000Z','operator','peer_add','["peer_unseen","prn_a"]'),
			('2026-11-03T00:00:00.000Z','operator','peer_add','["peer_unseen_since","prn_a"]'),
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
		"peer_added":        {"2026-11-03T00:00:00.000Z", "2026-11-11T00:00:00.000Z"},
		"peer_created":      {"2026-11-05T00:00:00.000Z", "2026-11-20T00:00:00.000Z"},
		"peer_unseen":       {"", ""},
		"peer_unseen_since": {"2026-11-03T00:00:00.000Z", "2026-11-20T00:00:00.000Z"},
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
			('peer_unarchived_last','prn_a','unarchived last','session','2026-11-02T00:00:00.000Z','prn_a',1,NULL),
			('peer_silent','prn_a','no rows','session','2026-11-02T00:00:00.000Z','prn_a',1,NULL),
			('peer_by_hand','prn_a','disabled by hand','session','2026-11-02T00:00:00.000Z','prn_a',1,NULL),
			('peer_enrolled','prn_a','enrolled','session','2026-11-02T00:00:00.000Z',NULL,1,NULL),
			('peer_rotated','prn_a','rotated since','session','2026-11-02T00:00:00.000Z','prn_a',1,NULL),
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
			('2026-11-03T00:00:00.000Z','operator','peer_archive','["peer_unarchived_last"]'),
			('2026-11-04T00:00:00.000Z','prn_a','peer_enable','["peer_unarchived_last"]'),
			('2026-11-05T00:00:00.000Z','prn_a','peer_disable','["peer_unarchived_last"]'),
			('2026-11-06T00:00:00.000Z','operator','peer_unarchive','["peer_unarchived_last"]'),
			('2026-11-03T00:00:00.000Z','prn_a','peer_disable','["peer_by_hand"]'),
			('2026-11-04T00:00:00.000Z','prn_a','peer_enable','["peer_by_hand"]'),
			('2026-11-03T00:00:00.000Z','operator','peer_disable','["peer_enrolled"]'),
			('2026-11-03T00:00:00.000Z','prn_a','peer_disable','["peer_rotated"]'),
			('2026-11-04T00:00:00.000Z','operator','rotate','["peer_rotated"]'),
			('2026-11-03T00:00:00.000Z','prn_a','peer_disable','["peer_enabled"]'),
			('2026-11-04T00:00:00.000Z','prn_a','peer_enable','["peer_enabled"]')`,
	} {
		a1Exec(t, db, q)
	}
	peerLifecycleMigrate(t, db)
	for peer, want := range map[string]string{
		"peer_own": "prn_a", "peer_operator": "operator", "peer_archived": "operator", "peer_unarchived": "operator", "peer_unarchived_last": "operator",
		"peer_silent": "operator", "peer_by_hand": "operator", "peer_enrolled": "operator", "peer_rotated": "prn_a", "peer_enabled": "",
	} {
		var got string
		if err := db.QueryRow(`SELECT coalesce(disabled_by,'') FROM peers WHERE peer_id=?`, peer).Scan(&got); err != nil || got != want {
			t.Errorf("%s: disabled_by = %q, %v; want %q", peer, got, err, want)
		}
	}
}

// lifecycleRow is one audit row of a peer, as {day of 2026-11, actor, action}.
type lifecycleRow [3]string

func lifecycleAt(day string) string { return "2026-11-" + day + "T00:00:00.000Z" }

func lifecycleAudit(t *testing.T, db *sql.DB, peer string, rows []lifecycleRow) {
	t.Helper()
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO audit(at,actor,action,target_ids) VALUES (?,?,?,json_array(?))`, lifecycleAt(r[0]), r[1], r[2], peer); err != nil {
			t.Fatal(err)
		}
	}
}

// A login from before an archive that an older hub made ends if it has no unrevoked
// token: the archive revoked them all, so it was not used since. One that has such a
// token, also an expired one, stays if the peer was enabled after that archive.
func TestPeerLifecycleMigrationEndsArchivedLogins(t *testing.T) {
	const (
		stays  = iota
		unused // ends without an unrevoked token, stays with one
		ends
	)
	cases := map[string]struct {
		login, archived string // days; archived "" for a peer that is not archived
		disabled        bool
		rows            []lifecycleRow
		want            int
	}{
		"never archived":            {login: "02"},
		"disabled only":             {login: "02", disabled: true, rows: []lifecycleRow{{"05", "operator", "peer_disable"}}},
		"archived":                  {login: "02", archived: "05", disabled: true, rows: []lifecycleRow{{"05", "operator", "peer_archive"}}, want: ends},
		"archived by the sweep":     {login: "02", archived: "05", disabled: true, rows: []lifecycleRow{{"05", "hub", "peer_archive"}}, want: ends},
		"archived, no audit row":    {login: "02", archived: "05", disabled: true, want: ends},
		"unarchived":                {login: "02", disabled: true, rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"06", "operator", "peer_unarchive"}}, want: ends},
		"unarchived and enabled":    {login: "02", rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"06", "operator", "peer_unarchive"}, {"06", "operator", "peer_enable"}}, want: unused},
		"enabled, disabled for now": {login: "02", disabled: true, rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"06", "operator", "peer_unarchive"}, {"06", "operator", "peer_enable"}, {"20", "operator", "peer_disable"}}, want: unused},
		"enabled before the archive only": {login: "02", disabled: true, want: ends,
			rows: []lifecycleRow{{"03", "operator", "peer_disable"}, {"04", "operator", "peer_enable"}, {"05", "operator", "peer_archive"}, {"06", "operator", "peer_unarchive"}}},
		"enabled, then archived again": {login: "02", disabled: true, want: ends,
			rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"06", "operator", "peer_unarchive"}, {"06", "operator", "peer_enable"}, {"08", "hub", "peer_archive"}, {"09", "operator", "peer_unarchive"}}},
		"linked after the archive":                       {login: "07", disabled: true, rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"06", "operator", "peer_unarchive"}}},
		"linked after the archive, enabled":              {login: "07", rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"06", "operator", "peer_unarchive"}, {"08", "operator", "peer_enable"}}},
		"archived and enabled":                           {login: "02", archived: "05", rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"06", "operator", "peer_enable"}}, want: unused},
		"archived and enabled, no audit row":             {login: "02", archived: "05", want: unused},
		"archived, enabled, disabled":                    {login: "02", archived: "05", disabled: true, rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"06", "operator", "peer_enable"}, {"08", "operator", "peer_disable"}}, want: unused},
		"archived, enabled by its principal":             {login: "02", archived: "05", rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"06", "prn_a", "peer_enable"}}, want: ends},
		"unarchived, enabled by its principal, disabled": {login: "02", disabled: true, rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"06", "operator", "peer_unarchive"}, {"06", "prn_a", "peer_enable"}, {"08", "operator", "peer_disable"}}, want: unused},
		"archived, enabled, linked, disabled":            {login: "07", archived: "05", disabled: true, rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"06", "operator", "peer_enable"}, {"08", "operator", "peer_disable"}}},
	}
	db := peerLifecycleOld(t)
	for name, tc := range cases {
		for _, live := range []int{0, 1} {
			peer := fmt.Sprintf("%s/%d", name, live)
			prn := "prn " + peer
			var archived any
			if tc.archived != "" {
				archived = lifecycleAt(tc.archived)
			}
			for _, q := range []struct {
				sql  string
				args []any
			}{
				{`INSERT INTO principals(prn_id,name,created_at) VALUES (?,?,'2026-11-01T00:00:00.000Z')`, []any{prn, peer}},
				{`INSERT INTO peers(peer_id,prn_id,name,kind,enrolled_at,created_by,disabled,archived_at) VALUES (?1,?2,?1,'grokbot','2026-11-01T00:00:00.000Z','prn_a',?3,?4)`, []any{peer, prn, tc.disabled, archived}},
				{`INSERT INTO oauth_principals(prn_id,subject,peer_id,created_at) VALUES (?,?,?,?)`, []any{prn, peer, peer, lifecycleAt(tc.login)}},
				{`INSERT INTO oauth_tokens(token_hash,kind,client_id,principal_id,scope,resource,expires_at,revoked_at,created_at) VALUES
					('old '||?1,'refresh','c',?1,'s','r','2099-01-01T00:00:00.000Z','2026-11-03T00:00:00.000Z','2026-11-02T00:00:00.000Z')`, []any{prn}},
				{`INSERT INTO oauth_tokens(token_hash,kind,client_id,principal_id,scope,resource,expires_at,revoked_at,created_at)
					SELECT 'live '||?1,'refresh','c',?1,'s','r','2026-11-11T00:00:00.000Z',NULL,'2026-11-10T00:00:00.000Z' WHERE ?2`, []any{prn, live}},
				{`INSERT INTO oauth_codes(code_hash,client_id,redirect_uri,scope,code_challenge,resource,principal_id,expires_at) VALUES ('code '||?1,'c','u','s','h','r',?1,'2099-01-01T00:00:00.000Z')`, []any{prn}},
			} {
				if _, err := db.Exec(q.sql, q.args...); err != nil {
					t.Fatal(err)
				}
			}
			lifecycleAudit(t, db, peer, tc.rows)
		}
	}
	peerLifecycleMigrate(t, db)
	for name, tc := range cases {
		for _, live := range []int{0, 1} {
			peer := fmt.Sprintf("%s/%d", name, live)
			prn := "prn " + peer
			var bound, unrevoked, code, retired int
			if err := db.QueryRow(`SELECT (SELECT count(*) FROM oauth_principals WHERE prn_id=?1 AND peer_id=?2),
				(SELECT count(*) FROM oauth_tokens WHERE principal_id=?1 AND revoked_at IS NULL),
				(SELECT count(*) FROM oauth_codes WHERE principal_id=?1 AND used_at IS NULL),
				(SELECT count(*) FROM audit WHERE action='oauth_principal_retire' AND actor='hub' AND target_ids=json_array(?2,?1) AND detail='{}' AND length(at)=24)`,
				prn, peer).Scan(&bound, &unrevoked, &code, &retired); err != nil {
				t.Fatal(err)
			}
			want := [4]int{1, live, 1, 0}
			if tc.want == ends || tc.want == unused && live == 0 {
				want = [4]int{0, 0, 0, 1}
			}
			if got := [4]int{bound, unrevoked, code, retired}; got != want {
				t.Errorf("%s unrevoked tokens: bound, unrevoked tokens, unused codes, audit rows = %v, want %v", peer, got, want)
			}
		}
	}
	a1Count(t, db, `SELECT count(*) FROM oauth_tokens WHERE token_hash LIKE 'old %' AND revoked_at='2026-11-03T00:00:00.000Z'`, 2*len(cases))
	a1Count(t, db, `SELECT count(*) FROM oauth_tokens WHERE token_hash LIKE 'live %' AND revoked_at IS NOT NULL AND length(revoked_at)!=24`, 0)
	a1Count(t, db, `SELECT count(*) FROM sqlite_schema WHERE name LIKE '%0043%'`, 0)
}

// An older hub let a principal enable the peer that the operator had archived. The
// archive holds again. What the operator enabled itself stays enabled.
func TestPeerLifecycleMigrationRestoresArchiveStop(t *testing.T) {
	db := peerLifecycleOld(t)
	cases := map[string]struct {
		archived bool
		rows     []lifecycleRow
		stopped  bool
	}{
		"by its principal":                  {archived: true, rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"06", "prn_a", "peer_enable"}}, stopped: true},
		"archived by the sweep":             {archived: true, rows: []lifecycleRow{{"05", "hub", "peer_archive"}, {"06", "prn_a", "peer_enable"}}, stopped: true},
		"by its principal, twice":           {archived: true, rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"06", "prn_a", "peer_enable"}, {"07", "prn_a", "peer_disable"}, {"08", "prn_a", "peer_enable"}}, stopped: true},
		"by its principal before that only": {archived: true, rows: []lifecycleRow{{"03", "prn_a", "peer_enable"}, {"05", "operator", "peer_archive"}}},
		"by the operator before that":       {archived: true, rows: []lifecycleRow{{"03", "operator", "peer_enable"}, {"05", "operator", "peer_archive"}, {"06", "prn_a", "peer_enable"}}, stopped: true},
		"by the operator":                   {archived: true, rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"06", "operator", "peer_enable"}}},
		"by the operator, then toggled":     {archived: true, rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"06", "operator", "peer_enable"}, {"07", "prn_a", "peer_disable"}, {"08", "prn_a", "peer_enable"}}},
		"no audit rows":                     {archived: true},
		"unarchived first":                  {rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"06", "operator", "peer_unarchive"}, {"07", "prn_a", "peer_enable"}}},
		"disabled by the operator, before":  {rows: []lifecycleRow{{"05", "operator", "peer_disable"}, {"06", "prn_a", "peer_enable"}}},
	}
	for name, tc := range cases {
		var archived any
		if tc.archived {
			archived = lifecycleAt("05")
		}
		if _, err := db.Exec(`INSERT INTO peers(peer_id,prn_id,name,kind,enrolled_at,created_by,disabled,archived_at) VALUES (?1,'prn_a',?1,'pagchat-bot','2026-11-01T00:00:00.000Z','prn_a',0,?2)`, name, archived); err != nil {
			t.Fatal(err)
		}
		lifecycleAudit(t, db, name, tc.rows)
	}
	peerLifecycleMigrate(t, db)
	for name, tc := range cases {
		var disabled bool
		var by string
		if err := db.QueryRow(`SELECT disabled, coalesce(disabled_by,'') FROM peers WHERE peer_id=?`, name).Scan(&disabled, &by); err != nil {
			t.Fatal(err)
		}
		want := ""
		if tc.stopped {
			want = "operator"
		}
		if disabled != tc.stopped || by != want {
			t.Errorf("%s: disabled=%v by %q, want %v by %q", name, disabled, by, tc.stopped, want)
		}
		audits := 0
		if tc.stopped {
			audits = 1
		}
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM audit WHERE action='peer_disable' AND actor='hub' AND target_ids=json_array(?) AND detail='{"reason":"archived"}' AND length(at)=24`, name).Scan(&n); err != nil || n != audits {
			t.Errorf("%s: audit rows = %d, %v; want %d", name, n, err, audits)
		}
	}
}

// What a peer's bearer subscribed is paused if that bearer is gone, by an archive or
// a link of an older hub. It is kept where a bearer from that time still works.
func TestPeerLifecycleMigrationPausesEndedBearers(t *testing.T) {
	db := peerLifecycleOld(t)
	type bearer struct{ created, revoked string } // days
	cases := map[string]struct {
		kind       string // principal_kind; "" is vecnet
		owner      string // principal_id; "" is the peer
		bearers    []bearer
		subscribed string
		refreshed  string
		was        string
		rows       []lifecycleRow
		resumed    string // the pause that the operator lifted on day 08, if it was recorded
		want       string
	}{
		"bearer works":                 {bearers: []bearer{{"02", ""}}, subscribed: "03"},
		"bearer ended":                 {bearers: []bearer{{"02", "05"}}, subscribed: "03", rows: []lifecycleRow{{"05", "operator", "peer_archive"}}, want: "credential_rotated"},
		"ended, and a new one since":   {bearers: []bearer{{"02", "05"}, {"06", ""}}, subscribed: "03", want: "credential_rotated"},
		"renewed by the new one":       {bearers: []bearer{{"02", "05"}, {"06", ""}}, subscribed: "03", refreshed: "07"},
		"renewed, then that one ended": {bearers: []bearer{{"02", "05"}, {"06", "08"}}, subscribed: "03", refreshed: "07", want: "credential_rotated"},
		"two bearers, both work":       {bearers: []bearer{{"02", ""}, {"04", ""}}, subscribed: "03"},
		"no bearer known":              {subscribed: "03", want: "credential_rotated"},
		"paused as unauthorized":       {bearers: []bearer{{"02", "05"}}, subscribed: "03", was: "unauthorized", want: "credential_rotated"},
		"paused by the operator":       {bearers: []bearer{{"02", "05"}}, subscribed: "03", was: "operator", want: "operator"},
		"works, paused as failed":      {bearers: []bearer{{"02", ""}}, subscribed: "03", was: "delivery_failed", want: "delivery_failed"},
		// A rotation paused at once, so what is not paused after one was resumed.
		"rotated, resumed":                     {bearers: []bearer{{"02", "05"}, {"05", ""}}, subscribed: "03", rows: []lifecycleRow{{"05", "operator", "rotate"}}},
		"rotated, resumed, recorded":           {bearers: []bearer{{"02", "05"}, {"05", ""}}, subscribed: "03", rows: []lifecycleRow{{"05", "operator", "rotate"}}, resumed: "credential_rotated"},
		"rotated, resumed, then failed":        {bearers: []bearer{{"02", "05"}, {"05", ""}}, subscribed: "03", rows: []lifecycleRow{{"05", "operator", "rotate"}}, was: "delivery_failed", want: "delivery_failed"},
		"archived, rotated, resumed":           {bearers: []bearer{{"02", "05"}, {"07", ""}}, subscribed: "03", rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"07", "operator", "rotate"}}},
		"rotated, resumed, archived":           {bearers: []bearer{{"02", "05"}, {"05", "09"}}, subscribed: "03", rows: []lifecycleRow{{"05", "operator", "rotate"}, {"09", "operator", "peer_archive"}}, want: "credential_rotated"},
		"rotated, resumed, recorded, archived": {bearers: []bearer{{"02", "05"}, {"05", "09"}}, subscribed: "03", rows: []lifecycleRow{{"05", "operator", "rotate"}, {"09", "operator", "peer_archive"}}, resumed: "credential_rotated", want: "credential_rotated"},
		"rotated, archived, resumed":           {bearers: []bearer{{"02", "05"}, {"05", "07"}}, subscribed: "03", rows: []lifecycleRow{{"05", "operator", "rotate"}, {"07", "operator", "peer_archive"}}, want: "credential_rotated"},
		"rotated, archived, resumed, recorded": {bearers: []bearer{{"02", "05"}, {"05", "07"}}, subscribed: "03", rows: []lifecycleRow{{"05", "operator", "rotate"}, {"07", "operator", "peer_archive"}}, resumed: "credential_rotated"},
		// An archive or a link code cuts off the old bearer also when it finds none to revoke.
		"archived, resumed, recorded, archived":  {bearers: []bearer{{"02", "05"}}, subscribed: "03", rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"09", "operator", "peer_archive"}}, resumed: "credential_rotated", want: "credential_rotated"},
		"archived, resumed, recorded, swept":     {bearers: []bearer{{"02", "05"}}, subscribed: "03", rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"09", "hub", "peer_archive"}}, resumed: "credential_rotated", want: "credential_rotated"},
		"archived, resumed, recorded, linked":    {bearers: []bearer{{"02", "05"}}, subscribed: "03", rows: []lifecycleRow{{"05", "operator", "peer_archive"}, {"09", "hub", "dot_link_consume"}}, resumed: "credential_rotated", want: "credential_rotated"},
		"archived and resumed at one time":       {bearers: []bearer{{"02", "05"}}, subscribed: "03", rows: []lifecycleRow{{"08", "operator", "peer_archive"}}, resumed: "credential_rotated", want: "credential_rotated"},
		"linked, resumed, recorded":              {bearers: []bearer{{"02", "05"}}, subscribed: "03", rows: []lifecycleRow{{"05", "hub", "dot_link_consume"}}, resumed: "credential_rotated"},
		"linked, resumed, recorded, moved":       {bearers: []bearer{{"02", "05"}}, subscribed: "03", rows: []lifecycleRow{{"05", "hub", "dot_link_consume"}, {"09", "operator", "peer_move"}}, resumed: "credential_rotated"},
		"linked, resumed, recorded, code made":   {bearers: []bearer{{"02", "05"}}, subscribed: "03", rows: []lifecycleRow{{"05", "hub", "dot_link_consume"}, {"09", "operator", "dot_link"}}, resumed: "credential_rotated"},
		"resumed without word of the credential": {bearers: []bearer{{"02", "05"}}, subscribed: "03", resumed: "unauthorized", want: "credential_rotated"},
		"a principal's own":                      {owner: "prn_a", bearers: []bearer{{"02", "05"}}, subscribed: "03"},
		"an OAuth login's":                       {kind: "oauth", owner: "prn_a", bearers: []bearer{{"02", "05"}}, subscribed: "03"},
	}
	for name, tc := range cases {
		kind, owner := "vecnet", name
		if tc.kind != "" {
			kind = tc.kind
		}
		if tc.owner != "" {
			owner = tc.owner
		}
		at := func(day string) any {
			if day == "" {
				return nil
			}
			return lifecycleAt(day)
		}
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := db.Exec(q, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO peers(peer_id,prn_id,name,kind,enrolled_at) VALUES (?1,'prn_a',?1,'grokbot','2026-11-01T00:00:00.000Z')`, name)
		for i, b := range tc.bearers {
			exec(`INSERT INTO credentials(cred_id,kind,subject_id,secret_hash,created_at,revoked_at) VALUES (?1||?2,'peer',?1,?1||?2,?3,?4)`, name, i, at(b.created), at(b.revoked))
		}
		exec(`INSERT INTO event_subscriptions(sub_id,principal_kind,principal_id,peer_id,name,arguments,url,secret_enc,cursor_epoch,cursor_seq,types,created_at,updated_at,last_refresh_at,paused_reason)
			VALUES ('sub '||?1,?2,?3,?1,'vecnet.message','{}','https://cb.example/'||?1,'x',1,0,'["delivery"]',?4,?4,?5,nullif(?6,''))`,
			name, kind, owner, at(tc.subscribed), at(tc.refreshed), tc.was)
		lifecycleAudit(t, db, name, tc.rows)
		if tc.resumed != "" {
			exec(`INSERT INTO audit(at,actor,action,target_ids,detail) VALUES (?,'operator','subscription_resume',json_array('sub '||?),json_object('reason',?))`, at("08"), name, tc.resumed)
		}
	}
	peerLifecycleMigrate(t, db)
	for name, tc := range cases {
		var got, updated string
		if err := db.QueryRow(`SELECT coalesce(paused_reason,''), updated_at FROM event_subscriptions WHERE sub_id='sub '||?`, name).Scan(&got, &updated); err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("%s: paused_reason = %q, want %q", name, got, tc.want)
		}
		if changed := updated != lifecycleAt(tc.subscribed); changed != (tc.want != tc.was) || len(updated) != 24 {
			t.Errorf("%s: updated_at = %q", name, updated)
		}
	}
}
