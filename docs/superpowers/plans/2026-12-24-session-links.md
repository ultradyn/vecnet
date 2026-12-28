# Session Links Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A session started by another session on the same machine is linked to it automatically, across Claude Code and agy, and each of the two is told the other's address.

**Architecture:** The local hub makes the link while it registers a session. It walks up the process tree from the new session's client process, and if that finds nothing it uses a single-use launch token that the hook passes on from `VECNET_LAUNCH`. A link is two columns on the child's record plus one notice for each side. Nothing else in vecnet reads a link as permission.

**Tech Stack:** Go, SQLite, Python 3 for the client tests, tmux, Bash for the launcher snippet.

**Spec:** `docs/superpowers/specs/2026-12-24-local-sessions-design.md`, section 6, its tests in section 12, and the parts of 4.5, 5.1 and 5.3 that mention links.

**Builds on:** Stage 1 and its contract, `docs/superpowers/specs/2026-12-24-local-sessions-interfaces.md`. Stage 1 already ships the tables `local_launch_tokens` and `local_notices`, the columns `parent_peer_id` and `parent_via`, a `link` that handles only teammates, the `parent` address, and an empty `launch_token` in every hook request. This stage adds no migration and leaves `localapi.API` at 1.

## Global Constraints

- "It gives the parent no authority over the child." No code may branch on a link, except to resolve the `parent` address, resolve a teammate to its lead (Stage 1), list it, show the two notices, and decide whether agy is asked to wait.
- Evidence, "tried in this order": process ancestry, then a launch token.
- "The walk stops at Claude's background daemon."
- A token is "single-use" and "valid for one hour". "The first session to present it is linked to the session that asked for it."
- "Inherited session variables alone never create a link." The hook sends no such variable to the hub.
- "The child is told its parent's address with its first prompt. The parent is told the child's address at its next step, without being woken."
- "A child started by a Claude Code subagent links to the main session."
- The helper scripts "behave as today when it is not [enabled], or when the command fails".
- A link never changes once made. If the parent's record is deleted after 30 days, the child has no parent and is not linked again.
- "A hook run that shows nothing writes nothing" also holds for a session whose environment still has a used token.
- The token is never logged, audited or stored in clear. Only `auth.HashSecret(token)` is stored.
- Inside a `Tx` callback every statement uses `tx` (lane `hub-writer-gate` makes anything else deadlock). Use the hub's clock, never `time.Now()`.
- Run Go commands as `scripts/bb/bin/build2 go test -p 2 …`, one package at a time.
- **Client tests** run only in Stage 1's lab (`scripts/e2e/local_lab.py`): isolated home, no session bus, stub models, own process and network namespaces, and tmux as `tmux -f /dev/null -S <dir>/sock` with `<dir>` from `mktemp -d /tmp/tmux-test.XXXXXXXX`. The checks of Task 8 follow the same rules.

## Review Focus

1. **The waiter registers the session before the hook does.** Claude runs both at session start. If only the hook sent the token, the link would be lost at random. Task 4, `TestHookAndWaiterSendLaunchToken`.
2. **The token reaches a session that already has a record**: the launcher resumed an old conversation, or a later scan found the session first. The token must still link it and be used up, or a grandchild that inherits it is linked to the wrong session. Task 3, `TestTokenOnExistingRecord`.
3. **Claude's daemon is not called `claude` in the process table.** Claude processes started from the versioned executable have a `comm` such as `2.1.357`. A walk that looks only for `claude` passes through the daemon and links to an unrelated session. Task 1, `TestClaudeProcessNames`.
4. **A session starts many children and then gets a message.** The notices must not take the message's place in the 4,096 bytes: it has already been woken for, so it would not wake the session again. Task 5, `TestFrameGivesMessagesRoomFirst`.
5. **The local hub hangs, or an older `vecnet` is first on `PATH`, when a launcher asks for a token.** The launch must go ahead, with nothing extra on the command line. Task 7, `TestLauncherSnippet`.

---

### Task 1: Recognise Claude's daemon and a sandbox

**Files:**
- Modify: `scripts/e2e/local_probes.py`, `docs/research/evidence/local-sessions-clients.json`, `internal/clientproc/proc_linux.go`, `proc_other.go`, `launch.go`, `internal/testhub/local.go`
- Test: `internal/clientproc/launch_test.go`, `internal/clientproc/proc_test.go`

**Interfaces:**
- Consumes: `clientproc.Tree{Root}`.
- Produces, for Task 3: `Launch.Daemon`, filled by the unchanged `func (t Tree) Launch(pid int, client string) (Launch, error)`; `func (t Tree) Namespaces(pid int) int`, the number of pids in the `NSpid` line of `/proc/<pid>/status`, 1 if it cannot be read; and `func (e *LocalEnv) Namespace(pid, depth int)`, which writes that line in the fake tree.

What is known: panes that Claude opens for teammates run the versioned executable, with `comm` equal to the version *(seen on 2.1.333 and 2.1.357)*. The same executable also runs as `ugrep`, with `argv[0]` = `ugrep`. The 2.1.357 binary contains the forms `daemon run`, `daemon --json-path … --origin service` and `--bg-pty-host <sock> <cols> <rows> -- <file>`. No daemon has been run for this plan.

- [ ] **Step 1: Write and run the probe.** Add the question `claude-daemon` to `scripts/e2e/local_probes.py`. In Stage 1's lab it installs a `SessionStart` hook that records its ancestors, runs `claude --bg "hello"`, waits up to 60 s for the hook, and records for each ancestor: `comm`, whether the executable is under `claude/versions/`, the base name of `argv[0]`, and `argv[1]`. Paths and ids are replaced by `<path>` and `<id>`. Leaving the lab's process namespace ends the daemon.

Run: `scripts/bb/bin/build2 python3 scripts/e2e/local_probes.py --only claude-daemon --out docs/research/evidence/local-sessions-clients.json`, which replaces only that answer in the file.

If the daemon or its terminal host has another `argv[1]` than `daemon` or `--bg-pty-host`, use the recorded value in Steps 2 and 4. If `--bg` cannot run without a sign-in, the probe prints `{"unavailable": "<reason>"}`. Keep the two forms then, and say in the commit message that they were read from the binary only.

- [ ] **Step 2: Write the failing test**

```go
func TestClaudeProcessNames(t *testing.T) {
	const exe = "/x/claude/versions/2.1.357"
	for _, c := range []struct {
		name, comm, exe string
		argv            []string
		client          string
		daemon          bool
	}{
		{"installed name", "claude", exe, []string{"claude"}, "claude", false},
		{"teammate pane", "2.1.357", exe, []string{exe, "--agent-id", "a@t"}, "claude", false},
		{"updated while running", "2.1.357", exe + " (deleted)", []string{exe}, "claude", false},
		{"bundled ugrep", "2.1.357", exe, []string{"ugrep", "-G", "x"}, "", false},
		{"other program", "2.1.357", "/opt/tool/2.1.357", []string{"2.1.357"}, "", false},
		{"daemon on demand", "2.1.357", exe, []string{exe, "daemon", "run"}, "claude", true},
		{"daemon as a service", "claude", exe, []string{"claude", "daemon", "--json-path", "/d.json"}, "claude", true},
		{"terminal host", "2.1.357", exe, []string{"claude bg-pty-host", "--bg-pty-host", "/s", "80", "24", "--", exe}, "claude", true},
		{"prompt that says daemon", "claude", exe, []string{"claude", "-p", "daemon"}, "claude", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			tree := fakeProc(t, 100, 1, c.comm, c.exe, c.argv) // this package's fake /proc helper
			if got := tree.Client(100); got != c.client {
				t.Fatalf("Client = %q, want %q", got, c.client)
			}
			if c.client == "" {
				return
			}
			l, err := tree.Launch(100, c.client)
			if err != nil || l.Daemon != c.daemon {
				t.Fatalf("Daemon = %v, %v, want %v", l.Daemon, err, c.daemon)
			}
		})
	}
}
```

`TestNamespaces`: `NSpid:\t70` gives 1, `NSpid:\t70\t2` gives 2, no such line and no such process give 1. *(Tested: a process under `bwrap --unshare-pid` has two pids there, and one more for each further namespace.)*

- [ ] **Step 3: Run them.** `scripts/bb/bin/build2 go test -p 2 -run 'TestClaudeProcessNames|TestNamespaces' ./internal/clientproc/`
Expected: `tree.Namespaces undefined`; then the daemon and terminal host rows FAIL with `Daemon = false`. The other rows pass: Stage 1 ships that rule in `Client`, and they guard it.

- [ ] **Step 4: Implement**
  - `Launch.Daemon` is true when the client is `claude` and `argv[1]` is `daemon` or `--bg-pty-host`. No other argument is looked at.
  - A session that runs inside the terminal host is a normal client process, not a daemon.

- [ ] **Step 5: Run it again.** Same command. Expected: PASS. Then the whole package: `scripts/bb/bin/build2 go test -p 2 ./internal/clientproc/`.

- [ ] **Step 6: Commit.** `git add scripts/e2e docs/research/evidence internal && git commit -m "feat(local): recognise Claude's background daemon and sandboxed processes"`

### Task 2: Launch tokens

**Files:**
- Modify: `internal/localapi/types.go`, `internal/localapi/text.go`, `internal/localhub/links.go`, `internal/httpapi/local.go`, `internal/cli/localhub.go`
- Test: `internal/httpapi/local_test.go`, `internal/httpapi/testdata/local_api1.json`, `internal/cli/localhub_test.go`

**Interfaces:**
- Consumes: `(*Service).Caller`, `auth.NewSecret("launch")`, `auth.HashSecret`, `hub.E`.
- Produces:

```go
// localapi/types.go
type LaunchToken struct {
	API       int    `json:"api"`
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}
func ValidLaunchToken(s string) bool // ^vn_launch_[A-Za-z0-9_-]{43}$

// localapi/text.go
const TextNotASession = "only a client session can ask for a launch token"

// localhub/links.go
const launchTokenTTL = time.Hour
func (s *Service) LaunchToken(ctx context.Context, c Caller) (localapi.LaunchToken, error)
```

- `POST /v1/local/launch-token`, and the command `vecnet local launch-token`.

- [ ] **Step 1: Write the failing endpoint test.** `e.Post` is Stage 1's: it calls the handler as process `pid`, and on an error answer decodes the `error` object into `out`.

```go
func TestLaunchTokenEndpoint(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude", "claude")
	e.Proc(101, 100, "vecnet", "vecnet")
	e.Hook(101, localapi.HookRequest{Client: "claude", Event: "session-start", SessionID: "aaaaaaaa-0000-4000-8000-000000000001"})

	var got localapi.LaunchToken
	if code := e.Post(101, localapi.CallerShell, "/v1/local/launch-token", struct{}{}, &got); code != 200 {
		t.Fatalf("status %d", code)
	}
	if got.API != 1 || !localapi.ValidLaunchToken(got.Token) {
		t.Fatalf("got %+v", got)
	}
	if want := envelope.FormatTime(e.Clock.Now().Add(time.Hour)); got.ExpiresAt != want {
		t.Fatalf("expires_at %s, want %s", got.ExpiresAt, want)
	}
	if n := e.Count(`SELECT count(*) FROM local_launch_tokens WHERE token_hash = ? AND used_at IS NULL`, auth.HashSecret(got.Token)); n != 1 {
		t.Fatalf("%d rows hold the hash", n)
	}

	e.Proc(900, 1, "bash", "bash") // a plain terminal
	e.Proc(901, 900, "vecnet", "vecnet")
	var refused localapi.Error
	if code := e.Post(901, localapi.CallerShell, "/v1/local/launch-token", struct{}{}, &refused); code != 403 ||
		refused.Code != "not_a_session" || refused.Message != localapi.TextNotASession {
		t.Fatalf("%d %+v", code, refused)
	}
}
```

Add two requests to `local_api1.json`, which `TestPreviousClientsStillWork` replays: `POST /v1/local/launch-token`, and a `/v1/local/hook` with a well-formed unknown `launch_token`, which still answers `registered: true`.

- [ ] **Step 2: Write the failing command test.** `TestLaunchTokenCommand` in `internal/cli` runs `Run([]string{"local", "launch-token"}, …)` against Stage 1's stand-in local hub, and asserts:

| Stand-in answers | Exit | stdout | stderr |
|---|---|---|---|
| 200 with token `T` | 0 | exactly `T` and a newline | empty |
| 200, with `--json` | 0 | the response body | empty |
| 403 `not_a_session` | 2 | empty | contains `TextNotASession` |
| 404 `not_found` (a Stage 1 hub) | 2 | empty | not empty |
| no socket | 2 | empty | contains `the local hub is not running` |
| extra argument `x` | 1 | empty | not empty |
- [ ] **Step 3: Run them.** `scripts/bb/bin/build2 go test -p 2 -run 'TestLaunchToken|TestPrevious' ./internal/httpapi/` and `… ./internal/cli/`.
Expected: compile errors for `ValidLaunchToken` and `TextNotASession`; once those exist, status 404 and exit code 1.

- [ ] **Step 4: Implement.** `LaunchToken` refuses client `terminal`, then inserts one row in `h.DB.Tx`: the hash, `c.Peer`, now, now + `launchTokenTTL`. It writes no audit row. The command uses `CallerShell` and prints the token only after a 200 whose token passes `ValidLaunchToken`. Its help line goes in `cmdLocal`'s own usage: `launch-token   print a one-hour, single-use token that links a session you start`.

- [ ] **Step 5: Run them again.** Expected: PASS.

- [ ] **Step 6: Commit.** `git add internal && git commit -m "feat(local): add single-use launch tokens"`

### Task 3: Make the link

**Files:**
- Modify: `internal/localhub/links.go`, `internal/localhub/registry.go`
- Test: `internal/localhub/links_test.go` (package `localhub_test`)

**Interfaces:**
- Consumes: Tasks 1 and 2; `Tree.Nearest`, `Tree.Parent`, `Tree.Launch`, `Tree.Namespaces`.
- Produces:

```go
// link runs once, when a record is created. Signature fixed by Stage 1.
func (s *Service) link(ctx context.Context, tx *sql.Tx, child record, launch clientproc.Launch, token string) error
// linkToken runs when an existing record's session presents a live token.
func (s *Service) linkToken(ctx context.Context, tx *sql.Tx, child record, token string) error
// ancestor returns the peer to link to by ancestry, "" for none.
func (s *Service) ancestor(ctx context.Context, tx *sql.Tx, child clientproc.ID) (string, error)
// spendToken marks a live token used and returns who asked for it, "" if it was not live.
func (s *Service) spendToken(ctx context.Context, tx *sql.Tx, token string) (string, error)
// tokenLive only reads. Hook calls it in its snapshot read, to decide whether a run needs a transaction.
func (s *Service) tokenLive(ctx context.Context, q *sql.Conn, token string) (bool, error)
// setParent reports whether it made the link. Task 5 adds the notices here.
func (s *Service) setParent(ctx context.Context, tx *sql.Tx, child, parent, via string) (bool, error)
```
- [ ] **Step 1: Write the ancestry test.** Each row is one line of processes from the top down. A node with an id registers with a `session-start` hook. The last node is the child under test.

```go
const (
	idA = "aaaaaaaa-0000-4000-8000-000000000001"
	idB = "bbbbbbbb-0000-4000-8000-000000000002"
	idX = "eeeeeeee-0000-4000-8000-000000000005"
)

type node struct {
	comm string
	args []string // without argv[0]
	id   string
}

func TestLinkByAncestry(t *testing.T) {
	sh := node{comm: "bash"}
	daemon := node{comm: "2.1.357", args: []string{"daemon", "run"}}
	box := node{comm: "bwrap"} // everything below it is one process namespace deeper
	host := node{comm: "2.1.357", args: []string{"--bg-pty-host", "/s", "80", "24", "--", "f"}}
	for _, c := range []struct {
		name  string
		chain []node
		want  string
	}{
		{"claude starts agy", []node{{"claude", nil, idA}, sh, {"agy", nil, idX}}, "claude:" + idA},
		{"agy starts claude", []node{{"agy", nil, idA}, sh, {"claude", nil, idX}}, "agy:" + idA},
		{"claude starts claude", []node{{"claude", nil, idA}, sh, {"claude", nil, idX}}, "claude:" + idA},
		{"nearest wins", []node{{"claude", nil, idA}, sh, {"agy", nil, idB}, sh, {"agy", nil, idX}}, "agy:" + idB},
		{"client without a session is passed over", []node{{"claude", nil, idA}, sh, {"codex", nil, ""}, sh, {"agy", nil, idX}}, "claude:" + idA},
		{"tmux pane", []node{{"tmux: server", nil, ""}, sh, {"claude", nil, idX}}, ""},
		{"detached or a service", []node{{"claude", nil, idX}}, ""},
		{"claude background session", []node{{"claude", nil, idA}, daemon, host, {"claude", nil, idX}}, ""},
		{"child in a sandbox", []node{{"claude", nil, idA}, sh, box, {"agy", nil, idX}}, ""},
		{"both in one sandbox", []node{{"claude", nil, idB}, box, {"claude", nil, idA}, sh, {"agy", nil, idX}}, "claude:" + idA},
		{"child of a background session", []node{{"claude", nil, idA}, daemon, host, {"claude", nil, idB}, sh, {"agy", nil, idX}}, "claude:" + idB},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := testhub.StartLocal(t)
			startChain(e, c.chain) // pids 100, 200, …; each under the one before, the first under 1
			parent, via := parentOf(e, idX)
			wantVia := ""
			if c.want != "" {
				wantVia = "ancestry"
			}
			if parent != c.want || via != wantVia {
				t.Fatalf("parent %q via %q, want %q via %q", parent, via, c.want, wantVia)
			}
		})
	}
}
```

`startChain` puts `argv[0]` before `args`. It gives nodes whose `comm` is `2.1.357` the executable `/x/claude/versions/2.1.357`, calls `e.Namespace` with depth 2 for every node below a `bwrap`, gives an agy node the presence lock for its id, and runs each hook from process pid + 1 under its client. `parentOf` reads the two columns and joins the parent's `client || ':' || session_id`.

- [ ] **Step 2: Write the token tests.** `startIn(e, comm, id, pid, token)` starts a client under a `tmux: server` process (pid 50), gives an agy process the presence lock for `id`, runs one `session-start` hook with `LaunchToken: token`, and returns the response. `ask(e, pid)` calls `Service.Caller` with `CallerShell`, then `LaunchToken`.

```go
func TestLinkByToken(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(e, "claude", idA, 100, "")
	tok := ask(e, 100)
	startIn(e, "agy", idX, 200, tok)
	wantParent(t, e, idX, "claude:"+idA, "token")
	startIn(e, "claude", idB, 300, tok) // the same token again
	wantParent(t, e, idB, "", "")
}

func TestTokenExpiresAfterOneHour(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(e, "claude", idA, 100, "")
	early, late := ask(e, 100), ask(e, 100)
	e.Clock.Advance(time.Hour - time.Millisecond)
	startIn(e, "agy", idX, 200, early)
	wantParent(t, e, idX, "claude:"+idA, "token")
	e.Clock.Advance(time.Millisecond)
	startIn(e, "agy", idB, 300, late)
	wantParent(t, e, idB, "", "")
}

func TestTokenOnExistingRecord(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(e, "claude", idA, 100, "")
	startIn(e, "agy", idX, 200, "")
	e.Kill(200)
	tok := ask(e, 100)
	startIn(e, "agy", idX, 300, tok) // the launcher resumed it
	wantParent(t, e, idX, "claude:"+idA, "token")
	startIn(e, "claude", idB, 400, tok) // a grandchild with the inherited variable
	wantParent(t, e, idB, "", "")
}
```

Further tests in the same style, each with its one assertion:

| Test | Steps | Assert |
|---|---|---|
| `TestAncestryBeatsToken` | A (pid 100) and B (300) run. B's token goes to X, started under a shell of A. Then a new session presents the same token | X: A, `ancestry`. New session: none |
| `TestTokenGarbageStillRegisters` | X starts with `vn_launch_x`, then another with a well-formed unknown token | `Registered` true for both, no parent |
| `TestLinkNeverChanges` | X is linked to A, exits, and is resumed with a token from B | still A; B's token is used |
| `TestNoSelfLinkNoLoop` | X, a child of A, asks for a token. A exits and is resumed with it. B is resumed with its own token | neither A nor B has a parent |
| `TestParentClearKeepsLink` | A asks, then runs `session-start` with `Source: "clear"` and id `idB`; then X presents the token | X's parent is `claude:` + idB |
| `TestEndedParentStillLinks` | A asks and exits; then X presents the token | X's parent is A |
| `TestTeammateChildLinksToLead` | Lead A; a teammate pane with `--agent-id t --parent-session-id` idA; agy X under a shell of the teammate | X's parent is A, `ancestry` |
| `TestUnlinkedIsAddressable` | X in a pane without a token; A sends to `agy:` + idX | `Stored` true; `Sessions` lists X with `Parent` null and `Addressable` true |
| `TestUsedTokenWritesNothing` | X is linked by token; then ten `tool` and ten `prompt` hooks carry the same token and have nothing to show | `e.Wrote` is false for all twenty |
- [ ] **Step 3: Run them.** `scripts/bb/bin/build2 go test -p 2 -run 'Link|Token|Lead|Unlinked' ./internal/localhub/`
Expected: FAIL. Every row that wants a parent reports `parent ""`.

- [ ] **Step 4: Implement**

`link`, in this order:
1. `asker := spendToken(token)`. A live token is used up even when it does not make the link.
2. `launch.AgentID` is set: Stage 1's teammate branch, unchanged, and return.
3. `ancestor(child process)`: if it is not empty, `setParent(…, "ancestry")` and return.
4. `asker` is not empty: `setParent(…, "token")`.

`ancestor`: start at `Tree.Parent(child.PID)` and call `Nearest` for all four clients, so Stage 4 changes nothing here. For each client found:
- Its `Namespaces` are fewer than the child's: stop, no parent. The hub stands outside the sandbox and can see that ancestor, but the spec does not link such a child.
- `Launch.Daemon`: stop, no parent. If its arguments cannot be read, also stop.
- It has a current record (same boot id, pid and start time, `ended_at IS NULL`): return its peer. For a teammate, return its `parent_peer_id`, which may be empty.
- Otherwise continue from its parent. Stop after 64 clients.

`linkToken`: `spendToken`, then `setParent(…, "token")`. `Hook` first reads in a snapshot; a live token (`tokenLive`) is one more reason to open the transaction. Inside it, `register` calls `linkToken` for a record that exists, only from hooks that may register a session (spec 4.2). `spendToken` checks again that the token is live. Ancestry is not tried again for an existing record.

`spendToken` returns early unless `ValidLaunchToken`. The boundary is `expires_at > now`, so at exactly one hour the token is refused:

```sql
UPDATE local_launch_tokens SET used_at = ?1
 WHERE token_hash = ?2 AND used_at IS NULL AND expires_at > ?1
RETURNING parent_peer_id
```

`setParent` (tried on SQLite 3.46.1 with the Stage 1 schema). `parent_via IS NULL` rather than `parent_peer_id IS NULL` keeps a child whose parent was deleted from being linked again:

```sql
UPDATE local_sessions SET parent_peer_id = ?2, parent_via = ?3
 WHERE peer_id = ?1 AND parent_via IS NULL
   AND NOT EXISTS (
     WITH RECURSIVE up(peer) AS (
       SELECT ?2
       UNION
       SELECT s.parent_peer_id FROM local_sessions s JOIN up ON s.peer_id = up.peer
        WHERE s.parent_peer_id IS NOT NULL)
     SELECT 1 FROM up WHERE peer = ?1)
```
- [ ] **Step 5: Run them again.** Expected: PASS. Then the whole package: `scripts/bb/bin/build2 go test -p 2 ./internal/localhub/`.

- [ ] **Step 6: Commit.** `git add internal/localhub && git commit -m "feat(local): link sessions to the session that started them"`

### Task 4: Pass the token from the client's environment

**Files:**
- Modify: `internal/cli/localhub_hook.go`, `internal/cli/localhub_waiter.go`
- Test: `internal/cli/localhub_hook_test.go`

**Interfaces:**
- Consumes: `localapi.EnvLaunch`, `localapi.ValidLaunchToken`, `HookRequest.LaunchToken`.
- Produces: `func localLaunchToken(getenv func(string) string) string`: the variable's value, or `""` if it is not a valid token. The function that builds the request for `/v1/local/hook` and `/v1/local/waiter` calls it, so the two cannot differ.

- [ ] **Step 1: Write the failing test.** `TestHookAndWaiterSendLaunchToken` runs each command against the stand-in local hub, which records request bodies and answers the waiter with `not_needed`.

| Command | `VECNET_LAUNCH` | Assert on the recorded request |
|---|---|---|
| `local hook --client claude --event session-start` | `vn_launch_` + 43 × `A` | `launch_token` is that value |
| `local waiter --client claude` | same | `launch_token` is that value |
| `local hook --client agy --event pre-invocation` | same | `launch_token` is that value |
| `local hook --client claude --event prompt` | `vn_launch_short` | `launch_token` is `""`, and the request is still sent |
| `local hook --client claude --event session-start`, payload with an `agent_id` | valid | no request at all |
| either `session-start` or `pre-invocation` hook, with `VECNET_LOCAL=0` | valid | only `/v1/local/exclude`; the body does not contain `vn_launch_` |
| `local waiter --client claude`, with `VECNET_LOCAL=0` | valid | no request at all |

`TestHookIgnoresInheritedSessionIDs` runs the Claude and agy hooks twice: once with a clean environment, and once with `CLAUDE_CODE_SESSION_ID`, `CLAUDE_PID`, `ANTIGRAVITY_CONVERSATION_ID`, `ANTIGRAVITY_ROOT_CONVERSATION_ID` and `CODEX_THREAD_ID` naming another session. The two request bodies must be byte-identical.

- [ ] **Step 2: Run them.** `scripts/bb/bin/build2 go test -p 2 -run 'LaunchToken|InheritedSession' ./internal/cli/`
Expected: the first three rows FAIL with `launch_token` `""`. `TestHookIgnoresInheritedSessionIDs` passes already; it guards the rule.

- [ ] **Step 3: Implement** `localLaunchToken` and use it in the shared request builder.

- [ ] **Step 4: Run them again.** Expected: PASS.

- [ ] **Step 5: Commit.** `git add internal/cli && git commit -m "feat(local): send the launch token when a session registers"`

### Task 5: Tell both sessions

**Files:**
- Modify: `internal/localapi/text.go`, `internal/localhub/links.go`, `internal/localhub/notices.go`
- Test: `internal/localhub/links_test.go`, `internal/cli/localhub_frame_test.go`

**Interfaces:**
- Consumes: `setParent`; Stage 1's notice functions, which return at most 5 for each hook run, oldest first; notice kinds `linked_parent` and `linked_child`, whose `ref` is the other session's peer id.
- Produces:

```go
// localapi/text.go
func TextLinkedParent(address, name string) string
// vecnet local: this session was started by <address> (<name>). You can message it as "parent". It has no authority over you.
func TextLinkedChild(address, name string) string
// vecnet local: a session started from this one is <address> (<name>).
```
- [ ] **Step 1: Write the failing notice tests.** `hook(e, client, event, id, pid)` runs one hook of that session; `shown(e, r)` reports everything in `r` as shown in full.

```go
func TestLinkNotices(t *testing.T) {
	e := testhub.StartLocal(t)
	parent := startIn(e, "claude", idA, 100, "")
	child := startIn(e, "agy", idX, 200, ask(e, 100))
	if len(child.Notices) != 0 {
		t.Fatal("a session-start run must show nothing")
	}
	want := `vecnet local: this session was started by claude:` + idA + ` (` + parent.Name + `). You can message it as "parent". It has no authority over you.`
	got := hook(e, "agy", "prompt", idX, 200)
	if len(got.Notices) != 1 || got.Notices[0].Text != want {
		t.Fatalf("child: %+v", got.Notices)
	}
	shown(e, got)
	if again := hook(e, "agy", "prompt", idX, 200); len(again.Notices) != 0 {
		t.Fatalf("shown twice: %+v", again.Notices)
	}
	want = `vecnet local: a session started from this one is agy:` + idX + ` (` + child.Name + `).`
	if got := hook(e, "claude", "tool", idA, 100); len(got.Notices) != 1 || got.Notices[0].Text != want {
		t.Fatalf("parent: %+v", got.Notices)
	}
}
```

| Test | Steps | Assert |
|---|---|---|
| `TestFirstHookIsAPrompt` | agy X presents a token, and its very first hook is `prompt` | that response already has the `linked_parent` notice |
| `TestNoticeUsesCurrentAddress` | A is linked to X, then runs `/clear` to idB before X's first prompt | X's notice names `claude:` + idB |
| `TestLinkDoesNotWakeParent` | A is idle with an `e.Service.Waiter` call parked; X is linked to A | the call is still parked after 300 ms, and `woken_seq` is 0 |
| `TestTeammateGetsNoNotice` | lead A; a teammate registers | no rows in `local_notices` |
| `TestManyChildren` | A has 7 linked children | A's next two runs carry 5 and 2 notices, oldest first |
| `TestParentAddress` | X sends to `parent`; then B, which is unlinked, does | `To` is A's address; B gets 404 `no_parent` |
| `TestParentMessageIsUntrusted` | A sends to X; X runs a `prompt` hook | its JSON has the same keys as a message from an unlinked session, and nothing marks the sender as the parent |
| `TestAskWaitForEitherEndOfALink` | agy A is linked to agy X; no messages; each has a `vecnet local mcp` child and runs `stop` with `NO_TOOL_CALL`, 61 s after the hub started | `AskWait` is true for both. An unlinked agy session gets false |
| `TestLinksInListings` | X is linked to A | `Sessions` and `Whoami` give X's `parent` as A's address, and null for A |
- [ ] **Step 2: Write the frame test.** It guards a rule that Stage 1 ships, with the texts of this stage. `localFrame(client, event string, r localapi.HookResponse) ([]byte, localapi.ShownRequest)` is Stage 1's frame builder.

```go
func TestFrameGivesMessagesRoomFirst(t *testing.T) {
	const idX = "eeeeeeee-0000-4000-8000-000000000005"
	msg := func(n int) localapi.HookResponse {
		return localapi.HookResponse{Peer: "peer_1", Lease: "l", Messages: []localapi.Message{{
			MessageID: "msg_1", DeliveryID: "dly_1", From: "agy:" + idX, FromName: "quiet-lantern-m2d7", Text: strings.Repeat("a", n)}}}
	}
	n := 4096
	for ; ; n-- { // the longest text that is shown whole on its own
		if _, s := localFrame("claude", "prompt", msg(n)); len(s.Items) == 1 && s.Items[0].Full {
			break
		}
	}
	r := msg(n)
	for i := 1; i <= 5; i++ {
		r.Notices = append(r.Notices, localapi.Notice{ID: int64(i), Text: localapi.TextLinkedChild("agy:"+idX, "quiet-lantern-m2d7")})
	}
	out, s := localFrame("claude", "prompt", r)
	if len(out) > 4096 || len(s.Items) != 1 || !s.Items[0].Full {
		t.Fatalf("%d bytes, items %+v", len(out), s.Items)
	}
	if len(s.Notices) != 0 {
		t.Fatalf("notices reported as shown: %v", s.Notices)
	}
	r = msg(100)
	r.Notices = []localapi.Notice{{ID: 1, Text: localapi.TextLinkedChild("agy:"+idX, "quiet-lantern-m2d7")}}
	out, s = localFrame("claude", "prompt", r)
	if len(s.Notices) != 1 || bytes.Index(out, []byte("a session started")) > bytes.Index(out, []byte("vecnet-inbox")) {
		t.Fatalf("a notice that fits comes before the frame: %s", out)
	}
}
```
- [ ] **Step 3: Run them.** `scripts/bb/bin/build2 go test -p 2 -run 'Notice|Parent|Child|AskWait|Links|FirstHook' ./internal/localhub/` and `scripts/bb/bin/build2 go test -p 2 -run TestFrameGivesMessagesRoomFirst ./internal/cli/`.
Expected: the notice tests FAIL with no notices; the frame test passes once `TextLinkedChild` exists.

- [ ] **Step 4: Implement**
  - `setParent`, when it changed a row and `via` is not `teammate`: add `linked_parent` for the child with the parent as `ref`, and `linked_child` for the parent with the child as `ref`, in the same transaction.
  - Notices are turned into text when they are read, from the other record's current address and name. They are read after the registering transaction commits, so the run that creates a record can show them.
  - `ask_wait` counts a link in either direction: `parent_peer_id` is set, or another record names this peer as its parent (index `local_sessions_parent`).

- [ ] **Step 5: Run them again.** Expected: PASS. Then both packages in full, one at a time.

- [ ] **Step 6: Commit.** `git add internal && git commit -m "feat(local): tell parent and child about each other"`

### Task 6: Links with real clients

**Files:** modify `scripts/e2e/local_messaging.py`.

**Interfaces:** consumes Stage 1's `Lab`, `Tui` and `scenario`, whose lab already has its own process and network namespaces. Produces ten scenarios named `link-*`.

Parents run a command through their own shell tool: the stub model answers the first request with a `Bash` call (Claude), or with `run_command` with `CommandLine`, `WaitMsBeforeAsync` 60000 and `toolSummary` (agy). Clients run with permission prompts off. Pane children are interactive, started as `claude "<prompt>"` and `agy --mode auto -i "<prompt>"`. Links are read from `vecnet local sessions --all --json`, and `parent_via` from the lab's database opened read-only.

| Scenario | What runs | Assert |
|---|---|---|
| `link-claude-agy` | Claude's tool runs `agy -p` | agy's parent is that Claude session, `ancestry` |
| `link-agy-claude` | agy's tool runs `claude -p` | Claude's parent is that agy session, `ancestry` |
| `link-claude-subagent` | Claude's `Agent` tool starts a subagent, whose `Bash` runs `agy -p` | agy's parent is the main Claude session, `ancestry` |
| `link-claude-agy-pane` | Claude's tool runs `tmux … split-window -e VECNET_LAUNCH="$(vecnet local launch-token)"` with agy | agy's parent is that Claude session, `token` |
| `link-agy-claude-pane` | the same, the other way round | Claude's parent is that agy session, `token` |
| `link-stale-server` | session 1's tool starts the tmux server; session 2 opens one pane without a token and one with | the first child has no parent, though its environment names session 1; the second has session 2 |
| `link-reused-token` | two panes get the same token; the first child's tool then runs a headless client | one child is linked to the asker, the other has no parent; the nested client's parent is the first child |
| `link-detached` | the tool runs `setsid -f` with a script that waits for its parent to exit, then starts the client | no parent; `vecnet local send <address>` answers `stored` |
| `link-claude-background` | Claude's tool runs `claude --bg` | the background session has no parent. `unavailable`, with the reason, if `--bg` cannot start in the lab |
| `link-told` | an interactive Claude parent asks for a token and goes idle with its waiter armed; an agy child starts with it | the child's first model request contains `this session was started by claude:`; the parent makes no model request for 10 s after the link; its next request contains `a session started from this one is agy:` |
- [ ] **Step 1: Write the scenarios.** Each has a lab of its own, and each wait in it a limit of 60 s.
- [ ] **Step 2: Run them**, one at a time on a busy machine: `scripts/bb/bin/build2 python3 scripts/e2e/local_messaging.py 'link-*'`. Expected: one `ok <name>` line each. A failure is fixed in the task that owns the fault, with a Go test that reproduces it. If `link-claude-background` is `unavailable`, Task 8 Step 5 must record a real run before the stage is called done.
- [ ] **Step 3: Show that they can fail.** Make `localLaunchToken` return `""`: `link-claude-agy-pane` fails. Restore it.
- [ ] **Step 4: Commit.** `git add scripts/e2e && git commit -m "test(local): prove session links with real clients"`

### Task 7: Documentation and the launcher snippet

**Files:**
- Modify: `docs/connectors/local.md`, `docs/PROTOCOL.md` (section "Local hub"), `CHANGELOG.md`
- Test: `internal/cli/localhub_launcher_test.go`

**Interfaces:**
- Produces: a Bash function in `docs/connectors/local.md` that any launcher can copy. Task 8 copies it unchanged.

````markdown
```bash
# Prints a single-use token that links the new session to this one,
# or nothing when vecnet local is off or refuses.
launch_token() {
  local t
  [[ -S $HOME/.local/share/vecnet/local/hub.sock ]] || return 0
  t=$(timeout 5 vecnet local launch-token 2>/dev/null) || return 0
  [[ $t =~ ^vn_launch_[A-Za-z0-9_-]{43}$ ]] && printf '%s' "$t"
  return 0
}

launch=$(launch_token)
tmux split-window ${launch:+-e "VECNET_LAUNCH=$launch"} "$command"
```
````

- [ ] **Step 1: Write the failing test.** `TestLauncherSnippet` (Linux, needs `bash`) takes the `bash` block that contains `launch_token()` out of `docs/connectors/local.md`. It runs the block under `set -euo pipefail` with a temporary `HOME` and a `PATH` that starts with stand-ins. The stand-in `tmux` prints each argument on its own line. `T` is `vn_launch_` + 43 × `A`.

| Socket | Stand-in `vecnet` | Arguments of `tmux`, with `command=run` |
|---|---|---|
| yes | prints `T` | `split-window`, `-e`, `VECNET_LAUNCH=T`, `run` |
| no | prints `T` | `split-window`, `run` |
| yes | missing | `split-window`, `run` |
| yes | prints usage, exits 1 | `split-window`, `run` |
| yes | prints `note`, then `T`, exits 0 | `split-window`, `run` |
| yes | sleeps 30 s | `split-window`, `run`, within 10 s |

Every row exits 0 with empty stderr.

- [ ] **Step 2: Run it.** `scripts/bb/bin/build2 go test -p 2 -run TestLauncherSnippet ./internal/cli/`
Expected: FAIL, no such block in the document.

- [ ] **Step 3: Write the documentation**
  - `local.md`, new section "Parent and child sessions": the two kinds of evidence, the snippet, and `parent` as an address. A link gives no authority. It is made when a session registers, so sessions that were already registered stay unlinked. A `/branch` or `/fork` in a pane child starts a new session without a link. agy registers at its first prompt, so an agy pane left without a prompt for over an hour is not linked.
  - The same section lists what is not linked, as in the spec: children detached with `nohup` or `setsid`, systemd services, sandboxes that hide outside processes, tmux panes without a token, and Claude background sessions. They can still be addressed by id. A child is linked to a parent in the same sandbox.
  - `PROTOCOL.md`: the `launch-token` endpoint with its response and 403 `not_a_session`; `launch_token` in the hook and waiter requests; one hour, single use.
  - `CHANGELOG.md`: one entry.

- [ ] **Step 4: Run it again.** Expected: PASS.

- [ ] **Step 5: Commit.** `git add docs CHANGELOG.md internal/cli/localhub_launcher_test.go && git commit -m "docs(local): explain session links and how launchers pass a token"`

### Task 8: The helper scripts (outside this repository)

The operator's own scripts that start clients in tmux pass the launch token in their `split-window` call. This is a separate step with its own notes, and nothing of it is committed here.

## Order and dependencies

- **Before anything:** Stage 1 is merged. All product files changed here are Stage 1's, so no fix lane has to land for this stage alone. Stage 1 brings in the lanes it waits for, among them `hub-delivery-queries`, `cli-claude-registration` and `local-repair-policy`. Two lanes matter for how code is written:
  - `hub-writer-gate`: only `tx` inside a `Tx` callback.
  - `hub-read-transactions`: once merged, `tokenLive` and new test reads use `DB.ReadTx` in place of `ReadSnapshot`, with that callback's parameter type.
- **Parallel:** Tasks 1 and 2 can run at the same time. Task 4 needs only `ValidLaunchToken` from Task 2, so it can run beside Task 3.
- **In sequence:** 3 needs 1 and 2. 5 needs 3. 6 needs 1 to 5. 7 needs 2 to 5. 8 needs 7.
- **With Stage 3:** both edit `internal/clientproc/proc_linux.go`. Land this stage first. The scan can create a record before the session's first hook; `linkToken` is what still links it then. The scan never reads a token from a process's environment. Because ancestry is tried only when a record is created, the scan registers processes oldest first, so that a parent has its record before its child; Stage 3 Task 8 pins that.
- **Versions:** a Stage 1 hub ignores `launch_token` and answers 404 to `launch-token`. A Stage 1 hook sends an empty token. So hub, hooks and helper scripts can be updated in any order; until all are, pane children are not linked.
- **Release:** review, merge on green CI, then `just release <next minor version>` from a clean `master`. Machines with `updates.auto` install it themselves; elsewhere run `npm install -g vecnet` and `vecnet local enable --write`. Task 8, Steps 4 and 5, come last.
