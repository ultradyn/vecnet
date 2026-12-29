//go:build linux

package localhub_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localhub"
	"github.com/XertroV/vecnet/internal/testhub"
)

type claudeProc struct {
	PID     int
	PPID    int
	ID      string
	Comm    string
	Exe     string
	Args0   string
	Args    []string
	Env     []string
	Status  string
	Updated time.Time
	RowDir  string // empty means <home>/.claude
}

func liveClaude(t *testing.T, e *testhub.LocalEnv, c claudeProc) int {
	t.Helper()
	ppid := c.PPID
	if ppid == 0 {
		ppid = 1
	}
	comm := c.Comm
	if comm == "" {
		comm = "claude"
	}
	arg0 := c.Args0
	if arg0 == "" {
		arg0 = comm
	}
	argv := append([]string{arg0}, c.Args...)
	e.Proc(c.PID, ppid, comm, argv...)
	if c.Exe != "" {
		e.Exe(c.PID, c.Exe)
	} else if comm != "claude" {
		e.Exe(c.PID, "/x/claude/versions/"+comm)
	}
	if len(c.Env) > 0 {
		e.Environ(c.PID, c.Env...)
	}
	status := c.Status
	if status == "" {
		status = "idle"
	}
	if c.RowDir == "" {
		if c.Updated.IsZero() {
			e.ClaudeRow(c.PID, c.ID, status)
		} else {
			e.ClaudeRow(c.PID, c.ID, status, c.Updated)
		}
	} else {
		writeClaudeRowIn(t, e, c.RowDir, c.PID, c.ID, status, c.Updated)
	}
	return c.PID
}

func writeClaudeRowIn(t *testing.T, e *testhub.LocalEnv, dir string, pid int, id, status string, updated time.Time) {
	t.Helper()
	procID, ok := e.Tree.ID(pid)
	if !ok {
		t.Fatalf("no proc id for pid %d", pid)
	}
	fields := map[string]any{
		"pid": pid, "sessionId": id, "procStart": procID.Start, "status": status,
		"cwd": "/work/row", "version": "2.1.357", "name": "row-" + strconv.Itoa(pid),
		"tmux": "s:@0.%" + strconv.Itoa(pid),
	}
	if !updated.IsZero() {
		fields["statusUpdatedAt"] = updated.UnixMilli()
	}
	raw, err := json.Marshal(fields)
	must(t, err)
	sessDir := filepath.Join(dir, "sessions")
	must(t, os.MkdirAll(sessDir, 0o700))
	must(t, os.WriteFile(filepath.Join(sessDir, strconv.Itoa(pid)+".json"), raw, 0o600))
}

func TestScanListsOnlyWhatItMay(t *testing.T) {
	env := testhub.StartLocal(t)
	now, home := env.Clock.Now(), "HOME="+env.Paths.Home
	idle := now.Add(-240 * time.Hour)
	liveClaude(t, env, claudeProc{PID: 101, ID: "plain", Env: []string{home}, Updated: idle})
	liveClaude(t, env, claudeProc{PID: 102, ID: "opted-out", Env: []string{home, "VECNET_LOCAL=0"}})
	liveClaude(t, env, claudeProc{PID: 103, ID: "other-home", Env: []string{"HOME=/elsewhere", "CLAUDE_CONFIG_DIR=" + env.Paths.Home + "/.claude"}})
	liveClaude(t, env, claudeProc{PID: 104, ID: "teammate", Comm: "2.1.357", Env: []string{home}, Args: []string{"--agent-id", "x", "--parent-session-id", "plain"}})
	liveClaude(t, env, claudeProc{PID: 105, ID: "unreadable"}) // no environ file
	liveClaude(t, env, claudeProc{PID: 106, ID: "helper", Comm: "2.1.357", Args0: "ugrep", Env: []string{home}})
	liveClaude(t, env, claudeProc{PID: 107, ID: "daemon", Env: []string{home}, Args: []string{"daemon"}})
	liveClaude(t, env, claudeProc{PID: 108, ID: "pty-host", Env: []string{home}, Args: []string{"--bg-pty-host"}})
	liveClaude(t, env, claudeProc{PID: 109, ID: "hidden-opt-out", Env: []string{home, "PAD=" + strings.Repeat("x", 64<<10), "VECNET_LOCAL=0"}})

	// Group-writable row inside a world-traversable sessions directory is refused by ClaudeRow.
	openDir := filepath.Join(t.TempDir(), "open-claude")
	liveClaude(t, env, claudeProc{PID: 110, ID: "group-writable", Env: []string{home, "CLAUDE_CONFIG_DIR=" + openDir}, RowDir: openDir})
	must(t, os.Chmod(filepath.Join(openDir, "sessions"), 0o755))
	must(t, os.Chmod(filepath.Join(openDir, "sessions", "110.json"), 0o664))

	for _, tc := range []struct {
		after time.Duration
		want  int
	}{{0, 0}, {29 * time.Second, 0}, {30 * time.Second, 1}, {40 * time.Second, 1}} {
		must(t, env.Service.ScanOnce(ctx, now.Add(tc.after)))
		list, err := env.Service.Sessions(ctx, true)
		must(t, err)
		if len(list) != tc.want {
			t.Fatalf("after %v: got %d sessions %+v, want %d", tc.after, len(list), list, tc.want)
		}
		if tc.want == 1 && (list[0].ID != "plain" || list[0].LastActiveAt != envelope.FormatTime(idle)) {
			t.Fatalf("after %v: got %+v, want plain at %s", tc.after, list[0], envelope.FormatTime(idle))
		}
	}
}

func TestScanSymlinkHomeAndCustomConfigDir(t *testing.T) {
	env := testhub.StartLocal(t)
	now := env.Clock.Now()
	homeLink := filepath.Join(t.TempDir(), "home-link")
	must(t, os.Symlink(env.Paths.Home, homeLink))
	altDir := filepath.Join(t.TempDir(), "claude-alt")
	liveClaude(t, env, claudeProc{
		PID: 101, ID: "via-link",
		Env:    []string{"HOME=" + homeLink, "CLAUDE_CONFIG_DIR=" + altDir},
		RowDir: altDir,
	})
	must(t, env.Service.ScanOnce(ctx, now))
	must(t, env.Service.ScanOnce(ctx, now.Add(30*time.Second)))
	list, err := env.Service.Sessions(ctx, true)
	must(t, err)
	if len(list) != 1 || list[0].ID != "via-link" {
		t.Fatalf("got %+v, want via-link", list)
	}
}

func TestScanClaudeConfigDir(t *testing.T) {
	t.Run("relative CLAUDE_CONFIG_DIR is skipped by scan", func(t *testing.T) {
		env := testhub.StartLocal(t)
		now, home := env.Clock.Now(), "HOME="+env.Paths.Home
		projDir := t.TempDir()
		liveClaude(t, env, claudeProc{
			PID:    101,
			ID:     "rel-dir",
			Env:    []string{home, "CLAUDE_CONFIG_DIR=.claude-alt"},
			RowDir: filepath.Join(projDir, ".claude-alt"),
		})
		// Even when the hub's working directory happens to match the session's
		// project directory, scan must not resolve relative CLAUDE_CONFIG_DIR.
		t.Chdir(projDir)
		must(t, env.Service.ScanOnce(ctx, now))
		must(t, env.Service.ScanOnce(ctx, now.Add(30*time.Second)))
		if n := env.Service.ScanSeen(); n != 0 {
			t.Fatalf("ScanSeen = %d, want 0", n)
		}
		if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 0 {
			t.Fatalf("relative CLAUDE_CONFIG_DIR was registered by scan: %+v, %v", list, err)
		}
		// The session's own hook still registers it with the resolved path.
		got := env.Hook(101, localapi.HookRequest{
			Client: "claude", Event: "prompt", SessionID: "rel-dir",
			ClientDir: filepath.Join(projDir, ".claude-alt"),
		})
		if got.Peer == "" {
			t.Fatal("hook did not register session with relative CLAUDE_CONFIG_DIR")
		}
	})

	t.Run("absolute CLAUDE_CONFIG_DIR is cleaned and scan then hook changes nothing", func(t *testing.T) {
		env := testhub.StartLocal(t)
		now, home := env.Clock.Now(), "HOME="+env.Paths.Home
		altDir := filepath.Join(t.TempDir(), "claude-alt")
		liveClaude(t, env, claudeProc{
			PID:    101,
			ID:     "clean-dir",
			Env:    []string{home, "CLAUDE_CONFIG_DIR=" + altDir + "/"},
			RowDir: altDir,
		})
		must(t, env.Service.ScanOnce(ctx, now))
		must(t, env.Service.ScanOnce(ctx, now.Add(30*time.Second)))

		readRow := func() (peer, clientDir, full string) {
			t.Helper()
			err := env.Hub.DB.QueryRow(`SELECT peer_id, client_dir,
				peer_id || '|' || client || '|' || session_id || '|' || role || '|' || found_by || '|' ||
				boot_id || '|' || pid || '|' || proc_start || '|' || headless || '|' ||
				client_dir || '|' || cwd || '|' || version || '|' || tmux_pane || '|' ||
				title || '|' || model || '|' || created_at || '|' || last_active_at || '|' || coalesce(ended_at, '')
				FROM local_sessions WHERE session_id = 'clean-dir'`).Scan(&peer, &clientDir, &full)
			must(t, err)
			return peer, clientDir, full
		}
		peerBefore, dirBefore, rowBefore := readRow()
		if dirBefore != altDir {
			t.Fatalf("client_dir after scan = %q, want %q", dirBefore, altDir)
		}

		// A hook for the same session sends the cleaned CLAUDE_CONFIG_DIR; it
		// must keep the peer and change nothing in the local_sessions row.
		var hookResp localapi.HookResponse
		wrote := env.Wrote(func() {
			hookResp = env.Hook(101, localapi.HookRequest{
				Client: "claude", Event: "prompt", SessionID: "clean-dir",
				ClientDir: altDir,
			})
		})
		if wrote {
			t.Error("hook after scan wrote to the database when nothing changed")
		}
		if hookResp.Peer != peerBefore {
			t.Fatalf("hook peer = %q, want %q", hookResp.Peer, peerBefore)
		}
		_, _, rowAfter := readRow()
		if rowAfter != rowBefore {
			t.Fatalf("local_sessions row changed after hook:\nbefore: %s\nafter:  %s", rowBefore, rowAfter)
		}
	})
}

// A process that the scan passes over is nothing that the hub has to remember and to
// look at every 10 seconds until it ends.
func TestScanRemembersNothingOfASessionWithoutARow(t *testing.T) {
	env := testhub.StartLocal(t)
	env.Proc(103, 1, "claude")
	env.Exe(103, "/usr/bin/claude")
	env.Environ(103, "HOME="+env.Paths.Home)
	must(t, env.Service.ScanOnce(ctx, env.Clock.Now()))
	if n := env.Service.Processes(); n != 0 {
		t.Fatalf("%d processes remembered, want 0", n)
	}
}

func TestScanSkipsClaudeWithUnreadableLaunch(t *testing.T) {
	t.Run("claude teammate with args past 64 KiB", func(t *testing.T) {
		env := testhub.StartLocal(t)
		now, home := env.Clock.Now(), "HOME="+env.Paths.Home
		liveClaude(t, env, claudeProc{
			PID:  104,
			ID:   "teammate-long-args",
			Env:  []string{home},
			Args: []string{"--system-prompt", strings.Repeat("x", 70<<10), "--agent-id", "t1", "--parent-session-id", "lead"},
		})
		must(t, env.Service.ScanOnce(ctx, now))
		must(t, env.Service.ScanOnce(ctx, now.Add(30*time.Second)))
		if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 0 {
			t.Fatalf("teammate with >64 KiB cmdline was registered: %+v, %v", list, err)
		}
	})

	t.Run("claude with overwritten cmdline is skipped by scan but hook still registers it", func(t *testing.T) {
		env := testhub.StartLocal(t)
		now, home := env.Clock.Now(), "HOME="+env.Paths.Home
		liveClaude(t, env, claudeProc{PID: 105, ID: "overwritten-argv", Env: []string{home}})
		must(t, os.WriteFile(filepath.Join(env.Tree.Root, "105/cmdline"), []byte("claude\x00\x00\x00\x00"), 0o600))
		must(t, env.Service.ScanOnce(ctx, now))
		must(t, env.Service.ScanOnce(ctx, now.Add(30*time.Second)))
		if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 0 {
			t.Fatalf("claude with overwritten cmdline was registered by scan: %+v, %v", list, err)
		}
		got := env.Hook(105, localapi.HookRequest{Client: "claude", Event: "prompt", SessionID: "overwritten-argv", ClientDir: env.Paths.Home + "/.claude"})
		if got.Peer == "" {
			t.Fatal("hook did not register regular session with overwritten cmdline")
		}
	})

	t.Run("claude with unreadable FIFO cmdline", func(t *testing.T) {
		env := testhub.StartLocal(t)
		now, home := env.Clock.Now(), "HOME="+env.Paths.Home
		liveClaude(t, env, claudeProc{PID: 106, ID: "fifo-cmdline", Env: []string{home}})
		p := filepath.Join(env.Tree.Root, "106/cmdline")
		must(t, os.Remove(p))
		must(t, unix.Mkfifo(p, 0o600))
		must(t, env.Service.ScanOnce(ctx, now))
		must(t, env.Service.ScanOnce(ctx, now.Add(30*time.Second)))
		if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 0 {
			t.Fatalf("claude with unreadable cmdline was registered: %+v, %v", list, err)
		}
	})

	t.Run("agy with overwritten or unreadable cmdline is still listed", func(t *testing.T) {
		env := testhub.StartLocal(t)
		now, home := env.Clock.Now(), "HOME="+env.Paths.Home
		env.Proc(201, 1, "agy")
		env.Environ(201, home)
		env.AgyLock(201, idA)
		must(t, os.WriteFile(filepath.Join(env.Tree.Root, "201/cmdline"), []byte("agy\x00\x00\x00\x00"), 0o600))

		env.Proc(202, 1, "agy")
		env.Environ(202, home)
		env.AgyLock(202, idB)
		p := filepath.Join(env.Tree.Root, "202/cmdline")
		must(t, os.Remove(p))
		must(t, unix.Mkfifo(p, 0o600))

		must(t, env.Service.ScanOnce(ctx, now))
		must(t, env.Service.ScanOnce(ctx, now.Add(30*time.Second)))
		list, err := env.Service.Sessions(ctx, true)
		must(t, err)
		if len(list) != 2 {
			t.Fatalf("agy sessions with launchErr = %+v, want 2", list)
		}
		for _, s := range list {
			if !s.Headless {
				t.Errorf("agy session %s with launchErr: headless=%v, want true", s.ID, s.Headless)
			}
		}
	})
}

func TestScanNeverChangesAnID(t *testing.T) {
	env := testhub.StartLocal(t)
	now := env.Clock.Now()
	pid := liveClaude(t, env, claudeProc{PID: 101, ID: "row-lags", Env: []string{"HOME=" + env.Paths.Home}})
	hook := localapi.HookRequest{Client: "claude", Event: "prompt", SessionID: "from-hook", ClientDir: env.Paths.Home + "/.claude"}
	first := env.Hook(pid, hook)
	for _, after := range []time.Duration{0, 30 * time.Second, time.Minute} {
		must(t, env.Service.ScanOnce(ctx, now.Add(after)))
	}
	if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 1 || list[0].ID != "from-hook" {
		t.Fatalf("got %+v, %v", list, err)
	}
	if again := env.Hook(pid, hook); again.Peer != first.Peer {
		t.Fatalf("peer changed: %s -> %s", first.Peer, again.Peer)
	}
	env.Kill(pid)
	must(t, env.Service.ScanOnce(ctx, now.Add(70*time.Second)))
	if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 1 || list[0].State != localapi.StateNotRunning || list[0].EndedAt == nil {
		t.Fatalf("after kill: %+v, %v", list, err)
	}
}

func TestScanLinksParentBeforeChild(t *testing.T) {
	env := testhub.StartLocal(t)
	now, home := env.Clock.Now(), "HOME="+env.Paths.Home
	liveClaude(t, env, claudeProc{PID: 900, ID: "parent", Env: []string{home}}) // added first, so it started first
	env.Proc(901, 900, "bash")
	env.Proc(300, 901, "agy")
	env.Environ(300, home)
	env.AgyLock(300, "child")
	for _, after := range []time.Duration{0, 30 * time.Second} {
		must(t, env.Service.ScanOnce(ctx, now.Add(after)))
	}
	list, err := env.Service.Sessions(ctx, true)
	must(t, err)
	peer := map[string]localapi.Session{}
	for _, s := range list {
		peer[s.ID] = s
	}
	if len(list) != 2 || peer["child"].ParentPeer == "" || peer["child"].ParentPeer != peer["parent"].Peer {
		t.Fatalf("got %+v, want child linked to parent", list)
	}
}

// Start times are clock ticks compared numerically, not lexicographically
// ("999" < "1000" even though "999" > "1000" as strings).
func TestScanOrdersStartTimeNumerically(t *testing.T) {
	env := testhub.StartLocal(t)
	now, home := env.Clock.Now(), "HOME="+env.Paths.Home
	env.Proc(900, 1, "claude")
	env.Environ(900, home)
	env.Proc(901, 900, "bash")
	env.Proc(300, 901, "agy")
	env.Environ(300, home)
	env.AgyLock(300, "child")
	// Rewrite stat start times across a digit boundary: parent=999, child=1000.
	must(t, os.WriteFile(filepath.Join(env.Tree.Root, "900/stat"),
		[]byte("900 (claude) S 1 1 1 0 -1 4194304 1 0 0 0 2 1 0 0 20 0 1 0 999 1000 10 0\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(env.Tree.Root, "300/stat"),
		[]byte("300 (agy) S 901 1 1 0 -1 4194304 1 0 0 0 2 1 0 0 20 0 1 0 1000 1000 10 0\n"), 0o600))
	writeClaudeRowIn(t, env, filepath.Join(env.Paths.Home, ".claude"), 900, "parent", "idle", time.Time{})
	for _, after := range []time.Duration{0, 30 * time.Second} {
		must(t, env.Service.ScanOnce(ctx, now.Add(after)))
	}
	list, err := env.Service.Sessions(ctx, true)
	must(t, err)
	peer := map[string]localapi.Session{}
	for _, s := range list {
		peer[s.ID] = s
	}
	if len(list) != 2 || peer["child"].ParentPeer == "" || peer["child"].ParentPeer != peer["parent"].Peer {
		t.Fatalf("numeric start order failed: %+v", list)
	}
}

func TestScanThenHookKeepsThePeer(t *testing.T) {
	env := testhub.StartLocal(t)
	now := env.Clock.Now()
	pid := liveClaude(t, env, claudeProc{PID: 101, ID: "plain", Env: []string{"HOME=" + env.Paths.Home}})
	must(t, env.Service.ScanOnce(ctx, now))
	must(t, env.Service.ScanOnce(ctx, now.Add(30*time.Second)))
	before, err := env.Service.Sessions(ctx, true)
	must(t, err)
	if len(before) != 1 {
		t.Fatalf("got %+v", before)
	}
	got := env.Hook(pid, localapi.HookRequest{Client: "claude", Event: "prompt", SessionID: "plain", ClientDir: env.Paths.Home + "/.claude"})
	if got.Peer != before[0].Peer {
		t.Fatalf("hook got peer %s, want %s", got.Peer, before[0].Peer)
	}
	after, err := env.Service.Sessions(ctx, true)
	must(t, err)
	if len(after) != 1 || after[0].Peer != before[0].Peer {
		t.Fatalf("after hook: %+v", after)
	}
}

// The hub cannot read process 300 for a moment, and another resumes its session meanwhile. When
// the scan finds 300 in a session of its own, it has left the one before.
func TestScanEndsTheStayBefore(t *testing.T) {
	e := testhub.StartLocal(t)
	home := "HOME=" + e.Paths.Home
	liveClaude(t, e, claudeProc{PID: 300, ID: idC, Env: []string{home}})
	e.Hook(300, start(idC))
	dir := filepath.Join(e.Tree.Root, "300")
	must(t, os.Rename(dir, dir+".x"))
	liveClaude(t, e, claudeProc{PID: 500, ID: idC, Env: []string{home}})
	e.Hook(500, source("resume", idC))
	must(t, os.Rename(dir+".x", dir))
	e.ClaudeRow(300, idD, "busy")

	before := e.Tree.Now()
	must(t, e.Service.ScanOnce(ctx, e.Clock.Now()))
	e.Clock.Advance(time.Minute)
	must(t, e.Service.ScanOnce(ctx, e.Clock.Now()))
	if n := e.Count(`SELECT count(*) FROM local_session_ids WHERE pid = 300 AND session_id = ? AND until IS NULL`, idD); n != 1 {
		t.Fatalf("the scan has added %d stays, want 1", n)
	}
	if n := e.Count(`SELECT count(*) FROM local_session_ids WHERE pid = 300 AND session_id = ? AND until BETWEEN ? AND ?`,
		idC, before, e.Tree.Now()); n != 1 {
		t.Error("the stay before has not ended with the scan")
	}
}

func TestScanFindsAgy(t *testing.T) {
	env := testhub.StartLocal(t)
	now := env.Clock.Now()
	updated := now.Add(-2 * time.Hour)
	env.Proc(300, 1, "agy")
	env.Environ(300, "HOME="+env.Paths.Home)
	env.AgyLock(300, idA)
	env.AgySummary(idA, "Agy Title", "CASCADE_RUN_STATUS_IDLE", updated)

	must(t, env.Service.ScanOnce(ctx, now))
	if list, _ := env.Service.Sessions(ctx, true); len(list) != 0 {
		t.Fatalf("listed too early: %+v", list)
	}
	must(t, env.Service.ScanOnce(ctx, now.Add(30*time.Second)))
	list, err := env.Service.Sessions(ctx, true)
	must(t, err)
	if len(list) != 1 || list[0].Client != localapi.ClientAgy || list[0].ID != idA ||
		list[0].Title != "Agy Title" || list[0].State != localapi.StateIdle ||
		list[0].LastActiveAt != envelope.FormatTime(updated) {
		t.Fatalf("got %+v, want agy %s with title and updated %s", list, idA, envelope.FormatTime(updated))
	}
}

func TestScanSkipsExcluded(t *testing.T) {
	env := testhub.StartLocal(t)
	now := env.Clock.Now()
	pid := liveClaude(t, env, claudeProc{PID: 101, ID: idA, Env: []string{"HOME=" + env.Paths.Home}})
	must(t, env.Service.Exclude(ctx, pid, localapi.ExcludeRequest{Client: localapi.ClientClaude, SessionID: idA}))
	for _, after := range []time.Duration{0, 30 * time.Second} {
		if env.Wrote(func() { must(t, env.Service.ScanOnce(ctx, now.Add(after))) }) {
			t.Errorf("scan at %v wrote to DB for excluded process", after)
		}
		if n := env.Service.ScanSeen(); n != 0 {
			t.Fatalf("after %v: ScanSeen = %d, want 0", after, n)
		}
	}
	if n := env.Count(`SELECT count(*) FROM local_sessions`); n != 0 {
		t.Fatalf("local_sessions count = %d, want 0", n)
	}
	if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 0 {
		t.Fatalf("excluded session was listed: %+v, %v", list, err)
	}

	// Once the excluded process exits and its exclusion is cleaned up, nothing
	// may appear as not_running either.
	env.Kill(pid)
	must(t, env.Service.ScanOnce(ctx, now.Add(40*time.Second)))
	if n := env.Count(`SELECT count(*) FROM local_sessions`); n != 0 {
		t.Fatalf("after kill: local_sessions count = %d, want 0", n)
	}
	if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 0 {
		t.Fatalf("after kill: excluded session appeared as %+v, %v", list, err)
	}
}

func TestScanNoWriteWhenNothingNew(t *testing.T) {
	env := testhub.StartLocal(t)
	now, home := env.Clock.Now(), "HOME="+env.Paths.Home

	// Empty tree writes nothing.
	if env.Wrote(func() { must(t, env.Service.ScanOnce(ctx, now)) }) {
		t.Error("empty scan wrote to the database")
	}

	// Candidate still settling writes nothing.
	liveClaude(t, env, claudeProc{PID: 101, ID: "plain", Env: []string{home}})
	if env.Wrote(func() { must(t, env.Service.ScanOnce(ctx, now)) }) {
		t.Error("first-seen scan wrote to the database")
	}
	if env.Wrote(func() { must(t, env.Service.ScanOnce(ctx, now.Add(20*time.Second))) }) {
		t.Error("settling scan wrote to the database")
	}

	// Once due, it writes once.
	if !env.Wrote(func() { must(t, env.Service.ScanOnce(ctx, now.Add(30*time.Second))) }) {
		t.Error("due scan did not write to the database")
	}

	// Subsequent pass with nothing new writes nothing.
	if env.Wrote(func() { must(t, env.Service.ScanOnce(ctx, now.Add(40*time.Second))) }) {
		t.Error("steady-state scan wrote to the database")
	}
}

func TestScanProcessReplacedMidPass(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(e *testhub.LocalEnv)
	}{
		{"killed", func(e *testhub.LocalEnv) { e.Kill(101) }},
		{"reused pid", func(e *testhub.LocalEnv) {
			e.Proc(101, 1, "claude")
			e.Environ(101, "HOME="+e.Paths.Home)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testhub.StartLocal(t)
			now := env.Clock.Now()
			liveClaude(t, env, claudeProc{PID: 101, ID: "plain", Env: []string{"HOME=" + env.Paths.Home}})
			must(t, env.Service.ScanOnce(ctx, now))

			paused := false
			restore := localhub.SetBeforeRecheckScan(func(pid int) {
				if pid == 101 && !paused {
					paused = true
					tc.change(env)
				}
			})
			defer restore()

			must(t, env.Service.ScanOnce(ctx, now.Add(30*time.Second)))
			if !paused {
				t.Fatal("recheck hook did not run")
			}
			if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 0 {
				t.Fatalf("replaced process was registered: %+v, %v", list, err)
			}
		})
	}
}

func TestScanRechecksClientInsideIDBracket(t *testing.T) {
	t.Run("claude execs into bundled helper mid-pass", func(t *testing.T) {
		env := testhub.StartLocal(t)
		now, home := env.Clock.Now(), "HOME="+env.Paths.Home
		liveClaude(t, env, claudeProc{
			PID:  101,
			ID:   "exec-to-ugrep",
			Comm: "2.1.357",
			Exe:  "/x/claude/versions/2.1.357",
			Env:  []string{home},
		})
		must(t, env.Service.ScanOnce(ctx, now))
		restore := localhub.SetBeforeRecheckScan(func(pid int) {
			if pid == 101 {
				must(t, os.WriteFile(filepath.Join(env.Tree.Root, "101/cmdline"), []byte("ugrep\x00-G\x00x\x00"), 0o600))
			}
		})
		defer restore()
		must(t, env.Service.ScanOnce(ctx, now.Add(30*time.Second)))
		if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 0 {
			t.Fatalf("process that exec'd into ugrep mid-pass was registered: %+v, %v", list, err)
		}
		if n := env.Service.ScanSeen(); n != 0 {
			t.Fatalf("ScanSeen = %d, want 0", n)
		}
	})

	t.Run("agy becomes non-client holding presence lock before remember", func(t *testing.T) {
		env := testhub.StartLocal(t)
		now, home := env.Clock.Now(), "HOME="+env.Paths.Home
		env.Proc(102, 1, "agy")
		env.Environ(102, home)
		env.AgyLock(102, idA)

		restore := localhub.SetBeforeRecheckScan(func(pid int) {
			if pid == 102 {
				must(t, os.WriteFile(filepath.Join(env.Tree.Root, "102/comm"), []byte("bash\n"), 0o600))
				env.Exe(102, "/bin/bash")
			}
		})
		defer restore()
		must(t, env.Service.ScanOnce(ctx, now))
		if n := env.Service.ScanSeen(); n != 0 {
			t.Fatalf("non-client process was remembered in ScanSeen: %d", n)
		}
	})
}

func TestScanSeenBoundedAndClockSetBack(t *testing.T) {
	env := testhub.StartLocal(t)
	now, home := env.Clock.Now(), "HOME="+env.Paths.Home
	liveClaude(t, env, claudeProc{PID: 101, ID: "transient", Env: []string{home}})
	liveClaude(t, env, claudeProc{PID: 102, ID: "steady", Env: []string{home}})

	must(t, env.Service.ScanOnce(ctx, now))
	if n := env.Service.ScanSeen(); n != 2 {
		t.Fatalf("seen = %d, want 2", n)
	}

	// Process 101 disappears; its seen entry must be forgotten immediately.
	env.Kill(101)
	// Clock jumps backward by 2 hours.
	earlier := now.Add(-2 * time.Hour)
	must(t, env.Service.ScanOnce(ctx, earlier))
	if n := env.Service.ScanSeen(); n != 1 {
		t.Fatalf("seen after kill = %d, want 1", n)
	}
	if list, _ := env.Service.Sessions(ctx, true); len(list) != 0 {
		t.Fatalf("registered immediately after clock step-back: %+v", list)
	}

	// 29 s after the backward jump: still settling.
	must(t, env.Service.ScanOnce(ctx, earlier.Add(29*time.Second)))
	if list, _ := env.Service.Sessions(ctx, true); len(list) != 0 {
		t.Fatalf("registered at 29s after clock step-back: %+v", list)
	}

	// 30 s after the backward jump: registered (did not wait 2 hours).
	must(t, env.Service.ScanOnce(ctx, earlier.Add(30*time.Second)))
	if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 1 || list[0].ID != "steady" {
		t.Fatalf("after 30s past backward jump: %+v, %v", list, err)
	}
	// Next pass forgets already-registered entries too.
	must(t, env.Service.ScanOnce(ctx, earlier.Add(40*time.Second)))
	if n := env.Service.ScanSeen(); n != 0 {
		t.Fatalf("seen after registration = %d, want 0", n)
	}
}

func TestScanResetsSettleWhenSessionIDChanges(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setup    func(t *testing.T, env *testhub.LocalEnv, home string)
		switchID func(env *testhub.LocalEnv)
	}{
		{
			name: "claude",
			setup: func(t *testing.T, env *testhub.LocalEnv, home string) {
				liveClaude(t, env, claudeProc{PID: 101, ID: idA, Env: []string{home}})
			},
			switchID: func(env *testhub.LocalEnv) {
				env.ClaudeRow(101, idB, "idle")
			},
		},
		{
			name: "agy",
			setup: func(t *testing.T, env *testhub.LocalEnv, home string) {
				env.Proc(102, 1, "agy")
				env.Environ(102, home)
				env.AgyLock(102, idA)
			},
			switchID: func(env *testhub.LocalEnv) {
				env.AgyLock(102, idB)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testhub.StartLocal(t)
			now, home := env.Clock.Now(), "HOME="+env.Paths.Home
			tc.setup(t, env, home)

			// First seen with idA at t=0.
			must(t, env.Service.ScanOnce(ctx, now))
			if n := env.Service.ScanSeen(); n != 1 {
				t.Fatalf("at 0s: ScanSeen = %d, want 1", n)
			}

			// Session ID switches to idB at t=20s; settle timer must restart.
			tc.switchID(env)
			for _, after := range []time.Duration{20 * time.Second, 30 * time.Second, 49 * time.Second} {
				must(t, env.Service.ScanOnce(ctx, now.Add(after)))
				if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 0 {
					t.Fatalf("at %v after id change: listed early %+v, %v", after, list, err)
				}
				if n := env.Service.ScanSeen(); n != 1 {
					t.Fatalf("at %v: ScanSeen = %d, want 1", after, n)
				}
			}

			// At t=50s (30s after idB was first seen), registers as idB.
			must(t, env.Service.ScanOnce(ctx, now.Add(50*time.Second)))
			list, err := env.Service.Sessions(ctx, true)
			must(t, err)
			if len(list) != 1 || list[0].ID != idB {
				t.Fatalf("at 50s: got %+v, want single session %s", list, idB)
			}
		})
	}
}

func TestScanOneErrorDoesNotStopOthersAndCancelEndsAtOnce(t *testing.T) {
	env := testhub.StartLocal(t)
	now, home := env.Clock.Now(), "HOME="+env.Paths.Home

	// Broken Claude candidate (corrupt row) alongside a good one.
	env.Proc(101, 1, "claude")
	env.Environ(101, home)
	must(t, os.MkdirAll(filepath.Join(env.Paths.Home, ".claude", "sessions"), 0o700))
	must(t, os.WriteFile(filepath.Join(env.Paths.Home, ".claude", "sessions", "101.json"), []byte("{not json"), 0o600))
	liveClaude(t, env, claudeProc{PID: 102, ID: "good", Env: []string{home}})

	must(t, env.Service.ScanOnce(ctx, now))
	must(t, env.Service.ScanOnce(ctx, now.Add(30*time.Second)))
	if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 1 || list[0].ID != "good" {
		t.Fatalf("corrupt candidate stopped good one: %+v, %v", list, err)
	}

	// Pre-canceled context ends at once.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := env.Service.ScanOnce(canceled, now.Add(40*time.Second)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled scan returned %v, want context.Canceled", err)
	}

	// Context canceled mid-pass stops without registering remaining candidates.
	liveClaude(t, env, claudeProc{PID: 103, ID: "c3", Env: []string{home}})
	liveClaude(t, env, claudeProc{PID: 104, ID: "c4", Env: []string{home}})
	must(t, env.Service.ScanOnce(ctx, now.Add(40*time.Second)))

	midCtx, midCancel := context.WithCancel(ctx)
	restore := localhub.SetBeforeRecheckScan(func(pid int) {
		if pid == 103 || pid == 104 {
			midCancel()
		}
	})
	defer restore()
	if err := env.Service.ScanOnce(midCtx, now.Add(80*time.Second)); !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-pass cancel returned %v, want context.Canceled", err)
	}
	if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 1 {
		t.Fatalf("mid-pass cancel still registered sessions: %+v, %v", list, err)
	}
}

func TestScanLinkNoticesDoNotWakeParent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := testhub.StartLocal(t)
		now, home := env.Clock.Now(), "HOME="+env.Paths.Home

		// Parent Claude session is registered, idle, and has a parked waiter.
		liveClaude(t, env, claudeProc{PID: 200, ID: idA, Env: []string{home}, Status: "idle"})
		parentHook := localapi.HookRequest{Client: "claude", Event: "session-start", Source: "startup", SessionID: idA, ClientDir: env.Paths.Home + "/.claude"}
		parentResp := env.Hook(200, parentHook)

		waitCtx, cancelWait := context.WithCancel(ctx)
		defer cancelWait()
		woke := make(chan localapi.WaitResponse, 1)
		go func() {
			resp, err := env.Service.Waiter(waitCtx, 200, localapi.HookRequest{
				Client: "claude", Event: "stop", SessionID: idA, ClientDir: env.Paths.Home + "/.claude", Retry: true,
			})
			if err == nil {
				woke <- resp
			}
		}()
		synctest.Wait()
		if env.Service.Routes() != 1 {
			t.Fatalf("parent waiter did not park: routes = %d", env.Service.Routes())
		}

		// Child session under parent is discovered by the scan.
		env.Proc(201, 200, "bash")
		liveClaude(t, env, claudeProc{PID: 202, PPID: 201, ID: idB, Env: []string{home}, Status: "idle"})
		must(t, env.Service.ScanOnce(ctx, now))
		must(t, env.Service.ScanOnce(ctx, now.Add(30*time.Second)))
		synctest.Wait()

		// Parent must NOT be woken by the link notice.
		select {
		case resp := <-woke:
			t.Fatalf("parent waiter woke on scan link: %+v", resp)
		default:
		}
		if env.Service.Routes() != 1 {
			t.Fatalf("parent route dropped: routes = %d", env.Service.Routes())
		}

		// Both child and parent receive their link notices on their next hook.
		childHook := env.Hook(202, localapi.HookRequest{Client: "claude", Event: "prompt", SessionID: idB, ClientDir: env.Paths.Home + "/.claude"})
		wantParentNotice := localapi.TextLinkedParent("claude:"+idA, parentResp.Name)
		if len(childHook.Notices) != 1 || childHook.Notices[0].Text != wantParentNotice {
			t.Fatalf("child notices = %+v, want [%q]", childHook.Notices, wantParentNotice)
		}

		parentNext := env.Hook(200, localapi.HookRequest{Client: "claude", Event: "prompt", SessionID: idA, ClientDir: env.Paths.Home + "/.claude"})
		wantChildNotice := localapi.TextLinkedChild("claude:"+idB, childHook.Name)
		if len(parentNext.Notices) != 1 || parentNext.Notices[0].Text != wantChildNotice {
			t.Fatalf("parent notices = %+v, want [%q]", parentNext.Notices, wantChildNotice)
		}

		cancelWait()
		synctest.Wait()
	})
}

func TestSessionsActivityUsesUpdatedAndClampsFuture(t *testing.T) {
	env := testhub.StartLocal(t)
	now, home := env.Clock.Now(), "HOME="+env.Paths.Home
	old := now.Add(-5 * time.Hour)
	newer := now.Add(-1 * time.Hour)
	future := now.Add(3 * time.Hour)

	// Claude session found by scan with old Updated.
	liveClaude(t, env, claudeProc{PID: 101, ID: idA, Env: []string{home}, Updated: old})
	// Agy session found by scan with old Updated.
	env.Proc(102, 1, "agy")
	env.Environ(102, home)
	env.AgyLock(102, idB)
	env.AgySummary(idB, "agy-t", "CASCADE_RUN_STATUS_IDLE", old)
	// Claude session found by scan whose Updated is in the future.
	liveClaude(t, env, claudeProc{PID: 103, ID: idC, Env: []string{home}, Updated: future})

	must(t, env.Service.ScanOnce(ctx, now))
	must(t, env.Service.ScanOnce(ctx, now.Add(30*time.Second)))
	env.Clock.Advance(30 * time.Second)
	now30 := env.Clock.Now()

	// Future Updated during scan was clamped to scan's now (now30).
	byID := func() map[string]localapi.Session {
		t.Helper()
		var list []localapi.Session
		var err error
		if env.Wrote(func() { list, err = env.Service.Sessions(ctx, true) }) {
			t.Error("Sessions wrote to the database")
		}
		must(t, err)
		m := map[string]localapi.Session{}
		for _, s := range list {
			m[s.ID] = s
		}
		return m
	}

	got := byID()
	if got[idA].LastActiveAt != envelope.FormatTime(old) {
		t.Errorf("claude initial = %s, want %s", got[idA].LastActiveAt, envelope.FormatTime(old))
	}
	if got[idB].LastActiveAt != envelope.FormatTime(old) {
		t.Errorf("agy initial = %s, want %s", got[idB].LastActiveAt, envelope.FormatTime(old))
	}
	if got[idC].LastActiveAt != envelope.FormatTime(now30) {
		t.Errorf("future on scan = %s, want clamped %s", got[idC].LastActiveAt, envelope.FormatTime(now30))
	}

	// Client files update without any hook: Sessions() returns newer Updated and writes nothing.
	env.ClaudeRow(101, idA, "idle", newer)
	env.AgySummary(idB, "agy-t", "CASCADE_RUN_STATUS_IDLE", newer)
	got = byID()
	if got[idA].LastActiveAt != envelope.FormatTime(newer) {
		t.Errorf("claude updated = %s, want %s", got[idA].LastActiveAt, envelope.FormatTime(newer))
	}
	if got[idB].LastActiveAt != envelope.FormatTime(newer) {
		t.Errorf("agy updated = %s, want %s", got[idB].LastActiveAt, envelope.FormatTime(newer))
	}

	// Client files jump into the future: Sessions() clamps to now and writes nothing.
	env.ClaudeRow(101, idA, "idle", future)
	env.AgySummary(idB, "agy-t", "CASCADE_RUN_STATUS_IDLE", future)
	got = byID()
	if got[idA].LastActiveAt != envelope.FormatTime(now30) {
		t.Errorf("claude future = %s, want clamped %s", got[idA].LastActiveAt, envelope.FormatTime(now30))
	}
	if got[idB].LastActiveAt != envelope.FormatTime(now30) {
		t.Errorf("agy future = %s, want clamped %s", got[idB].LastActiveAt, envelope.FormatTime(now30))
	}
}

func TestRunScansEveryTenSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := testhub.StartLocal(t)
		env.Hub.Now = time.Now // advance in lockstep with synctest's fake clock
		liveClaude(t, env, claudeProc{PID: 101, ID: "bg-scan", Env: []string{"HOME=" + env.Paths.Home}})

		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			env.Service.Run(runCtx)
		}()
		synctest.Wait()

		// Seen at 10s; still settling at 39s; due at 40s (30s after first seen at 10s).
		time.Sleep(39 * time.Second)
		synctest.Wait()
		if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 0 {
			t.Fatalf("at 39s: %+v, %v; want 0", list, err)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 1 || list[0].ID != "bg-scan" {
			t.Fatalf("at 41s: %+v, %v; want bg-scan", list, err)
		}

		cancel()
		<-done
	})
}

func TestRunScanTimerSurvivesWakeupJitter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := testhub.StartLocal(t)
		start := time.Now()
		var delayed atomic.Bool
		// Simulate the first scan pass waking 5 ms after its 10 s mark while
		// subsequent passes wake on schedule. With a fixed-grid ticker, pass 4
		// fires at 40.000 s (29.995 s after 10.005 s) and misses the 30 s mark.
		env.Hub.Now = func() time.Time {
			if time.Since(start) >= 10*time.Second && delayed.CompareAndSwap(false, true) {
				time.Sleep(5 * time.Millisecond)
			}
			return time.Now()
		}
		liveClaude(t, env, claudeProc{PID: 101, ID: "jitter-scan", Env: []string{"HOME=" + env.Paths.Home}})

		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			env.Service.Run(runCtx)
		}()
		defer func() {
			cancel()
			<-done
		}()
		synctest.Wait()

		// Still settling before 30 s has elapsed since the first pass at 10.005 s.
		time.Sleep(40 * time.Second)
		synctest.Wait()
		if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 0 {
			t.Fatalf("at 40s: %+v, %v; want 0", list, err)
		}

		// Pass 4 runs at 40.005 s (exactly 30 s after pass 1) and must register
		// without waiting another 10 s until 50 s.
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 1 || list[0].ID != "jitter-scan" {
			t.Fatalf("at 45s: %+v, %v; want jitter-scan", list, err)
		}

		tBefore := time.Now()
		cancel()
		<-done
		if d := time.Since(tBefore); d != 0 {
			t.Fatalf("Run took %v after cancel, want 0", d)
		}
	})
}

func TestRunScanTimerLongPassClockBackAndCancel(t *testing.T) {
	t.Run("long pass does not stop timer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := testhub.StartLocal(t)
			env.Hub.Now = time.Now
			liveClaude(t, env, claudeProc{PID: 101, ID: "after-long", Env: []string{"HOME=" + env.Paths.Home}})

			var slowed atomic.Bool
			restore := localhub.SetBeforeRecheckScan(func(pid int) {
				if pid == 101 && slowed.CompareAndSwap(false, true) {
					time.Sleep(15 * time.Second) // longer than scanEvery (10 s)
				}
			})
			defer restore()

			runCtx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() {
				defer close(done)
				env.Service.Run(runCtx)
			}()
			defer func() {
				cancel()
				<-done
			}()
			synctest.Wait()

			// Pass 1 starts at 10 s (first=10 s) and finishes at 25 s.
			// Pass 2 runs at 35 s (25 s after first): still settling.
			time.Sleep(36 * time.Second)
			synctest.Wait()
			if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 0 {
				t.Fatalf("at 36s: %+v, %v; want 0", list, err)
			}

			// Pass 3 runs at 45 s (35 s after first): registered.
			time.Sleep(10 * time.Second)
			synctest.Wait()
			if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 1 || list[0].ID != "after-long" {
				t.Fatalf("at 46s: %+v, %v; want after-long", list, err)
			}

			// A later session is still picked up, proving the timer kept running.
			liveClaude(t, env, claudeProc{PID: 102, ID: "second-after-long", Env: []string{"HOME=" + env.Paths.Home}})
			time.Sleep(45 * time.Second)
			synctest.Wait()
			if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 2 {
				t.Fatalf("at 91s: %+v, %v; want 2 sessions", list, err)
			}

			tBefore := time.Now()
			cancel()
			<-done
			if d := time.Since(tBefore); d != 0 {
				t.Fatalf("Run took %v after cancel, want 0", d)
			}
		})
	})

	t.Run("clock set back does not stop timer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := testhub.StartLocal(t)
			var offset atomic.Int64
			env.Hub.Now = func() time.Time {
				return time.Now().Add(time.Duration(offset.Load()))
			}
			liveClaude(t, env, claudeProc{PID: 101, ID: "after-stepback", Env: []string{"HOME=" + env.Paths.Home}})

			runCtx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() {
				defer close(done)
				env.Service.Run(runCtx)
			}()
			defer func() {
				cancel()
				<-done
			}()
			synctest.Wait()

			// Pass 1 at 10 s sees PID 101.
			time.Sleep(11 * time.Second)
			synctest.Wait()
			if n := env.Service.ScanSeen(); n != 1 {
				t.Fatalf("at 11s: ScanSeen = %d, want 1", n)
			}

			// Jump wall clock back 2 hours; pass 2 at 20 s resets first-seen.
			offset.Store(int64(-2 * time.Hour))
			time.Sleep(38 * time.Second) // now at 49 s (29 s after pass 2 at 20 s)
			synctest.Wait()
			if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 0 {
				t.Fatalf("at 49s: %+v, %v; want 0", list, err)
			}

			// Pass 5 at 50 s is 30 s after pass 2 and registers without waiting 2 h.
			time.Sleep(2 * time.Second)
			synctest.Wait()
			if list, err := env.Service.Sessions(ctx, true); err != nil || len(list) != 1 || list[0].ID != "after-stepback" {
				t.Fatalf("at 51s: %+v, %v; want after-stepback", list, err)
			}

			tBefore := time.Now()
			cancel()
			<-done
			if d := time.Since(tBefore); d != 0 {
				t.Fatalf("Run took %v after cancel, want 0", d)
			}
		})
	})

	t.Run("cancel during active pass ends Run at once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := testhub.StartLocal(t)
			env.Hub.Now = time.Now
			liveClaude(t, env, claudeProc{PID: 101, ID: "mid-cancel", Env: []string{"HOME=" + env.Paths.Home}})

			runCtx, cancel := context.WithCancel(ctx)
			inPass := make(chan struct{})
			var fired atomic.Bool
			restore := localhub.SetBeforeRecheckScan(func(pid int) {
				if pid == 101 && fired.CompareAndSwap(false, true) {
					close(inPass)
					cancel()
				}
			})
			defer restore()

			done := make(chan struct{})
			go func() {
				defer close(done)
				env.Service.Run(runCtx)
			}()
			defer func() {
				cancel()
				<-done
			}()
			synctest.Wait()

			<-inPass
			tBefore := time.Now()
			<-done
			if d := time.Since(tBefore); d != 0 {
				t.Fatalf("Run took %v after mid-pass cancel, want 0", d)
			}
		})
	})
}
