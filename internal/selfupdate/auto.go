package selfupdate

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// autoPoll is how soon RunAuto notices that updates were turned on or off.
	autoPoll = 2 * time.Second
	// rollbackTimeout, for going back and for the check after npm, is apart from
	// InstallTimeout, which npm may have used up.
	rollbackTimeout = 5 * time.Minute
	// checkGrace is how long a hub that stops goes on checking files, so that it can
	// still rename a whole package back. undo and renameBack take it once each, so
	// systemd's stop limit has to leave room for both.
	checkGrace = 10 * time.Second
	// retryPause follows the first failed try to go back. It doubles with each further
	// one, and from the sixth on it is maxRetryPause.
	retryPause    = 10 * time.Minute
	maxRetryPause = 6 * time.Hour
)

// AutoOptions is what RunAuto asks and tells its hub.
type AutoOptions struct {
	Enabled   func() bool   // updates.auto, read at every step
	Failed    func() string // the version that failed last, "" for none
	SetFailed func(version, reason string)
	Starting  func(version string) // told right before the hub restarts into version; may be nil
	Every     time.Duration        // looks at the installed package; 0 means 10 minutes
	// Between is called every 2 s while no update runs, also while Enabled is false. An
	// update waits until it returns. It may be nil.
	Between func(ctx context.Context)
}

// RunAuto keeps the hub on the current release until ctx ends or the hub
// restarts: it starts a newer package that it finds installed, and installs a
// newer release from npm. A version that failed is skipped until a newer one
// appears, and going back from it is tried again until it works. A hub that rolls back
// runs Detect again before each check while it has found no installation. While Enabled
// is false it does nothing but call Between.
func (s *Service) RunAuto(ctx context.Context, o AutoOptions) {
	if s == nil || !s.Checker.Enabled() {
		return
	}
	s.mu.Lock()
	s.auto = o
	s.mu.Unlock()
	every := cmp.Or(o.Every, 10*time.Minute)
	var look, check time.Time // when each is due
	logged := ""
	for wait := s.Checker.firstDelay(); ; wait = autoPoll {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			s.lastRename(ctx)
			return
		case <-t.C:
		}
		if o.Between != nil {
			if o.Between(ctx); ctx.Err() != nil {
				continue
			}
		}
		if now := time.Now(); o.Enabled() && (!now.Before(look) || s.dueRetry(now) != nil) {
			look = now.Add(every)
			restarting, err := s.RestartIfNewer(ctx)
			if restarting {
				return
			}
			s.mu.Lock()
			s.looked = err
			s.mu.Unlock()
			if err != nil && err.Error() != logged {
				logged = err.Error()
				s.Log.Warn("vecnet-hub: not restarting into the installed package", "err", logged)
			}
			s.retryRollback(ctx)
		}
		if o.Enabled() && !time.Now().Before(check) {
			if s.Rollback && s.found() == nil {
				s.detect(ctx) // what was in the way at the start can be gone
				if !o.Enabled() {
					continue // npm can have taken a while
				}
			}
			check = time.Now().Add(s.Checker.next())
			if s.autoUpdate(ctx, o) {
				return
			}
		}
	}
}

// autoUpdate asks npm once and installs a newer release.
func (s *Service) autoUpdate(ctx context.Context, o AutoOptions) (restarting bool) {
	latest, err := s.Checker.Check(ctx)
	if err != nil {
		s.Log.Debug("vecnet-hub: update check failed", "err", err.Error())
		return false
	}
	failed := s.lastFailed()
	if !Newer(latest, s.Checker.Current) || failed != "" && !Newer(latest, failed) || !o.Enabled() {
		return false
	}
	// Without a cooldown: npm is asked only every few hours.
	if _, _, err := s.begin(latest, 0); err != nil {
		s.Log.Debug("vecnet-hub: automatic update not started", "version", latest, "err", err.Error())
		return false
	}
	s.run(ctx, latest)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.job.State == StateRestarting
}

// RestartIfNewer checks the package on disk at the root that Detect found and
// restarts into it when it is newer than the running hub and not the version that
// failed last.
func (s *Service) RestartIfNewer(ctx context.Context) (restarting bool, err error) {
	if s == nil || s.Restart == nil {
		return false, nil
	}
	inst := s.found()
	if inst == nil {
		return false, nil
	}
	unlock, busy := s.lock(inst)
	if busy {
		return false, errors.New("another vecnet hub is updating the installed package")
	}
	defer unlock()
	version, err := s.version(inst)
	if err != nil {
		return false, &packageError{"", err}
	}
	if !Newer(version, s.Checker.Current) || version == s.lastFailed() {
		return false, nil
	}
	if err := s.verify(ctx, inst, version); err != nil {
		return false, &packageError{version, err}
	}
	if !s.enabled() {
		return false, nil
	}
	if s.Rollback {
		// The npm that installed it can have been killed before it was done. The old
		// package that it left beside stays: it can be the only whole one of its version.
		if _, err := s.commandsBack(inst); err != nil {
			return false, &packageError{version, err}
		}
	}
	s.Log.Info("vecnet-hub: a newer version is installed; restarting", "version", version)
	s.restartInto(version)
	return true, nil
}

// restartInto tells the Starting that RunAuto was given, and asks for the restart.
func (s *Service) restartInto(version string) {
	s.mu.Lock()
	starting := s.auto.Starting
	s.mu.Unlock()
	if starting != nil {
		starting(version)
	}
	s.Restart()
}

// packageError is why RestartIfNewer does not start the installed package. version is
// "" when that is not known.
type packageError struct {
	version string
	err     error
}

func (e *packageError) Error() string { return e.err.Error() }

// LastLook says for a status what was wrong with the installed package when RunAuto
// looked last, "" for nothing. broken means that it cannot be started, and not only
// that this is not known.
func (s *Service) LastLook() (why string, broken bool) {
	s.mu.Lock()
	err := s.looked
	s.mu.Unlock()
	var p *packageError
	switch {
	case err == nil:
		return "", false
	case !errors.As(err, &p):
		return err.Error(), false
	case notKnown(p.err):
		return "the installed package could not be checked", false
	case p.version == "":
		return "the installed package is damaged: " + brief(p.Error()) + ". Reinstall with: " + reinstall(s.Checker.Current), true
	}
	return "vecnet " + p.version + " is installed, but the hub cannot start it: " + brief(p.Error()) +
		". Reinstall it with: " + reinstall(p.version) + ". To go back to the version that runs: " + reinstall(s.Checker.Current), true
}

// found is the installation Detect found, nil when there is none.
func (s *Service) found() *Install {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inst
}

// enabled asks the Enabled that RunAuto was given, and is true without one.
func (s *Service) enabled() bool {
	s.mu.Lock()
	enabled := s.auto.Enabled
	s.mu.Unlock()
	return enabled == nil || enabled()
}

// lastFailed is the version that failed last, "" for none.
func (s *Service) lastFailed() string {
	s.mu.Lock()
	failed := s.auto.Failed
	s.mu.Unlock()
	if failed == nil {
		return ""
	}
	return failed()
}

// lock keeps other hubs from updating the same npm prefix until unlock runs.
func (s *Service) lock(inst *Install) (unlock func(), busy bool) {
	if s.Sys.LockDir == nil {
		return func() {}, false
	}
	unlock, busy, err := s.Sys.LockDir(path.Dir(inst.Root))
	if err != nil {
		// Some file systems have no locks. Updates worked there without one.
		s.Log.Warn("vecnet-hub: could not lock the npm prefix", "err", err.Error())
		return func() {}, false
	}
	return unlock, busy
}

// recheck is Redetect for a hub that rolls back. It starts from the path found
// at startup, because the running program's own path is gone once npm has
// replaced the package.
func (s *Service) recheck(ctx context.Context) (*Install, string) {
	versions, err := s.replaceable(ctx, s.found())
	if err != nil {
		return nil, err.Error()
	}
	inst, reason := detect(ctx, s.Sys, s.found().Exe, true, versions...)
	if inst != nil {
		s.mu.Lock()
		s.inst = inst
		s.mu.Unlock()
	}
	return inst, reason
}

// replaceable lists the versions on disk that an update may replace: ours, and what
// an npm that was killed left of any other. A person installed the rest.
func (s *Service) replaceable(ctx context.Context, inst *Install) ([]string, error) {
	versions := s.ours()
	byHand, err := s.byHand(ctx, inst, versions)
	if v := s.onDisk(inst); v != "" && !byHand {
		versions = append(versions, v)
	}
	return versions, err
}

// ours lists the versions that this hub itself leaves on disk: the running one, and
// the one that failed last, which stays there when a rollback fails.
func (s *Service) ours() []string {
	versions := []string{s.Checker.Current}
	if v := s.lastFailed(); Newer(v, s.Checker.Current) {
		versions = append(versions, v)
	}
	return versions
}

// byHand reports whether a person installed what is at inst: a whole package of a
// version that is not in ours. An error says why that is not known.
func (s *Service) byHand(ctx context.Context, inst *Install, ours []string) (bool, error) {
	v, err := s.version(inst)
	if err == nil {
		if slices.Contains(ours, v) {
			return false, nil
		}
		err = s.whole(ctx, inst, v)
	}
	if notKnown(err) {
		return false, err
	}
	return err == nil, nil
}

// whole checks that inst holds version, and in a hub that rolls back that no file of
// it is missing or damaged. It has a third answer, see notKnown: nothing may be
// deleted, replaced, started or blamed because of that one.
func (s *Service) whole(ctx context.Context, inst *Install, version string) error {
	if err := VerifyInstalled(s.Sys, inst, version); err != nil || !s.Rollback {
		return err
	}
	return verifyFiles(ctx, s.Sys, inst.Root, version)
}

// verify checks that inst holds the whole version and that it runs.
func (s *Service) verify(ctx context.Context, inst *Install, version string) error {
	if err := s.whole(ctx, inst, version); err != nil {
		return err
	}
	return s.runs(ctx, inst, version)
}

// runs is SelfCheck. In a hub that rolls back it is not known either if version runs
// when ctx ended first, and one that was too slow gets a second try: the machine can
// have been busy.
func (s *Service) runs(ctx context.Context, inst *Install, version string) error {
	err := SelfCheck(ctx, s.Sys, inst, version)
	if errors.As(err, new(tooSlow)) && ctx.Err() == nil && s.Rollback {
		err = SelfCheck(ctx, s.Sys, inst, version)
	}
	if err != nil && ctx.Err() != nil && s.Rollback {
		return unfinished(ctx)
	}
	return err
}

// outlive returns a context for checks of files, which ends checkGrace after ctx.
func outlive(ctx context.Context) (context.Context, context.CancelFunc) {
	longer, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(checkGrace, cancel) })
	return longer, func() { stop(); cancel() }
}

// version reads which version the package at inst has. The error can mean that this is
// not known.
func (s *Service) version(inst *Install) (string, error) {
	v, err := packageVersion(s.Sys.ReadFile, inst.Root)
	if err != nil {
		return "", failedRead("package.json", "installed package.json is unreadable", err)
	}
	return v, nil
}

// onDisk is version, "" for none and when that is not known.
func (s *Service) onDisk(inst *Install) string {
	v, _ := s.version(inst)
	return v
}

// repair puts the running version back at the root if an earlier npm was killed and
// left it beside. It returns the version that is at the root then, "" for none, or an
// error when that is not known. hub is the hub's own context.
func (s *Service) repair(ctx, hub context.Context, inst *Install) (string, error) {
	if byHand, err := s.byHand(ctx, inst, s.ours()); !byHand && err == nil {
		s.renameBack(hub, inst, s.Checker.Current)
	}
	v, err := s.version(inst)
	if notKnown(err) {
		return "", err
	}
	return v, nil
}

// turnedOff is why a job or a try to go back ended early.
const turnedOff = "automatic updates were turned off"

// changed says why an update must not install after all, "" if it may. Its downloads
// can take minutes. before is the version that was at the root.
func (s *Service) changed(ctx context.Context, inst *Install, before string) string {
	if !s.enabled() {
		return turnedOff
	}
	v, err := s.version(inst)
	byHand := false
	if !notKnown(err) {
		byHand, err = s.byHand(ctx, inst, s.ours())
	}
	if err != nil {
		return err.Error()
	}
	if byHand || v != before {
		return "the installed package changed during the download"
	}
	return ""
}

// failedUpdate is an update that a hub which rolls back has to undo.
type failedUpdate struct {
	job     *Job
	version string
	what    string   // failed; "" if npm did not, and what it installed could not be checked
	before  string   // the version at the root before npm ran
	ours    []string // versions at the root that may be replaced
	// npmFailed: npm itself failed, so someone else can have installed version.
	npmFailed bool
	again     bool      // this is a later try, not the job
	open      bool      // it is not known yet if version is to blame
	until     time.Time // the limit of a later try
}

// goBack ends a failed update to version in a hub that rolls back, and does nothing
// in any other. err says what failed, npmFailed that it was npm itself. before is
// the version that was at the root, and ctx the hub's own.
func (s *Service) goBack(ctx context.Context, inst *Install, version, before string, err error, npmFailed bool) bool {
	if !s.Rollback {
		return false
	}
	stopping := ctx.Err() != nil
	current := s.Checker.Current
	s.mu.Lock()
	f := &failedUpdate{job: s.job, version: version, before: before, ours: []string{current, version}, npmFailed: npmFailed}
	s.mu.Unlock()
	if slices.Contains(s.ours(), before) {
		f.ours = append(f.ours, before)
	}
	if notKnown(err) {
		s.fail(s.leave(ctx, f, err)) // asking again at once would hold the lock for longer
		return true
	}
	f.what = err.Error()
	msg, onDisk, left := s.undo(ctx, inst, f)
	// Neither a stop nor what another npm left tells anything about the version.
	if !left && !stopping && slices.Contains([]string{"", current, before, version}, onDisk) {
		s.blame(f, onDisk, msg)
	}
	s.fail(msg)
	return true
}

// blame reports the version of f as failed. onDisk was at the root before undo.
func (s *Service) blame(f *failedUpdate, onDisk, reason string) {
	// An npm that fails and changes nothing, say without a network, tells nothing
	// about the version. It is then tried again.
	if f.npmFailed && onDisk == f.before {
		return
	}
	s.mu.Lock()
	setFailed := s.auto.SetFailed
	s.mu.Unlock()
	if setFailed != nil {
		setFailed(f.version, reason)
	}
}

// undo puts the running version back after f. It leaves what is at the root there if
// someone installed another version meanwhile, or if that is not known. It returns
// the text for the job, and the version that it found at the root.
func (s *Service) undo(ctx context.Context, inst *Install, f *failedUpdate) (msg, onDisk string, left bool) {
	current := s.Checker.Current
	s.setPending(f) // for rollback, and for a later try if this one fails
	onDisk, err := s.version(inst)
	if notKnown(err) {
		return s.leave(ctx, f, err), "", true
	}
	files, cancel := outlive(ctx)
	defer cancel()
	keep, err := s.recovered(ctx, files, inst, f, onDisk)
	if f.what == "" && err != nil && !notKnown(err) && onDisk == f.version {
		f.what = err.Error()
	}
	what, keeps := f.failed(), "; the hub keeps running "+current
	if !keep && !notKnown(err) {
		keep, err = s.byHand(files, inst, f.ours)
	}
	if !keep && err == nil {
		err = s.whole(files, inst, current)
	}
	switch {
	case keep:
	case notKnown(err):
		return s.leave(ctx, f, err), onDisk, true
	case err != nil:
		err = s.rollback(ctx, current)
		keep = errors.Is(err, errByHand)
	case !f.again:
		return s.settled(ctx, inst, what, keeps), onDisk, false
	default:
		// The npm of an earlier try can have been killed before it was done.
		s.commandsBack(inst)
		s.clearLeftovers(files, inst, current)
		if err = s.runs(ctx, inst, current); err != nil {
			// npm would only install the same files again.
			err = &advised{err.Error(), ". Reinstall with: " + reinstall(current)}
		}
	}
	if keep {
		s.setPending(nil)
		onDisk = cmp.Or(s.onDisk(inst), "another version")
		s.Log.Info("vecnet-hub: not rolled back over a version installed meanwhile", "version", onDisk)
		return fitted(what, keeps+". The installed package is now "+onDisk+", which was left as it is", "", ""), onDisk, true
	}
	if ctx.Err() != nil && s.whole(files, inst, current) == nil {
		err = nil // a stop ends the self-check of a good version too
	}
	if err != nil {
		s.Log.Warn("vecnet-hub: rollback failed", "version", current, "err", err.Error())
		s.tryLater()
		why := &advised{err.Error(), ""}
		errors.As(err, &why)
		return fitted(what, keeps+", but its next start may fail: ", why.why, why.advice), onDisk, false
	}
	s.Log.Info("vecnet-hub: rolled back", "version", current, "failed", f.version)
	return s.settled(ctx, inst, what, keeps+", which is installed again"), onDisk, false
}

// settled ends the tries to go back when the running version is whole at the root, and
// brings its commands back. It returns the text for the job, with the commands that are
// missing.
func (s *Service) settled(ctx context.Context, inst *Install, what, then string) string {
	missing, err := s.commandsBack(inst)
	if err != nil && ctx.Err() == nil {
		s.tryLater() // for the commands
	} else {
		s.setPending(nil)
	}
	if len(missing) == 0 {
		return fitted(what, then, "", "")
	}
	word := "command "
	if len(missing) > 1 {
		word = "commands "
	}
	return fitted(what, then+", but without its "+word+strings.Join(missing, " and ")+". Reinstall with: "+reinstall(s.Checker.Current), "", "")
}

// failed is the start of the job's text.
func (f *failedUpdate) failed() string { return cmp.Or(f.what, "npm installed "+f.version) }

// advised is an error that ends with what to do.
type advised struct{ why, advice string }

func (e *advised) Error() string { return e.why + e.advice }

// maxText is how many characters of a job's error the web UI shows.
const maxText = 300

// fitted joins the text for a job from what failed, why the hub cannot go back, and the
// fixed parts after each. Only the two reasons are shortened when it is too long: what
// to do is at its end.
func fitted(what, then, why, advice string) string {
	room := maxText - utf8.RuneCountInString(then+advice)
	if utf8.RuneCountInString(what+why) > room {
		what, why = brief(what), brief(why)
	}
	what = cut(what, max(room-utf8.RuneCountInString(why), room/2))
	return what + then + cut(why, room-utf8.RuneCountInString(what)) + advice
}

var folders = regexp.MustCompile(`[^ ]*/`)

// brief leaves out of a reason what the program wrote, and the folders of a file.
func brief(reason string) string {
	reason, _, _ = strings.Cut(reason, " (stderr: ")
	return folders.ReplaceAllString(reason, "")
}

func cut(text string, n int) string {
	if utf8.RuneCountInString(text) <= n {
		return text
	}
	return string([]rune(text)[:max(n-1, 0)]) + "…"
}

// leave ends a try to undo f because err, from a check, is not known: nothing is
// touched, and a later try asks again. It returns the text for the job.
func (s *Service) leave(ctx context.Context, f *failedUpdate, err error) string {
	s.Log.Warn("vecnet-hub: not rolled back: the installed package could not be checked", "err", err.Error())
	f.open = f.open || !f.again
	s.setPending(f)
	s.tryLater()
	left := ", so the installed package was left as it is"
	if ctx.Err() == nil {
		left += " and is checked again later"
	}
	return fitted(f.failed(), "; the hub keeps running "+s.Checker.Current+", but ", err.Error(),
		left+". If the hub no longer starts, reinstall with: "+reinstall(s.Checker.Current))
}

// recovered reports whether v, the version at the root, is one that f may replace, and
// is whole and runs after all. err says what is wrong with it, or that this is not known.
func (s *Service) recovered(ctx, files context.Context, inst *Install, f *failedUpdate, v string) (ok bool, err error) {
	old, unread := s.retired(path.Dir(inst.Root), PackageName)
	switch {
	case v == f.version && f.what == "":
	case unread != nil:
		return false, unread
	case len(old) > 0:
		return false, nil // a killed npm leaves a whole package too, but beside the old one
	case v == f.version && f.npmFailed:
		// Someone else's npm can have installed it while this one failed.
	case f.again && Newer(v, s.Checker.Current) && slices.Contains(f.ours, v):
		// Or since then, also the version of an earlier update.
	default:
		return false, nil
	}
	if err = s.whole(files, inst, v); err == nil {
		err = s.runs(ctx, inst, v)
	}
	return err == nil, err
}

// setPending keeps f for a later try. nil ends the series of them.
func (s *Service) setPending(f *failedUpdate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = f
	if f == nil {
		s.failures = 0
	}
}

// tryLater sets the time of the next try after one that failed.
func (s *Service) tryLater() {
	s.mu.Lock()
	defer s.mu.Unlock()
	pause := maxRetryPause
	if s.failures < 5 {
		pause = retryPause << s.failures
	}
	s.failures++
	s.nextTry = time.Now().Add(pause)
}

// dueRetry is the update to undo now, nil for none.
func (s *Service) dueRetry(now time.Time) *failedUpdate {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Before(s.nextTry) {
		return nil
	}
	return s.pending
}

// retryRollback tries once more to undo the update whose rollback failed last, say
// because the disk was full, when that is due.
func (s *Service) retryRollback(ctx context.Context) {
	now, inst := time.Now(), s.found()
	if s.dueRetry(now) == nil {
		return
	}
	unlock, busy := s.lock(inst)
	if busy {
		s.mu.Lock()
		s.nextTry = time.Now().Add(retryPause) // without counting this as a try
		s.mu.Unlock()
		return
	}
	defer unlock()
	f := s.dueRetry(now) // whoever had the lock can have dealt with it
	if f == nil {
		return
	}
	f.until = now.Add(rollbackTimeout)
	if old, _ := s.retired(path.Dir(inst.Root), PackageName); !s.cached && len(old) > 0 && s.enabled() {
		// Only then may a leftover that is in npm's way be deleted.
		dctx, cancel := context.WithDeadline(ctx, f.until)
		s.cached = s.download(dctx, inst, s.Checker.Current)
		cancel()
	}
	if !s.enabled() {
		return
	}
	f.again = true
	msg, onDisk, left := s.undo(ctx, inst, f)
	if !left {
		// Anything else at the root is there because someone else ran npm.
		if f.open && onDisk == f.version {
			s.blame(f, onDisk, msg)
		}
		f.open = false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job == f.job { // not that of a later update, which installed nothing
		s.job.Error = msg
	}
}

// lastRename is for a hub that stops between two tries to go back, when the root could
// not start: it renames a copy of the running version back. That needs no npm, so it
// happens also when updates are off by now.
func (s *Service) lastRename(ctx context.Context) {
	s.mu.Lock()
	due := s.pending != nil && !s.renamed
	s.mu.Unlock()
	inst := s.found()
	if !due || !s.unusable(inst) {
		return
	}
	unlock, busy := s.lock(inst)
	if busy {
		return
	}
	defer unlock()
	s.renameBack(ctx, inst, s.Checker.Current)
}

// errByHand ends a rollback during which someone installed another version.
var errByHand = errors.New("another version was installed meanwhile")

// rollback puts version back after a failed update and checks it again. When hub,
// the hub's own context, has ended, there is time for a rename but not for npm.
// undo calls it for the pending update, which needs Rollback set.
func (s *Service) rollback(hub context.Context, version string) error {
	s.mu.Lock()
	f, inst := cmp.Or(s.pending, &failedUpdate{}), s.inst // without one, npm replaces nothing whole
	s.mu.Unlock()
	until := f.until
	if !f.again {
		until = time.Now().Add(rollbackTimeout)
	}
	ctx, cancel := context.WithDeadline(hub, until)
	defer cancel()
	back, unsure := s.renameBack(hub, inst, version)
	var kept []string
	failed := func(what string) error {
		left := strings.Join(kept, "")
		if len(kept) > 1 {
			left = ".vecnet-*"
		}
		if len(kept) > 0 && unsure != nil {
			return &advised{unsure.Error(), ". " + left + " in the folder `npm root -g` prints may be whole" +
				", so it stays. The hub tries again later. If that fails, delete it and run: " + reinstall(version)}
		}
		if len(kept) > 0 {
			return &advised{what, ". " + left + " in the folder `npm root -g` prints can be what is left of " + version +
				", so it was not deleted. Once npm can download again, delete it and run: " + reinstall(version)}
		}
		return &advised{what, ". Reinstall with: " + reinstall(version) + ifNotEmpty}
	}
	unknown := func(err error) error {
		return &advised{err.Error(), ", so the installed package was left as it is. The hub tries again later. Reinstall with: " + reinstall(version)}
	}
	// check is verify, done when that was the end of it.
	check := func() (done bool, err error) {
		if err = s.verify(ctx, inst, version); err == nil {
			s.clearLeftovers(ctx, inst, version)
			return true, nil
		}
		if notKnown(err) && hub.Err() == nil {
			return true, unknown(err)
		}
		return false, err
	}
	if done, err := check(); done {
		return err
	}
	if hub.Err() != nil {
		switch {
		case back && unsure == nil:
			return nil
		case back:
			return failed(version + " was put back without a full check")
		}
		return failed(version + " could not be put back")
	}
	kept, err := s.clearLeftovers(ctx, inst, version)
	if err != nil {
		return unknown(err)
	}
	// The self-check and the look at the leftovers can have taken a while.
	byHand, err := s.byHand(ctx, inst, f.ours)
	switch {
	case byHand:
		return errByHand
	case err != nil && hub.Err() == nil:
		return unknown(err)
	case err != nil || len(kept) > 0 && !s.empty(inst.Root): // npm would stop with ENOTEMPTY
		return failed(version + " could not be put back")
	case f.again && !s.enabled():
		return &advised{turnedOff, ". Reinstall with: " + reinstall(version)}
	}
	if out, err := s.npm(ctx, s.installer(), inst, installArgs(inst, version, "--prefer-offline")); err != nil {
		s.Log.Warn("vecnet-hub: npm install failed", "version", version, "err", err.Error(), "output", tail(out, 4096))
		return failed("npm could not install " + version + " again")
	}
	done, err := check()
	if !done {
		err = failed(err.Error())
	}
	return err
}

// aside is inst with the package that npm moved to name, in the same folder.
func aside(inst *Install, name string) *Install {
	old := *inst
	old.Root = path.Join(path.Dir(inst.Root), name)
	old.Exe = old.Root + strings.TrimPrefix(inst.Exe, inst.Root)
	return &old
}

// renameBack undoes the renames of an npm that was killed, if version is not whole
// at the root but is beside it. That needs no network and no space on the disk. back
// says that version is at the root now, and unsure what could not be checked. hub is
// the hub's own context.
func (s *Service) renameBack(hub context.Context, inst *Install, version string) (back bool, unsure error) {
	ctx, cancel := outlive(hub)
	defer cancel()
	if hub.Err() != nil {
		s.mu.Lock()
		s.renamed = true
		s.mu.Unlock()
	}
	if err := s.whole(ctx, inst, version); err == nil || notKnown(err) {
		return err == nil, err
	}
	names, err := s.retired(path.Dir(inst.Root), PackageName)
	if err != nil {
		return false, err
	}
	for _, name := range names {
		old := aside(inst, name)
		if err := s.whole(ctx, old, version); notKnown(err) {
			unsure = err
			// A hub that stops cannot look again, and a root that cannot start is no loss.
			if hub.Err() == nil || VerifyInstalled(s.Sys, old, version) != nil || !s.unusable(inst) {
				continue
			}
		} else if err != nil {
			continue
		} else {
			unsure = nil
		}
		// A rename needs what npm wrote of the new package gone.
		if err := errors.Join(s.Sys.RemoveAll(inst.Root), s.Sys.Rename(old.Root, inst.Root)); err != nil {
			s.Log.Warn("vecnet-hub: could not rename the previous package back", "err", err.Error())
			return false, unsure
		}
		s.commandsBack(inst)
		return true, unsure
	}
	return false, unsure
}

// commandsBack renames the package's commands back, which npm moves aside in the same
// way, and returns those that are missing after that. An error says why it is not known
// if one of them can be renamed.
func (s *Service) commandsBack(inst *Install) (missing []string, err error) {
	bin := path.Join(inst.Prefix, "bin")
	for _, command := range []string{"vecnet", "vecnet-hub"} {
		to := path.Join(bin, command)
		gone := func() bool { _, err := s.Sys.Stat(to); return errors.Is(err, fs.ErrNotExist) }
		if !gone() {
			continue
		}
		links, unread := s.retired(bin, command)
		err = cmp.Or(err, unread)
		for _, link := range links {
			if !gone() {
				break
			}
			if err := s.Sys.Rename(path.Join(bin, link), to); err != nil {
				s.Log.Warn("vecnet-hub: could not rename a command back", "command", command, "err", err.Error())
			}
		}
		if gone() {
			missing = append(missing, command)
		}
	}
	return missing, err
}

// unusable reports whether what is at inst cannot start, whatever its version.
func (s *Service) unusable(inst *Install) bool {
	v, err := s.version(inst)
	if err == nil {
		err = VerifyInstalled(s.Sys, inst, v)
	}
	return err != nil && !notKnown(err)
}

// clearLeftovers deletes the old packages that interrupted npm runs left behind,
// because npm fails while one is there. While version is not installed it keeps, and
// returns, a copy of it that is or may be whole, and every leftover if npm's cache
// lacks version. An error says why it is not known if there are any.
func (s *Service) clearLeftovers(ctx context.Context, inst *Install, version string) (kept []string, err error) {
	names, err := s.retired(path.Dir(inst.Root), PackageName)
	if len(names) == 0 {
		return nil, err
	}
	installed := s.whole(ctx, inst, version) == nil
	damaged := func(old *Install) bool {
		err := s.whole(ctx, old, version)
		return err != nil && !notKnown(err)
	}
	for _, name := range names {
		old := aside(inst, name)
		if !installed && (!s.cached || !damaged(old)) {
			kept = append(kept, name)
			continue
		}
		if err := s.Sys.RemoveAll(old.Root); err != nil {
			s.Log.Warn("vecnet-hub: could not delete what an earlier npm left behind", "name", name, "err", err.Error())
		}
	}
	return kept, nil
}

// retired lists what npm moved aside in dir while it replaced name: npm calls it
// .<name>-<hash>, with a hash of letters and digits. An error means that this is not
// known; a dir that is missing has nothing in it.
func (s *Service) retired(dir, name string) ([]string, error) {
	names, err := s.Sys.ReadDir(dir)
	if err != nil {
		s.Log.Warn("vecnet-hub: could not look for what an earlier npm left behind", "err", err.Error())
		if err = failedRead("the folder "+path.Base(dir), "", err); notKnown(err) {
			return nil, err
		}
		return nil, nil
	}
	return slices.DeleteFunc(names, func(n string) bool {
		hash, ok := strings.CutPrefix(n, "."+name+"-")
		return !ok || hash == "" || strings.Contains(hash, "-")
	}), nil
}

// empty reports whether dir is missing or has nothing in it.
func (s *Service) empty(dir string) bool {
	names, err := s.Sys.ReadDir(dir)
	return errors.Is(err, fs.ErrNotExist) || err == nil && len(names) == 0
}
