package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/XertroV/vecnet/internal/selfupdate"
)

// The launcher says in its state directory how many sessions end with it, and
// takes no new job while a drain file for its process is there.
// connectors/launcher/src/restart-files.ts is the other side.
const (
	launcherStatusFile = "status.json"
	launcherDrainFile  = "drain.json"
	// The launcher writes its status at least every 30 s.
	launcherStatusAge = 90 * time.Second
	// The launcher obeys a request for 60 s.
	launcherDrainRenew = 30 * time.Second
	// A deferral is remembered beside the record of its launcher, because passes for
	// other reasons can come every 30 s. Ordinary use has a pass after 10 minutes,
	// which must not find it a few seconds too young.
	launcherDeferredFile = "repair-deferred.json"
	launcherDeferral     = 9 * time.Minute
	// A launcher that never says how many sessions it has is not waited for longer
	// within one process, nor longer than launcherUnknownCap across restarts.
	launcherUnknownLimit = 24 * time.Hour
	launcherUnknownCap   = 72 * time.Hour
	// launcherUnaskedCapPrefix marks intent.Unasked when the 72-hour cross-restart
	// cap forced the restart, without adding a new JSON field to repair-pending.json.
	launcherUnaskedCapPrefix = "72 hours across restarts: "
)

var (
	// launcherSpeakLimit is how long an overdue upgrade still waits for a number. The
	// computer may have slept all that time, and then the launcher writes the next one
	// within 30 s.
	launcherSpeakLimit = 40 * time.Second
	launcherSpeakPause = func(ctx context.Context) bool { return sleepCtx(ctx, 500*time.Millisecond) }
)

// launcherUnaskedKept is for how long the report names such a restart.
const launcherUnaskedKept = 7 * 24 * time.Hour

type launcherUnasked struct {
	Launcher string    `json:"launcher"` // path of its record
	Version  string    `json:"version"`
	At       time.Time `json:"at"`
	Reason   string    `json:"reason"`
}

// unaskedStill leaves out what is over: after seven days, and once a later version
// has replaced that launcher. One restart is named once.
func (a *app) unaskedStill(all []launcherUnasked) []launcherUnasked {
	projects, _ := a.localProjects()
	var named []launcherUnasked
	return slices.DeleteFunc(all, func(u launcherUnasked) bool {
		if slices.ContainsFunc(named, func(v launcherUnasked) bool { return u.Launcher == v.Launcher && u.At.Equal(v.At) }) {
			return true
		}
		named = append(named, u)
		return time.Since(u.At).Abs() >= launcherUnaskedKept || slices.ContainsFunc(projects, func(p localProject) bool {
			return slices.ContainsFunc(p.Artifacts, func(art localArtifact) bool {
				return art.Path == u.Launcher && selfupdate.Newer(art.Version, u.Version)
			})
		})
	})
}

type launcherSessions struct {
	Schema       int    `json:"schema"`
	PID          int    `json:"pid"`
	ProcessStart string `json:"process_start"`
	StartedAt    int64  `json:"started_at"` // milliseconds, as WrittenAt
	WrittenAt    int64  `json:"written_at"`
	Sessions     int    `json:"sessions"`
}
type launcherDrain struct {
	Schema    int   `json:"schema"`
	PID       int   `json:"pid"`
	WrittenAt int64 `json:"written_at"`
}

// launcherDeferredError is an upgrade that waits for the sessions of a running
// launcher. sessions is -1 when the launcher does not say how many it has.
type launcherDeferredError struct {
	sessions int
	why      string
	until    time.Time // when an unknown number does not count any more
}

func (e *launcherDeferredError) Error() string {
	if e.sessions < 0 {
		return "pending: the running launcher does not say how many sessions a restart would end (" + e.why + "); automatic maintenance tries again after about 10 minutes, and restarts it after " + e.until.Local().Format("2006-01-02 15:04") + " in any case; `vecnet repair` goes on now"
	}
	return "pending: " + launcherSessionCount(e.sessions) + ", which a restart would end; automatic maintenance tries again after about 10 minutes, and `vecnet repair` goes on now"
}
func launcherSessionCount(n int) string {
	if n == 1 {
		return "1 active session"
	}
	return fmt.Sprintf("%d active sessions", n)
}

// launcherOpenState opens the state directory that config names. Only the directory
// itself has to be private: the launcher makes it so, and asks nothing of the path
// above it, which may be a link or writable for the group.
func launcherOpenState(config []byte) (*launcherRoot, error) {
	dir, err := launcherStateDir(config)
	if err != nil {
		return nil, err
	}
	if runtime.GOOS == "windows" {
		return launcherOpenDir(dir, dir, false)
	}
	above, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil {
		return nil, err
	}
	dir = filepath.Join(above, filepath.Base(dir))
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	// OpenRoot follows a link in the last place, which the comparison refuses.
	opened, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	root := &launcherRoot{Root: opened}
	pinned, err := opened.Stat(".")
	if err == nil && !os.SameFile(info, pinned) {
		err = usageErr("unsafe launcher path type")
	}
	if err == nil {
		err = launcherWritableAt(dir, launcherSafeInfo(pinned, true, true))
	}
	if err != nil {
		root.Close()
		return nil, usageErr(fmt.Sprintf("launcher directory %s: %v", dir, err))
	}
	return root, nil
}
func launcherStateDir(config []byte) (string, error) {
	var c struct {
		State string `json:"state_dir"`
	}
	if err := json.Unmarshal(config, &c); err != nil {
		return "", err
	}
	if !localRegistryPath(c.State) {
		return "", errors.New("launcher config names no state directory")
	}
	return c.State, nil
}

// launcherReadFromNode reads a file that the launcher's Node wrote itself. Windows
// gives the files of an elevated process to the group Administrators, so the owner
// may be one that may own shared software. Such an account can change every file of
// the user anyway. A file that another user can write is refused; one that others
// can read is not, so this is not for secrets.
func launcherReadFromNode(root *launcherRoot, name string) ([]byte, error) {
	if runtime.GOOS != "windows" {
		return launcherManagedRead(root, name)
	}
	return launcherReadOwned(root, name, false)
}

// launcherReadStatus returns what the last launcher process wrote, whether it
// still runs or not.
func launcherReadStatus(config []byte) (status launcherSessions, err error) {
	root, err := launcherOpenState(config)
	if err != nil {
		return status, err
	}
	defer root.Close()
	raw, err := launcherReadFromNode(root, launcherStatusFile)
	if err != nil {
		return status, err
	}
	return status, launcherDecode(raw, &status)
}

// launcherSays is what the running launcher says about its sessions.
type launcherSays struct {
	sessions int           // that a restart ends; -1 when it is not known
	age      time.Duration // of the last number, when it is not current
	why      string        // what is wrong with the number; empty when it holds until the restart
}

// launcherReadSessions reads what the launcher says that runs now. pid is 0 when
// the file is not from a process that still runs.
func launcherReadSessions(root *launcherRoot) (says launcherSays, pid int) {
	unknown := func(why string) (launcherSays, int) { return launcherSays{sessions: -1, why: why}, 0 }
	raw, err := launcherReadFromNode(root, launcherStatusFile)
	if errors.Is(err, os.ErrNotExist) {
		return unknown("this version does not say how many")
	}
	if err != nil {
		return unknown("its " + launcherStatusFile + " cannot be used: " + err.Error())
	}
	var status launcherSessions
	if launcherDecode(raw, &status) != nil || status.Schema != 1 || status.PID <= 0 || status.Sessions < 0 {
		return unknown("its " + launcherStatusFile + " is damaged")
	}
	age := time.Since(time.UnixMilli(status.WrittenAt)).Abs()
	start := procStart(status.PID)
	if alive, known := procAlive(status.PID); known && !alive || start != "" && status.ProcessStart != "" && start != status.ProcessStart {
		return launcherSays{-1, age, "it has not said yet how many"}, 0
	}
	if age <= launcherStatusAge {
		return launcherSays{sessions: status.Sessions}, status.PID
	}
	says = launcherSays{status.Sessions, age, "it last said how many " + age.Round(time.Second).String() + " ago"}
	if says.sessions == 0 {
		says.sessions = -1
	}
	return says, status.PID
}

// launcherDrainRequest is the request to one launcher to take no new job. It
// stands from the first ask to end: a launcher that finds none goes on at once.
type launcherDrainRequest struct {
	config []byte
	pid    int // 0 before one was written
}

// ask makes or renews the request, and returns what the launcher says after that:
// it announces a job before it looks for a request, so that no job starts unseen.
func (d *launcherDrainRequest) ask(config []byte) launcherSays {
	root, err := launcherOpenState(config)
	if errors.Is(err, os.ErrNotExist) {
		return launcherSays{sessions: -1, why: "this version does not say how many"}
	}
	if err != nil {
		return launcherSays{sessions: -1, why: err.Error()}
	}
	defer root.Close()
	says, pid := launcherReadSessions(root)
	if pid == 0 {
		return says
	}
	if err = launcherWriteDrain(root, pid); err != nil {
		if says.why == "" {
			says.why = "it could not be asked to take no new job: " + err.Error()
		}
		return says
	}
	d.config, d.pid = config, pid
	says, _ = launcherReadSessions(root)
	return says
}

// wait gives a launcher without a current number the time to write one, and asks
// again.
func (d *launcherDrainRequest) wait(ctx context.Context, config []byte) launcherSays {
	for began := time.Now(); time.Since(began) < launcherSpeakLimit && launcherSpeakPause(ctx); {
		root, err := launcherOpenState(config)
		if err != nil {
			continue
		}
		says, _ := launcherReadSessions(root)
		root.Close()
		if says.why == "" {
			break
		}
	}
	return d.ask(config)
}

// renew has the request count from now on.
func (d *launcherDrainRequest) renew() {
	d.open(func(root *launcherRoot) { _ = launcherWriteDrain(root, d.pid) })
}

// end takes the request back.
func (d *launcherDrainRequest) end() {
	d.open(func(root *launcherRoot) { _ = root.Remove(launcherDrainFile) })
}
func (d *launcherDrainRequest) open(do func(*launcherRoot)) {
	if d.pid == 0 {
		return
	}
	if root, err := launcherOpenState(d.config); err == nil {
		do(root)
		root.Close()
	}
}
func launcherWriteDrain(root *launcherRoot, pid int) error {
	return launcherDurableWrite(root, launcherDrainFile, launcherManagedJSON(launcherDrain{1, pid, time.Now().UnixMilli()}), 0o600)
}

// launcherEndsSessions tells the user of an explicit repair what the restart of a
// launcher ends, and asks once for each launcher, or again when a later look is
// worse than what was agreed.
func (a *app) launcherEndsSessions(yes bool) func(meta launcherManaged, says launcherSays) error {
	type agreement struct {
		known        int  // highest known count agreed without caveat; -1 when none
		knownNoDrain int  // highest known count agreed when drain could not be written; -1 when none
		knownStale   int  // highest known count agreed from a stale count ("at least N"); -1 when none
		unknown      bool // agreed to an unknown count
	}
	agreed, refused := map[string]agreement{}, map[string]error{} // by configuration file: two can name one profile
	var in *bufio.Reader
	return func(meta launcherManaged, says launcherSays) error {
		profile, launcher := meta.Profile, meta.ConfigPath
		sessions := says.sessions
		if refused[launcher] != nil {
			return refused[launcher]
		}
		if sessions == 0 && says.why == "" && says.age == 0 {
			return nil
		}
		ag, ok := agreed[launcher]
		if !ok {
			ag = agreement{known: -1, knownNoDrain: -1, knownStale: -1}
		}
		var covered bool
		switch {
		case sessions < 0:
			covered = ag.unknown
		case says.age > 0:
			covered = sessions <= ag.knownStale
		case says.why != "":
			covered = sessions <= ag.knownNoDrain
		default:
			covered = sessions <= max(ag.known, ag.knownNoDrain, ag.knownStale)
		}
		if covered {
			return nil
		}
		count := launcherSessionCount(max(sessions, 0))
		if says.age > 0 {
			count = "at least " + count
		}
		switch {
		case sessions < 0:
			a.warn("the upgrade restarts launcher %s, which ends its running ACP jobs, if it has any; %s", profile, says.why)
		case says.why != "" && sessions > 0:
			a.warn("the upgrade restarts launcher %s, which ends %s; %s", profile, count, says.why)
		case says.why != "":
			a.warn("the upgrade restarts launcher %s, and a job that starts before that ends with it; %s", profile, says.why)
		case sessions > 0:
			a.warn("the upgrade restarts launcher %s, which ends %s", profile, count)
		}
		if !yes {
			switch terminal := !a.json && isTerminal(a.stdin) && isTerminal(a.stdout); {
			case terminal:
				if in == nil {
					in = bufio.NewReader(a.stdin)
				}
				fmt.Fprint(a.stderr, "restart it now? [y/N] ")
				line, err := a.awaitInput(func() (string, error) { return in.ReadString('\n') })
				if err != nil && !errors.Is(err, io.EOF) {
					return err
				}
				if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
					refused[launcher] = errors.New("not restarted, as you chose; run `vecnet repair` again once its sessions are done")
				}
			case sessions > 0:
				refused[launcher] = fmt.Errorf("not restarted, because that ends %s; run `vecnet repair --yes` to go on, or wait until they are done", count)
			}
		}
		if refused[launcher] == nil {
			switch {
			case sessions < 0:
				ag.unknown = true
			case says.age > 0:
				ag.knownStale = max(ag.knownStale, sessions)
			case says.why != "":
				ag.knownNoDrain = max(ag.knownNoDrain, sessions)
			default:
				ag.known = max(ag.known, sessions)
			}
			agreed[launcher] = ag
		}
		return refused[launcher]
	}
}

type launcherDeferred struct {
	Schema   int       `json:"schema"`
	At       time.Time `json:"at"`
	Target   string    `json:"target"` // hash of the record that the upgrade makes
	Sessions int       `json:"sessions"`
	Why      string    `json:"why,omitempty"` // the number is not known
	// Since is when the number was first not known for this process.
	Since time.Time `json:"since,omitzero"`
	// FirstSince is when this upgrade first waited for an unknown number, across
	// restarts of the launcher. Records without it count from Since.
	FirstSince time.Time `json:"first_since,omitzero"`
	// PID and ProcessStart identify the launcher process this deferral belongs to.
	// Records from earlier versions (and Windows, where the manager does not report
	// a PID) omit these fields and count as before. Only a build of master without
	// this lane reads a file with these fields as absent (DisallowUnknownFields),
	// and then it starts a new waiting time.
	PID          int    `json:"pid,omitempty"`
	ProcessStart string `json:"process_start,omitempty"`
}

func (d launcherDeferred) deadline() time.Time {
	until := d.Since.Add(launcherUnknownLimit)
	if !d.FirstSince.IsZero() {
		if cap := d.FirstSince.Add(launcherUnknownCap); cap.Before(until) {
			until = cap
		}
	}
	return until
}

func launcherReadDeferral(root *launcherRoot) (d launcherDeferred, ok bool) {
	raw, err := launcherManagedRead(root, launcherDeferredFile)
	return d, err == nil && launcherDecode(raw, &d) == nil && d.Schema == 1
}

func launcherDeferralMatchesProcess(d launcherDeferred, pid int, start string) bool {
	// Legacy records without a PID (and Windows, where the manager does not report
	// a PID) apply without process matching.
	if d.PID == 0 || pid == 0 {
		return true
	}
	return d.PID == pid && d.ProcessStart == start
}

func launcherStillDeferred(root *launcherRoot, target []byte, pid int, start string) error {
	d, ok := launcherReadDeferral(root)
	if !ok || d.Target != launcherHash(target) || !launcherDeferralMatchesProcess(d, pid, start) {
		return nil
	}
	now := time.Now()
	if age := now.Sub(d.At); age < 0 || age >= launcherDeferral {
		return nil
	}
	if d.Since.After(now) || d.FirstSince.After(now) {
		return nil
	}
	return &launcherDeferredError{d.Sessions, d.Why, d.deadline()}
}

// launcherDefer puts an automatic upgrade off, unless the launcher says that a
// restart ends nothing. overdue is launcherUnknownLimit or launcherUnknownCap when
// it has not said anything of use for so long that the upgrade goes on. No pass
// may have looked in between, so an old number counts too: the launcher was not
// silent before that.
func launcherDefer(root *launcherRoot, target []byte, says launcherSays, pid int, start string) (overdue time.Duration, err error) {
	if says.sessions == 0 && says.why == "" {
		return 0, nil
	}
	now := time.Now().UTC()
	d := launcherDeferred{Schema: 1, At: now, Target: launcherHash(target), Sessions: says.sessions, PID: pid, ProcessStart: start}
	if says.sessions < 0 || says.age > 0 || says.sessions == 0 {
		d.Sessions, d.Why, d.Since, d.FirstSince = -1, says.why, now, now
		if last, ok := launcherReadDeferral(root); ok {
			first := last.FirstSince
			if first.IsZero() {
				first = last.Since
			}
			if !first.IsZero() && !first.After(now) {
				d.FirstSince = first
			}
			if !last.Since.IsZero() && !last.Since.After(now) && launcherDeferralMatchesProcess(last, pid, start) {
				d.Since = last.Since
			}
			if d.Since.Before(d.FirstSince) {
				d.FirstSince = d.Since
			}
		}
		if spoke := now.Add(-says.age); says.age > 0 {
			if spoke.After(d.Since) {
				d.Since = spoke
			}
			if spoke.After(d.FirstSince) {
				d.FirstSince = spoke
			}
		}
		if now.Sub(d.Since) >= launcherUnknownLimit {
			return launcherUnknownLimit, nil
		}
		if now.Sub(d.FirstSince) >= launcherUnknownCap {
			return launcherUnknownCap, nil
		}
	}
	if err := launcherAtomicWrite(root, launcherDeferredFile, launcherManagedJSON(d)); err != nil {
		return 0, err
	}
	return 0, &launcherDeferredError{d.Sessions, d.Why, d.deadline()}
}
