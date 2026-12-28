package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/XertroV/vecnet/internal/jsonsplice"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/selfupdate"
)

// claudeWakeMin is the oldest Claude Code that a waiter was seen to wake. An older
// one may not know "async" and "asyncRewake", and would wait for the waiter to end.
// The versions come from scripts/e2e/local_probes.py.
const claudeWakeMin = "2.1.318"

// claudeJSONMin is the oldest Claude Code that was seen to read a server from stdin. In an
// argument every user of the machine could see its keys.
const claudeJSONMin = "2.1.333"

// claudeLoadsMin is the oldest Claude Code that was always seen to load hooks that are added
// while it runs. 2.1.318 misses them when it has rewritten its settings.json at its start.
const claudeLoadsMin = "2.1.322"

// localWaiterTime is the waiter's timeout in seconds, 7 days.
const localWaiterTime = 604800

// localServer is the name of the MCP server in each client.
const localServer = "vecnet-local"

// localHookCommand is the command of an answering hook. For Claude the shell sets
// the exit code: 2 blocks a prompt there, and a Go program that runs out of
// memory exits with it.
func localHookCommand(bin, client, event string) string {
	command := hookShellWord(bin) + " local hook --client " + client + " --event " + event
	if client == localapi.ClientAgy {
		return "exec " + command
	}
	return command + " || exit 0"
}

// localWaiterCommand is the command that wakes Claude. Only the waiter's own 42
// becomes the 2 that does so.
func localWaiterCommand(bin string) string {
	return hookShellWord(bin) + " local waiter --client claude; [ $? -eq 42 ] && exit 2; exit 0"
}

// localBin matches the path of any vecnet as hookShellWord writes it.
const localBin = `(?:/(?:[A-Za-z0-9/._-]*/)?vecnet|'/(?:(?:[^']|'"'"')*/)?vecnet')`

// localOwned matches what the two functions above give for any path that ends in
// vecnet, with any flags that have a plain word as their value, and nothing
// longer.
var localOwned = func() *regexp.Regexp {
	const flags = `(?: --[a-z][a-z-]* [A-Za-z0-9/._][A-Za-z0-9/._-]*)*`
	return regexp.MustCompile(`^(?:` +
		localBin + ` local hook --client claude` + flags + ` \|\| exit 0|` +
		localBin + ` local waiter --client claude` + flags + `; \[ \$\? -eq 42 \] && exit 2; exit 0|` +
		`exec ` + localBin + ` local hook --client agy` + flags + `)$`)
}()

var localBinPath = regexp.MustCompile(localBin)

// otherCopy reports whether two commands differ only in the path of vecnet, as after an
// upgrade of Node. They are lines for a shell, or the path alone.
func otherCopy(old, now string) bool {
	bare := func(command string) string {
		if filepath.IsAbs(command) && filepath.Base(command) == "vecnet" {
			return "vecnet"
		}
		return localBinPath.ReplaceAllString(command, "vecnet")
	}
	return bare(old) == bare(now)
}

// ownedLocalCommand reports whether a command in a client's settings is ours to
// replace or remove.
func ownedLocalCommand(command string) bool { return localOwned.MatchString(command) }

// clientInstaller installs vecnet local in one kind of client. in is install.json:
// the methods save what they add to a client's file before they change that file.
// An error does not keep them from the client's other files.
type clientInstaller interface {
	Preview(in *install) (changes []string, err error)
	Install(in *install) error
	Remove(in *install) error
}

// localEvents are the hooks of Claude Code that vecnet local uses. An event
// without a name has only the waiter.
var localEvents = []struct {
	key, name, matcher string
	waiter             bool
}{
	{"SessionStart", "session-start", "", true},
	{"UserPromptSubmit", "prompt", "", true},
	{"PostToolUse", "tool", "*", false},
	{"Stop", "", "", true},
}

type localHandler struct {
	Type        string `json:"type"`
	Command     string `json:"command"`
	Async       bool   `json:"async,omitempty"`
	AsyncRewake bool   `json:"asyncRewake,omitempty"`
	Timeout     int    `json:"timeout"`
}

// members are what vecnet sets in a handler that is there already.
func (h localHandler) members() []entryMember {
	return []entryMember{{"type", h.Type}, {"command", h.Command}, {"timeout", h.Timeout}, {"async", h.Async}, {"asyncRewake", h.AsyncRewake}}
}

func (h localHandler) waits() bool { return strings.HasSuffix(h.Command, "; exit 0") }

// localHandlers are the handlers for one event: none for an event that vecnet
// local does not use, and none at all without bin.
func localHandlers(key, bin string, wake bool) (handlers []localHandler, matcher string) {
	for _, e := range localEvents {
		if e.key != key {
			continue
		}
		matcher = e.matcher
		if e.name != "" && bin != "" {
			handlers = append(handlers, localHandler{Type: "command", Command: localHookCommand(bin, localapi.ClientClaude, e.name), Timeout: 5})
		}
		if e.waiter && wake && bin != "" {
			handlers = append(handlers, localHandler{Type: "command", Command: localWaiterCommand(bin), Async: true, AsyncRewake: true, Timeout: localWaiterTime})
		}
	}
	return handlers, matcher
}

// entryMember is a member that vecnet sets in an entry of a client's file.
type entryMember struct {
	name  string
	value any
}

// setMembers sets our members in the entry at path, each where it stands, and leaves the
// others to the user. old is the entry in src, nil for an empty one. replaced names those
// that had a value of the user's.
func setMembers(src []byte, path []any, old *jsonNode, ours []entryMember) (out []byte, replaced []string, err error) {
	out = src
	for _, m := range ours {
		was := old.member(m.name)
		if was == nil && m.value == false {
			continue // the client's default
		}
		before := out
		if out, _, err = jsonsplice.SetMember(out, slices.Concat(path, []any{m.name}), localJSONText(m.value)); err != nil {
			return nil, nil, err
		}
		if was == nil || bytes.Equal(out, before) {
			continue
		}
		if now, _ := m.value.(string); m.name == "command" && otherCopy(was.scalarString(), now) {
			continue
		}
		replaced = append(replaced, m.name)
	}
	return out, replaced, nil
}

// replacing is what a line about a change adds for the names from setMembers.
func replacing(replaced []string) string {
	if len(replaced) == 0 {
		return ""
	}
	return ", replacing your " + strings.Join(replaced, ", ")
}

// setLocalHooks gives the settings in src exactly the handlers of vecnet local for
// bin, or none when bin is "". One of ours that differs is corrected where it stands,
// a copy is removed, and those that are missing get a group of their own at the end.
// created names the objects and arrays that this added, and replaced is that of
// setMembers.
func setLocalHooks(src []byte, bin string, wake bool) (out []byte, created, replaced []string, err error) {
	root, err := parseJSONNode(src)
	if err != nil {
		return nil, nil, nil, err
	}
	type place struct {
		key            string
		group, handler int
	}
	var gone []place
	found := map[string][]localHandler{}
	out = src
	if hooks := root.member("hooks"); hooks != nil && hooks.kind == '{' {
		for i, groups := range hooks.vals {
			var key string
			if err := json.Unmarshal(hooks.keys[i], &key); err != nil {
				return nil, nil, nil, err
			}
			missing, _ := localHandlers(key, bin, wake)
			for g, group := range groups.vals {
				list := group.member("hooks")
				if list == nil || list.kind != '[' {
					continue
				}
				for h, handler := range list.vals {
					old := localHandler{Command: handler.member("command").scalarString()}
					if !ownedLocalCommand(old.Command) {
						continue
					}
					k := slices.IndexFunc(missing, func(w localHandler) bool { return w.waits() == old.waits() })
					if k < 0 {
						gone = append(gone, place{key, g, h})
						continue
					}
					var names []string
					if out, names, err = setMembers(out, []any{"hooks", key, g, "hooks", h}, handler, missing[k].members()); err != nil {
						return nil, nil, nil, err
					}
					for _, name := range names {
						replaced = append(replaced, key+" "+name)
					}
					found[key] = append(found[key], missing[k])
					missing = slices.Delete(missing, k, k+1)
				}
			}
		}
	}
	for _, at := range slices.Backward(gone) { // so that the indexes before it stay right
		if out, err = removeLocalHook(out, at.key, at.group, at.handler); err != nil {
			return nil, nil, nil, err
		}
	}
	for _, e := range localEvents {
		missing, matcher := localHandlers(e.key, bin, wake)
		missing = slices.DeleteFunc(missing, func(h localHandler) bool { return slices.Contains(found[e.key], h) })
		if len(missing) == 0 {
			continue
		}
		group := localJSONText(struct {
			Matcher string         `json:"matcher,omitempty"`
			Hooks   []localHandler `json:"hooks"`
		}{matcher, missing})
		var added []string
		if out, added, err = jsonsplice.AppendElement(out, []any{"hooks", e.key}, group); err != nil {
			return nil, nil, nil, err
		}
		created = append(created, added...)
	}
	return out, created, replaced, nil
}

// removeLocalHook removes a handler, and its group if that holds nothing but what
// vecnet local writes there.
func removeLocalHook(src []byte, key string, group, handler int) ([]byte, error) {
	at := func(want int) func([]byte) bool {
		i := -1
		return func([]byte) bool { i++; return i == want }
	}
	out, err := jsonsplice.RemoveElements(src, []any{"hooks", key, group, "hooks"}, at(handler))
	if err != nil {
		return nil, err
	}
	root, err := parseJSONNode(out)
	if err != nil {
		return nil, err
	}
	left := root.member("hooks").member(key).vals[group]
	_, matcher := localHandlers(key, "", false)
	members := 1
	if m := left.member("matcher"); m != nil && m.scalarString() == matcher {
		members = 2
	}
	if len(left.member("hooks").vals) > 0 || len(left.vals) != members {
		return out, nil
	}
	return jsonsplice.RemoveElements(out, []any{"hooks", key}, at(group))
}

// dropCreated removes the objects and arrays that enable added and that are empty.
func dropCreated(src []byte, created []string) ([]byte, error) {
	names := slices.DeleteFunc(slices.Clone(created), func(name string) bool { return name == "." || name == "{}" })
	slices.SortStableFunc(names, func(a, b string) int { return len(b) - len(a) }) // what is inside first
	for _, name := range names {
		at, err := parseJSONNode(src)
		if err != nil {
			return nil, err
		}
		path := jsonsplice.Split(name)
		for _, step := range path {
			key, _ := step.(string)
			at = at.member(key)
		}
		if at == nil || at.kind == 's' || len(at.vals) > 0 {
			continue
		}
		if src, err = jsonsplice.RemoveMember(src, path); err != nil {
			return nil, err
		}
	}
	if slices.Contains(created, "{}") && string(bytes.TrimSpace(src)) == "{}" {
		src = bytes.Replace(src, []byte("{}"), nil, 1)
	}
	return src, nil
}

// localJSONText encodes v in one line, with & < > as they are.
func localJSONText(v any) []byte {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v) // only strings, numbers and booleans
	return bytes.TrimSpace(out.Bytes())
}

// unreadableFile is the error for a client's file that cannot be edited as JSON.
type unreadableFile struct {
	refused *refusedError
	ours    bool // the text has a name of ours, so our entries may be in it
}

func (e *unreadableFile) Error() string { return e.refused.msg }
func (e *unreadableFile) Unwrap() error { return e.refused }

// errClientFile makes that error. Such a file can hold keys, and a parser's error can
// quote it, so this says only where.
func errClientFile(client, path string, raw []byte) error {
	what := "it has a name twice, or another structure than " + client + " documents"
	var value json.RawMessage
	var syntax *json.SyntaxError
	if errors.As(json.Unmarshal(raw, &value), &syntax) {
		at := min(max(int(syntax.Offset)-1, 0), len(raw))
		what = fmt.Sprintf("line %d is not valid JSON", 1+bytes.Count(raw[:at], []byte("\n")))
		comment := bytes.HasPrefix(raw[at:], []byte("//")) || bytes.HasPrefix(raw[at:], []byte("/*"))
		comma := at < len(raw) && (raw[at] == '}' || raw[at] == ']') && bytes.HasSuffix(bytes.TrimRight(raw[:at], " \t\r\n"), []byte(","))
		// At the end of half a file, that character can be in a string.
		if (comment || comma) && strings.HasPrefix(syntax.Error(), "invalid character") {
			what += ": vecnet does not support comments or trailing commas"
		}
	}
	return &unreadableFile{
		refused: &refusedError{msg: fmt.Sprintf("%s was left as it is: %s. Correct the file, then run this command again", path, what)},
		ours: slices.ContainsFunc([]string{localServer, " local hook --client ", " local waiter --client "}, func(name string) bool {
			return bytes.Contains(raw, []byte(name))
		}),
	}
}

// leaveOut reports whether disable can go on without a file because nothing of ours is in
// it, and says so.
func leaveOut(path string, err error, say func(format string, args ...any)) bool {
	var unreadable *unreadableFile
	if !errors.As(err, &unreadable) || unreadable.ours {
		return false
	}
	say("%s cannot be read as JSON, and nothing of vecnet local is in it, so it was left as it is", path)
	return true
}

// openSessions is what a run of enable added that the open sessions of a client do not
// have yet.
type openSessions struct{ hooks, server bool }

func (o openSessions) note(client string) string {
	join, tools := "join at their next prompt", "get the MCP tools when they are started again"
	if client == "Claude Code" {
		join += "; one of a release before " + claudeLoadsMin + " that does not has to be started again"
	}
	start := "Sessions of " + client + " that are open now "
	switch {
	case o.hooks && o.server:
		return start + join + ". They " + tools + "."
	case o.hooks:
		return start + join + "."
	case o.server:
		return start + tools + "."
	}
	return ""
}

// clientFile is a JSON file of a client that gets entries of vecnet local. Its methods
// are the rules for a file that is new, blank, a link or away.
type clientFile struct {
	a       *app
	client  string // its name
	path    string
	created *[]string // the file's list in install.json
	save    func() error
	say     func(format string, args ...any)

	replaced []string // what the last put replaced
	added    bool     // install wrote our entries into a file that had none

	// put gives src our entries and names what it added for them, and the members of the
	// user's that it replaced. take takes them out.
	put  func(src []byte) (out []byte, created, replaced []string, err error)
	take func(src []byte) (out []byte, err error)
}

// failed keeps a refusal, and hides any other error: see errClientFile.
func (f *clientFile) failed(existing []byte, err error) error {
	var refused *refusedError
	if errors.As(err, &refused) {
		return err
	}
	return errClientFile(f.client, f.path, existing)
}

// edit returns the file with our entries. existing is nil when there is no file.
func (f *clientFile) edit(existing []byte) (out []byte, created []string, err error) {
	src := existing
	blank := len(bytes.TrimSpace(src)) == 0
	if blank {
		src = slices.Concat([]byte("{}"), existing) // the white space stays, for disable
	}
	if out, created, f.replaced, err = f.put(src); err != nil {
		return nil, nil, f.failed(existing, err)
	}
	switch {
	case existing == nil:
		created = slices.Insert(created, 0, ".")
	case blank:
		created = slices.Insert(created, 0, "{}")
	}
	return out, created, nil
}

// preview reports whether install would change the file.
func (f *clientFile) preview() (changes bool, err error) {
	target, err := hookTarget(f.path)
	var existing, out []byte
	if err == nil {
		existing, _, err = readHookSettings(target)
	}
	if err == nil {
		out, _, err = f.edit(existing)
	}
	return err == nil && !bytes.Equal(out, existing), clientFileError(f.path, err)
}

func (f *clientFile) install() (changed bool, err error) {
	earlier, had := *f.created, false
	changed, err = f.a.updateHookSettings(f.path, func(existing []byte) ([]byte, bool, error) {
		// This runs again when another program has changed the file meanwhile.
		out, created, err := f.edit(existing)
		if err != nil {
			return nil, false, err
		}
		// Without an entry of ours the file is not the one that an earlier run
		// changed, and what has those names is the user's.
		bare, err := f.take(existing)
		if had = err == nil && !bytes.Equal(bare, existing); had {
			created = slices.DeleteFunc(created, func(name string) bool { return slices.Contains(earlier, name) })
			created = slices.Concat(earlier, created)
		}
		*f.created = created
		return out, !bytes.Equal(out, existing), f.save()
	})
	f.added = changed && !had
	return changed, clientFileError(f.path, err)
}

// settingsBeforeDelete lets a test change the file just before it is deleted.
var settingsBeforeDelete func()

// remove reports whether the file was there. One that is away can come back with our
// entries in it. again is for a file that this run took our entries out of before.
func (f *clientFile) remove(again bool) (there, changed bool, err error) {
	if _, err := os.Stat(f.path); errors.Is(err, fs.ErrNotExist) {
		return false, false, nil // also a link to a file that is gone
	}
	var whole []byte // the file, when nothing but what enable wrote is in it
	changed, err = f.a.updateHookSettings(f.path, func(existing []byte) ([]byte, bool, error) {
		whole = nil
		if len(bytes.TrimSpace(existing)) == 0 {
			return nil, false, nil
		}
		out, err := f.take(existing)
		if err == nil && bytes.Equal(out, existing) && !again {
			return nil, false, nil // see install: "created" is not about this file
		}
		if err == nil {
			out, err = dropCreated(out, *f.created)
		}
		if err != nil {
			return nil, false, f.failed(existing, err)
		}
		st, err := os.Lstat(f.path)
		if err == nil && st.Mode().IsRegular() && slices.Contains(*f.created, ".") && string(bytes.TrimSpace(out)) == "{}" {
			whole = existing
			return nil, false, nil
		}
		return out, !bytes.Equal(out, existing), nil
	})
	if err == nil && whole != nil {
		if settingsBeforeDelete != nil {
			settingsBeforeDelete()
		}
		if err = unchangedSettings(f.path, f.path, whole)(); err == nil {
			err = os.Remove(f.path)
		}
		changed = err == nil
	}
	if leaveOut(f.path, err, f.say) {
		err = nil
	}
	return true, changed, clientFileError(f.path, err)
}

// claudeInstaller installs the hooks and the MCP server in each directory of
// install.json's list "claude".
type claudeInstaller struct {
	a       *app
	p       localapi.Paths
	bin     string // vecnet
	claude  string // "" when there is none
	version string // "" when it is unknown
	refresh bool
	away    []string // directories in install.json that are missing or unreadable now
	cleaned []string // settings files that this run took our handlers out of
	open    openSessions
	save    func() error // writes install.json
	say     func(format string, args ...any)
}

func (c *claudeInstaller) isAway(client claudeInstall) bool {
	return slices.Contains(c.away, client.ConfigDir)
}

// release reports whether the version is one that can be compared with
// claudeWakeMin. A pre-release is not: nobody has tried a waiter with one.
func (c *claudeInstaller) release() bool {
	v, ok := selfupdate.ParseVersion(c.version)
	return ok && len(v.Pre) == 0 && v.Build == ""
}

func (c *claudeInstaller) wakes() bool {
	return c.release() && !selfupdate.Newer(claudeWakeMin, c.version)
}

func (c *claudeInstaller) settings(client *claudeInstall) *clientFile {
	return &clientFile{
		a: c.a, client: "Claude Code", path: client.Settings, created: &client.Created, save: c.save, say: c.say,
		put: func(src []byte) ([]byte, []string, []string, error) {
			// The hub runs refresh, and it can fail to start claude. That is no reason to
			// stop waking sessions.
			wake := c.wakes() || c.refresh && c.version == "" && bytes.Contains(src, []byte(" local waiter --client claude"))
			return setLocalHooks(src, c.bin, wake)
		},
		take: func(src []byte) ([]byte, error) {
			out, _, _, err := setLocalHooks(src, "", false)
			return out, err
		},
	}
}

func (c *claudeInstaller) Preview(in *install) (changes []string, err error) {
	var problems []error
	for i := range in.Claude {
		client := &in.Claude[i]
		if c.isAway(*client) {
			continue
		}
		file := c.settings(client)
		differs, err := file.preview()
		switch {
		case err != nil:
			problems = append(problems, err)
		case differs:
			hooks := "SessionStart, UserPromptSubmit and PostToolUse"
			if c.wakes() {
				hooks = "SessionStart, UserPromptSubmit, PostToolUse and Stop"
			}
			change := fmt.Sprintf("change %s: hooks for %s that run %s%s", client.Settings, hooks, c.bin, replacing(file.replaced))
			if !slices.Contains(changes, change) { // two config directories can share the file
				changes = append(changes, change)
			}
		}
		state := client.stateFile(c.p.Home)
		server, err := readClaudeServer(state)
		if err != nil {
			problems = append(problems, err)
			continue
		}
		if server.foreign() {
			problems = append(problems, errForeign("the MCP server", state))
			continue
		}
		if server.runs(c.bin) {
			continue
		}
		entry, replaced, err := c.entry(client, server)
		if err != nil {
			problems = append(problems, err)
			continue
		}
		with := "with: " + c.byHand(client, server.found, true)
		if entry != nil {
			with = fmt.Sprintf("with claude mcp remove and claude mcp add-json, which keeps what Claude Code knows of your %s", strings.Join(theirServerMembers(entry), ", "))
		}
		changes = append(changes, fmt.Sprintf("change %s: MCP server %s, %s%s", state, localServer, with, replacing(replaced)))
	}
	return changes, errors.Join(problems...)
}

const localAway = " is missing or cannot be read"

// awayNotes name the directories that enable leaves alone because they are away.
func awayNotes(away []string) (notes []string) {
	for _, dir := range away {
		notes = append(notes, fmt.Sprintf("%s%s, so the hooks and the MCP server for it are left as they are. Once it is back, run: %s", dir, localAway, localEnableAgain))
	}
	return notes
}

// notes are what enable cannot settle: where sessions are not woken or do not get the
// MCP server.
func (c *claudeInstaller) notes(in *install) (notes []string) {
	if len(in.Claude) > 0 && !c.wakes() {
		what := "Claude Code " + c.version + " is too old"
		if c.version == "" {
			what = "the version of Claude Code is not known"
		} else if !c.release() {
			what = "Claude Code " + c.version + " is not a release"
		}
		notes = append(notes, fmt.Sprintf("%s, so idle sessions are not woken: they get messages at their next prompt. Waking needs Claude Code %s or a later release. Once you have it, run: %s", what, claudeWakeMin, localEnableAgain))
	}
	for i := range in.Claude {
		file := in.Claude[i].stateFile(c.p.Home)
		if server, err := readClaudeServer(file); err == nil && server.projects > 0 {
			notes = append(notes, fmt.Sprintf("%s also has an MCP server %s in the local scope of %d project(s), for example of a profile called local. Sessions there get that one instead. If you do not need it, run in that project: claude mcp remove --scope local %s", file, localServer, server.projects, localServer))
		}
	}
	return notes
}

func (c *claudeInstaller) Install(in *install) error {
	var problems []error
	for i := range in.Claude {
		client := &in.Claude[i]
		if c.isAway(*client) {
			continue
		}
		problems = append(problems, c.installHooks(client), c.installServer(client))
	}
	return errors.Join(problems...)
}

func (c *claudeInstaller) installHooks(client *claudeInstall) error {
	file := c.settings(client)
	changed, err := file.install()
	if changed {
		c.say("changed %s%s", client.Settings, replacing(file.replaced))
	}
	c.open.hooks = c.open.hooks || file.added
	return err
}

// theirServerMembers names what a user has added to an entry of ours in .claude.json.
func theirServerMembers(entry []byte) (names []string) {
	var all map[string]json.RawMessage
	_ = json.Unmarshal(entry, &all) // an entry of another form is not ours
	for name, value := range all {
		// "env": {} is from claude mcp add.
		if !slices.Contains([]string{"type", "command", "args"}, name) && !(name == "env" && string(value) == "{}") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// entry is what claude mcp add-json gets, so that what the user added to our server stays.
// It is nil when they added nothing.
func (c *claudeInstaller) entry(client *claudeInstall, server claudeServer) (entry []byte, replaced []string, err error) {
	raw := server.entry
	if !server.found {
		raw = client.Server
	}
	if len(raw) == 0 {
		return nil, nil, nil
	}
	old, err := parseJSONNode(raw)
	if err != nil { // a name twice: nobody can say which one to keep
		return nil, nil, errClientFile("Claude Code", client.stateFile(c.p.Home), raw)
	}
	entry, replaced, err = setMembers(raw, nil, old, []entryMember{{"type", "stdio"}, {"command", c.bin}, {"args", localServerArgs}})
	if err != nil {
		return nil, nil, err
	}
	theirs := theirServerMembers(entry)
	if len(theirs) == 0 {
		return nil, replaced, nil
	}
	if !c.release() || selfupdate.Newer(claudeJSONMin, c.version) {
		if !server.found {
			return nil, nil, &refusedError{msg: fmt.Sprintf("the MCP server %s is not in %s, and only Claude Code %s or a later release can add it with your %s, which %s keeps. Update Claude Code and run: %s. To add it without them, run: %s",
				localServer, client.stateFile(c.p.Home), claudeJSONMin, strings.Join(theirs, ", "), c.p.Install, localEnableAgain, c.byHand(client, false, true))}
		}
		return nil, nil, &refusedError{msg: fmt.Sprintf("the MCP server %s in %s runs another copy of vecnet, and only Claude Code %s or a later release can change that and keep your %s. Update Claude Code, or set \"command\" in that entry to %s and \"args\" to %s while no Claude Code runs. Then run this command again",
			localServer, client.stateFile(c.p.Home), claudeJSONMin, strings.Join(theirs, ", "), c.bin, localJSONText(localServerArgs))}
	}
	var line bytes.Buffer // install.json indents what it keeps
	err = json.Compact(&line, entry)
	return line.Bytes(), replaced, err
}

func (c *claudeInstaller) installServer(client *claudeInstall) error {
	file := client.stateFile(c.p.Home)
	server, err := readClaudeServer(file)
	if err != nil {
		return err
	}
	if server.foreign() {
		return errForeign("the MCP server", file)
	}
	if server.runs(c.bin) {
		client.Server = nil
		return c.save()
	}
	entry, replaced, err := c.entry(client, server)
	if err != nil {
		return err
	}
	// Before claude removes the entry: a run that ends here must not lose it.
	client.Server = entry
	if err := c.save(); err != nil {
		return err
	}
	added, old := !server.found, server.found
	if old {
		if err = c.run(client, nil, claudeRemoveServer...); err == nil {
			old = false
		}
	}
	if err == nil && entry != nil {
		err = c.run(client, entry, "mcp", "add-json", "--scope", "user", localServer, "-")
	} else if err == nil {
		err = c.run(client, nil, claudeAddServer(c.bin)...)
	}
	if err == nil {
		if server, err = readClaudeServer(file); err == nil && !server.runs(c.bin) {
			err = errors.New("claude reported no error, but the entry is not there")
		}
	}
	theirs := theirServerMembers(entry)
	if err != nil {
		advice := "To add it, run: "
		if len(theirs) > 0 {
			advice = fmt.Sprintf("%s keeps your %s until it is added: run %s again. To add it without them, run: ", c.p.Install, strings.Join(theirs, ", "), localEnableAgain)
		}
		return &refusedError{msg: fmt.Sprintf("the MCP server %s for this vecnet is not in %s: %v. The hooks work without it. %s%s", localServer, file, err, advice, c.byHand(client, old, true))}
	}
	c.say("added the MCP server %s to %s%s", localServer, file, replacing(replaced))
	c.open.server = c.open.server || added
	kept := theirServerMembers(server.entry)
	if lost := slices.DeleteFunc(theirs, func(name string) bool { return slices.Contains(kept, name) }); len(lost) > 0 {
		c.say("Claude Code did not keep %s in the MCP server %s", strings.Join(lost, ", "), localServer)
	}
	client.Server = nil
	return c.save()
}

func (c *claudeInstaller) Remove(in *install) error {
	var problems []error
	for _, client := range slices.Clone(in.Claude) {
		there, err := c.removeHooks(&client)
		if err == nil && there {
			// The server may stay, and with it this entry. By the next run, what has
			// these names is the user's.
			for i := range in.Claude {
				if client.same(in.Claude[i]) {
					in.Claude[i].Created = nil
				}
			}
			if err := c.save(); err != nil {
				return errors.Join(append(problems, err)...)
			}
		}
		if err := errors.Join(err, c.removeServer(&client)); err != nil {
			problems = append(problems, err)
			continue
		}
		if c.isAway(client) {
			c.say("%s is missing, so nothing was removed there. If it comes back with the hooks in it, run: %s --claude-config-dir %s, and then: vecnet local disable", client.ConfigDir, localEnableAgain, hookShellWord(client.ConfigDir))
		}
		in.Claude = slices.DeleteFunc(in.Claude, client.same)
		if err := c.save(); err != nil {
			return errors.Join(append(problems, err)...)
		}
	}
	return errors.Join(problems...)
}

// removeHooks reports whether the settings file was there.
func (c *claudeInstaller) removeHooks(client *claudeInstall) (there bool, err error) {
	target := hookResolvePath(client.Settings)
	there, changed, err := c.settings(client).remove(slices.Contains(c.cleaned, target))
	if changed {
		c.cleaned = append(c.cleaned, target)
		c.say("removed the hooks from %s", client.Settings)
	}
	return there, err
}

func (c *claudeInstaller) removeServer(client *claudeInstall) error {
	file := client.stateFile(c.p.Home)
	server, err := readClaudeServer(file)
	if leaveOut(file, err, c.say) {
		return nil
	}
	if err != nil || !server.found || server.foreign() {
		return err
	}
	if err = c.run(client, nil, claudeRemoveServer...); err == nil {
		if server, err = readClaudeServer(file); err == nil && server.found {
			err = errors.New("claude reported no error, but the entry is still there")
		}
	}
	if err != nil {
		advice := "Run: " + c.byHand(client, true, false)
		if c.claude == "" {
			advice = "Close Claude Code and delete the entry " + localServer + " below mcpServers in that file"
		}
		return &refusedError{msg: fmt.Sprintf("the MCP server %s is still in %s: %v. %s. Then run this command again", localServer, file, err, advice)}
	}
	c.say("removed the MCP server %s from %s", localServer, file)
	return nil
}

var claudeRemoveServer = []string{"mcp", "remove", "--scope", "user", localServer}

func claudeAddServer(bin string) []string {
	return append([]string{"mcp", "add", "--scope", "user", localServer, "--", bin}, localServerArgs...)
}

var localServerArgs = []string{"local", "mcp", "--client", localapi.ClientClaude}

// run runs claude for one config directory, with stdin when that is not nil. Its output is
// dropped, because it can quote .claude.json.
func (c *claudeInstaller) run(client *claudeInstall, stdin []byte, args ...string) error {
	if c.claude == "" {
		return errors.New("claude is not on your PATH")
	}
	var env []string
	if !client.DefaultDir {
		env = []string{"CLAUDE_CONFIG_DIR=" + client.ConfigDir}
	}
	_, err := c.a.localProgramInput(c.p.Home, localClientTime, env, stdin, c.claude, args...)
	if err != nil {
		return fmt.Errorf("claude mcp %s failed (%w)", args[1], err)
	}
	return nil
}

// byHand is what a person types to do the same.
func (c *claudeInstaller) byHand(client *claudeInstall, remove, add bool) string {
	claude := "claude "
	if !client.DefaultDir {
		claude = "CLAUDE_CONFIG_DIR=" + hookShellWord(client.ConfigDir) + " claude "
	} else if c.a.getenv("CLAUDE_CONFIG_DIR") != "" {
		claude = "env -u CLAUDE_CONFIG_DIR claude "
	}
	var commands []string
	if remove {
		commands = append(commands, claude+strings.Join(claudeRemoveServer, " "))
	}
	if add {
		words := claudeAddServer(c.bin)
		for i := range words {
			words[i] = hookShellWord(words[i])
		}
		commands = append(commands, claude+strings.Join(words, " "))
	}
	return strings.Join(commands, " && ")
}

// stateFile is the .claude.json of a config directory. Without CLAUDE_CONFIG_DIR
// it is beside the directory, not in it.
func (c *claudeInstall) stateFile(home string) string {
	if c.DefaultDir {
		return filepath.Join(home, ".claude.json")
	}
	return filepath.Join(c.ConfigDir, ".claude.json")
}

func (c claudeInstall) same(o claudeInstall) bool {
	return c.ConfigDir == o.ConfigDir && c.DefaultDir == o.DefaultDir
}

// claudeServer is the user's MCP server vecnet-local in a .claude.json.
type claudeServer struct {
	found    bool
	command  string
	args     []string
	entry    []byte // all of it. It can hold keys
	projects int    // how many projects have one of that name in their local scope
}

func (s claudeServer) foreign() bool {
	return s.found && (len(s.args) < 2 || !slices.Equal(s.args[:2], localServerArgs[:2]))
}

func (s claudeServer) runs(bin string) bool {
	return s.found && s.command == bin && slices.Equal(s.args, localServerArgs)
}

// errForeign is for an entry vecnet-local in a client's file that is not ours.
func errForeign(what, file string) error {
	return &refusedError{msg: fmt.Sprintf("%s %s in %s runs something else than vecnet local, so it was left as it is. Give it another name or remove it, then run this command again", what, localServer, file)}
}

// readClaudeServer reads only the entries of that name. Nothing else of the file
// may get into a message.
func readClaudeServer(file string) (s claudeServer, err error) {
	raw, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, clientFileError(file, err)
	}
	// Maps, because names in a struct would also match in other upper and lower case.
	var all, servers, projects map[string]json.RawMessage
	object := func(raw json.RawMessage, to *map[string]json.RawMessage) {
		if err == nil && raw != nil {
			err = json.Unmarshal(raw, to)
		}
	}
	object(raw, &all)
	object(all["mcpServers"], &servers)
	object(all["projects"], &projects)
	for _, project := range projects {
		var settings, local map[string]json.RawMessage
		object(project, &settings)
		object(settings["mcpServers"], &local)
		if _, ok := local[localServer]; ok {
			s.projects++
		}
	}
	if err != nil {
		return claudeServer{}, errClientFile("Claude Code", file, raw)
	}
	entry, found := servers[localServer]
	s.found, s.entry = found, entry
	var fields struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}
	if json.Unmarshal(entry, &fields) == nil { // an entry of another form is not ours
		s.command, s.args = fields.Command, fields.Args
	}
	return s, nil
}

// clientFileError says which file of a client an error is about.
func clientFileError(path string, err error) error {
	var refused *refusedError
	if err == nil || errors.As(err, &refused) {
		return err
	}
	return &refusedError{msg: "cannot change " + path + ": " + strings.TrimPrefix(err.Error(), "hook install: ")}
}

// agyLocalEvents are the hooks of agy that vecnet local uses.
var agyLocalEvents = []struct{ key, name string }{
	{"SessionStart", "session-start"},
	{"PreInvocation", "pre-invocation"},
	{"Stop", "stop"},
}

// agyLocalHandler has the members of our handler for one event, none for an event that
// vecnet local does not use, and without bin.
func agyLocalHandler(key, bin string) []entryMember {
	for _, e := range agyLocalEvents {
		if e.key == key && bin != "" {
			return []entryMember{{"type", "command"}, {"command", localHookCommand(bin, localapi.ClientAgy, e.name)}, {"timeout", 5}}
		}
	}
	return nil
}

func isJSON(n *jsonNode, literal string) bool {
	return n != nil && n.kind == 's' && string(bytes.TrimSpace(n.raw)) == literal
}

// agyRuns says what a hook group of agy runs. In one that runs nothing are only
// "enabled" and the null and [] that agy's own panel leaves for deleted handlers.
func agyRuns(group *jsonNode) (ours, nothing bool) {
	if group == nil || group.kind != '{' {
		return false, group == nil
	}
	nothing = true
	for i, list := range group.vals {
		if string(group.keys[i]) == `"enabled"` || isJSON(list, "null") {
			continue
		}
		nothing = nothing && list.kind == '[' && len(list.vals) == 0
		if list.kind == '[' {
			ours = ours || slices.ContainsFunc(list.vals, agyOwned)
		}
	}
	return ours, nothing
}

func agyOwned(handler *jsonNode) bool {
	return ownedLocalCommand(handler.member("command").scalarString())
}

// setAgyHooks gives the group vecnet-local in agy's hooks exactly our handlers for bin,
// and leaves what somebody else added to it. Without bin it takes ours out, and the
// group too when nothing is left that runs. One of ours that differs is corrected where
// it stands. replaced is that of setMembers.
func setAgyHooks(src []byte, bin string) (out []byte, replaced []string, err error) {
	root, err := parseJSONNode(src)
	if err != nil {
		return nil, nil, err
	}
	group := root.member(localServer)
	found := map[string]bool{}
	out = src
	if group != nil && group.kind == '{' {
		for i, list := range group.vals {
			var key string
			if err := json.Unmarshal(group.keys[i], &key); err != nil {
				return nil, nil, err
			}
			if list.kind != '[' || !slices.ContainsFunc(list.vals, agyOwned) {
				continue
			}
			path, want := []any{localServer, key}, agyLocalHandler(key, bin)
			var old *jsonNode // the first of ours
			first, n := -1, 0 // where it will be, and how many stay
			if out, err = jsonsplice.RemoveElements(out, path, func(raw []byte) bool {
				handler, err := parseJSONNode(raw)
				if err == nil && agyOwned(handler) {
					if want == nil || first >= 0 {
						return true
					}
					first, old = n, handler
				}
				n++
				return false
			}); err != nil {
				return nil, nil, err
			}
			if first >= 0 {
				found[key] = true
				var names []string
				out, names, err = setMembers(out, append(path, first), old, want)
				for _, name := range names {
					replaced = append(replaced, key+" "+name)
				}
			} else if n == 0 {
				out, err = jsonsplice.RemoveMember(out, path)
			}
			if err != nil {
				return nil, nil, err
			}
		}
	}
	if bin == "" {
		if root, err = parseJSONNode(out); err != nil {
			return nil, nil, err
		}
		if group := root.member(localServer); group != nil {
			if _, nothing := agyRuns(group); nothing {
				out, err = jsonsplice.RemoveMember(out, []any{localServer})
			}
		}
		return out, nil, err
	}
	for _, e := range agyLocalEvents {
		if found[e.key] {
			continue
		}
		path := []any{localServer, e.key}
		want, _, err := setMembers([]byte("{}"), nil, nil, agyLocalHandler(e.key, bin))
		if err != nil {
			return nil, nil, err
		}
		if isJSON(group.member(e.key), "null") {
			out, _, err = jsonsplice.SetMember(out, path, slices.Concat([]byte("["), want, []byte("]")))
		} else {
			out, _, err = jsonsplice.AppendElement(out, path, want)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	return out, replaced, nil
}

// agyLocalServer has the members of our entry in agy's MCP servers but "tools". The timeout
// covers every tool, and vecnet_wait has none, so the server limits the others itself.
func agyLocalServer(bin string) []entryMember {
	return []entryMember{{"command", bin}, {"args", []string{"local", "mcp", "--client", localapi.ClientAgy}}, {"timeoutSeconds", -1}}
}

var agyLocalTools = []entryMember{
	{"vecnet_sessions", agyMCPTool{Eager: true}},
	{"vecnet_send", agyMCPTool{Eager: true}},
	{"vecnet_reply", agyMCPTool{Eager: true}},
	{"vecnet_inbox", agyMCPTool{Eager: true}},
	{"vecnet_thread", agyMCPTool{Eager: true}},
	{"vecnet_wait", agyMCPTool{Eager: true, Background: "always"}},
}

var agyServerPath = []any{"mcpServers", localServer}

// setAgyServer gives agy's MCP servers our entry for bin. In one that is there it sets
// only our members, and adds only the tools that are missing: the hub's refresh runs this
// too, and must not turn on what the user turned off.
func setAgyServer(src []byte, bin string) (out []byte, created, replaced []string, err error) {
	root, err := parseJSONNode(src)
	if err != nil {
		return nil, nil, nil, err
	}
	out, server := src, agyServer(root)
	if server == nil {
		if out, created, err = jsonsplice.SetMember(out, agyServerPath, []byte("{}")); err != nil {
			return nil, nil, nil, err
		}
	}
	if out, replaced, err = setMembers(out, agyServerPath, server, agyLocalServer(bin)); err != nil {
		return nil, nil, nil, err
	}
	path, tools := slices.Concat(agyServerPath, []any{"tools"}), server.member("tools")
	if tools != nil && tools.kind != '{' {
		if !isJSON(tools, "null") {
			replaced = append(replaced, "tools")
		}
		if out, _, err = jsonsplice.SetMember(out, path, []byte("{}")); err != nil {
			return nil, nil, nil, err
		}
	}
	missing := slices.DeleteFunc(slices.Clone(agyLocalTools), func(tool entryMember) bool { return tools.member(tool.name) != nil })
	if out, _, err = setMembers(out, path, nil, missing); err != nil {
		return nil, nil, nil, err
	}
	return out, created, replaced, nil
}

func agyServer(root *jsonNode) *jsonNode { return root.member("mcpServers").member(localServer) }

func agyServerForeign(server *jsonNode) bool {
	if server == nil {
		return false
	}
	args := server.member("args")
	return args == nil || args.kind != '[' || len(args.vals) < 2 || args.vals[0].scalarString() != "local" || args.vals[1].scalarString() != "mcp"
}

// agyInstaller installs the hooks and the MCP server in the two files of install.json's
// "agy". It does nothing without that.
type agyInstaller struct {
	a    *app
	p    localapi.Paths
	bin  string   // vecnet
	away []string // agy's config directory, when install.json has it and it is missing or unreadable now
	open openSessions
	save func() error
	say  func(format string, args ...any)
}

// files are agy's two files, and what each gets.
func (g *agyInstaller) files(in *agyInstall) (hooks, servers *clientFile) {
	hooks = &clientFile{
		a: g.a, client: "agy", path: in.Hooks, created: &in.HooksCreated, save: g.save, say: g.say,
		put: func(src []byte) ([]byte, []string, []string, error) {
			root, err := parseJSONNode(src)
			if err != nil {
				return nil, nil, nil, err
			}
			if ours, nothing := agyRuns(root.member(localServer)); !ours && !nothing {
				return nil, nil, nil, errForeign("the hook group", in.Hooks)
			}
			// The group is ours by its name, so it needs no entry in "created".
			out, replaced, err := setAgyHooks(src, g.bin)
			return out, nil, replaced, err
		},
		take: func(src []byte) ([]byte, error) {
			out, _, err := setAgyHooks(src, "")
			return out, err
		},
	}
	servers = &clientFile{
		a: g.a, client: "agy", path: in.MCP, created: &in.Created, save: g.save, say: g.say,
		put: func(src []byte) ([]byte, []string, []string, error) {
			root, err := parseJSONNode(src)
			if err != nil {
				return nil, nil, nil, err
			}
			if agyServerForeign(agyServer(root)) {
				return nil, nil, nil, errForeign("the MCP server", in.MCP)
			}
			return setAgyServer(src, g.bin)
		},
		take: func(src []byte) ([]byte, error) {
			root, err := parseJSONNode(src)
			if err != nil {
				return nil, err
			}
			if server := agyServer(root); server == nil || agyServerForeign(server) {
				return src, nil
			}
			return jsonsplice.RemoveMember(src, agyServerPath)
		},
	}
	return hooks, servers
}

func (g *agyInstaller) Preview(in *install) (changes []string, err error) {
	if in.Agy == nil || len(g.away) > 0 {
		return nil, nil
	}
	hooks, servers := g.files(in.Agy)
	differs, err := hooks.preview()
	if differs {
		changes = append(changes, fmt.Sprintf("change %s: hooks for SessionStart, PreInvocation and Stop that run %s%s", hooks.path, g.bin, replacing(hooks.replaced)))
	}
	differs, err2 := servers.preview()
	if differs {
		changes = append(changes, fmt.Sprintf("change %s: MCP server %s that runs %s%s", servers.path, localServer, g.bin, replacing(servers.replaced)))
	}
	return changes, errors.Join(err, err2)
}

func (g *agyInstaller) Install(in *install) error {
	if in.Agy == nil || len(g.away) > 0 {
		return nil
	}
	var problems []error
	hooks, servers := g.files(in.Agy)
	for _, f := range []*clientFile{hooks, servers} {
		changed, err := f.install()
		if changed {
			g.say("changed %s%s", f.path, replacing(f.replaced))
		}
		problems = append(problems, err)
	}
	g.open = openSessions{hooks: hooks.added, server: servers.added}
	return errors.Join(problems...)
}

func (g *agyInstaller) Remove(in *install) error {
	if in.Agy == nil {
		return nil
	}
	var problems []error
	hooks, servers := g.files(in.Agy)
	for _, f := range []*clientFile{hooks, servers} {
		there, changed, err := f.remove(false)
		if changed {
			g.say("removed the entries of vecnet local from %s", f.path)
		}
		if err != nil {
			problems = append(problems, err)
		} else if there {
			// The other file may fail, and with it this entry stays. See claudeInstaller.
			*f.created = nil
			if err := g.save(); err != nil {
				return errors.Join(append(problems, err)...)
			}
		}
	}
	if len(problems) > 0 {
		return errors.Join(problems...)
	}
	for _, dir := range g.away {
		g.say("%s is missing, so nothing was removed there. If it comes back with the hooks in it, run: %s, and then: vecnet local disable", dir, localEnableAgain)
	}
	in.Agy = nil
	return g.save()
}

// notes are what enable cannot settle for agy: entries that are turned off, and tools
// that agy asks about. It never edits agy's settings.
func (g *agyInstaller) notes(in *install) (notes []string) {
	if in.Agy == nil || len(g.away) > 0 {
		return nil
	}
	read := func(path string) *jsonNode {
		raw, _ := os.ReadFile(path)
		root, _ := parseJSONNode(raw)
		return root
	}
	if group := read(in.Agy.Hooks).member(localServer); isJSON(group.member("enabled"), "false") {
		notes = append(notes, fmt.Sprintf("the hook group %s is turned off in %s. To turn it on, use /hooks in agy", localServer, in.Agy.Hooks))
	}
	server := agyServer(read(in.Agy.MCP))
	if agyServerForeign(server) {
		return notes // the rules would be for that one
	}
	if isJSON(server.member("disabled"), "true") {
		notes = append(notes, fmt.Sprintf("the MCP server %s is turned off in %s. To turn it on, run: agy mcp enable %s", localServer, in.Agy.MCP, localServer))
	}

	file := filepath.Join(g.p.Home, ".gemini", "antigravity-cli", "settings.json")
	settings := read(file)
	if settings.member("toolPermission").scalarString() == "always-proceed" {
		return notes
	}
	allowed := map[string]bool{}
	if list := settings.member("permissions").member("allow"); list != nil && list.kind == '[' {
		for _, rule := range list.vals {
			allowed[rule.scalarString()] = true
		}
	}
	rules := func(tools ...string) (missing []string) {
		for _, tool := range tools {
			rule := "mcp(" + localServer + "/" + tool + ")"
			if !allowed[rule] && !allowed["mcp("+localServer+"/*)"] && !allowed["mcp(*)"] {
				missing = append(missing, "  "+rule)
			}
		}
		return missing
	}
	where := "add to permissions.allow in " + file + ":"
	if missing := rules("vecnet_wait", "vecnet_inbox", "vecnet_sessions"); len(missing) > 0 {
		notes = append(notes, "agy asks before each call of these tools. To allow them, "+where)
		notes = append(notes, missing...)
	}
	if missing := rules("vecnet_send", "vecnet_reply"); len(missing) > 0 {
		notes = append(notes, "To let agy send messages without asking, "+where, localapi.TextSendGate)
		notes = append(notes, missing...)
	}
	return notes
}
