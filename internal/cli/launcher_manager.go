package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func launcherManagedUnit(raw []byte) bool {
	if runtime.GOOS == "windows" {
		return launcherWindowsManagedUnit(raw)
	}
	return bytes.HasPrefix(raw, []byte("# Managed by vecnet launcher install."))
}
func (a *app) launcherManagerInstall(p launcherPaths, unit []byte, enable, start bool) error {
	if err := a.launcherRun("systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	if enable {
		if err := a.launcherRun("systemctl", "--user", "enable", filepath.Base(p.Unit)); err != nil {
			return err
		}
	}
	if start {
		return a.launcherRun("systemctl", "--user", "restart", filepath.Base(p.Unit))
	}
	return nil
}
func (a *app) launcherManagerReload(meta launcherManaged, intent *launcherRepairIntent) error {
	if runtime.GOOS == "windows" {
		return a.launcherWindowsManagerReload(meta, intent)
	}
	_, err := a.launcherManager("daemon-reload")
	return err
}
func (a *app) launcherManagerRestart(meta launcherManaged) error {
	if runtime.GOOS == "windows" {
		return a.launcherWindowsManagerRestart(meta)
	}
	_, err := a.launcherManager("restart", filepath.Base(meta.UnitPath))
	if err != nil {
		// The manager finishes a restart also when the call has given up on it.
		if state, e := a.launcherManagerInspect(meta, true); e == nil && state.Active == "active" && launcherRuns(state.PID, meta) {
			return nil
		}
	}
	return err
}

var (
	// launcherSettle is how long a launcher has to run after its restart.
	launcherSettle = 8 * time.Second
	// launcherUpLimit is how long a repair waits until it says that it is up. On a
	// loaded machine a first start from the disk took 45 s.
	launcherUpLimit = 60 * time.Second
	// launcherUpLate is when a launcher that runs on without a status, for example
	// on a full disk, counts as up all the same.
	launcherUpLate = 10 * time.Minute
	launcherUpPoll = 500 * time.Millisecond
)

// launcherDownError is about a launcher that was restarted and is not up, for all
// projects that it has.
type launcherDownError struct{ text string }

func (e *launcherDownError) Error() string { return e.text }

// launcherAwaitUp waits until the launcher that was started with meta is up: it
// has written its status and still runs a while after the start. Where the status
// cannot be read, running that long is enough. since is the time of the restart,
// and again is set when an earlier repair did that and has already waited. At the
// limit one whose process the manager does not name counts as up, because the next
// repair could not recognize it and would restart it.
func (a *app) launcherAwaitUp(meta launcherManaged, config []byte, since time.Time, again bool) error {
	journal := "`journalctl --user -u " + filepath.Base(meta.UnitPath) + "` says why"
	if runtime.GOOS == "windows" {
		journal = "its task in Task Scheduler says with which code it ended"
	}
	limit := launcherUpLimit
	if again {
		limit = launcherSettle
	}
	pid := 0
	for began := time.Now(); ; {
		state, err := a.launcherManagerInspect(meta, true)
		if err != nil {
			return err
		}
		if state.Active != "active" || pid != 0 && state.PID != pid {
			why := journal
			if runtime.GOOS == "windows" && state.Active == "activating" {
				// Its task still runs, so the scheduler does not know the code.
				why = "it ended with an error, and its task starts it again"
			}
			return &launcherDownError{fmt.Sprintf("launcher %s does not stay up; %s; a later version replaces it, or run %s", meta.Version, why, launcherInstallCommand(meta, true))}
		}
		pid = state.PID
		age := time.Since(began)
		status, err := launcherReadStatus(config)
		up := err != nil && !errors.Is(err, os.ErrNotExist)
		if err == nil && pid != 0 {
			up = status.PID == pid && (status.ProcessStart == "" || status.ProcessStart == procStart(pid))
		} else if err == nil {
			up = status.StartedAt >= since.Add(-time.Second).UnixMilli()
		}
		if up && age >= launcherSettle {
			return nil
		}
		if age >= limit {
			if pid == 0 || again && time.Since(since) >= launcherUpLate {
				return nil
			}
			return &launcherDownError{fmt.Sprintf("launcher %s was started but is not up yet; the next repair looks again and does not restart it; %s", meta.Version, strings.Replace(journal, "says why", "shows what it does", 1))}
		}
		if !sleepCtx(a.localRegistryContext(), launcherUpPoll) {
			return a.localRegistryContext().Err()
		}
	}
}

func (a *app) launcherPrepareManagerInstall(p launcherPaths, unit []byte, enable, start bool) (func() error, error) {
	if runtime.GOOS == "windows" {
		return a.launcherWindowsPrepareInstall(p, unit, enable, start)
	}
	return func() error { return a.launcherManagerInstall(p, unit, enable, start) }, nil
}
