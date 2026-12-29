package localhub

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/XertroV/vecnet/internal/agystate"
	"github.com/XertroV/vecnet/internal/clientproc"
	"github.com/XertroV/vecnet/internal/localapi"
)

const (
	scanEvery  = 10 * time.Second
	scanSettle = 30 * time.Second
)

// scanKey identifies one live process and session id while waiting for scanSettle.
type scanKey struct {
	proc      clientproc.ID
	client    string
	sessionID string
}

// beforeRecheckScan runs after reading a candidate's metadata and before
// rechecking its process identity. Only tests set it.
var beforeRecheckScan = func(pid int) {}

type scanDue struct {
	key       scanKey
	launch    clientproc.Launch
	launchErr error
	details   details
	updated   time.Time
}

// scanOnce ends records whose process is gone, finds live Claude Code and agy
// sessions that no hook has reported, and registers those first seen at least
// scanSettle ago, oldest process first.
func (s *Service) scanOnce(ctx context.Context, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.endGone(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	candidates, err := s.o.Tree.Candidates()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(candidates) == 0 {
		s.mu.Lock()
		clear(s.scanSeen)
		s.mu.Unlock()
		return nil
	}

	have := map[clientproc.ID]bool{}
	excl := map[clientproc.ID]bool{}
	if err := s.o.Hub.DB.ReadSnapshot(ctx, func(q *sql.Conn) error {
		running, err := records(ctx, q, `s.ended_at IS NULL AND s.client <> 'terminal'`)
		if err != nil {
			return err
		}
		for _, r := range running {
			have[r.proc] = true
		}
		out, err := exclusions(ctx, q)
		if err != nil {
			return err
		}
		for _, x := range out {
			excl[x.proc] = true
		}
		return nil
	}); err != nil {
		return err
	}

	s.mu.Lock()
	prevSeen := maps.Clone(s.scanSeen)
	s.mu.Unlock()

	nextSeen := map[scanKey]time.Time{}
	rawHubHome := filepath.Clean(s.o.Paths.Home)
	hubHome := resolveHome(rawHubHome)
	var due []scanDue

	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		proc, ok := s.o.Tree.ID(c.PID)
		if !ok || have[proc] || excl[proc] {
			continue
		}
		envNames := []string{"HOME", localapi.EnvOptOut}
		if c.Client == localapi.ClientClaude {
			envNames = append(envNames, "CLAUDE_CONFIG_DIR")
		}
		vars, ok := s.o.Tree.Env(c.PID, envNames...)
		if !ok || vars[localapi.EnvOptOut] == "0" || !sameHome(hubHome, rawHubHome, vars["HOME"]) {
			continue
		}
		// A Claude process whose arguments cannot be read in full may be a
		// teammate or daemon, so skip it; its own hook still registers a
		// regular session. For agy, Launch only detects headless mode.
		launch, launchErr := s.o.Tree.Launch(c.PID, c.Client)
		if launch.AgentID != "" || launch.Daemon || (c.Client == localapi.ClientClaude && launchErr != nil) {
			continue
		}

		var id string
		var det details
		var updated time.Time
		switch c.Client {
		case localapi.ClientClaude:
			configDir := filepath.Join(s.o.Paths.Home, ".claude")
			if dir := vars["CLAUDE_CONFIG_DIR"]; dir != "" {
				if !filepath.IsAbs(dir) {
					// A relative CLAUDE_CONFIG_DIR depends on the session's initial
					// cwd; skip it and let the session's own hook register it.
					continue
				}
				configDir = filepath.Clean(dir)
			}
			row, err := s.o.Tree.ClaudeRow(configDir, proc)
			if err != nil || !localapi.ValidSessionID(row.SessionID) {
				continue
			}
			id = row.SessionID
			det = details{clientDir: configDir, cwd: row.Cwd, version: row.Version, tmuxPane: tmuxPane(row.Tmux), title: row.Name}
			updated = row.Updated
		case localapi.ClientAgy:
			var dataDir string
			id, dataDir, ok = s.o.Tree.AgyConversation(c.PID)
			if !ok || !localapi.ValidSessionID(id) {
				continue
			}
			row, _ := agystate.Read(ctx, dataDir, id)
			if err := ctx.Err(); err != nil {
				return err
			}
			det = details{clientDir: dataDir, title: row.Title}
			updated = row.Updated
		default:
			continue
		}

		// Confirm the pid still belongs to the same client and process after
		// reading its state; this runs only for candidates that would be
		// remembered or registered, so steady-state passes pay nothing extra.
		beforeRecheckScan(c.PID)
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.o.Tree.Client(c.PID) != c.Client {
			continue
		}
		if again, ok := s.o.Tree.ID(c.PID); !ok || again != proc {
			continue
		}

		key := scanKey{proc: proc, client: c.Client, sessionID: id}
		first, seenBefore := prevSeen[key]
		if !seenBefore || now.Before(first) {
			// Reset on a backward clock jump so a session never waits longer than scanSettle.
			first = now
		}
		nextSeen[key] = first
		if now.Sub(first) >= scanSettle {
			due = append(due, scanDue{
				key:       key,
				launch:    launch,
				launchErr: launchErr,
				details:   det,
				updated:   updated,
			})
		}
	}

	s.mu.Lock()
	s.scanSeen = nextSeen
	s.mu.Unlock()

	if len(due) == 0 {
		return nil
	}
	// Register oldest process first so ancestry links find the parent's record.
	slices.SortFunc(due, func(a, b scanDue) int {
		return procStartCompare(a.key.proc, b.key.proc)
	})

	var regErr error
	for _, d := range due {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.registerScanned(ctx, d, now); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			regErr = errors.Join(regErr, err)
		}
	}
	return regErr
}

func (s *Service) registerScanned(ctx context.Context, d scanDue, now time.Time) error {
	done, err := s.queue(ctx, d.key.proc)
	if err != nil {
		return err
	}
	defer done()

	if s.o.Tree.Client(d.key.proc.PID) != d.key.client {
		s.forgetSeen(d.key)
		return nil
	}
	if again, ok := s.o.Tree.ID(d.key.proc.PID); !ok || again != d.key.proc || !s.o.Tree.Alive(d.key.proc) {
		s.forgetSeen(d.key)
		return nil
	}
	at := d.updated
	if at.IsZero() || at.After(now) {
		at = now
	}
	reg := registration{
		client:    d.key.client,
		sessionID: d.key.sessionID,
		proc:      d.key.proc,
		eligible:  true,
		launch:    d.launch,
		launchErr: d.launchErr,
		at:        at,
		now:       s.o.Tree.Now(),
		details:   d.details,
	}

	var before, next record
	if err := s.o.Hub.DB.ReadSnapshot(ctx, func(q *sql.Conn) (err error) {
		before, next, err = s.decide(ctx, q, reg, foundByScan)
		return err
	}); err != nil {
		return err
	}
	if next == before {
		if before.peer != "" {
			s.forgetSeen(d.key)
		}
		return nil
	}

	var rec record
	if err := s.write(ctx, func(tx *sql.Tx) (err error) {
		rec, err = s.register(ctx, tx, reg, foundByScan)
		return err
	}); err != nil {
		return err
	}
	if rec.peer != "" && (before.peer != rec.peer || before.sessionID != rec.sessionID) {
		s.o.Hub.Log.Notify(before.peer, rec.peer, d.key.proc.Key())
	}
	s.forgetSeen(d.key)
	return nil
}

func (s *Service) forgetSeen(key scanKey) {
	s.mu.Lock()
	delete(s.scanSeen, key)
	s.mu.Unlock()
}

func resolveHome(home string) string {
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(home)
}

func sameHome(hubHome, rawHubHome, envHome string) bool {
	if envHome == "" || !filepath.IsAbs(envHome) {
		return false
	}
	cleaned := filepath.Clean(envHome)
	if cleaned == rawHubHome || cleaned == hubHome {
		return true
	}
	resolved, err := filepath.EvalSymlinks(cleaned)
	return err == nil && filepath.Clean(resolved) == hubHome
}

// startCompare compares when two processes of the same boot started.
func startCompare(a, b clientproc.ID) int {
	sa, erra := strconv.ParseUint(a.Start, 10, 64)
	sb, errb := strconv.ParseUint(b.Start, 10, 64)
	if erra != nil || errb != nil {
		return cmp.Compare(a.Start, b.Start)
	}
	return cmp.Compare(sa, sb)
}

func procStartCompare(a, b clientproc.ID) int {
	return cmp.Or(startCompare(a, b), cmp.Compare(a.PID, b.PID))
}
