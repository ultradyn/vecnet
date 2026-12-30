package localhub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localconfig"
	"github.com/XertroV/vecnet/internal/platform"
	"github.com/XertroV/vecnet/internal/selfupdate"
)

// siblingTime is the limit for each command after an update.
const siblingTime = 3 * time.Minute

// repairAgain is the pause before commands that failed after an update are run again.
const repairAgain = 30 * time.Minute

// maxUnchecked is how long npm may leave the hub without an answer before the state of
// the updates is failed.
const maxUnchecked = 24 * time.Hour

type updates struct {
	mu     sync.Mutex // everything below, and the file
	file   localapi.UpdateFile
	repair []followUp // what failed after the update to this version
}

// followUp is a command that the hub runs after an update, with the vecnet beside it.
type followUp struct {
	args, byHand string
	failed       string // for a person, "" while it has not failed
}

// followUps move what vecnet installed on this machine to the hub's release. --background
// leaves alone what a newer vecnet installed, and --wait lets it wait for another repair.
var followUps = []followUp{
	{args: "repair --background --wait", byHand: "vecnet repair"},
	{args: "local refresh", byHand: "vecnet local enable --write"},
}

// readUpdates returns the content of update.json. It forgets a failed version that is
// not newer than the hub's version.
func readUpdates(p localapi.Paths, version string) localapi.UpdateFile {
	f, err := p.ReadUpdate()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("vecnet-hub: update.json cannot be used and is written anew", "err", err)
	}
	if !selfupdate.Newer(f.FailedVersion, version) {
		f.FailedVersion, f.FailedAt, f.FailedReason = "", "", ""
	}
	return f
}

// NewerHubs are versions above that of the hub that starts, "" for none.
type NewerHubs struct {
	Ran    string // the last one that listened, unless it is Failed
	Failed string // the last one that failed; nobody should install it again
}

// Starting notes that the hub of version starts, and returns the newer ones before it. One
// that was started and never came to listen has failed too. The caller has the hub's lock.
func Starting(p localapi.Paths, version string) (n NewerHubs) {
	f := readUpdates(p, version)
	if began := f.StartingVersion; selfupdate.Newer(began, version) && !selfupdate.Newer(f.FailedVersion, began) {
		f.FailedVersion, f.FailedAt, f.FailedReason = began, envelope.FormatTime(time.Now()), "its hub did not start"
	}
	f.StartingVersion = version
	if f.StartErrorVersion != version { // it says nothing about this one
		f.StartError, f.StartErrorVersion = "", ""
	}
	saveUpdates(p, f)
	if selfupdate.Newer(f.LastVersion, version) && f.LastVersion != f.FailedVersion {
		n.Ran = f.LastVersion
	}
	n.Failed = f.FailedVersion
	return n
}

// Opened notes that no hub of version can use the database that is there, which is not
// that version's fault. why has the reason and the way out for a person, and is "" in any
// other case.
func Opened(p localapi.Paths, version, why string) {
	f := readUpdates(p, version)
	f.StartError, f.StartErrorVersion = why, ""
	if why != "" {
		f.StartErrorVersion, f.StartingVersion = version, ""
	}
	saveUpdates(p, f)
}

// changeUpdates changes update.json. When it cannot be written, the change holds until
// the hub ends.
func (s *Service) changeUpdates(change func(*localapi.UpdateFile)) {
	s.updates.mu.Lock()
	defer s.updates.mu.Unlock()
	old := s.updates.file
	change(&s.updates.file)
	if s.updates.file != old {
		saveUpdates(s.o.Paths, s.updates.file)
	}
}

func saveUpdates(p localapi.Paths, f localapi.UpdateFile) {
	if err := writeUpdates(p.Update, f); err != nil {
		slog.Error("vecnet-hub: could not save update.json", "err", err)
	}
}

func writeUpdates(path string, content localapi.UpdateFile) error {
	raw, err := json.Marshal(content)
	if err != nil {
		return err
	}
	f, err := platform.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, err = f.Write(append(raw, '\n'))
	if err = errors.Join(err, f.Close()); err == nil {
		err = platform.Replace(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// RunUpdates keeps the hub on the current release while updates.auto is on. First it
// does what is left to do after an update. It returns when ctx has ended or the hub is
// to restart, and no program that it started runs then.
func (s *Service) RunUpdates(ctx context.Context) {
	due := false
	s.changeUpdates(func(f *localapi.UpdateFile) {
		// The server listens before this runs.
		f.StartingVersion, f.StartError, f.StartErrorVersion = "", "", ""
		due = selfupdate.Newer(s.o.Version, f.RepairedVersion) // never at a first start
		if f.LastVersion = s.o.Version; !due {
			f.RepairedVersion = s.o.Version
		}
	})
	s.o.Update.Detect(ctx)
	// Not beside an update, which replaces the program that this runs.
	var left []followUp
	if due {
		left = s.afterUpdate(ctx, followUps, false)
	}
	again := time.Now().Add(repairAgain)
	s.o.Update.RunAuto(ctx, selfupdate.AutoOptions{
		Enabled: func() bool {
			c, err := localconfig.Load(s.o.Paths.Config)
			return err == nil && c.UpdatesAuto
		},
		Failed: func() string {
			s.updates.mu.Lock()
			defer s.updates.mu.Unlock()
			return s.updates.file.FailedVersion
		},
		SetFailed: func(version, reason string) {
			s.changeUpdates(func(f *localapi.UpdateFile) {
				f.FailedVersion, f.FailedAt, f.FailedReason = version, envelope.FormatTime(s.o.Hub.Now()), reason
			})
		},
		// Here too, because that version may end before it can note anything.
		Starting: func(version string) {
			s.changeUpdates(func(f *localapi.UpdateFile) { f.StartingVersion = version })
		},
		Between: func(ctx context.Context) {
			if len(left) > 0 && !time.Now().Before(again) {
				left = s.afterUpdate(ctx, left, true)
				again = time.Now().Add(repairAgain)
			}
		},
	})
	// A later try to go back changes the text of the job.
	job := s.o.Update.Status().Job
	s.changeUpdates(func(f *localapi.UpdateFile) { f.FailedReason = failedReason(*f, job) })
}

// failedReason is why f's version failed. The job knows more, if it is of that version.
func failedReason(f localapi.UpdateFile, job *selfupdate.Job) string {
	if job != nil && job.Version == f.FailedVersion && job.State == selfupdate.StateFailed {
		return job.Error
	}
	return f.FailedReason
}

// afterUpdate runs commands, which are some of followUps, and returns those that are left
// for repairAgain and the next start because they failed. One that worked is not among them:
// a person can have changed since what it did. When again is set, a person can also have
// installed another version, whose commands are not for this hub.
func (s *Service) afterUpdate(ctx context.Context, commands []followUp, again bool) (left []followUp) {
	for _, c := range commands {
		if again && !s.siblingIsOurs(ctx) {
			left = append(left, c)
			continue
		}
		why := s.runSibling(ctx, strings.Fields(c.args)...)
		if ctx.Err() != nil {
			return commands
		}
		if why == "" {
			slog.Info("vecnet-hub: a command after the update is done", "command", "vecnet "+c.args, "result", "ended with exit code 0")
			continue
		}
		slog.Warn("vecnet-hub: a command after the update failed", "command", "vecnet "+c.args, "result", why)
		c.failed = fmt.Sprintf("after the update to %s, vecnet %s %s. The hub tries again every %.0f minutes, and this message goes when that works. To do it now, run: %s. To clear this message at once after that: systemctl --user restart %s",
			s.o.Version, c.args, why, repairAgain.Minutes(), c.byHand, filepath.Base(s.o.Paths.Unit))
		left = append(left, c)
	}
	if len(left) == 0 {
		s.changeUpdates(func(f *localapi.UpdateFile) { f.RepairedVersion = s.o.Version })
	}
	s.updates.mu.Lock()
	defer s.updates.mu.Unlock()
	s.updates.repair = left
	return left
}

// siblingIsOurs reports whether the vecnet beside this hub has the hub's version.
func (s *Service) siblingIsOurs(ctx context.Context) bool {
	out, _ := s.askSibling(ctx, "--version")
	return strings.TrimSpace(string(out)) == "vecnet "+s.o.Version
}

// runSibling runs the vecnet beside this hub. It returns how that failed, without what
// the program printed, which can be private.
func (s *Service) runSibling(ctx context.Context, args ...string) (failed string) {
	_, failed = s.askSibling(ctx, args...)
	return failed
}

// askSibling is runSibling for a command whose output the hub needs. out is nil when it failed.
func (s *Service) askSibling(ctx context.Context, args ...string) (out []byte, failed string) {
	ctx, cancel := context.WithTimeout(ctx, siblingTime)
	defer cancel()
	run := s.o.Run
	if run == nil {
		run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return selfupdate.ExecRunner(ctx, name, args, siblingEnv(s.o.Paths.Home))
		}
	}
	out, err := run(ctx, s.o.Sibling, args...)
	var exit *exec.ExitError
	switch {
	case err == nil:
		return out, ""
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return nil, fmt.Sprintf("did not end within %.0f minutes", siblingTime.Minutes())
	case errors.As(err, &exit) && exit.ExitCode() >= 0:
		return nil, fmt.Sprintf("ended with exit code %d", exit.ExitCode())
	}
	return nil, "could not be run to its end"
}

// siblingEnv has no VECNET_NODE, so each service keeps the Node that it has.
func siblingEnv(home string) []string {
	env := []string{"HOME=" + home, "VECNET_LOCAL_MAINTENANCE=0"}
	for _, name := range []string{
		"PATH", "USER", "LOGNAME", "LANG", "LC_ALL", "TMPDIR", "DBUS_SESSION_BUS_ADDRESS",
		"XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME",
	} {
		if v := os.Getenv(name); v != "" {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// updateStatus describes the updates from local.toml's parsed config.
func (s *Service) updateStatus(c localconfig.Config) (u localapi.StatusUpdates) {
	s.updates.mu.Lock()
	f, repair := s.updates.file, s.updates.repair
	s.updates.mu.Unlock()
	job, cannot := s.o.Update.Status().Job, s.o.Update.Unavailable()
	u = localapi.StatusUpdates{Auto: c.UpdatesAuto, FailedVersion: f.FailedVersion, FailedReason: failedReason(f, job)}
	if s.o.Update != nil {
		if latest, at := s.o.Update.Checker.Latest(); latest != "" {
			u.Latest, u.CheckedAt = latest, envelope.FormatTime(at)
		}
	}

	var why []string
	u.State = "current"
	add := func(text string, failed bool) {
		if why = append(why, text); failed && u.State == "current" {
			u.State = "failed"
		}
	}
	switch {
	case job == nil:
		if f.FailedVersion != "" {
			add(f.FailedReason, true)
		}
	case job.State == selfupdate.StateFailed:
		add(job.Error, true)
	case job.State == selfupdate.StateInstalled: // updates were turned off before the restart
		add(job.Version+" is installed and starts with the next restart of the hub", false)
	default:
		u.State = "installing"
	}
	for _, c := range repair {
		add(c.failed, true)
	}
	for _, p := range s.updateProblems() {
		if u.Auto {
			p.text += p.again
		}
		add(p.text, p.failed)
	}
	switch {
	case u.State == "installing": // also when updates were turned off since: npm is not stopped
	case !u.Auto:
		u.State = "off"
	case cannot != "":
		u.State, why = "unavailable", slices.Insert(why, 0, cannot)
	}
	u.Reason = strings.Join(why, "; ")
	return u
}

// updateProblem is something that keeps the hub from updating itself for now. again
// says when the hub tries again, which it does only while updates are on.
type updateProblem struct {
	text, again string
	failed      bool // a person has to look at it
}

// updateProblems are those of the last look at the installed package and of the last
// check of the release.
func (s *Service) updateProblems() (all []updateProblem) {
	if s.o.Update == nil {
		return nil
	}
	if why, broken := s.o.Update.LastLook(); why != "" {
		all = append(all, updateProblem{why, ". The hub looks again every 10 minutes", broken})
	}
	if since, err := s.o.Update.Checker.Failing(); err != nil {
		good := s.started
		if latest, at := s.o.Update.Checker.Latest(); latest != "" {
			good = at
		}
		all = append(all, updateProblem{
			"npm could not be asked for the latest release since " + envelope.FormatTime(since) + " (" + err.Error() + ")",
			". The hub tries again every 6 hours", s.o.Hub.Now().Sub(good) >= maxUnchecked,
		})
	}
	return all
}
