package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// Golden keys use the engine's JSON.stringify(ownerOf(binding)) encoding.
func TestCodexReceiptKeyMatchesEngineEncoding(t *testing.T) {
	b := codexBinding{Profile: "p", Hub: "http://hub", Caller: "peer_A", CodexHome: "/home/codex", ThreadID: bindT1, ConfigPath: "/config/v.toml", Generation: strings.Repeat("a", 32)}
	if got := codexReceiptKey(b, []string{"dly_z", "dly_a"}); got != "vn.31f906d922203a52bf592cf7" {
		t.Fatalf("engine key mismatch: %s", got)
	}
	b.ConfigPath = "/config/<>&\u2028\\u2028.toml"
	if got := codexReceiptKey(b, []string{"dly_a", "dly_z"}); got != "vn.5c55cab4c375b10f144e0f4b" {
		t.Fatalf("Unicode/literal escape engine key mismatch: %s", got)
	}
}

func receiptOwner(t *testing.T, f *bindFixture) codexBinding {
	t.Helper()
	file, err := readCodexAuthority(f.path)
	if err != nil || len(file.Bindings) != 1 {
		t.Fatalf("authority: %+v %v", file, err)
	}
	return file.Bindings[0]
}

func TestCodexReceiptPublishesOnlyCompleteExactBatch(t *testing.T) {
	for _, evidence := range []string{"ambiguous", "accepted"} {
		t.Run(evidence, func(t *testing.T) {
			f := newBindFixture(t)
			f.bind("p", bindT1)
			path := f.seedGuardClaim("send1")
			b := receiptOwner(t, f)
			flags := f.guardFlags("send1")
			f.ok(append([]string{"guard"}, flags...)...)
			if evidence == "accepted" {
				f.ok(append([]string{"settle", "--outcome", "accepted"}, flags...)...)
			}
			if len(readHookState(t, path).Displayed) != 0 {
				t.Fatal("RPC acceptance created display proof")
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, bad := range []struct{ key, ids string }{
				{codexReceiptKey(b, []string{"dly_other"}), "dly_other"},
				{codexReceiptKey(b, []string{"dly_claim", "dly_other"}), "dly_claim,dly_other"},
				{codexReceiptKey(b, []string{"dly_claim"}), "dly_claim,dly_claim"},
				{"vn.wrong", "dly_claim"},
			} {
				args := append([]string{"settle", "--outcome", "accepted", "--receipt-key", bad.key, "--delivery-ids", bad.ids}, flags...)
				code, _, _ := f.run(args...)
				after, _ := os.ReadFile(path)
				if code == 0 || !bytes.Equal(before, after) {
					t.Fatal("mismatched receipt changed claim/proof")
				}
			}
			args := append([]string{"settle", "--outcome", "accepted", "--receipt-key", codexReceiptKey(b, []string{"dly_claim"}), "--delivery-ids", "dly_claim"}, flags...)
			f.ok(args...)
			state := readHookState(t, path)
			if len(state.Claims) != 0 || !slices.Contains(state.Displayed, "dly_claim") {
				t.Fatalf("missing exact proof: %+v", state)
			}
			f.ok(args...) // committed response loss is idempotent
		})
	}
}

func TestCodexReceiptWithoutSendEvidenceRefuses(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	path := f.seedGuardClaim("send1")
	b := receiptOwner(t, f)
	before, _ := os.ReadFile(path)
	args := append([]string{"settle", "--outcome", "accepted", "--receipt-key", codexReceiptKey(b, []string{"dly_claim"}), "--delivery-ids", "dly_claim"}, f.guardFlags("send1")...)
	code, _, _ := f.run(args...)
	after, _ := os.ReadFile(path)
	if code == 0 || !bytes.Equal(before, after) {
		t.Fatal("unsent reservation turned into display proof")
	}
}

func TestCodexReceiptPreservesUnrelatedRecovery(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	path := f.seedGuardClaim("send1")
	b := receiptOwner(t, f)
	if err := codexUpdateState(t.Context(), path, false, func(s *hookState) error {
		s.Claims = append(s.Claims, claimRef{ID: "dly_unrelated", Claim: "other", Generation: b.Generation, Accepted: true})
		s.Replay = []replayRef{{ID: "dly_unread", After: "opaque"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.ok(append([]string{"guard"}, f.guardFlags("send1")...)...)
	args := append([]string{"settle", "--outcome", "accepted", "--receipt-key", codexReceiptKey(b, []string{"dly_claim"}), "--delivery-ids", "dly_claim"}, f.guardFlags("send1")...)
	f.ok(args...)
	s := readHookState(t, path)
	if len(s.Claims) != 1 || s.Claims[0].ID != "dly_unrelated" || !s.Claims[0].Accepted || len(s.Replay) != 1 || s.Replay[0].After != "opaque" {
		t.Fatalf("receipt discarded unrelated recovery: %+v", s)
	}
	// Proof survives strict serialization and can be read without hidden state.
	raw, _ := os.ReadFile(path)
	if !json.Valid(raw) {
		t.Fatal("invalid persisted proof")
	}
}

// A message that Codex took although it answered with an error has no send mark.
// Its receipt must count after expiry too, when guard can no longer make one.
func TestCodexReceiptOfAnUnmarkedClaim(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	path := f.seedGuardClaim("send1")
	b := receiptOwner(t, f)
	f.now = f.now.Add(48 * time.Hour)
	if code, _, _ := f.run(append([]string{"guard"}, f.guardFlags("send1")...)...); code == 0 {
		t.Fatal("control: guard took an expired binding")
	}
	before, _ := os.ReadFile(path)
	receipt := []string{"--receipt-key", codexReceiptKey(b, []string{"dly_claim"}), "--delivery-ids", "dly_claim"}
	other := codexReceiptKey(b, []string{"dly_other"})
	for name, args := range map[string][]string{
		"without a receipt": append([]string{"settle", "--unmarked", "--outcome", "accepted"}, f.guardFlags("send1")...),
		"another claim":     append(append([]string{"settle", "--unmarked", "--outcome", "accepted"}, receipt...), f.guardFlags("send2")...),
		"other deliveries":  append([]string{"settle", "--unmarked", "--outcome", "accepted", "--receipt-key", other, "--delivery-ids", "dly_other"}, f.guardFlags("send1")...),
		"guard":             append([]string{"guard", "--unmarked"}, f.guardFlags("send1")...),
	} {
		code, _, _ := f.run(args...)
		if after, _ := os.ReadFile(path); code == 0 || !bytes.Equal(before, after) {
			t.Fatalf("%s: exit %d", name, code)
		}
	}
	args := append(append([]string{"settle", "--unmarked", "--outcome", "accepted"}, receipt...), f.guardFlags("send1")...)
	f.ok(args...)
	if s := readHookState(t, path); len(s.Claims) != 0 || !slices.Contains(s.Displayed, "dly_claim") {
		t.Fatalf("receipt not recorded: %+v", s)
	}
	f.ok(args...) // The answer can be lost.
}

func TestCodexUnmarkedReceiptRespectsAnotherSendsMark(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	path := f.seedGuardClaim("send1")
	b := receiptOwner(t, f)
	if err := codexUpdateState(t.Context(), path, false, func(s *hookState) error {
		s.Claims = append(s.Claims, claimRef{ID: "dly_two", Claim: "send2", Generation: b.Generation})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.ok(append([]string{"guard"}, f.guardFlags("send1")...)...)
	args := append([]string{"settle", "--unmarked", "--outcome", "accepted", "--receipt-key", codexReceiptKey(b, []string{"dly_two"}), "--delivery-ids", "dly_two"}, f.guardFlags("send2")...)
	if code, _, errs := f.run(args...); code == 0 || !strings.Contains(errs, "another claim") {
		t.Fatalf("exit %d, stderr %q", code, errs)
	}
}

// An accepted send outlives its binding. The claim that unbind keeps is the proof
// with which its receipt can still be recorded.
func TestCodexReceiptOfAnEndedBinding(t *testing.T) {
	for _, next := range []string{"unbound", "bound again"} {
		t.Run(next, func(t *testing.T) {
			f := newBindFixture(t)
			f.bind("p", bindT1)
			path := f.seedGuardClaim("send1")
			b := receiptOwner(t, f)
			flags := append([]string{"--ended", "--outcome", "accepted", "--receipt-key", codexReceiptKey(b, []string{"dly_claim"}), "--delivery-ids", "dly_claim"}, f.guardFlags("send1")...)
			f.ok(append([]string{"guard"}, f.guardFlags("send1")...)...)
			f.ok(append([]string{"settle", "--outcome", "accepted"}, f.guardFlags("send1")...)...)
			f.rejected("has not ended", append([]string{"settle"}, flags...)...)
			f.ok("unbind")
			if next == "bound again" {
				f.bind("p", bindT1)
			}
			before, _ := os.ReadFile(path)
			f.peer.Store("peer_replaced")
			if code, _, _ := f.run(append([]string{"settle"}, flags...)...); code == 0 {
				t.Fatal("another peer recorded the receipt")
			}
			f.peer.Store("peer_A")
			otherClaim := append([]string{}, flags...)
			otherClaim[len(otherClaim)-3] = "send2"
			if out := f.ok(append([]string{"settle"}, otherClaim...)...); !strings.Contains(out, `"unproven":true`) {
				t.Fatalf("another claim: %s", out)
			}
			if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
				t.Fatal("a refused receipt changed the state")
			}
			for range 2 { // The answer can be lost.
				if out := f.ok(append([]string{"settle"}, flags...)...); strings.Contains(out, "unproven") {
					t.Fatal(out)
				}
			}
			if s := readHookState(t, path); len(s.Claims) != 0 || !slices.Contains(s.Displayed, "dly_claim") {
				t.Fatalf("receipt not recorded: %+v", s)
			}
		})
	}
}

// unbind hands back a claim that has no send mark. Go then knows of no send.
func TestCodexReceiptOfAnEndedBindingNeedsItsClaim(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	path := f.seedGuardClaim("send1")
	b := receiptOwner(t, f)
	flags := append([]string{"settle", "--ended", "--outcome", "accepted", "--receipt-key", codexReceiptKey(b, []string{"dly_claim"}), "--delivery-ids", "dly_claim"}, f.guardFlags("send1")...)
	f.ok("unbind")
	before, _ := os.ReadFile(path)
	if out := f.ok(flags...); !strings.Contains(out, `"unproven":true`) {
		t.Fatal(out)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("an unproven receipt changed the state")
	}
}

// `codex status` says to move a damaged state file away. An accepted send that still
// waits for its receipt has its claim in that file, so the receipt must count
// without it, or the binding stays unresolved.
func TestCodexReceiptAfterTheStateFileWasMoved(t *testing.T) {
	for _, next := range []string{"no state file", "a fresh one"} {
		for _, evidence := range []string{"accepted", "unresolved", "ended"} {
			t.Run(next+"/"+evidence, func(t *testing.T) {
				f := newBindFixture(t)
				f.bind("p", bindT1)
				path := f.seedGuardClaim("send1")
				b := receiptOwner(t, f)
				receipt := append([]string{"settle", "--outcome", "accepted", "--receipt-key", codexReceiptKey(b, []string{"dly_claim"}), "--delivery-ids", "dly_claim"}, f.guardFlags("send1")...)
				f.ok(append([]string{"guard"}, f.guardFlags("send1")...)...)
				if evidence != "unresolved" {
					f.ok(append([]string{"settle", "--outcome", "accepted"}, f.guardFlags("send1")...)...)
				}
				if evidence == "ended" {
					f.ok("unbind")
					receipt = append(receipt, "--ended")
				}
				if err := cliFixtureWriteFile(path, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
				f.rejected(path, receipt...)
				if err := os.Rename(path, path+".damaged"); err != nil {
					t.Fatal(err)
				}
				fresh := []byte(`{"hub":"` + f.hub + `","caller":"peer_A","app_cursor":"e1.5","shown":["dly_later"]}`)
				if next != "no state file" {
					if err := cliFixtureWriteFile(path, fresh, 0600); err != nil {
						t.Fatal(err)
					}
				}
				for range 2 { // The answer can be lost.
					if out := f.ok(receipt...); out != "" {
						t.Fatalf("not settled: %s", out)
					}
				}
				if codexHasPending(f.path, b) {
					t.Fatal("the send still counts as unresolved")
				}
				if _, err := os.Stat(path); (err == nil) != (next != "no state file") {
					t.Fatal("a receipt made or removed a state file", err)
				} else if err == nil {
					if s := readHookState(t, path); s.AppCursor != "e1.5" || !slices.Equal(s.Shown, []string{"dly_later"}) || len(s.Displayed)+len(s.Claims)+len(s.Replay) != 0 {
						t.Fatalf("a receipt without a claim changed the state: %+v", s)
					}
				}
			})
		}
	}
}

// In the file that held the claim something is wrong if it is gone.
func TestCodexReceiptWithoutItsClaimInTheSameFile(t *testing.T) {
	for name, change := range map[string]func(*hookState){
		"claim lost": func(s *hookState) { s.Claims = nil },
		"handed back": func(s *hookState) {
			s.Claims, s.Shown, s.Replay = nil, nil, []replayRef{{ID: "dly_claim", After: "e1.0"}}
		},
		"other peer": func(s *hookState) { s.Claims, s.Shown, s.Caller = nil, nil, "peer_B" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newBindFixture(t)
			f.bind("p", bindT1)
			path := f.seedGuardClaim("send1")
			receipt := append([]string{"settle", "--outcome", "accepted", "--receipt-key", codexReceiptKey(receiptOwner(t, f), []string{"dly_claim"}), "--delivery-ids", "dly_claim"}, f.guardFlags("send1")...)
			f.ok(append([]string{"guard"}, f.guardFlags("send1")...)...)
			if err := codexUpdateState(t.Context(), path, false, func(s *hookState) error { change(s); return nil }); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(path)
			f.rejected("receipt", receipt...)
			if after, _ := os.ReadFile(path); !bytes.Equal(before, after) || !codexHasPending(f.path, receiptOwner(t, f)) {
				t.Fatal("a refused receipt changed the evidence")
			}
		})
	}
}

// An unsent claim can outlive its binding too, if unbind could not reach the state
// file. It proves no send, so recording it as displayed would lose the message.
func TestCodexReceiptOfAnEndedBindingNeedsAnAcceptedClaim(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	path := f.seedGuardClaim("send1")
	b := receiptOwner(t, f)
	flags := append([]string{"settle", "--ended", "--outcome", "accepted", "--receipt-key", codexReceiptKey(b, []string{"dly_claim"}), "--delivery-ids", "dly_claim"}, f.guardFlags("send1")...)
	if err := cliFixtureWriteFile(f.path, []byte(`{"version":1,"bindings":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	if out := f.ok(flags...); !strings.Contains(out, `"unproven":true`) {
		t.Fatal(out)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("a claim without a send was recorded as displayed")
	}
}

// The connector lists only the ids. The earlier binding of the thread can have been of
// another profile, so the inbox of this one is only a guess.
func TestCodexStatusShowsSetAsideMessages(t *testing.T) {
	for as, inbox := range map[string]string{"": "`vecnet --net p inbox`", "peer_scoped": "`vecnet --net p --as peer_scoped inbox`"} {
		t.Run("as "+as, func(t *testing.T) {
			f := newBindFixture(t)
			f.env["CODEX_THREAD_ID"] = bindT1
			var global []string
			if as != "" {
				global = []string{"--as", as}
			}
			f.ok(append(global, "bind", "--thread", bindT1)...)
			writeSetupStatus(t, f)
			raw, err := os.ReadFile(f.path + ".status.json")
			if err != nil {
				t.Fatal(err)
			}
			raw = bytes.Replace(raw, []byte(`"state":"ready"`), []byte(`"state":"ready","set_aside":["dly_1","dly_2"]`), 1)
			if err := cliFixtureWriteFile(f.path+".status.json", raw, 0600); err != nil {
				t.Fatal(err)
			}
			out := f.ok(append(global, "status")...)
			for _, want := range []string{"delivery ready", "of an earlier binding of this thread", "the profile that was bound then", "if it was this one, with " + inbox, "dly_1, dly_2"} {
				if !strings.Contains(out, want) {
					t.Errorf("%s: no %q", out, want)
				}
			}
		})
	}
}
