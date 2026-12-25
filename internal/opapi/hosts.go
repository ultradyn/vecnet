package opapi

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// Limits of one host report.
const (
	MaxHostSessions = 200
	MaxHostReport   = 256 << 10 // bytes of JSON
	MaxHostLabel    = 100       // characters
)

// HostReport is one machine's full snapshot of its sessions. It carries no
// message text, transcript content, command lines or environment.
type HostReport struct {
	Version  string        `json:"version"`
	Label    string        `json:"label"`
	Now      string        `json:"now"`   // the machine's clock
	Total    int           `json:"total"` // sessions before cutting
	Sessions []HostSession `json:"sessions"`
}

type HostSession struct {
	Key          string  `json:"key"` // local peer id; unique where a client's id is not
	Client       string  `json:"client"`
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Unnamed      bool    `json:"unnamed"`
	Title        string  `json:"title"`
	Cwd          string  `json:"cwd"`
	Model        string  `json:"model"`
	State        string  `json:"state"` // working, idle, waiting, not_running or ""
	LastActivity string  `json:"last_activity"`
	Parent       *string `json:"parent"` // another session's key
}

// Host is one enrolled machine with its latest report, as the operator reads it.
type Host struct {
	HostID     string        `json:"host_id"`
	Label      string        `json:"label"`
	Online     bool          `json:"online"`
	CreatedAt  string        `json:"created_at"`
	LastSeen   *string       `json:"last_seen"`
	ReceivedAt *string       `json:"received_at"` // null when offline
	Version    string        `json:"version"`
	Total      int           `json:"total"`
	Sessions   []HostSession `json:"sessions"` // never null
}

// MarshalJSON keeps empty collections in Host non-null.
func (v Host) MarshalJSON() ([]byte, error) {
	type plain Host
	if v.Sessions == nil {
		v.Sessions = []HostSession{}
	}
	return json.Marshal(plain(v))
}

// HostInvite is a new single-use invite and the command that redeems it.
type HostInvite struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
	Command   string `json:"command"`
}

// Clip applies the length limits; the machine and the hub both call it. It
// edits r.Sessions in place and never drops a session.
func (r *HostReport) Clip() {
	r.Version = clipRunes(r.Version, maxHostText)
	r.Label = clipRunes(r.Label, MaxHostLabel)
	r.Now = clipRunes(r.Now, maxHostText)
	r.Total = max(r.Total, len(r.Sessions))
	if r.Sessions == nil {
		r.Sessions = []HostSession{}
	}
	for i := range r.Sessions {
		s := &r.Sessions[i]
		for _, text := range []*string{&s.Key, &s.Client, &s.ID, &s.Name, &s.Title, &s.Model, &s.LastActivity} {
			*text = clipRunes(*text, maxHostText)
		}
		s.Cwd = clipBytes(s.Cwd, maxHostCwd)
		switch s.State {
		case "working", "idle", "waiting", "not_running":
		default:
			s.State = ""
		}
		if s.Parent != nil {
			// The caller may share the string behind the pointer.
			parent := clipRunes(*s.Parent, maxHostText)
			s.Parent = &parent
		}
	}
}

const (
	maxHostText = 200  // characters, for every string without its own limit
	maxHostCwd  = 1024 // bytes
)

// clipRunes returns s as valid UTF-8 of at most n characters. What it cuts off
// does not stay in memory behind the result.
func clipRunes(s string, n int) string {
	s = strings.ToValidUTF8(s, "�")
	for i := range s {
		if n == 0 {
			return strings.Clone(s[:i])
		}
		n--
	}
	return s
}

// clipBytes does the same for n bytes.
func clipBytes(s string, n int) string {
	s = strings.ToValidUTF8(s, "�")
	if len(s) <= n {
		return s
	}
	for !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.Clone(s[:n])
}
