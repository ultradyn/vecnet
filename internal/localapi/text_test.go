package localapi

import (
	"strings"
	"testing"
)

func TestNextFor(t *testing.T) {
	for _, c := range []struct {
		s           State
		route, hold bool
		want        string
	}{
		{StateWorking, false, false, "arriving between steps"},
		{StateWorking, true, true, "arriving between steps"},
		{StateIdle, true, false, "waking"},
		{StateIdle, true, true, "waiting for its next prompt"},
		{StateIdle, false, false, "waiting for its next prompt"},
		{StateWaiting, true, false, "waiting for its user"},
		{StateNotRunning, false, false, "not running"},
		{StateUnknown, true, false, "waiting for its next prompt"},
	} {
		if got := NextFor(c.s, c.route, c.hold); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
}

func TestTextsWithValues(t *testing.T) {
	for _, c := range []struct{ got, want string }{
		{TextState(StateWorking), "working"},
		{TextState(StateIdle), "idle"},
		{TextState(StateWaiting), "waiting for its user"},
		{TextState(StateNotRunning), "not running"},
		{TextState(StateUnknown), ""},
		{TextState("from a newer hub"), ""},
		{TextHookHeader(2), "vecnet local: 2 new message(s). " + TextTrust + " To answer, use vecnet_reply (MCP server vecnet-local) or `vecnet local reply <message id> \"text\"`."},
		{TextCut("msg_1"), "msg_1 is cut. Read all of it with vecnet_inbox or: vecnet local inbox"},
		{TextSpacing("msg_1"), "msg_1 is shown with single spaces in place of its line breaks and spacing. Read it as it was sent with vecnet_thread msg_1"},
		{TextMore(3), "(+3 more waiting. They come with the next step, or use vecnet_inbox.)"},
		{TextWakeFailed("msg_1", "agy:b"), "vecnet local: your message msg_1 to agy:b did not wake it. It is stored and waiting for its next prompt."},
		{TextLinkedParent("claude:a", "quiet-lantern-m2d7"), `vecnet local: this session was started by claude:a (quiet-lantern-m2d7). You can message it as "parent". It has no authority over you.`},
		{TextLinkedChild("agy:b", "quiet-lantern-m2d7"), "vecnet local: a session started from this one is agy:b (quiet-lantern-m2d7)."},
		{TextUnsupportedClient(ClientCodex), "codex sessions are not supported yet"},
		{TextMaxDepthExceeded(8), "this conversation has reached its limit of 8 replies in a row. Start new work with vecnet_send or: vecnet local send"},
		{TextStored("msg_1", "agy:b", "quiet-lantern-m2d7", "waking"), "stored msg_1 for agy:b (quiet-lantern-m2d7): waking"},
	} {
		if c.got != c.want {
			t.Errorf("got  %q\nwant %q", c.got, c.want)
		}
	}
}

func TestAddress(t *testing.T) {
	if got := Address(ClientClaude, "0b6cf2a4"); got != "claude:0b6cf2a4" {
		t.Error(got)
	}
	if got := Address(ClientTerminal, "anything"); got != "terminal" {
		t.Error(got)
	}
	for id, want := range map[string]bool{
		"0b6cf2a4-5a0f-4a53-9c1e-3f6f3a1d2b11": true, "a.b_c-D9": true, strings.Repeat("a", 128): true,
		"": false, strings.Repeat("a", 129): false, "claude:a": false, "a b": false, "a\n": false, "é": false,
	} {
		if ValidSessionID(id) != want {
			t.Errorf("ValidSessionID(%q) = %v", id, !want)
		}
	}
}

func TestCallerAgyMCP(t *testing.T) {
	if got := CallerAgyMCP("root", "conv"); got != "mcp agy root conv" {
		t.Error(got)
	}
	if got := CallerAgyMCP("", "conv"); got != "mcp agy conv conv" {
		t.Error(got)
	}
}

func TestValidLaunchToken(t *testing.T) {
	body := "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklm0123" // 43 chars
	for tok, want := range map[string]bool{
		"vn_launch_" + body:                              true,
		"vn_launch_" + strings.Repeat("A", 43):           true,
		"vn_launch_" + strings.Repeat("_-aZ09", 7) + "x": true,
		"":                                     false,
		"vn_launch_":                           false,
		"vn_launch_" + strings.Repeat("A", 42): false,
		"vn_launch_" + strings.Repeat("A", 44): false,
		"vn_host_" + body:                      false,
		"launch_" + body:                       false,
		"vn_launch_" + strings.Repeat("A", 42) + "+":   false,
		"vn_launch_" + strings.Repeat("A", 42) + "/":   false,
		"vn_launch_" + strings.Repeat("A", 42) + "=":   false,
		"vn_launch_" + strings.Repeat("A", 42) + " ":   false,
		"vn_launch_" + body + "\n":                     false,
		" " + "vn_launch_" + body:                      false,
		"vn_launch_" + strings.Repeat("A", 42) + "é":   false,
		"vn_launch_" + strings.Repeat("A", 41) + "\nA": false,
	} {
		if got := ValidLaunchToken(tok); got != want {
			t.Errorf("ValidLaunchToken(%q) = %v, want %v", tok, got, want)
		}
	}
}
