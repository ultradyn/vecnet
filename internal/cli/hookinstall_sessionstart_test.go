package cli_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/cli"
	"github.com/XertroV/vecnet/internal/testhub"
)

// claudeInstallEvents are the Claude Code events `hook install` writes, each
// with the word its handler's command uses.
var claudeInstallEvents = map[string]string{"SessionStart": "session-start", "UserPromptSubmit": "user-prompt", "PostToolUse": "post-tool"}

// An install written before the SessionStart hook existed gains exactly that
// group when hook install runs again; its two delivery hooks stay as they were.
func TestHookInstallUpgradesTwoEventInstall(t *testing.T) {
	// --mcp --write registers the relay through `claude`; keep that off the
	// developer's real Claude config.
	fakeClaude(t, 0)
	u := installUser(t)
	before := `{
  "hooks": {
    "UserPromptSubmit": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "vecnet hook --profile p --event user-prompt --mcp vecnet-p",
            "timeout": 5
          }
        ]
      }
    ],
    "PostToolUse": [
      {
        "matcher": "*",
        "hooks": [
          {
            "type": "command",
            "command": "vecnet hook --profile p --event post-tool --mcp vecnet-p",
            "timeout": 5
          }
        ]
      }
    ]
  }
}
`
	path := installFile(t, []byte(before), 0644)
	_, errs := installRun(t, u, "--profile", "p", "--mcp", "--write", "--settings", path)
	const want = `{
  "hooks": {
    "UserPromptSubmit": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "vecnet hook --profile p --event user-prompt --mcp vecnet-p",
            "timeout": 5
          }
        ]
      }
    ],
    "PostToolUse": [
      {
        "matcher": "*",
        "hooks": [
          {
            "type": "command",
            "command": "vecnet hook --profile p --event post-tool --mcp vecnet-p",
            "timeout": 5
          }
        ]
      }
    ],
    "SessionStart": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "vecnet hook --profile p --event session-start --mcp vecnet-p",
            "timeout": 5
          }
        ]
      }
    ]
  }
}
`
	if got := string(readSettings(t, path)); got != want {
		t.Fatalf("upgraded install:\n%s\nwant:\n%s", got, want)
	}
	if !strings.Contains(errs, "wrote "+path+" (SessionStart, UserPromptSubmit, PostToolUse)") {
		t.Fatalf("stderr: %q", errs)
	}
	installRun(t, u, "--profile", "p", "--mcp", "--write", "--settings", path)
	if _, _, errs := u.run("hook", "install", "--bin", "vecnet", "--profile", "p", "--mcp", "--write", "--settings", path); !strings.Contains(errs, "unchanged "+path) {
		t.Fatalf("second run is not a no-op: %q", errs)
	}
}

// Every handler `hook install` writes for Claude Code is one `vecnet hook`
// runs: each printed command, given its event's payload, exits 0. The
// SessionStart one is silent: registration only, no context, no diagnostics.
func TestHookInstallWrittenHandlersRun(t *testing.T) {
	env := testhub.Start(t)
	_, sec := env.NewPeer("session", "A")
	u := hookUser(t, env.URL, sec)
	out, _ := installRun(t, u, "--profile", "p", "--mcp")
	for event, word := range claudeInstallEvents {
		commands := settingsCommands(t, []byte(out), event)
		if len(commands) != 1 || commands[0] != "vecnet hook --profile p --event "+word+" --mcp vecnet-p" {
			t.Fatalf("%s commands=%v", event, commands)
		}
		payload := `{"hook_event_name":"` + event + `","session_id":"S1","cwd":"/proj"}`
		var stdout, stderr bytes.Buffer
		code := cli.RunContext(context.Background(), strings.Fields(commands[0])[1:], strings.NewReader(payload), &stdout, &stderr, u.getenv)
		if code != 0 {
			t.Fatalf("%s handler: exit %d, stderr %q", event, code, stderr.String())
		}
		if event == "SessionStart" && (stdout.String() != "" || stderr.String() != "") {
			t.Fatalf("SessionStart handler spoke: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	}
}

// A SessionStart handler carries the install's flags, like the other two.
func TestHookInstallSessionStartCarriesInstallFlags(t *testing.T) {
	u := installUser(t)
	path := installFile(t, []byte("{}\n"), 0644)
	installRun(t, u, "--profile", "p", "--auto-ack", "--write", "--settings", path)
	if got := settingsCommands(t, readSettings(t, path), "SessionStart"); len(got) != 1 || got[0] != "vecnet hook --profile p --event session-start --auto-ack" {
		t.Fatalf("SessionStart commands=%v", got)
	}
	groups := decodeSettings(t, readSettings(t, path))["hooks"].(map[string]any)["SessionStart"].([]any)
	if group := groups[0].(map[string]any); group["matcher"] != nil {
		t.Fatalf("SessionStart group has a matcher: %v", group)
	}
}
