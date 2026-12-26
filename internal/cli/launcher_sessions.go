package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// The launcher says in its state directory how many sessions end with it, and
// takes no new job while a drain file for its process is there.
// connectors/launcher/src/restart-files.ts is the other side.
const (
	launcherStatusFile = "status.json"
	launcherDrainFile  = "drain.json"
	// The launcher writes its status at least every 30 s.
	launcherStatusAge = 90 * time.Second
	// A deferral is remembered beside the record of its launcher, because passes for
	// other reasons can come every 30 s. Ordinary use has a pass after 10 minutes,
	// which must not find it a few seconds too young.
	launcherDeferredFile = "repair-deferred.json"
	launcherDeferral     = 9 * time.Minute
)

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
type launcherDeferredError struct{ sessions int }

func (e *launcherDeferredError) Error() string {
	if e.sessions < 0 {
		return "pending: the running launcher does not say how many sessions a restart would end; run `vecnet repair` once they are done"
	}
	return "pending: " + launcherSessionCount(e.sessions) + ", which a restart would end; automatic maintenance tries again later, and `vecnet repair` goes on now"
}
func launcherSessionCount(n int) string {
	if n == 1 {
		return "1 active session"
	}
	return fmt.Sprintf("%d active sessions", n)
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

// launcherReadStatus returns what the last launcher process wrote, whether it
// still runs or not.
func launcherReadStatus(config []byte) (status launcherSessions, err error) {
	dir, err := launcherStateDir(config)
	if err != nil {
		return status, err
	}
	root, err := launcherOpenDir(dir, dir, false)
	if err != nil {
		return status, err
	}
	defer root.Close()
	raw, err := launcherManagedRead(root, launcherStatusFile)
	if err != nil {
		return status, err
	}
	return status, launcherDecode(raw, &status)
}

// launcherReadSessions returns the status of the launcher that runs now. ok is
// false without a current one: an older launcher writes none.
func launcherReadSessions(root *launcherRoot) (status launcherSessions, ok bool) {
	raw, err := launcherManagedRead(root, launcherStatusFile)
	if err != nil || launcherDecode(raw, &status) != nil || status.Schema != 1 || status.PID <= 0 || status.Sessions < 0 {
		return launcherSessions{}, false
	}
	if alive, known := procAlive(status.PID); known && !alive {
		return launcherSessions{}, false
	}
	if start := procStart(status.PID); start != "" && status.ProcessStart != "" && start != status.ProcessStart {
		return launcherSessions{}, false
	}
	age := time.Since(time.UnixMilli(status.WrittenAt))
	return status, age <= launcherStatusAge && age >= -launcherStatusAge
}

// launcherAskDrain asks a running launcher to take no new job, and returns the
// number of sessions that a restart ends, or -1 when it does not say. The number
// is read after the request: the launcher announces a job before it looks for one,
// so that no job starts unseen. end takes the request back.
func launcherAskDrain(config []byte) (sessions int, end func(), err error) {
	end = func() {}
	dir, err := launcherStateDir(config)
	if err != nil {
		return -1, end, err
	}
	root, err := launcherOpenDir(dir, dir, false)
	if errors.Is(err, os.ErrNotExist) {
		return -1, end, nil
	}
	if err != nil {
		return -1, end, err
	}
	status, ok := launcherReadSessions(root)
	if !ok {
		root.Close()
		return -1, end, nil
	}
	end = func() {
		_ = root.Remove(launcherDrainFile)
		root.Close()
	}
	if err = launcherDurableWrite(root, launcherDrainFile, launcherManagedJSON(launcherDrain{1, status.PID, time.Now().UnixMilli()}), 0o600); err != nil {
		end()
		return -1, func() {}, err
	}
	if status, ok = launcherReadSessions(root); !ok {
		return -1, end, nil
	}
	return status.Sessions, end, nil
}

// launcherEndsSessions tells the user of an explicit repair what the restart of a
// launcher ends, and asks once for each launcher, or again when it became more.
func (a *app) launcherEndsSessions(yes bool) func(profile string, sessions int) error {
	agreed, refused := map[string]int{}, map[string]error{}
	return func(profile string, sessions int) error {
		if refused[profile] != nil {
			return refused[profile]
		}
		if before, ok := agreed[profile]; ok && sessions <= before {
			return nil
		}
		what := "ends " + launcherSessionCount(sessions)
		if sessions < 0 {
			what = "ends its running ACP jobs, if it has any; this version does not say how many"
		}
		if sessions != 0 {
			a.warn("the upgrade restarts launcher %s, which %s", profile, what)
		}
		if sessions != 0 && !yes {
			switch terminal := !a.json && isTerminal(a.stdin) && isTerminal(a.stdout); {
			case terminal:
				fmt.Fprint(a.stderr, "restart it now? [y/N] ")
				line, err := a.awaitInput(func() (string, error) { return bufio.NewReader(a.stdin).ReadString('\n') })
				if err != nil && !errors.Is(err, io.EOF) {
					return err
				}
				if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
					refused[profile] = errors.New("not restarted, as you chose; run `vecnet repair` again once its sessions are done")
				}
			case sessions > 0:
				refused[profile] = fmt.Errorf("not restarted, because that ends %s; run `vecnet repair --yes` to go on, or wait until they are done", launcherSessionCount(sessions))
			}
		}
		if refused[profile] == nil {
			agreed[profile] = sessions
		}
		return refused[profile]
	}
}

type launcherDeferred struct {
	Schema   int       `json:"schema"`
	At       time.Time `json:"at"`
	Target   string    `json:"target"` // hash of the record that the upgrade makes
	Sessions int       `json:"sessions"`
}

func launcherStillDeferred(root *launcherRoot, target []byte) error {
	raw, err := launcherManagedRead(root, launcherDeferredFile)
	var d launcherDeferred
	if err != nil || launcherDecode(raw, &d) != nil || d.Schema != 1 || d.Target != launcherHash(target) {
		return nil
	}
	if age := time.Since(d.At); age < 0 || age >= launcherDeferral {
		return nil
	}
	return &launcherDeferredError{d.Sessions}
}
func launcherDefer(root *launcherRoot, target []byte, sessions int) error {
	if err := launcherAtomicWrite(root, launcherDeferredFile, launcherManagedJSON(launcherDeferred{1, time.Now().UTC(), launcherHash(target), sessions})); err != nil {
		return err
	}
	return &launcherDeferredError{sessions}
}
