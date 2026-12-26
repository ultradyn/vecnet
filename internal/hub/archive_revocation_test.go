package hub_test

import (
	"context"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/testhub"
)

func TestPeerArchiveSharedRevocation(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		t.Run(map[bool]string{false: "manual", true: "sweep"}[automatic], func(t *testing.T) {
			env := testhub.Start(t)
			ctx := context.Background()
			p, _ := env.NewPeer("session", "revoked")
			now := env.Now.Now()
			at := envelope.FormatTime(now)
			old := envelope.FormatTime(now.Add(-3 * 24 * time.Hour))
			archiveExec(t, env, `INSERT INTO enrol_tokens(token_hash,peer_id,expires_at) VALUES('enrol-archive',?,?)`, p, at)
			archiveExec(t, env, `INSERT INTO dot_links(code_hash,peer_id,expires_at) VALUES('link-archive',?,?)`, p, at)
			var prn string
			if err := env.Hub.DB.QueryRow(`SELECT prn_id FROM peers WHERE peer_id=?`, p).Scan(&prn); err != nil {
				t.Fatal(err)
			}
			archiveExec(t, env, `INSERT INTO oauth_principals(prn_id,subject,peer_id,created_at) VALUES(?,'archive-subject',?,?)`, prn, p, at)
			archiveExec(t, env, `INSERT INTO oauth_tokens(token_hash,kind,client_id,principal_id,scope,resource,expires_at,created_at) VALUES('access-archive','access','client',?,'scope','resource',?,?),('refresh-archive','refresh','client',?,'scope','resource',?,?)`, prn, at, at, prn, at, at)
			archiveExec(t, env, `INSERT INTO oauth_codes(code_hash,client_id,redirect_uri,scope,code_challenge,resource,principal_id,expires_at) VALUES('code-archive','client','https://client.example/cb','scope','challenge','resource',?,?)`, prn, at)
			archiveExec(t, env, `UPDATE peers SET last_seen=?,enrolled_at=? WHERE peer_id=?`, old, old, p)
			if automatic {
				if n, err := env.Hub.ArchiveIdlePeers(ctx, now); err != nil || n != 1 {
					t.Fatalf("sweep=%d %v", n, err)
				}
			} else if err := env.Hub.SetPeerArchived(ctx, p, true); err != nil {
				t.Fatal(err)
			}
			for _, q := range []string{`SELECT count(*) FROM enrol_tokens WHERE peer_id=? AND used_at IS NULL`, `SELECT count(*) FROM dot_links WHERE peer_id=? AND used_at IS NULL`, `SELECT count(*) FROM credentials WHERE subject_id=? AND revoked_at IS NULL`, `SELECT count(*) FROM oauth_principals WHERE peer_id=?`} {
				if n := archiveCount(t, env, q, p); n != 0 {
					t.Fatalf("unrevoked %d: %s", n, q)
				}
			}
			// By principal: the binding that led to them is gone.
			for _, q := range []string{`SELECT count(*) FROM oauth_tokens WHERE principal_id=? AND revoked_at IS NOT NULL`, `SELECT 1+count(*) FROM oauth_codes WHERE principal_id=? AND used_at IS NOT NULL`} {
				if n := archiveCount(t, env, q, prn); n != 2 {
					t.Fatalf("ended %d, want 2: %s", n, q)
				}
			}
			if n := archiveCount(t, env, `SELECT count(*) FROM audit WHERE action='oauth_principal_retire' AND actor='hub' AND target_ids=json_array(?,?)`, p, prn); n != 1 {
				t.Fatalf("oauth_principal_retire audits = %d, want 1", n)
			}
			if n := archiveCount(t, env, `SELECT count(*) FROM events WHERE type='directory_updated' AND json_extract(data,'$.peer_id')=? AND json_extract(data,'$.change')='removed'`, p); n < 1 {
				t.Fatal("directory removal missing")
			}
		})
	}
}
