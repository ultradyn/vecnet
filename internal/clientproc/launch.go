// Package clientproc tells which AI client a process belongs to, and what that
// client's own files say about its session. It only reads, and only Linux has
// what it reads. Inherited environment variables can name another session, so
// they are no evidence here.
package clientproc

import (
	"fmt"
	"slices"
	"strings"

	"github.com/XertroV/vecnet/internal/localapi"
)

// Launch is what a client's arguments say about it.
type Launch struct {
	Headless                 bool
	Unattended               bool   // Claude with --init-only or --sdk-url: nobody sits in front of it either
	Daemon                   bool   // Claude's background daemon or its terminal host
	AgentID, ParentSessionID string // Claude teammate
}

// Programs that embed Claude pass the format flags without -p. agy opens its
// terminal UI with --output-format alone, and takes one dash or two.
var headlessFlags = map[string][]string{
	localapi.ClientClaude: {"-p", "--print", "--input-format", "--output-format"},
	localapi.ClientAgy:    {"-p", "--p", "-print", "--print", "-prompt", "--prompt"},
}

// agyValueFlags are agy's flags that take the next argument as their value. The
// ones in headlessFlags are left out, because after them nothing else matters.
var agyValueFlags = []string{
	"add-dir", "agent", "conversation", "effort", "hub-port", "i", "input-format", "json-schema", "log-file", "mode",
	"model", "output-format", "print-timeout", "project", "prompt-interactive", "r", "resume", "settings",
}

// agyServes reports whether agy runs as a server on stdin and stdout: its command,
// the first argument that is neither a flag nor the value of one, is acp.
func agyServes(args []string) bool {
	for i := 1; i < len(args); i++ {
		if !strings.HasPrefix(args[i], "-") {
			return args[i] == "acp"
		}
		if slices.Contains(agyValueFlags, strings.TrimLeft(args[i], "-")) {
			i++
		}
	}
	return false
}

// AgyHeadlessArgs reports whether an agy command line runs without its
// terminal UI (-p/--print/--prompt, --input-format stream-json, or `agy acp`).
func AgyHeadlessArgs(args []string) bool {
	if len(args) < 2 {
		return false
	}
	if agyServes(args) {
		return true
	}
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" { // the rest is the prompt
			break
		}
		name, value, joined := strings.Cut(arg, "=")
		if !joined && i+1 < len(args) {
			value = args[i+1]
		}
		if slices.Contains(headlessFlags[localapi.ClientAgy], name) {
			return true
		}
		if name == "-input-format" || name == "--input-format" {
			if value == "stream-json" {
				return true
			}
			if !joined {
				i++
			}
			continue
		}
		if !joined && strings.HasPrefix(arg, "-") && slices.Contains(agyValueFlags, strings.TrimLeft(name, "-")) {
			i++
		}
	}
	return false
}

// Launch reads pid's arguments as those of client. After an error a flag may be
// missing from the result.
func (t Tree) Launch(pid int, client string) (Launch, error) {
	args, err := t.argv(pid)
	// A process that sets its title, as Node does, writes over its arguments.
	if err == nil && len(args) > 2 && strings.Join(args[1:], "") == "" {
		err = fmt.Errorf("process %d has overwritten its arguments", pid)
	}
	if client == localapi.ClientAgy {
		return Launch{Headless: AgyHeadlessArgs(args)}, err
	}
	var l Launch
	if client == localapi.ClientClaude && len(args) > 1 && (args[1] == "daemon" || args[1] == "--bg-pty-host") {
		l.Daemon = true
	}
	for i, arg := range args {
		if i == 0 {
			continue
		}
		if arg == "--" { // the rest is the prompt
			break
		}
		name, value, joined := strings.Cut(arg, "=")
		if !joined && i+1 < len(args) {
			value = args[i+1]
		}
		switch {
		case slices.Contains(headlessFlags[client], name):
			l.Headless = true
		case client == localapi.ClientClaude && (name == "--init-only" || name == "--sdk-url"):
			l.Unattended = true
		case client == localapi.ClientClaude && name == "--agent-id":
			l.AgentID = value
		case client == localapi.ClientClaude && name == "--parent-session-id":
			l.ParentSessionID = value
		}
	}
	return l, err
}
