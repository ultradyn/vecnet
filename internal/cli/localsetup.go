package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/XertroV/vecnet/internal/localruntime"
	"github.com/XertroV/vecnet/internal/platform"
)

type localEnrollment struct {
	IntentID  string    `json:"intent_id,omitempty"`
	Hub       string    `json:"hub,omitempty"`
	Caller    string    `json:"caller,omitempty"`
	Config    string    `json:"config"`
	Profile   string    `json:"profile"`
	As        string    `json:"as,omitempty"`
	Directory string    `json:"directory"`
	ThreadID  string    `json:"thread_id"`
	CodexHome string    `json:"codex_home"`
	State     string    `json:"state"`
	Reason    string    `json:"reason,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}
type localSetupResult struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

func (a *app) localEnrollments() ([]localEnrollment, error) {
	raw, err := a.readLocalState("enrollments.json")
	if errors.Is(err, os.ErrNotExist) {
		return []localEnrollment{}, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		Version     int               `json:"version"`
		Enrollments []localEnrollment `json:"enrollments"`
	}
	if _, err := parseJSONNode(raw); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &doc); err != nil || doc.Version != 1 {
		return nil, usageErr("invalid local enrollment state")
	}
	for _, r := range doc.Enrollments {
		if !filepath.IsAbs(r.Config) || !filepath.IsAbs(r.Directory) || r.Profile == "" || !codexThreadID.MatchString(r.ThreadID) || !filepath.IsAbs(r.CodexHome) {
			return nil, usageErr("invalid local enrollment target")
		}
	}
	return doc.Enrollments, nil
}
func (a *app) saveLocalEnrollment(r localEnrollment) error {
	unlock, err := a.lockLocalState(a.ctx, "enrollments")
	if err != nil {
		return err
	}
	defer unlock()
	records, err := a.localEnrollments()
	if err != nil {
		return err
	}
	found := false
	for i, old := range records {
		if old.IntentID == r.IntentID && old.Config == r.Config && old.Profile == r.Profile && old.As == r.As && old.ThreadID == r.ThreadID && old.CodexHome == r.CodexHome {
			records[i] = r
			found = true
			break
		}
	}
	if !found {
		records = append(records, r)
	}
	raw, err := json.Marshal(struct {
		Version     int               `json:"version"`
		Enrollments []localEnrollment `json:"enrollments"`
	}{1, records})
	if err != nil {
		return err
	}
	return a.writeLocalState("enrollments.json", raw)
}

// prepareLocalEnrollment records the exact intent before the one-use token is
// redeemed. A crash after saving credentials can therefore resume via repair.
func (a *app) prepareLocalEnrollment(profile string) (*localEnrollment, error) {
	if !isCodexEnvironment(a.getenv) {
		return nil, nil
	}
	thread := a.getenv("CODEX_THREAD_ID")
	if !codexThreadID.MatchString(thread) {
		return nil, errLocalEnrollmentHost
	}
	config, err := configPath(a.getenv)
	if err != nil {
		return nil, err
	}
	config, err = canonicalLocalSetupPath(config)
	if err != nil {
		return nil, err
	}
	project, err := a.observeLocalProject(localSoftwareVersion(), time.Now())
	if err != nil {
		return nil, err
	}
	home := a.getenv("CODEX_HOME")
	if home == "" {
		home = filepath.Join(platform.Home(a.getenv), ".codex")
	}
	home, err = canonicalCodexPath(home)
	if err != nil {
		return nil, usageErr("Codex home is unavailable")
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	r := localEnrollment{IntentID: hex.EncodeToString(id[:]), Config: config, Profile: profile, As: a.as, Directory: project.Root, ThreadID: thread, CodexHome: home, State: "prepared", UpdatedAt: time.Now().UTC()}
	if err := a.saveLocalEnrollment(r); err != nil {
		return nil, err
	}
	return &r, nil
}

// This is a host capability result, not a retryable filesystem failure. No
// target is persisted without an exact identity supplied by the host.
var errLocalEnrollmentHost = errors.New("unsupported automatic setup: host must supply the exact root thread ID in CODEX_THREAD_ID; credentials can be enrolled, but setup requires running enrollment in the intended supported root or explicit vecnet --net PROFILE codex setup --thread UUID --codex-home DIR")

// automaticEnrollment only replays committed intent. It cannot manufacture
// authority for credentials already present under a reused profile name.
func (a *app) automaticEnrollment(profile string) localSetupResult {
	if isCodexEnvironment(a.getenv) && !codexThreadID.MatchString(a.getenv("CODEX_THREAD_ID")) {
		return localSetupResult{State: "unsupported", Reason: errLocalEnrollmentHost.Error()}
	}
	config, err := configPath(a.getenv)
	if err != nil {
		return localSetupResult{State: "pending", Reason: err.Error()}
	}
	config, err = canonicalLocalSetupPath(config)
	if err != nil {
		return localSetupResult{State: "pending", Reason: err.Error()}
	}
	cfg, err := loadConfig(config)
	if err != nil {
		return localSetupResult{State: "pending", Reason: err.Error()}
	}
	records, err := a.localEnrollments()
	if err != nil {
		return localSetupResult{State: "pending", Reason: err.Error()}
	}
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Config == config && records[i].Profile == profile && records[i].As == a.as && records[i].IntentID != "" && records[i].IntentID == cfg.Profiles[profile].EnrollmentIntent {
			return a.reconcileLocalEnrollment(records[i])
		}
	}
	return localSetupResult{State: "pending", Reason: "no saved enrollment intent; use explicit codex setup with the intended exact thread"}
}

// installLocalRuntime is replaced in tests of what the callers below ask for.
var installLocalRuntime = func(ctx context.Context, o localruntime.Options) error {
	if strings.HasSuffix(o.Binary, ".test") || strings.HasSuffix(o.Binary, ".test.exe") {
		return usageErr("delivery runtime unavailable in test executable")
	}
	_, err := localruntime.Ensure(ctx, o)
	return err
}

// ensureLocalRuntime installs this CLI's delivery runtime. An automatic call
// never replaces a build that is not older; it returns *localruntime.KeptError.
func (a *app) ensureLocalRuntime(ctx context.Context, automatic bool) error {
	if a.localRuntime != nil {
		return a.localRuntime(ctx)
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	return installLocalRuntime(ctx, localruntime.Options{Home: platform.Home(a.getenv), Binary: bin, Node: a.getenv("VECNET_NODE"), Version: localSoftwareVersion(), Getenv: a.getenv, Automatic: automatic})
}

// Enrollment needs a running delivery runtime, not this copy's. It returns the
// one that another build keeps, or nil.
func (a *app) ensureEnrollmentRuntime(ctx context.Context) (*localruntime.KeptError, error) {
	err := a.ensureLocalRuntime(ctx, true)
	var kept *localruntime.KeptError
	if errors.As(err, &kept) && kept.Active {
		return kept, nil
	}
	return nil, err
}

// codexNoActiveBinding is reportCodexSetup's reason when no binding for the
// target is in force, for example because it expired.
const codexNoActiveBinding = "no matching active binding; run codex setup"

func (a *app) reconcileLocalEnrollment(r localEnrollment) localSetupResult {
	result := localSetupResult{State: "pending"}
	var kept *localruntime.KeptError
	fail := func(err error) localSetupResult {
		result.Reason = err.Error()
		// `vecnet repair` is the retry that enrollment prints. It cannot renew an
		// expired binding with any CLI, so that reason stays as it is.
		if kept != nil && result.State == "pending" && result.Reason != codexNoActiveBinding {
			installed := kept.Installed.Version
			if installed == "" {
				installed = "no recorded version"
			}
			result.Reason += "; `vecnet repair` with this CLI (" + localSoftwareVersion() + ") would replace the delivery runtime in use (" + installed + "), so retry with the CLI that installed it"
		}
		r.State = result.State
		r.Reason = result.Reason
		r.UpdatedAt = time.Now().UTC()
		if e := a.saveLocalEnrollment(r); e != nil {
			result.State = "pending"
			result.Reason += "; could not save setup progress: " + e.Error()
		}
		return result
	}
	stop := func(state string, err error) localSetupResult { result.State = state; return fail(err) }
	// Runtime activation has its own 30s bound. Leave room afterward for two
	// 10s connector publication cycles and the addressed readiness probes.
	ctx, cancel := context.WithTimeout(a.ctx, time.Minute)
	defer cancel()
	// Serialize credential replacement with everything setup writes. The
	// existing setup path only writes the independent pin and authority stores.
	configUnlock, err := lockPath(ctx, r.Config+".lock")
	if err != nil {
		return fail(err)
	}
	configUnlock = sync.OnceFunc(configUnlock)
	defer configUnlock()
	superseded := usageErr("saved enrollment was not committed or its credential/profile identity was replaced; use explicit addressed setup for the current credentials")
	cfg, err := loadConfig(r.Config)
	if err != nil {
		return fail(err)
	}
	p, ok := cfg.Profiles[r.Profile]
	if !ok || r.IntentID == "" || r.Hub == "" || p.EnrollmentCaller == "" ||
		p.EnrollmentIntent != r.IntentID || p.EnrollmentCredential != hookDigest([]byte(p.Secret)) ||
		normalizeHub(p.Hub) != r.Hub || p.EnrollmentHub != r.Hub || p.PeerID != p.EnrollmentCaller ||
		(r.Caller != "" && r.Caller != p.EnrollmentCaller) || p.Secret == "" {
		return stop("superseded", superseded)
	}
	// The config commit carries the redeemed caller even if interruption preceded
	// the first post-commit progress write. The registry never carries a secret.
	r.Caller = p.EnrollmentCaller
	if err := a.checkCodexEnrollmentOptOut(r.Config, r.Profile, r.As); err != nil {
		if errors.Is(err, errCodexOptOut) {
			return stop("disabled", err)
		}
		return fail(err)
	}
	if st, err := os.Stat(r.Directory); errors.Is(err, os.ErrNotExist) {
		return stop(localEnrollmentUnavailable, usageErr("enrollment project is missing; restore it, then run `vecnet repair` to finish setup of profile "+r.Profile))
	} else if err != nil || !st.IsDir() {
		return fail(usageErr("enrollment project is unavailable"))
	}
	worker := *a
	worker.ctx = ctx
	worker.localEnrollmentRetry = true
	worker.localProjectRoot = r.Directory
	worker.net = r.Profile
	worker.as = r.As
	worker.json = true
	worker.getenv = func(k string) string {
		switch k {
		case "VECNET_CONFIG":
			return r.Config
		case "CODEX_HOME":
			return r.CodexHome
		case "CODEX_THREAD_ID":
			return r.ThreadID
		case "VECNET_PROFILE":
			return r.Profile
		}
		return a.getenv(k)
	}
	if err := worker.useStoredHub(r.Profile, p); err != nil {
		return fail(err)
	}
	caller, err := worker.codexBindCaller(newClient(p.Hub, p.Secret))
	if err != nil {
		return fail(err)
	}
	if caller != r.Caller {
		return stop("superseded", usageErr("saved enrollment caller changed; use explicit addressed setup for the current credentials"))
	}
	var captured bytes.Buffer
	worker.stdout = &captured
	worker.stderr = io.Discard
	// Saved setup is addressed to this original root. It never follows the
	// conversation that happens to run repair, and never passes --renew.
	if kept, err = worker.ensureEnrollmentRuntime(ctx); err != nil {
		return fail(err)
	}
	if err := worker.retireEmptyLegacySources(); err != nil {
		return fail(err)
	}
	settings := filepath.Join(r.Directory, ".codex/hooks.json")
	// Automatic enrollment uses the default personal project layer's guards.
	// Existing tracked files still need a deliberate explicit installer action.
	if err := defaultSettingsRedirect(settings, "the project .codex/hooks.json"); err != nil {
		return fail(err)
	}
	if _, err := worker.hookGit(r.Directory, "--show-toplevel"); err == nil {
		if err := worker.checkCodexUntracked(r.Directory, settings); err != nil {
			return fail(err)
		}
	} else if !hookNotGitRepo(err) {
		return fail(fmt.Errorf("cannot verify project hook target: %w", err))
	}
	if err := worker.cmdCodexSetup([]string{"--thread", r.ThreadID, "--codex-home", r.CodexHome, "--settings", settings}, time.Now); err != nil {
		return fail(err)
	}
	// From here on setup only reads, and other config changes wait only 2s.
	configUnlock()
	warning := worker.temporaryHooksWarning(settings)
	if worker.codexHooksRolledBack(settings) {
		warning = rolledBackHooks(settings)
	}
	if warning != "" {
		a.warn("%s", warning)
	}
	// A reload first publishes the newly launched engine as unverified; its
	// ready status may not be published until the following 10s heartbeat.
	deadline := time.Now().Add(25 * time.Second)
	for {
		captured.Reset()
		if err := worker.reportCodexSetup(r.Profile, r.ThreadID, r.CodexHome, r.Config, time.Now(), ""); err != nil {
			return fail(err)
		}
		var report codexSetupReport
		if err := json.Unmarshal(captured.Bytes(), &report); err != nil {
			return fail(err)
		}
		if report.Delivery == "ready" {
			current, err := loadConfig(r.Config)
			if err != nil {
				return fail(err)
			}
			if current.Profiles[r.Profile].EnrollmentIntent != r.IntentID {
				return stop("superseded", superseded)
			}
			result.State, result.Reason = "ready", warning
			break
		}
		result.Reason = report.Reason
		// Setup never renews an expired binding, so waiting cannot help.
		if report.Delivery == "unsupported" || report.Reason == codexNoActiveBinding {
			return fail(usageErr(report.Reason))
		}
		if time.Now().After(deadline) || !sleepCtx(ctx, 250*time.Millisecond) {
			return fail(usageErr(result.Reason))
		}
	}
	r.State = result.State
	r.Reason = ""
	r.UpdatedAt = time.Now().UTC()
	if err := a.saveLocalEnrollment(r); err != nil {
		return fail(err)
	}
	return result
}

// temporaryHooksWarning says what to do about hooks that a copy that will disappear
// set up: they call that copy, or vecnet by name while there is none on PATH.
func (a *app) temporaryHooksWarning(path string) string {
	why := localTemporary()
	if why == "" {
		return ""
	}
	raw, err := readLocalHooks(path)
	if err != nil {
		return ""
	}
	bin := localBinary()
	owners := codexHookOwners(raw, bin)
	call := func(name string) bool {
		return slices.ContainsFunc(owners, func(o codexHookOwner) bool { return o.binary == name })
	}
	if bin != "vecnet" && call(bin) {
		return "hooks call this executable, which " + strings.TrimPrefix(why, "executable ") + "; run `vecnet repair` with the installed CLI before you delete it"
	}
	if !call("vecnet") || vecnetOnPath(a.getenv("PATH")) {
		return ""
	}
	return "hooks call vecnet from PATH, because the running " + why + ", but PATH has no vecnet, so they cannot run; install it with `npm install -g vecnet`"
}

// retrySavedEnrollments returns setup that waits for a missing directory apart
// from the failures. Only an explicit repair looks for that directory again.
// Setup installs hooks, so a copy that will disappear leaves it to the installed one.
func (a *app) retrySavedEnrollments(automatic bool) ([]localRepairDeferred, error) {
	temporary := localTemporary()
	records, err := a.localEnrollments()
	if err != nil {
		return nil, err
	}
	var failures []error
	var deferred []localRepairDeferred
	for _, r := range records {
		result := localSetupResult{State: r.State, Reason: r.Reason}
		if temporary != "" {
			if !automatic {
				result.Reason = "saved setup was not run, because the running " + temporary + "; run `vecnet repair` with the installed CLI"
			} else if localEnrollmentRetryable(r.State) {
				continue // the report says so, see workForInstalledCopy
			}
		} else if localEnrollmentRetryable(r.State) || r.State == localEnrollmentUnavailable && !automatic {
			result = a.reconcileLocalEnrollment(r)
		}
		if result.State == localEnrollmentUnavailable {
			deferred = append(deferred, localRepairDeferred{Root: r.Directory, Reason: result.Reason})
		} else if localEnrollmentRetryable(result.State) {
			failures = append(failures, fmt.Errorf("%s: %s", r.Profile, result.Reason))
		}
	}
	return deferred, errors.Join(failures...)
}

// Resolve the existing prefix for a config that is about to be created.
func canonicalLocalSetupPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	tail := []string{}
	for {
		resolved, err := platform.Canonical(path)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(path) == path {
			return "", err
		}
		if st, e := os.Lstat(path); e == nil && st.Mode()&os.ModeSymlink != 0 {
			return "", usageErr("dangling setup path symlink")
		}
		tail = append(tail, filepath.Base(path))
		path = filepath.Dir(path)
	}
}

// localEnrollmentUnavailable is saved setup whose project directory is gone.
const localEnrollmentUnavailable = "unavailable"

func localEnrollmentRetryable(state string) bool { return state == "prepared" || state == "pending" }
