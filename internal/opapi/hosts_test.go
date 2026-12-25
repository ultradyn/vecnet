package opapi_test

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/XertroV/vecnet/internal/opapi"
)

func TestHostReportClip(t *testing.T) {
	r := opapi.HostReport{Label: strings.Repeat("l", 150), Version: strings.Repeat("v", 300), Sessions: []opapi.HostSession{
		{Title: strings.Repeat("é", 300), Cwd: strings.Repeat("€", 400), State: "dreaming"}, {State: "waiting"}}}
	r.Clip()
	s := r.Sessions[0]
	got := []any{len(r.Label), len(r.Version), r.Total, utf8.RuneCountInString(s.Title), len(s.Cwd), s.State, r.Sessions[1].State}
	if want := []any{100, 200, 2, 200, 1023, "", "waiting"}; !slices.Equal(got, want) { // € is 3 bytes
		t.Fatal(got)
	}
	var empty opapi.HostReport
	if empty.Clip(); empty.Sessions == nil {
		t.Fatal("nil sessions")
	}
}

func TestHostReportClipEveryString(t *testing.T) {
	// One bad byte, then more characters than any limit allows.
	long := "\xff" + strings.Repeat("€", 1100)
	parent := long
	r := opapi.HostReport{Version: long, Label: long, Now: long, Total: 7, Sessions: []opapi.HostSession{{
		Key: long, Client: long, ID: long, Name: long, Title: long, Cwd: long, Model: long, LastActivity: long, Parent: &parent,
	}, {}}}
	r.Clip()
	s := r.Sessions[0]
	for name, text := range map[string]string{
		"version": r.Version, "now": r.Now, "key": s.Key, "client": s.Client, "id": s.ID, "name": s.Name,
		"title": s.Title, "model": s.Model, "last_activity": s.LastActivity, "parent": *s.Parent,
	} {
		if want := "�" + strings.Repeat("€", 199); text != want {
			t.Errorf("%s = %d bytes %.9q, want %d", name, len(text), text, len(want))
		}
	}
	if want := "�" + strings.Repeat("€", 99); r.Label != want {
		t.Errorf("label = %d bytes %.9q, want %d", len(r.Label), r.Label, len(want))
	}
	if want := "�" + strings.Repeat("€", 340); s.Cwd != want {
		t.Errorf("cwd = %d bytes %.9q, want %d", len(s.Cwd), s.Cwd, len(want))
	}
	if parent != long || r.Sessions[1].Parent != nil {
		t.Error("Clip wrote through a parent pointer or made one")
	}
	if r.Total != 7 {
		t.Errorf("total = %d, want the machine's 7", r.Total)
	}
}

func TestHostReportClipStates(t *testing.T) {
	for _, state := range []string{"working", "idle", "waiting", "not_running", ""} {
		r := opapi.HostReport{Sessions: []opapi.HostSession{{State: state}}}
		if r.Clip(); r.Sessions[0].State != state {
			t.Errorf("state %q became %q", state, r.Sessions[0].State)
		}
	}
}

func TestHostReportClipKeepsWhatFits(t *testing.T) {
	report := func() opapi.HostReport {
		parent := strings.Repeat("p", 200)
		return opapi.HostReport{Version: "v", Label: strings.Repeat("€", 100), Now: "now", Total: 3, Sessions: []opapi.HostSession{
			{Key: "k", Client: "c", ID: "i", Name: "n", Unnamed: true, Title: strings.Repeat("é", 200), Cwd: strings.Repeat("w", 1024),
				Model: "m", State: "idle", LastActivity: "then", Parent: &parent}, {}}}
	}
	got := report()
	if got.Clip(); !reflect.DeepEqual(got, report()) {
		t.Fatalf("Clip changed a report within its limits: %+v", got)
	}
}

// The web UI and the machines read these names, which Go code on both ends
// would not notice changing.
func TestHostWireNames(t *testing.T) {
	const session = `{"key":"k","client":"claude","id":"i","name":"n","unnamed":true,"title":"t","cwd":"/w","model":"m","state":"working","last_activity":"then","parent":null}`
	for _, tc := range []struct {
		into any
		wire string
	}{
		{&opapi.HostReport{}, `{"version":"v","label":"l","now":"now","total":1,"sessions":[` + session + `]}`},
		{&opapi.Host{}, `{"host_id":"h","label":"l","online":true,"created_at":"c","last_seen":"s","received_at":"r","version":"v","total":1,"sessions":[` + session + `]}`},
		{&opapi.Host{}, `{"host_id":"h","label":"l","online":false,"created_at":"c","last_seen":null,"received_at":null,"version":"","total":0,"sessions":[]}`},
		{&opapi.HostInvite{}, `{"token":"t","expires_at":"e","command":"c"}`},
	} {
		dec := json.NewDecoder(strings.NewReader(tc.wire))
		dec.DisallowUnknownFields()
		if err := dec.Decode(tc.into); err != nil {
			t.Fatalf("%T: %v", tc.into, err)
		}
		if got, err := json.Marshal(tc.into); err != nil || !bytes.Equal(got, []byte(tc.wire)) {
			t.Errorf("%T = %s (%v), want %s", tc.into, got, err, tc.wire)
		}
	}
}
