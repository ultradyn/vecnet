package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/XertroV/vecnet/internal/platform"
)

func unsafeCodexBindings(path, why string) error {
	return usageErr("unsafe codex bindings file " + path + ": " + why + "; make it yours with mode 0600 (and check its rows), or remove it")
}

// codexBindingsPath is shared with the launcher connector's default path.
func codexBindingsPath(getenv func(string) string) (string, error) {
	home := platform.Home(getenv)
	if home == "" || !filepath.IsAbs(home) {
		return "", usageErr("Codex ownership requires an absolute HOME")
	}
	home, err := canonicalCodexPath(home)
	if err != nil {
		return "", err
	}
	path := filepath.Join(home, ".local", "state", "vecnet", "codex", "bindings.json")
	if override := getenv("VECNET_CODEX_BINDINGS"); override != "" {
		// Resolve both paths' existing ancestors (including Windows spelling),
		// while retaining the HOME-derived default for authority reads and locks.
		canonical, err := canonicalLocalSetupPath(override)
		expected, expectedErr := canonicalLocalSetupPath(path)
		if !filepath.IsAbs(override) || err != nil || expectedErr != nil || canonical != expected {
			return "", usageErr("VECNET_CODEX_BINDINGS cannot select a separate ownership authority; use a private HOME for fixtures")
		}
	}
	return path, nil
}

type codexBinding struct {
	ConfigPath       string    `json:"config_path"`
	Generation       string    `json:"generation"`
	Profile          string    `json:"profile"`
	As               string    `json:"as"`
	Hub              string    `json:"hub"`
	Caller           string    `json:"caller"`
	CodexHome        string    `json:"codex_home"`
	ThreadID         string    `json:"thread_id"`
	CreatedAt        time.Time `json:"created_at"`
	ExpiresAt        time.Time `json:"expires_at"`
	IdleDormantHours float64   `json:"idle_dormant_hours,omitempty"`
	Attended         bool      `json:"attended,omitempty"`
}
type codexBindingsFile struct {
	Version  int            `json:"version"`
	Bindings []codexBinding `json:"bindings"`
}

var codexThreadID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func codexBindDuration(o opts, name string, def time.Duration) (time.Duration, error) {
	if !o.has(name) {
		return def, nil
	}
	d, err := time.ParseDuration(o.str(name))
	if err != nil || d < time.Hour || d > 168*time.Hour {
		return 0, usageErr("--" + name + " must be a duration from 1h to 168h")
	}
	return d, nil
}

// codexCallerMismatch marks a hub answer that names another caller or
// recipient. Every other codexBindCaller error proves nothing about identity.
type codexCallerMismatch struct{ error }

func (e codexCallerMismatch) Unwrap() error { return e.error }

// codexHubBudget bounds each question about a Codex binding to the hub. A
// variable for the same reason as localGitProbeBudget.
var codexHubBudget = 2 * time.Second

// codexBindCaller preserves hub errors so dispatch can verify and follow a
// relocation. Transport failures and unusable identities still exit 1 for bind.
func (a *app) codexBindCaller(c *client) (string, error) {
	ctx, cancel := context.WithTimeout(a.ctx, codexHubBudget)
	defer cancel()
	var me struct {
		Kind        string `json:"kind"`
		PeerID      string `json:"peer_id"`
		PrincipalID string `json:"principal_id"`
		RecipientID string `json:"recipient_id"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/peers/me", a.peerQuery(), nil, &me); err != nil {
		var he *hubError
		if errors.As(err, &he) {
			return "", err
		}
		return "", usageErr("cannot resolve binding identity from hub")
	}
	var caller string
	switch me.Kind {
	case "peer":
		if a.as != "" && me.PeerID != "" && a.as != me.PeerID {
			return "", codexCallerMismatch{usageErr("--as must name the authenticated peer")}
		}
		caller = me.PeerID
	case "principal":
		if a.as == "" {
			return "", codexCallerMismatch{usageErr("Codex principal bindings require --as with one peer")}
		}
		if me.RecipientID != a.as {
			err := usageErr("hub cannot verify the scoped Codex recipient")
			if me.RecipientID != "" { // An older hub omits it; only another peer is a mismatch.
				err = codexCallerMismatch{err}
			}
			return "", err
		}
		caller = me.PrincipalID
	case "operator":
		return "", codexCallerMismatch{usageErr("cannot resolve binding identity from hub")}
	}
	if !hookID.MatchString(caller) {
		return "", usageErr("cannot resolve binding identity from hub")
	}
	return caller, nil
}

// cmdCodex takes its clock at the command boundary so expiry and renewal are
// deterministic without changing the clock used by other CLI commands.
func (a *app) cmdCodex(args []string, nowTime func() time.Time) error {
	return a.cmdCodexWithBindingLockContext(args, nowTime, a.ctx)
}

// The separate context lets tests observe real lock contention without replacing
// the lock or sharing that observation context with authentication HTTP.
func (a *app) cmdCodexWithBindingLockContext(args []string, nowTime func() time.Time, bindingLockContext context.Context) error {
	if len(args) == 0 {
		return usageErr("codex: expected setup, status, bind, unbind or bindings")
	}
	if args[0] == "setup" {
		return a.cmdCodexSetup(args[1:], nowTime)
	}
	if args[0] == "status" {
		return a.cmdCodexStatus(args[1:], nowTime)
	}
	if args[0] == "report-status" {
		return a.cmdCodexReportStatus(args[1:], nowTime)
	}
	if args[0] == "verify" {
		return a.cmdCodexVerify(args[1:], nowTime)
	}
	if args[0] == "guard" || args[0] == "settle" {
		return a.cmdCodexGuard(args[1:], nowTime, args[0] == "settle")
	}
	var spec map[string]flagKind
	switch args[0] {
	case "bind":
		spec = map[string]flagKind{"thread": strFlag, "codex-home": strFlag, "ttl": strFlag, "idle-dormant": strFlag, "attended": boolFlag, "renew": boolFlag, "expect-generation": strFlag}
	case "unbind":
		spec = map[string]flagKind{"thread": strFlag, "codex-home": strFlag}
	case "bindings":
		spec = map[string]flagKind{}
	default:
		return usageErr("codex: expected setup, status, bind, unbind or bindings")
	}
	o, err := parseFlags("codex "+args[0], args[1:], spec)
	if err != nil {
		return err
	}
	if len(o.pos) != 0 {
		return usageErr("codex " + args[0] + ": unexpected arguments")
	}
	thread := o.str("thread")
	if args[0] == "bind" && !o.has("thread") {
		thread = a.getenv("CODEX_THREAD_ID")
	}
	if (args[0] == "bind" || o.has("thread")) && !codexThreadID.MatchString(thread) {
		return usageErr("--thread must be a lowercase UUID")
	}
	configFile, err := configPath(a.getenv)
	if err != nil {
		return err
	}
	namespace := codexResolvedPath(configFile)
	if args[0] == "bind" { // The others must work with the config gone.
		if namespace, err = canonicalCodexPath(configFile); err != nil {
			return err
		}
	}
	now := nowTime().UTC()
	var binding codexBinding
	var c *client
	if args[0] == "bind" {
		ttl, err := codexBindDuration(o, "ttl", 24*time.Hour)
		if err != nil {
			return err
		}
		idle, err := codexBindDuration(o, "idle-dormant", 0)
		if err != nil {
			return err
		}
		home := o.str("codex-home")
		if !o.has("codex-home") {
			home = a.getenv("CODEX_HOME")
			if home == "" {
				if platform.Home(a.getenv) == "" {
					return usageErr("cannot locate codex-home: set CODEX_HOME or HOME")
				}
				home = filepath.Join(platform.Home(a.getenv), ".codex")
			}
		}
		if !filepath.IsAbs(home) {
			return usageErr("--codex-home must be absolute")
		}
		home, err = platform.Canonical(home)
		if err != nil {
			return fmt.Errorf("codex-home: %w", err)
		}
		home = filepath.Clean(home)
		info, err := os.Stat(home)
		if err != nil {
			return fmt.Errorf("codex-home: %w", err)
		}
		if !info.IsDir() {
			return usageErr("codex-home must be a directory")
		}
		config, err := configPath(a.getenv)
		if err != nil {
			return err
		}
		cfg, err := loadConfig(config)
		if err != nil {
			return err
		}
		if err := cfg.checkDefault(); err != nil {
			return err
		}
		name, p, err := cfg.profile(a.namedProfile())
		if err != nil {
			return err
		}
		if err := a.useStoredHub(name, p); err != nil {
			return err
		}
		// Bind is a non-hook command: record best-effort first-use trust before
		// looking up the authenticated caller, as ordinary hub commands do.
		a.ensurePin(name, p)
		if err := a.sendAs(name, p); err != nil {
			return err
		}
		c = newClient(p.Hub, p.Secret)
		c.allowHTTP = p.AllowInsecureHTTP || a.getenv(insecureEnv) == "1"
		if label := a.operatorLabel(p); label != nil {
			c.clientHeader = label.Header()
		}
		caller, err := a.codexBindCaller(c)
		if err != nil {
			return err
		}
		config, err = platform.Canonical(config)
		if err != nil {
			return fmt.Errorf("config namespace: %w", err)
		}
		config, err = filepath.Abs(config)
		if err != nil {
			return err
		}
		var generation [16]byte
		if _, err := rand.Read(generation[:]); err != nil {
			return err
		}
		binding = codexBinding{ConfigPath: config, Generation: hex.EncodeToString(generation[:]), Profile: name, As: a.as, Hub: normalizeHub(p.Hub), Caller: caller, CodexHome: home, ThreadID: thread, CreatedAt: now, ExpiresAt: now.Add(ttl), IdleDormantHours: idle.Hours(), Attended: o.has("attended")}
	}
	if args[0] == "unbind" && thread == "" && o.has("codex-home") {
		return usageErr("codex unbind: --codex-home needs --thread <uuid>")
	}
	if args[0] == "unbind" && thread == "" && a.namedProfile() == "" {
		return usageErr("codex unbind: pass --net <profile> or --thread <uuid>")
	}
	path, err := codexBindingsPath(a.getenv)
	if err != nil {
		return err
	}
	if args[0] != "bindings" {
		dir := filepath.Dir(path)
		if err := platform.MkdirAll(dir, 0700); err != nil {
			return err
		}
		if err := os.Chmod(dir, 0700); err != nil {
			return err
		}
		unlock, err := lockCodexAuthority(bindingLockContext, path, lockPath)
		if err != nil {
			return err
		}
		defer unlock()
	}
	var optouts codexOptOuts
	if args[0] != "bindings" {
		optouts, err = readCodexOptOuts(path)
		if err != nil {
			return err
		}
	}
	if args[0] == "bind" && a.localEnrollmentRetry && optouts.disabled(namespace, binding.Profile, binding.As) {
		return errCodexOptOut
	}
	file := codexBindingsFile{Version: 1, Bindings: []codexBinding{}}
	raw, err := readCodexBindings(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		if err := json.Unmarshal(raw, &file); err != nil {
			return fmt.Errorf("read codex bindings: %w", err)
		}
		if file.Version != 1 {
			return usageErr("unsupported codex bindings version")
		}
		if file.Bindings == nil {
			file.Bindings = []codexBinding{}
		}
	}
	stored := slices.Clone(file.Bindings)
	switch args[0] {
	case "bindings":
		type listedBinding struct {
			codexBinding
			State   string `json:"state"`
			Problem string `json:"problem,omitempty"`
		}
		list := make([]listedBinding, 0, len(file.Bindings))
		for _, b := range file.Bindings {
			state := "active"
			if !now.Before(b.ExpiresAt) {
				state = "expired"
			}
			problem := codexRowHint(b, namespace, path)
			// b is a presentation copy; inspection never rewrites stored rows.
			if checkHubURL(b.Hub, a.getenv(insecureEnv) == "1") != nil {
				b.Hub = "(unusable)"
			}
			list = append(list, listedBinding{b, state, problem})
		}
		if a.json {
			return a.emitValue(list)
		}
		for _, b := range list {
			profile := b.Profile
			if b.As != "" {
				profile += "@" + b.As
			}
			problem := ""
			if b.Problem != "" {
				problem = " cannot be used: " + b.Problem
			}
			fmt.Fprintf(a.stdout, "%s %s %s %s (expires %s)%s\n", profile, b.ThreadID, b.CodexHome, b.State, b.ExpiresAt.Format(time.RFC3339), problem)
		}
		return nil
	case "unbind":
		kept := make([]codexBinding, 0, len(file.Bindings))
		noMatch := fmt.Sprintf("no Codex binding for thread %s in %s; see `vecnet codex bindings`", thread, namespace)
		// Two rows can lead to one place by now. The one that has the path as it was
		// given is meant then, and where a row leads counts only if there is none.
		storedHome := func(home string) bool {
			return slices.ContainsFunc(file.Bindings, func(b codexBinding) bool { return b.ThreadID == thread && b.CodexHome == home })
		}
		home := o.str("codex-home")
		if !storedHome(home) { // A shell completes it with a slash at its end, for example.
			if named := codexStoredName(home, storedHome); named != "" {
				home = named
			}
		}
		homeStored := storedHome(home)
		storedConfig := func(config string, rows []codexBinding, profile, as string) bool {
			return slices.ContainsFunc(rows, func(b codexBinding) bool { return b.ConfigPath == config && b.Profile == profile && b.As == as })
		}
		config := namespace
		if given := codexStoredName(configFile, func(p string) bool { return storedConfig(p, file.Bindings, a.namedProfile(), a.as) }); given != "" {
			config = given
		}
		configStored := storedConfig(config, file.Bindings, a.namedProfile(), a.as)
		var leads []codexBinding // Removed, and their config can lead to another place.
		for _, b := range file.Bindings {
			// The config that was bound can be a symlink by now, as dotfile managers make it.
			mine := codexSamePath(b.ConfigPath, namespace)
			remove := mine && b.Profile == a.namedProfile() && b.As == a.as && (b.ConfigPath == config || !configStored)
			if thread != "" {
				remove = b.ThreadID == thread && (!o.has("codex-home") || b.CodexHome == home || !homeStored && codexSamePath(b.CodexHome, home))
				if remove && !mine {
					// Another config's row, unless that config is gone and the row is named in full.
					remove = o.has("codex-home") && codexConfigProblem(b) != ""
					next := codexRowHint(b, namespace, path)
					if next == "" {
						next = "run this again with VECNET_CONFIG set to it"
					}
					noMatch = fmt.Sprintf("Codex thread %s is bound through another config, %s; %s", thread, b.ConfigPath, next)
				}
			}
			if remove && codexHasPending(path, b) {
				msg := "unresolved Codex send blocks unbind; recover its receipt first"
				if problem := codexRowProblem(b); problem != "" {
					msg += ": " + problem + "; restore it, so that the delivery connector can do that. If it is gone for good, the binding stays, because nothing else shows whether Codex has the message: check it yourself with " + codexInboxCommand(b)
				}
				return usageErr(msg)
			}
			if remove {
				err := a.codexTransferClaims(b)
				if err != nil && !errors.Is(err, errCodexOtherState) {
					return err
				}
				optouts.disable(b.ConfigPath, b.Profile, b.As)
				if filepath.IsAbs(b.ConfigPath) && err == nil { // Else that is the other profile's.
					leads = append(leads, b)
				}
			}
			if !remove {
				kept = append(kept, b)
			}
		}
		if thread != "" && len(kept) == len(file.Bindings) {
			return usageErr(noMatch)
		}
		file.Bindings = kept
		for _, b := range leads {
			// A binding that stays there keeps its enrollment.
			if config := codexResolvedPath(b.ConfigPath); !storedConfig(config, kept, b.Profile, b.As) {
				optouts.disable(config, b.Profile, b.As)
			}
		}
		if thread == "" && a.namedProfile() != "" {
			optouts.disable(config, a.namedProfile(), a.as)
			// Automatic enrollment looks where the config leads.
			if !storedConfig(namespace, kept, a.namedProfile(), a.as) {
				optouts.disable(namespace, a.namedProfile(), a.as)
			}
		}
	case "bind":
		existing := -1
		for i, b := range file.Bindings {
			hint := codexRowHint(b, namespace, path)
			if hint != "" {
				hint = "; " + hint
			}
			sameProfile := b.ConfigPath == binding.ConfigPath && b.Profile == binding.Profile && b.As == binding.As
			if !sameProfile && b.Profile == binding.Profile && b.As == binding.As {
				// Its config is damaged, or became a symlink to the one in use.
				if !filepath.IsAbs(b.ConfigPath) || codexSamePath(b.ConfigPath, binding.ConfigPath) {
					return usageErr("already bound: " + binding.Profile + " to Codex thread " + b.ThreadID + hint)
				}
				if codexSamePath(filepath.Dir(b.ConfigPath), filepath.Dir(binding.ConfigPath)) {
					return usageErr("config files share delivery state; use distinct config directories" + hint)
				}
			}
			sameRecipient := normalizeHub(b.Hub) == binding.Hub && codexRecipient(b) == codexRecipient(binding)
			if sameProfile {
				if b.ConfigPath != "" && b.ConfigPath != binding.ConfigPath {
					return usageErr("config namespace differs from binding")
				}
				if o.has("expect-generation") {
					if codexHasPending(path, b) {
						return usageErr("unresolved Codex send blocks handoff; recover its receipt first")
					}
					if o.has("renew") {
						return usageErr("handoff and renewal cannot be combined")
					}
					if b.Generation == "" || b.Generation != o.str("expect-generation") {
						return usageErr("binding generation changed; inspect codex bindings before handoff")
					}
					if !sameRecipient {
						return usageErr("identity changed since bind; unbind and bind again")
					}
					existing = i
					continue
				}
				if b.ThreadID != thread {
					return usageErr("already bound: " + binding.Profile + " to Codex thread " + b.ThreadID + hint)
				}
				if b.CodexHome != binding.CodexHome {
					return usageErr("Codex home differs from binding; use an addressed handoff" + hint)
				}
				if !sameRecipient {
					return usageErr("identity changed since bind; unbind and bind again")
				}
				existing = i
				continue
			}
			if sameRecipient {
				return usageErr("recipient already bound through profile " + b.Profile + hint)
			}
			if b.ThreadID == thread && codexSamePath(b.CodexHome, binding.CodexHome) {
				return usageErr("already bound: Codex thread " + thread + " to " + b.Profile + hint)
			}
		}
		if o.has("expect-generation") && existing < 0 {
			return usageErr("binding generation does not exist")
		}
		if existing >= 0 {
			b := file.Bindings[existing]
			if b.Generation == "" && b.ConfigPath == "" {
				b.Generation, b.ConfigPath = binding.Generation, binding.ConfigPath
				file.Bindings[existing] = b
			}
			if o.has("expect-generation") {
				if err := a.codexTransferClaims(b); err != nil {
					return err
				}
				b = binding
				file.Bindings[existing] = b
			}
			if o.has("renew") {
				if b.Hub != binding.Hub || b.Caller != binding.Caller {
					return usageErr("identity changed since bind; unbind and bind again")
				}
				b.ExpiresAt = binding.ExpiresAt
				if o.has("idle-dormant") {
					b.IdleDormantHours = binding.IdleDormantHours
				}
				if o.has("attended") {
					b.Attended = true
				}
				file.Bindings[existing] = b
			}
			binding = b
		} else {
			if o.has("renew") {
				return usageErr("no existing binding to renew")
			}
			limit, err := strconv.Atoi(a.getenv("VECNET_CODEX_MAX_BINDINGS"))
			if err != nil || limit < 1 || limit > 32 {
				limit = 8
			}
			// Stored homes were canonical at bind time but may since have become
			// symlinks (a moved home), so resolve both sides. A stored home that
			// no longer resolves keeps its slot: it might be this home.
			count, unresolved := 0, 0
			for _, b := range file.Bindings {
				if !now.Before(b.ExpiresAt) {
					continue
				}
				home, err := platform.Canonical(b.CodexHome)
				switch {
				case err != nil:
					count++
					unresolved++
				case filepath.Clean(home) == binding.CodexHome:
					count++
				}
			}
			if count >= limit {
				msg := fmt.Sprintf("binding limit %d reached for %s; unbind one or raise VECNET_CODEX_MAX_BINDINGS", limit, binding.CodexHome)
				if unresolved > 0 {
					msg += fmt.Sprintf(" (%d counted binding(s) have a codex_home that no longer resolves; see `vecnet codex bindings`)", unresolved)
				}
				return usageErr(msg)
			}
			file.Bindings = append(file.Bindings, binding)
		}
	}
	if args[0] == "bind" && binding.Generation != "" && !slices.ContainsFunc(stored, func(b codexBinding) bool { return b.Generation == binding.Generation }) {
		if err := a.codexStartCursor(c, binding, path, file.Bindings); err != nil {
			return err
		}
	}
	encoded, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	// Persist refusal before removing authority. If the following write fails,
	// repair remains conservatively disabled instead of reacquiring ownership.
	if args[0] == "unbind" {
		if err := optouts.write(path); err != nil {
			return err
		}
	}
	if err := writeCodexDurable(path, encoded); err != nil {
		return err
	}
	sweepStateTemps(filepath.Dir(path), time.Now())
	if args[0] == "unbind" {
		const done = "unbound Codex binding"
		return unwritten(done, a.writeStdout([]byte(done+"\n")))
	}
	if !a.localEnrollmentRetry && optouts.disabled(binding.ConfigPath, binding.Profile, binding.As) {
		optouts.enable(binding.ConfigPath, binding.Profile, binding.As)
		if err := optouts.write(path); err != nil {
			return err
		}
	}
	hint := ""
	if !binding.Attended {
		hint = " (needs -a never or the auto reviewer; pass --attended if a human answers approvals)"
	}
	done := "bound " + binding.Profile + " to Codex thread " + binding.ThreadID
	return unwritten(done, a.writeStdout([]byte(done+"; the launcher connector picks it up within 10 s"+hint+"\n")))
}

// codexStartCursor marks where a new binding begins, so that a wake that comes
// before the connector's first claim is delivered. What waited before that stays with
// the hooks and the inbox. A cursor that an earlier binding left is kept. So are its
// claims, if unbind could not reach this file: they go back to the replay queue.
// The caller holds the lock of authority, which will hold rows.
func (a *app) codexStartCursor(c *client, b codexBinding, authority string, rows []codexBinding) error {
	path, err := a.codexOwnerStatePath(b)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(a.ctx, codexHubBudget)
	defer cancel()
	worker := *a
	worker.ctx = ctx
	return codexUpdateState(ctx, path, true, func(s *hookState) error {
		s.bind(hookIdentity{Hub: b.Hub, As: b.As, Cred: hookCredential(c.secret), Caller: b.Caller})
		codexHandBack(s, func(r claimRef) bool {
			ended := codexBinding{Generation: r.Generation}
			// Before v0.2.2 a claim had no generation, and nothing says whether it was sent.
			return r.Generation != "" && !codexHasPending(authority, ended) &&
				!slices.ContainsFunc(rows, func(row codexBinding) bool { return row.Generation == r.Generation })
		})
		if s.AppCursor != "" {
			return nil
		}
		head, err := worker.poll(c, "head", 0, 0)
		if err != nil {
			var he *hubError
			if errors.As(err, &he) {
				return err
			}
			return usageErr("cannot read the hub's event log, so nothing was bound; run the command again")
		}
		if head.NextCursor == "" {
			return usageErr("the hub answered without a cursor, so nothing was bound; run the command again")
		}
		s.AppCursor = head.NextCursor
		return nil
	})
}

// codexInboxCommand is the command, in backquotes, that reads the inbox of b's profile.
func codexInboxCommand(b codexBinding) string {
	profile, note := pathWord(b.Profile, "PROFILE")
	command := "vecnet --net " + profile
	if b.As != "" {
		command += " --as " + b.As
	}
	return "`" + command + " inbox`" + note
}

// Acting as a peer addresses that peer's inbox; the credential's principal is
// retained separately for authentication and rotation checks.
func codexRecipient(b codexBinding) string {
	if b.As != "" {
		return b.As
	}
	return b.Caller
}

func isCodexEnvironment(getenv func(string) string) bool {
	for _, key := range []string{"CODEX_THREAD_ID", "CODEX_CI", "CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED"} {
		if getenv(key) != "" {
			return true
		}
	}
	return false
}

// codexStoredName is how a given path is stored: as it was given, or with only its upper
// directories resolved, as when HOME is a symlink. It is "" when no stored path is meant.
func codexStoredName(path string, stored func(string) bool) string {
	path, err := filepath.Abs(path)
	if err != nil {
		return ""
	}
	if stored(path) {
		return path
	}
	found := ""
	for dir, tail := path, ""; ; dir, tail = filepath.Dir(dir), filepath.Join(filepath.Base(dir), tail) {
		if resolved, err := platform.Canonical(dir); err == nil {
			if p := filepath.Join(resolved, tail); stored(p) {
				found = p // The last one resolved the least.
			}
		}
		if filepath.Dir(dir) == dir {
			return found
		}
	}
}
