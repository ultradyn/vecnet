package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/testhub"
)

func TestNoticePostListClear(t *testing.T) {
	e := testhub.Start(t)
	_, env := pinTestEnv(t, "[profiles.p]\nhub = \""+e.URL+"\"\nsecret = \""+e.OperatorSecret+"\"\n")
	for _, args := range [][]string{{"notice", "post", "--kind", "maintenance", "--message", "Tonight", "--expires", "2h"}, {"notice", "list"}} {
		code, out, errs := pinRun(env, args...)
		if code != 0 || !strings.Contains(out, "Tonight") || !strings.Contains(out, "maintenance") {
			t.Fatalf("%v: %d %q %q", args, code, out, errs)
		}
	}
	if code, _, errs := pinRun(env, "notice", "clear", "--kind", "maintenance"); code != 0 {
		t.Fatalf("clear: %d %s", code, errs)
	}
	if code, out, errs := pinRun(env, "--json", "notice", "list"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("empty list: %d %q %s", code, out, errs)
	}
	if code, out, errs := pinRun(env, "notice", "clear", "--kind", "maintenance"); code != 0 || strings.TrimSpace(out) != "no active maintenance notice" {
		t.Fatalf("clear with nothing active: %d %q %s", code, out, errs)
	}
	_, secret := e.NewPeer("session", "peer")
	_, peerEnv := pinTestEnv(t, "[profiles.p]\nhub = \""+e.URL+"\"\nsecret = \""+secret+"\"\n")
	if code, _, errs := pinRun(peerEnv, "notice", "post", "--kind", "maintenance", "--message", "No"); code != 1 || !strings.Contains(errs, "forbidden") {
		t.Fatalf("peer post: %d %s", code, errs)
	}
}

func noticeEvent(message string) envelope.Event {
	raw, _ := json.Marshal(envelope.HubNoticeEvent{Change: "posted", Notice: envelope.HubNotice{Hub: "https://source.example", Kind: "moving", At: "2026-11-06T02:00:00.000Z", NewURL: "https://new.example", Message: message}})
	return envelope.Event{Cursor: "c", Type: "hub_notice", Data: raw}
}
func TestMonitorLineHubNotice(t *testing.T) {
	if got := monitorLine(noticeEvent("Moving tonight"), nil); got != "c hub_notice - hub hub: [moving 2026-11-06T02:00:00.000Z -> https://new.example] Moving tonight" {
		t.Fatal(got)
	}
	got := monitorLine(noticeEvent("a\r\nb\n\x1b\u202e"+strings.Repeat("界", 150)), nil)
	// Issue #108: the whole notice text is carried, still one safe line.
	if strings.ContainsAny(got, "\r\n\x1b\u202e") || strings.Count(got, "界") != 150 || strings.Contains(got, "…[") {
		t.Fatalf("unsafe or cut: %q", got)
	}
	raw, _ := json.Marshal(envelope.HubNoticeEvent{Change: "cleared", Notice: envelope.HubNotice{Hub: "https://source.example", Kind: "maintenance", Message: "done"}})
	if got := monitorLine(envelope.Event{Cursor: "c", Type: "hub_notice", Data: raw}, nil); got != "c hub_notice - hub hub: [cleared maintenance] done" {
		t.Fatal(got)
	}
}
func TestInboxLineHubNotice(t *testing.T) {
	got := inboxLine(noticeEvent("Moving tonight"), nil)
	fields := strings.Fields(got)
	if len(fields) < 7 || fields[3] != "hub" || fields[4] != "-" || fields[5] != "-" || !strings.Contains(got, "Moving tonight") {
		t.Fatal(got)
	}
}

// Issue #108 review: a hub notice can be wider than any delivery-sized cap
// through its new_url (bounded only by the hub's 256 KiB request cap), and
// once the notice is cleared or replaced `vecnet notice list` cannot
// recover it, so hub-notice monitor lines are never cut: the whole text is
// the only honest option.
func TestMonitorLineHubNoticeWholeTextNeverCut(t *testing.T) {
	if got := monitorLine(noticeEvent(strings.Repeat("m", 500)), nil); strings.Count(got, "m") < 500 || strings.Contains(got, "…[") {
		t.Fatalf("notice monitor line cut a 500-rune message: %.80q", got)
	}
	message := strings.Repeat("m", 70000)
	raw, _ := json.Marshal(envelope.HubNoticeEvent{Change: "posted", Notice: envelope.HubNotice{Hub: "https://source.example", Kind: "maintenance", Message: message}})
	got := monitorLine(envelope.Event{Cursor: "c", Type: "hub_notice", Data: raw}, nil)
	if want := "c hub_notice - hub hub: [maintenance] " + message; got != want {
		t.Fatalf("monitorLine = %.120q…, want the whole notice text, never a cut", got)
	}
}

// A `notice post` / `notice list` line is never cut (issue #108 review): a
// moving notice's new_url is bounded only by the hub's 256 KiB request cap,
// so a protocol-valid notice can be wider than any delivery-sized cap, and
// once the notice is cleared, replaced or expired the active-only listing
// cannot recover its text — no honest recovery command exists, so the whole
// notice is printed.
func TestNoticeLineWholeTextNeverCut(t *testing.T) {
	n := envelope.HubNotice{NoticeID: "ntc_01ARZ3NDEKTSV4RRFFQ69G5FAV", Hub: "https://source.example", Kind: "maintenance", Message: strings.Repeat("m", 1024)}
	if got, want := noticeLine(n), n.NoticeID+" [maintenance] "+strings.Repeat("m", 1024); got != want {
		t.Fatalf("noticeLine = %.80q…, want the whole 1024-byte-capped message", got)
	}
	// A moving notice whose new_url alone is wider than the old cap: the
	// line still carries it whole, with no cut marker.
	n.Kind = "moving"
	n.NewURL = "https://dest.example/" + strings.Repeat("u", 70000)
	got := noticeLine(n)
	want := n.NoticeID + " [moving -> " + n.NewURL + "] " + n.Message
	if got != want || strings.Contains(got, "…[") {
		t.Fatalf("noticeLine = %.120q…, want the whole wide notice with no cut marker", got)
	}
}
