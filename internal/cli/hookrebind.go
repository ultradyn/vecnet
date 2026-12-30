package cli

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// cmdHookRebind hands a profile's hook to another Claude Code session
// (PROTOCOL §13.9). Run from a session's Bash tool, CLAUDE_CODE_SESSION_ID
// names that session, so it binds directly. Without it (an older Claude
// Code, or a plain terminal) it opens a hookRebindWindow window and the
// next hook run from any session takes the binding; from Bash that is the
// same session's PostToolUse right after this command.
func (a *app) cmdHookRebind(args []string) error {
	o, err := parseFlags("hook rebind", args, map[string]flagKind{"profile": strFlag, "client": strFlag})
	if err != nil {
		return err
	}
	if len(o.pos) != 0 {
		return usageErr("usage: vecnet hook rebind [--profile P] [--client pi|claude]")
	}
	// pi exports PI_SESSION_ID to its tool, which may also inherit a
	// Claude session ID. Select the host before connecting or changing state.
	// Pi never binds directly: only the named session's interactive hook can
	// take the window and record its process identity.
	session := hookSession(a.getenv("CLAUDE_CODE_SESSION_ID"))
	piSession := hookSession(a.getenv("PI_SESSION_ID"))
	// A client started from a Codex shell inherits its variables, so only a
	// named client is taken at its word, and only for its own session.
	if isCodexEnvironment(a.getenv) {
		switch {
		case o.str("client") == "":
			return usageErr("Codex does not use next-hook rebind; use vecnet codex bind with an exact thread and --expect-generation for an ownership handoff. In a Claude Code or pi session started from a Codex shell, add --client claude or --client pi")
		case o.str("client") == "claude" && session == "":
			return usageErr("hook rebind --client claude: CLAUDE_CODE_SESSION_ID is not set; run from the Claude Code session's Bash tool")
		}
	}
	switch o.str("client") {
	case "pi":
		if piSession == "" {
			return usageErr("hook rebind --client pi: PI_SESSION_ID is not set; run from the pi agent's tool")
		}
		session = ""
	case "claude":
		piSession = ""
	case "":
		if session != "" && piSession != "" {
			return usageErr("hook rebind: both PI_SESSION_ID and CLAUDE_CODE_SESSION_ID are set; choose --client pi or --client claude")
		}
	default:
		return usageErr("hook rebind: --client must be pi or claude")
	}
	if o.has("profile") {
		a.net = o.str("profile")
	}
	want := a.namedProfile()
	if want == "" {
		return usageErr("hook rebind: name the agent's profile with --profile P (or --net P, or $VECNET_PROFILE)")
	}
	path, err := configPath(a.getenv)
	if err != nil {
		return err
	}
	cfg, err := loadConfig(path)
	if err != nil {
		return err
	}
	name, _, err := cfg.profile(want)
	if err != nil {
		return err
	}
	if v := strings.TrimSpace(a.getenv("VECNET_PROFILE")); v != "" && v != name {
		return usageErr(fmt.Sprintf("hook rebind: this session has VECNET_PROFILE=%s, so its hook ignores profile %s; binding %s here would silence it in every session", inert(v, 64), inert(name, 64), inert(name, 64)))
	}
	c, _, _, err := a.connect()
	if err != nil {
		return err
	}
	unlock, err := a.lockLegacyHookRecipient(c, lockPath)
	if err != nil {
		return err
	}
	defer unlock()
	sp, err := statePath(a.getenv, name, a.as)
	if err != nil {
		return err
	}
	now := hookNow()
	var prev string
	var prevAt time.Time
	ctx, cancel := context.WithTimeout(a.ctx, 2*time.Second)
	defer cancel()
	err = stateFile{path: sp}.update(ctx, func(s *hookState) error {
		prev, prevAt = s.Session, s.SessionAt
		if session != "" {
			s.bindSession(hookOwner{session: session, proc: currentProc(a.getenv)}, bindRebind, now)
		} else {
			s.RebindUntil, s.RebindFor = now.Add(hookRebindWindow).UTC(), piSession
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("hook rebind: %w", err)
	}
	was := "it was unbound"
	if prev != "" {
		was = fmt.Sprintf("it was bound to session %s since %s", inert(prev, 64), prevAt.UTC().Format("2006-01-02 15:04 UTC"))
	}
	p := inert(name, 64)
	say := func(before, done, after string) error {
		return unwritten(done, a.writeStdout([]byte("vecnet: "+before+done+after+"\n")))
	}
	until := now.Add(hookRebindWindow).UTC().Format("15:04 UTC")
	switch {
	case session != "" && prev == session:
		return say("", fmt.Sprintf("profile %s's hook is already bound to this Claude Code session (%s)", p, session), ".")
	case session != "":
		return say("", fmt.Sprintf("profile %s's hook is now bound to this Claude Code session (%s)", p, session), "; "+was+".")
	case piSession != "" && prev == piSession:
		return say("", fmt.Sprintf("profile %s's hook is already bound to this pi session (%s)", p, piSession), ".")
	case piSession != "":
		return say("", fmt.Sprintf("profile %s's hook will bind to this pi session (%s) at its next hook run before %s (%s)", p, piSession, until, hookRebindWindow),
			": this session's next tool call or prompt, if it is an interactive session; "+was+".")
	}
	return say("CLAUDE_CODE_SESSION_ID is not set here, so ",
		fmt.Sprintf("profile %s's hook will bind to the next Claude Code session whose hook runs before %s (%s)", p, until, hookRebindWindow),
		"; "+was+". From a session's Bash tool, that session's own PostToolUse hook runs next.")
}
