package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/opapi"
)

const hostUsage = "usage: vecnet host invite [--ttl 24h] [--copy] | host list | host revoke <host_id>"

// cmdHost manages the machines that may report their sessions to the hub
// (PROTOCOL §2.12).
func (a *app) cmdHost(args []string) error {
	o, err := parseFlags("host", args, map[string]flagKind{"ttl": strFlag, "copy": boolFlag})
	if err != nil {
		return err
	}
	sub := ""
	if len(o.pos) > 0 {
		sub = o.pos[0]
	}
	switch {
	case sub == "invite" && len(o.pos) == 1:
		return a.hostInvite(o)
	case sub == "list" && len(o.pos) == 1 && len(o.vals) == 0:
		return a.hostList()
	case sub == "revoke" && len(o.pos) == 2 && len(o.vals) == 0:
		id := o.pos[1]
		if err := checkArgumentID("host", id, ids.Host); err != nil {
			return err
		}
		if err := a.callHosts(http.MethodDelete, "/"+pathEscape(id), nil, nil); err != nil {
			return err
		}
		return a.ok("revoked " + id)
	}
	return usageErr(hostUsage)
}

// callHosts is call for the operator's host routes.
func (a *app) callHosts(method, path string, body, out any) error {
	err := a.call(method, "/v1/admin/hosts"+path, body, out)
	var he *hubError
	if errors.As(err, &he) && he.Status == http.StatusNotFound && he.Code == "not_found" {
		he.Hint = "this hub does not have the host commands yet; update the hub, then try again"
	}
	return err
}

// hostInvite prints the hub's command alone on stdout. The command holds the
// single-use token, so nothing else repeats it.
func (a *app) hostInvite(o opts) error {
	ttl, err := parseTTL(o.str("ttl"))
	if err != nil {
		return err
	}
	var body any
	if ttl != 0 {
		body = map[string]int{"ttl_seconds": ttl}
	}
	var raw json.RawMessage
	if err := a.callHosts(http.MethodPost, "/invites", body, &raw); err != nil {
		return err
	}
	var inv opapi.HostInvite
	if json.Unmarshal(raw, &inv) != nil || inv.Command == "" {
		return &hubError{Code: "bad_response", Message: "the answer is not a host invite"}
	}
	lost := func(err error) error {
		again, missing := a.nextCommand("host invite", "", "", o, "ttl")
		next := "its command was not written; " + again + " makes another one"
		if _, e := envelope.ParseTime(inv.ExpiresAt); e == nil {
			next += ", and the lost one expires " + inv.ExpiresAt
		}
		return a.lostOutput("a host invite was issued", err, next+missing)
	}
	if a.json {
		return lost(a.emitJSON(raw))
	}
	command := displayText(inv.Command)
	if err := lost(a.writeStdout([]byte(command + "\n"))); err != nil {
		return err
	}
	fmt.Fprintf(a.stderr, "the command works once and expires %s. Shown once.\n", displayText(inv.ExpiresAt))
	fmt.Fprintln(a.stderr, "that machine needs Linux and vecnet 0.4.0 or later")
	if o.has("copy") {
		if tool, err := copyClipboard(a.ctx, a.getenv, command); err != nil {
			fmt.Fprintf(a.stderr, "not copied: %v\n", err)
		} else {
			fmt.Fprintf(a.stderr, "copied to the clipboard (%s)\n", tool)
		}
	}
	return nil
}

func (a *app) hostList() error {
	var raw json.RawMessage
	if err := a.callHosts(http.MethodGet, "", nil, &raw); err != nil {
		return err
	}
	var body struct {
		Hosts []opapi.Host `json:"hosts"`
	}
	if json.Unmarshal(raw, &body) != nil || body.Hosts == nil {
		return &hubError{Code: "bad_response", Message: "the answer is not a list of hosts"}
	}
	if a.json {
		return a.emitJSON(raw)
	}
	for _, h := range body.Hosts {
		state, seen := "offline", "never"
		if h.Online {
			state = "online"
		}
		if h.LastSeen != nil {
			seen = *h.LastSeen
		}
		// The machine chose its label and version. The label is one column.
		label := strings.ReplaceAll(displayText(h.Label), " ", "_")
		fmt.Fprintln(a.stdout, displayText(fmt.Sprintf("%s %s %s sessions=%d last_seen=%s version=%s", h.HostID, label, state, h.Total, seen, dash(h.Version))))
	}
	return nil
}
