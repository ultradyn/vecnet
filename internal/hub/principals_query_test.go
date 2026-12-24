package hub

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

func TestPrincipalsReadsLimitsAndScopesOnce(t *testing.T) {
	f := newSizedPlanFixture(t, 1)
	const at = "2026-11-15T00:00:00.000Z"
	queries := func() ([]PrincipalInfo, int) {
		t.Helper()
		f.probe.stmts = nil
		infos, err := f.hub.Principals(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return infos, len(f.probe.stmts)
	}
	_, one := queries()

	f.exec(`INSERT INTO principals VALUES ('prn_a','a',?1),('prn_b','b',?1),('prn_c','c',?1),('prn_d','d',?1)`, at)
	f.exec(`INSERT INTO principal_limits(prn_id,max_peers,creates_per_hour,kinds,updated_at) VALUES
 ('prn_a',3,7,'["session"]',?1),('prn_c',0,9,'null',?1)`, at)
	// No foreign key ties a default scope to its principal.
	f.exec(`INSERT INTO principal_default_scopes(prn_id,mode,target_id) VALUES
 ('prn_a','deny','peer_4'),('prn_a','allow','peer_3'),('prn_a','allow','peer_1'),('prn_b','deny','peer_2'),('prn_absent','allow','peer_1')`)
	infos, five := queries()
	if five != one {
		t.Errorf("5 principals took %d statements and 1 took %d, want the same", five, one)
	}

	none := []string{}
	info := func(id, name string, max, perHour int, kinds, allow, deny []string) PrincipalInfo {
		return PrincipalInfo{PrincipalID: id, Name: name, Limits: PrincipalLimits{MaxPeers: max, CreatesPerHour: perHour, Kinds: kinds}, DefaultAllow: allow, DefaultDeny: deny}
	}
	want := []PrincipalInfo{
		info("prn_a", "a", 3, 7, []string{"session"}, []string{"peer_1", "peer_3"}, []string{"peer_4"}),
		info("prn_b", "b", 0, 60, none, none, []string{"peer_2"}),
		info("prn_c", "c", 0, 9, none, none, none),
		info("prn_d", "d", 0, 60, none, none, none),
		info("prn_synthetic", "plans", 0, 60, none, none, none),
	}
	if !reflect.DeepEqual(infos, want) {
		raw, _ := json.MarshalIndent([]any{infos, want}, "", " ")
		t.Fatalf("principals, got then want: %s", raw)
	}
}
