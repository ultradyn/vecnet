package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/XertroV/vecnet/internal/platform"
)

// The pi installer. pi (the pi coding agent) has no hook configuration file:
// lifecycle hooks are TypeScript extensions, auto-discovered from
// <cwd>/.pi/extensions/ (project-local, loaded once the project is trusted)
// and ~/.pi/agent/extensions/ (global). The installer owns exactly one file,
// vecnet-<profile>.ts, marked by its first line; it replaces only a file
// that carries that marker and never edits pi's settings.json.

// piExtensionMarker is the first line of every extension the installer
// writes. A file without it is the user's, and is never replaced.
const piExtensionMarker = "// vecnet-managed: written by `vecnet hook install --client pi`; rerun the installer to change it."

// piInspectFile returns the bytes of the regular file at path, or nil when
// the path does not exist. Anything else — a FIFO or device, whose open
// blocks until a writer appears, a directory, an unreadable file — is an
// error, so a non-regular file beside or at the extension target can hang
// neither the preview nor the write. The read is bounded: a managed
// extension is a few KiB, so anything at the cap is foreign by construction.
func piInspectFile(path string) ([]byte, error) {
	f, err := openPiRegular(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > 1<<20 {
		return nil, fmt.Errorf("hook install: %s exceeds 1 MiB; move it aside or pass --settings with another path", path)
	}
	return raw, nil
}

// piExtensionName is the owned extension's file name for profile.
func piExtensionName(profile string) string { return "vecnet-" + profile + ".ts" }

// piExtensionTemplate is the extension body; @CONFIG@ is replaced by a JSON
// object literal (bin, args, env). The hook protocol is hook_pi.go's.
//
// before_agent_start runs before a prompt's agent run and may return one
// message, which pi stores in the session and sends to the model. Only runs
// started by a user prompt (typed, or sent by an RPC client or an
// extension's sendUserMessage) count as a turn start; runs started by a
// custom message are left alone.
//
// tool_execution_end fires once for every finished tool call, without
// blocking the agent: the hook runs in the background (one at a time; the
// hook itself rate limits post-tool polls to one per 5 s), and its context
// is steered into the conversation after the current tool calls, before
// the next model request — or, if the run has ended meanwhile, stored for
// the next prompt. The hook has already recorded the deliveries as shown,
// so a steer the user discards (Esc clears pi's queue) must not be lost:
// each steer carries an id in details, and when the run settles any steer
// that never reached the session is stored again while idle. pi also
// invalidates the whole extension API after session_shutdown (reload,
// session replacement, quit) — and a background poll can still be running
// then, with its result already recorded as shown — so session_shutdown,
// which pi emits and awaits before invalidating, drains the poll first.
// What happens to the drained deliveries then depends on why the session
// ends, which pi's event says (its reason, and targetSessionFile for /new,
// /resume and /fork): a reload or quit keeps the same session file, so
// they are stored into it, reconciled against the entries already there
// (a steer stored while idle must not be sent twice); a session
// replacement abandons the outgoing transcript, so they are carried in a
// module-scope handoff keyed by the session file pi names as the
// destination, and the replacement session's first prompt returns them
// ahead of its own poll. pi reuses the extension module across /new,
// /resume and /fork (only /reload re-imports it), which is what lets that
// handoff survive the switch. A quit or /reload of a session pi has not
// written a transcript for yet cannot store through sendMessage: pi creates
// the session file only once the session holds a user or assistant entry,
// so those entries stay in memory and die with the process. They are then
// kept in a durable sidecar file beside that session file, which the
// session that finally opens the file consumes on its first prompt (its
// second without VECNET_PROFILE, as the first then only binds the profile) —
// including a /reload of the same session, which re-imports the module and
// so loses the in-memory handoff.
//
// Only interactive sessions (ctx.mode tui or rpc) ever run the hook; it
// refuses every other mode anyway (hook_pi.go). pi loads one extension
// module per process, so an in-process subagent's session runs these same
// handlers with its own ctx: the pending steers belong to the interactive
// session alone, and only its own settle may re-store them.
//
// A paused profile delivers nothing and says why only on the hook's stderr.
// ctx.ui.notify shows that line without storing it in the session or sending
// it to the model; the extension calls it before a prompt's run, never during
// one.
const piExtensionTemplate = piExtensionMarker + `
//
// vecnet inbox delivery for pi, profile @PROFILE@. New vecnet messages for the
// profile arrive at the start of a prompt and after tool calls, framed as
// untrusted data. The profile binds to the first interactive pi session
// (terminal UI or RPC) that sends a prompt; subagents, print mode
// (pi -p) and JSON mode (pi --mode json) never bind or receive anything.
// Docs: docs/connectors/pi.md in the vecnet repository.
import { spawn } from "node:child_process";
import { closeSync, constants, existsSync, fstatSync, lstatSync, openSync, readSync, readdirSync, renameSync, unlinkSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";

const VECNET = @CONFIG@;
const PROFILE = @PROFILE_JSON@;
const TIMEOUT_MS = 4000;
// The one stderr line that asks the user to act; the rest is dropped.
const PAUSED = /^vecnet: hook: profile .* is paused: .*$/m;
const STDERR_MAX = 64 * 1024;
// Deliveries the outgoing session never consumed, keyed by the session file
// they are waiting for. Only session replacement writes here (see the
// session_shutdown handler); entries expire so an abandoned switch cannot
// pin memory. Kept at module scope because pi reuses this module across
// /new, /resume and /fork, re-invoking its factory for each replacement
// session.
const HANDOFF_TTL_MS = 30 * 60 * 1000;
const handoff = new Map(); // session file -> { at: ms, messages: [...] }

// getHandoff returns the live handoff entry for key, dropping one whose TTL
// has passed: expiry must hold on consumption too, not only when remember
// sweeps, or an idle target still receives a stale handoff after half an
// hour.
const getHandoff = (key) => {
  const entry = handoff.get(key);
  if (!entry) return undefined;
  if (Date.now() - entry.at > HANDOFF_TTL_MS) {
    handoff.delete(key);
    return undefined;
  }
  return entry;
};

// The durable form of the handoff: a sidecar file beside the session file
// it waits for, written when a quit or /reload hits a session pi has not
// written a transcript for yet (pi creates the file only once the session
// holds a user or assistant entry, so sendMessage's entries would die with
// the process). The session that finally opens that session file consumes
// the sidecar on that first or second prompt — a fresh process, or a /reload, which
// re-imports the module and loses the in-memory handoff. Entries expire
// like the in-memory ones, and expired sidecars for this profile are swept
// when one is written, so abandoned switches cannot pin files either.
const SIDECAR_MAX_BYTES = 1024 * 1024;
const sidecarOf = (sessionFile) => sessionFile + ".vecnet-" + PROFILE + ".pending.json";

const messagesOf = (entry) =>
  Array.isArray(entry?.messages)
    ? entry.messages.filter(
        (m) => typeof m?.details?.vecnetSteer === "string" && typeof m?.content === "string",
      )
    : [];

const writeSidecar = (sessionFile, messages) => {
  if (!sessionFile || messages.length === 0) return;
  const path = sidecarOf(sessionFile);
  let tmp, fd;
  try {
    const data = JSON.stringify({ at: Date.now(), messages });
    if (Buffer.byteLength(data) > SIDECAR_MAX_BYTES) return;
    const dir = dirname(sessionFile);
    for (const name of readdirSync(dir)) {
      if (!name.endsWith(".vecnet-" + PROFILE + ".pending.json")) continue;
      const other = join(dir, name);
      try {
        const st = lstatSync(other);
        if (st.isFile() && Date.now() - st.mtimeMs > HANDOFF_TTL_MS) unlinkSync(other);
      } catch {}
    }
    const candidate = path + "." + process.pid + ".tmp";
    fd = openSync(candidate, "wx", 0o600);
    tmp = candidate;
    writeFileSync(fd, data);
    closeSync(fd);
    fd = undefined;
    renameSync(tmp, path);
    tmp = undefined;
  } catch {
  } finally {
    if (fd !== undefined) { try { closeSync(fd); } catch {} }
    if (tmp !== undefined) { try { unlinkSync(tmp); } catch {} }
  }
};

const readSidecar = (sessionFile, consume = true) => {
  if (!sessionFile) return [];
  const path = sidecarOf(sessionFile);
  let fd;
  try {
    // Check the path before opening (also on Windows, where Node does not
    // expose O_NOFOLLOW), then verify the opened file before reading it.
    const before = lstatSync(path, { bigint: true });
    if (!before.isFile()) return [];
    fd = openSync(path, constants.O_RDONLY | (constants.O_NOFOLLOW ?? 0) | (constants.O_NONBLOCK ?? 0));
    const st = fstatSync(fd, { bigint: true });
    if (!st.isFile() || st.ino !== before.ino || st.dev !== before.dev || st.size > SIDECAR_MAX_BYTES) return [];
    // Cap reads even if the file grows beyond the size reported by fstat.
    const buf = Buffer.alloc(Number(st.size) + 1);
    let size = 0;
    while (size < buf.length) {
      const n = readSync(fd, buf, size, buf.length - size, null);
      if (n === 0) break;
      size += n;
    }
    if (size !== Number(st.size)) return [];
    closeSync(fd);
    fd = undefined;
    const after = lstatSync(path, { bigint: true });
    if (!after.isFile() || after.ino !== st.ino || after.dev !== st.dev) return [];
    if (consume) unlinkSync(path);
    const entry = JSON.parse(buf.toString("utf8", 0, size));
    if (!Number.isFinite(entry?.at) || Date.now() - entry.at > HANDOFF_TTL_MS) return [];
    return messagesOf(entry);
  } catch {
    return [];
  } finally {
    if (fd !== undefined) { try { closeSync(fd); } catch {} }
  }
};

function runHook(event, ctx) {
  let payload;
  try {
    payload = JSON.stringify({
      event,
      session_id: String(ctx.sessionManager.getSessionId() ?? ""),
      session_file: String(ctx.sessionManager.getSessionFile() ?? ""),
      pid: process.pid,
      mode: String(ctx.mode ?? ""),
    }) + "\n";
  } catch {
    return Promise.resolve({});
  }
  return new Promise((resolve) => {
    let out = "";
    let err = "";
    let settled = false;
    let timer;
    const finish = (result = {}) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      resolve(result);
    };
    let child;
    try {
      child = spawn(VECNET.bin, [...VECNET.args, "--event", event], {
        stdio: ["pipe", "pipe", "pipe"],
        env: { ...process.env, ...VECNET.env },
        windowsHide: true,
      });
    } catch {
      finish();
      return;
    }
    timer = setTimeout(() => {
      try { child.kill(); } catch {}
      finish();
    }, TIMEOUT_MS);
    child.on("error", () => finish());
    child.stdout.setEncoding("utf8");
    child.stdout.on("data", (chunk) => { out += chunk; });
    child.stderr.setEncoding("utf8");
    child.stderr.on("error", () => {});
    child.stderr.on("data", (chunk) => { if (err.length < STDERR_MAX) err += chunk; });
    child.on("close", (code) => {
      if (code !== 0) { finish(); return; }
      const paused = PAUSED.exec(err)?.[0] ?? "";
      try {
        const parsed = JSON.parse(out);
        finish({
          text: typeof parsed?.additionalContext === "string" ? parsed.additionalContext : "",
          admitted: parsed?.admitted === true,
          paused,
        });
      } catch {
        finish({ paused }); // a silent run prints nothing
      }
    });
    child.stdin.on("error", () => {});
    child.stdin.end(payload);
  });
}

const interactive = (ctx) => ctx.mode === "tui" || ctx.mode === "rpc";

const sessionFileOf = (ctx) => {
  try {
    return String(ctx.sessionManager.getSessionFile() ?? "");
  } catch {
    return "";
  }
};

// Steer ids already stored as session entries: a delivery that reached this
// session (delivered in a turn, stored while idle, copied into a /fork) is
// never sent again.
const seenIds = (ctx) => {
  const seen = new Set();
  try {
    for (const entry of ctx.sessionManager.getEntries()) {
      const id = entry?.type === "custom_message" ? entry.details?.vecnetSteer : undefined;
      if (typeof id === "string") seen.add(id);
    }
  } catch {}
  return seen;
};

// remember records messages as waiting for the session file key, bounded and
// deduplicated by their steer id.
const remember = (key, messages) => {
  if (messages.length === 0) return;
  const now = Date.now();
  for (const [k, entry] of handoff) {
    if (now - entry.at > HANDOFF_TTL_MS) handoff.delete(k);
  }
  while (handoff.size >= 8) {
    let oldest;
    for (const [k, entry] of handoff) {
      if (oldest === undefined || entry.at < handoff.get(oldest).at) oldest = k;
    }
    handoff.delete(oldest);
  }
  const entry = handoff.get(key) ?? { at: now, messages: [] };
  for (const message of messages) {
    if (!entry.messages.some((m) => m?.details?.vecnetSteer === message?.details?.vecnetSteer)) {
      entry.messages.push(message);
    }
  }
  entry.at = now;
  handoff.set(key, entry);
};

export default function vecnetHook(pi) {
  let told = ""; // the paused line this session has been shown
  pi.on("before_agent_start", async (event, ctx) => {
    if (event.messageType !== "user" || !interactive(ctx)) return;
    const { text = "", admitted, paused = "" } = await runHook("user-prompt", ctx);
    if (paused && paused !== told) {
      try {
        ctx.ui.notify(paused, "warning");
        told = paused;
      } catch {} // a notice must never cost the user the prompt
    }
    if (!admitted) {
      if (text) return { message: { customType: "vecnet", content: text, display: true } };
      return;
    }
    // Deliveries carried across a session switch wait for exactly this
    // session — in the module's memory, or in the durable sidecar a quit or
    // /reload of a never-prompted session left beside its session file;
    // ones already stored in it (a /fork copies the entries) are dropped,
    // so they are not delivered twice.
    const key = sessionFileOf(ctx);
    const seen = seenIds(ctx);
    const carried = [];
    const addCarried = (messages) => {
      for (const message of messages) {
        if (
          typeof message?.content === "string" &&
          message.content &&
          !seen.has(message?.details?.vecnetSteer) &&
          !carried.some((m) => m.details.vecnetSteer === message.details.vecnetSteer)
        ) {
          carried.push(message);
        }
      }
    };
    addCarried(getHandoff(key)?.messages ?? []);
    handoff.delete(key);
    addCarried(readSidecar(key));
    const carriedText = carried.map((m) => m.content).join("\n");
    const content = carriedText && text ? carriedText + "\n" + text : carriedText || text;
    if (!content) return;
    return { message: { customType: "vecnet", content, display: true } };
  });

  let inFlight = null; // the running post-tool poll (its promise), or null
  let shuttingDown = false; // session_shutdown is draining: store, never steer
  let seq = 0;
  const pending = new Map(); // steer id -> message, until seen in the session
  pi.on("tool_execution_end", (_event, ctx) => {
    if (inFlight || shuttingDown || !interactive(ctx)) return;
    inFlight = runHook("post-tool", ctx)
      .then(({ text }) => {
        if (!text) return;
        const id = process.pid + "-" + Date.now() + "-" + (++seq);
        const message = { customType: "vecnet", content: text, display: true, details: { vecnetSteer: id } };
        pending.set(id, message);
        // A poll resolving during session_shutdown is stored by the shutdown
        // handler instead: after it pi invalidates this API, and a steer
        // would be lost with the old instance.
        if (!shuttingDown) pi.sendMessage(message, { deliverAs: "steer" });
      })
      .catch(() => {})
      .finally(() => { inFlight = null; });
  });

  pi.on("agent_settled", (_event, ctx) => {
    // pending belongs to the interactive session alone. A subagent sharing
    // this module settles with its own ctx: reading its entries would
    // never prune, and re-storing would deliver into the subagent's session.
    if (pending.size === 0 || !interactive(ctx)) return;
    const seen = seenIds(ctx);
    const rest = [];
    for (const [id, message] of pending) {
      if (!seen.has(id)) rest.push(message);
    }
    // Idle and without triggerTurn: stored, and sent with the next prompt.
    for (const message of rest) {
      try { pi.sendMessage(message); } catch {}
    }
    // A session switch before that prompt would leave the stored copies in
    // the abandoned transcript, so remember them for the handoff too; a
    // prompt in this very session drops them again (seenIds above).
    remember(sessionFileOf(ctx), rest);
    pending.clear();
  });

  pi.on("session_shutdown", async (event, ctx) => {
    // pi emits session_shutdown — reload, /new, /resume, /fork, quit — and
    // awaits its handlers before invalidating this extension's API. A
    // post-tool poll can still be running, and the hook has already
    // recorded its result as shown: wait for it here, while sendMessage
    // still works.
    if (!interactive(ctx)) return;
    shuttingDown = true;
    if (inFlight !== null) {
      try { await inFlight; } catch {}
    }
    const reason = event?.reason;
    if (reason === "new" || reason === "resume" || reason === "fork" || (event && event.targetSessionFile !== undefined)) {
      // Session replacement: the outgoing transcript is abandoned with the
      // outgoing session, so storing there loses everything the hook has
      // already recorded as shown. pi names the session that continues, and
      // this module instance survives the switch, so the deliveries are
      // carried to that session's first prompt instead. A sidecar left for
      // the outgoing session by an earlier quit or /reload belongs to
      // whatever continues, not to the abandoned file, so it is carried too.
      const from = sessionFileOf(ctx);
      const to = String(event?.targetSessionFile ?? "");
      const messages = [...(getHandoff(from)?.messages ?? []), ...readSidecar(from), ...pending.values()];
      pending.clear();
      handoff.delete(from);
      remember(to, messages);
      return;
    }
    // Only this session's own post-tool deliveries can go directly into its
    // transcript. Carried text must still pass the prompt admission check,
    // even if a refused prompt has since created the transcript.
    const seen = seenIds(ctx);
    const key = sessionFileOf(ctx);
    const store = [...pending.values()].filter((m) => !seen.has(m.details.vecnetSteer));
    pending.clear();
    if (key) {
      const durable = !existsSync(key);
      const carried = getHandoff(key)?.messages ?? [];
      const toPersist = [...carried, ...(durable ? store : [])];
      if (toPersist.length > 0) {
        const merged = new Map();
        for (const message of [...toPersist, ...readSidecar(key, false)]) {
          if (!seen.has(message.details.vecnetSteer)) merged.set(message.details.vecnetSteer, message);
        }
        writeSidecar(key, [...merged.values()]);
      }
      handoff.delete(key);
      if (durable) return;
    }
    // Fileless sessions retain their in-memory SessionManager on reload.
    for (const message of store) {
      try { pi.sendMessage(message); } catch {}
    }
  });
}
`

// piExtensionConfig is the VECNET object the extension spawns from.
type piExtensionConfig struct {
	Bin  string            `json:"bin"`
	Args []string          `json:"args"`
	Env  map[string]string `json:"env"`
}

// renderPiExtension is the complete extension for profile. VECNET_CONFIG,
// when set at install time, is baked in as an absolute path so the hook
// reads the installer's config whatever environment pi starts in. The
// profile is baked in twice: as prose in the header comment, and as a JSON
// string literal the extension reads for its sidecar file names. The JSON
// encoding keeps the literal safe whatever the profile name turns out to
// be (hookInstallProfile already bounds it to plain word characters).
func renderPiExtension(bin, profile string, getenv func(string) string) ([]byte, error) {
	cfg := piExtensionConfig{Bin: bin, Args: []string{"hook", "--client", "pi", "--profile", profile}, Env: map[string]string{}}
	if conf := getenv("VECNET_CONFIG"); conf != "" {
		if abs, err := filepath.Abs(conf); err == nil {
			conf = abs
		}
		cfg.Env["VECNET_CONFIG"] = conf
	}
	var raw bytes.Buffer
	encoder := json.NewEncoder(&raw)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(cfg); err != nil {
		return nil, err
	}
	profileJSON, err := json.Marshal(profile)
	if err != nil {
		return nil, err
	}
	body := strings.Replace(piExtensionTemplate, "@CONFIG@", strings.TrimSuffix(raw.String(), "\n"), 1)
	body = strings.Replace(body, "@PROFILE@", profile, 1)
	body = strings.Replace(body, "@PROFILE_JSON@", string(profileJSON), 1)
	return []byte(body), nil
}

// piAgentDir is pi's global config directory: PI_CODING_AGENT_DIR, else
// ~/.pi/agent (pi docs/environment-variables.md).
func piAgentDir(getenv func(string) string) (string, error) {
	if dir := getenv("PI_CODING_AGENT_DIR"); dir != "" {
		return piAgentDirOverride(dir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".pi", "agent"), nil
}

// piAgentDirOverride normalises PI_CODING_AGENT_DIR the way pi does
// (config.js getAgentDir → utils/paths.js normalizePath, whose tilde
// expansion defaults on): "~" and "~/" name the home directory. A value that
// is still relative afterwards is one pi resolves against the directory it
// starts in, which this installer cannot know, so it is refused rather than
// written somewhere pi never loads.
func piAgentDirOverride(dir string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch {
	case dir == "~":
		return home, nil
	case strings.HasPrefix(dir, "~/"):
		return filepath.Join(home, dir[2:]), nil
	case runtime.GOOS == "windows" && strings.HasPrefix(dir, `~\`):
		return filepath.Join(home, dir[2:]), nil
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("hook install: PI_CODING_AGENT_DIR=%s is not an absolute path: pi resolves a relative agent directory against the directory pi starts in, which this installer cannot know. Use an absolute path (a leading ~ names the home directory)", dir)
	}
	return dir, nil
}

// piTarget resolves the extension path: --settings PATH (a .ts/.js file, or
// a directory to put vecnet-<profile>.ts in), --global (pi's global
// extensions directory), or by default <cwd>/.pi/extensions, the only
// project directory pi loads extensions from.
func (a *app) piTarget(o opts, profile, cwd string) (path string, explicit bool, err error) {
	name := piExtensionName(profile)
	switch {
	case o.has("settings"):
		path = o.str("settings")
		if path == "" {
			return "", false, usageErr("hook install: --settings must not be empty")
		}
		if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
			path = filepath.Join(path, name)
		} else if ext := filepath.Ext(path); ext != ".ts" && ext != ".js" {
			return "", false, usageErr("hook install: --client pi --settings takes an extension file (.ts or .js) or an existing directory")
		}
		fmt.Fprintf(a.stderr, "extension target %s (explicit --settings)\n", path)
		return path, true, nil
	case o.has("global"):
		dir, err := piAgentDir(a.getenv)
		if err != nil {
			return "", false, err
		}
		path = filepath.Join(dir, "extensions", name)
		fmt.Fprintf(a.stderr, "extension target %s (global; every pi session loads it)\n", path)
		return path, false, nil
	}
	path = filepath.Join(cwd, ".pi", "extensions", name)
	fmt.Fprintf(a.stderr, "extension target %s (project-local: pi loads it for sessions started in %s, once the project is trusted)\n", path, cwd)
	return path, false, nil
}

// installPiHooks writes the owned extension. Without --write it prints a
// diff and writes nothing. A default project target must not be a symlink
// and, inside a git repository, must be provably untracked; an existing
// file is replaced only when it carries piExtensionMarker.
func (a *app) installPiHooks(o opts, bin, profile string) error {
	cwd, err := os.Getwd()
	if err != nil && !o.has("settings") {
		return err
	}
	// pi resolves its project directory physically; so does git's
	// top-level, which the untracked check compares against.
	if c, cerr := platform.Canonical(cwd); cerr == nil {
		cwd = c
	}
	path, explicit, err := a.piTarget(o, profile, cwd)
	if err != nil {
		return err
	}
	project := !explicit && !o.has("global")
	if o.has("write") && project {
		root, fallback, unknown := a.projectTargetRoot(cwd)
		if unknown != nil {
			return fmt.Errorf("hook install: cannot tell whether %s is tracked by git (repository discovery failed: %s); pass --settings %s to write it anyway", path, hookGitReason(unknown), path)
		}
		if !fallback {
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("hook install: cannot place %s inside the repository at %s; pass --settings %s to write it anyway", path, root, path)
			}
			rel = filepath.ToSlash(rel)
			if err := a.checkUntracked(root, rel, path, "; to keep this file personal, list "+rel+" in .git/info/exclude"); err != nil {
				return err
			}
		}
	}
	if o.has("write") && !explicit {
		what := "the project .pi/extensions directory"
		if o.has("global") {
			what = "pi's global extensions directory"
		}
		if err := defaultSettingsRedirect(path, what); err != nil {
			return err
		}
		// A symlinked .pi would redirect the write, and the untracked check
		// above, somewhere else.
		if project {
			if err := symlinkSettingsRefused(filepath.Join(cwd, ".pi"), what, path); err != nil {
				return err
			}
		}
	}
	if others := piOtherProfiles(filepath.Dir(path), profile); len(others) > 0 {
		a.warn("%s already has vecnet extensions for profile(s) %s; every pi session that loads them runs all of them. Session binding keeps each profile's deliveries in one session, and a session that runs several profiles' hooks binds none of them until its agent runs `vecnet hook rebind --client pi --profile P`. Launch each session with its own profile, e.g. VECNET_PROFILE=%s pi, so the other profiles' hooks stay silent there", filepath.Dir(path), strings.Join(others, ", "), profile)
	}
	body, err := renderPiExtension(bin, profile, a.getenv)
	if err != nil {
		return err
	}
	target, err := platform.Canonical(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		// Do not replace a dangling symlink with an ordinary file.
		if info, statErr := os.Lstat(path); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return err
		}
		target = path
	}
	mode := os.FileMode(0644)
	if runtime.GOOS == "windows" {
		mode = 0666
	}
	existing, err := piInspectFile(target)
	if err != nil {
		return err
	}
	if existing != nil {
		if !bytes.HasPrefix(existing, []byte(piExtensionMarker+"\n")) {
			return fmt.Errorf("hook install: %s exists and was not written by vecnet; move it aside or pass --settings with another path", path)
		}
		// The file is vecnet's, but for another profile: replacing it would
		// silently end that profile's delivery. Each profile owns one file.
		if other, ok := piExtensionProfile(existing); ok && other != profile {
			return fmt.Errorf("hook install: %s is vecnet's extension for profile %s; profile %s's extension is %s; pass --settings with that file to write it", path, other, profile, piExtensionName(profile))
		}
		info, err := os.Stat(target)
		if err != nil {
			return err
		}
		mode = info.Mode().Perm()
	}
	if bytes.Equal(existing, body) {
		fmt.Fprintf(a.stderr, "unchanged %s\n", path)
		a.piAdvice(project)
		return nil
	}
	if !o.has("write") {
		if err := printHookDiff(a.stdout, path, existing, body); err != nil {
			return err
		}
		fmt.Fprintf(a.stderr, "would write %s; rerun with --write\n", path)
		a.piAdvice(project)
		return nil
	}
	if err := writeHookSettings(target, body, mode, unchangedSettings(target, path, existing)); err != nil {
		return err
	}
	fmt.Fprintf(a.stderr, "wrote %s (before_agent_start, tool_execution_end)\n", path)
	if conf := a.getenv("VECNET_CONFIG"); conf != "" {
		fmt.Fprintf(a.stderr, "pi: the extension's hook reads VECNET_CONFIG=%s, but the agent's own vecnet commands (reply, ack) see only pi's environment: start pi with the same VECNET_CONFIG\n", conf)
	}
	a.piAdvice(project)
	return nil
}

// piExtensionProfile reports the profile a rendered extension belongs to:
// the --profile value of its VECNET args. ok is false for a body that does
// not positively name one, which is never refused as cross-profile.
func piExtensionProfile(body []byte) (string, bool) {
	i := bytes.Index(body, []byte("const VECNET = "))
	if i < 0 {
		return "", false
	}
	var cfg piExtensionConfig
	if json.NewDecoder(bytes.NewReader(body[i+len("const VECNET = "):])).Decode(&cfg) != nil {
		return "", false
	}
	for j := 0; j+1 < len(cfg.Args); j++ {
		if cfg.Args[j] == "--profile" {
			return cfg.Args[j+1], true
		}
	}
	return "", false
}

// piOtherProfiles lists the profiles of other vecnet-managed extensions in
// dir, inert for display. Only regular files are inspected: a FIFO or
// device named like an extension must not hang the scan.
func piOtherProfiles(dir, profile string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var found []string
	for _, e := range entries {
		name := e.Name()
		other, ok := strings.CutPrefix(strings.TrimSuffix(name, ".ts"), "vecnet-")
		if !ok || !strings.HasSuffix(name, ".ts") || other == profile || !e.Type().IsRegular() {
			continue
		}
		raw, err := piInspectFile(filepath.Join(dir, name))
		if err != nil || !bytes.HasPrefix(raw, []byte(piExtensionMarker+"\n")) {
			continue
		}
		if p := inert(other, 64); !slices.Contains(found, p) {
			found = append(found, p)
		}
	}
	slices.Sort(found)
	return found
}

// piAdvice prints the installer's stderr advice.
func (a *app) piAdvice(project bool) {
	if project {
		fmt.Fprintln(a.stderr, "pi: project extensions load only from the directory pi starts in, once you trust the project; start pi there (or install with --global)")
	}
	fmt.Fprintln(a.stderr, "pi: running sessions pick up the extension after /reload; the profile binds to the first interactive session that sends a prompt")
}
