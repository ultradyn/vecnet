package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/platform"
)

const piMarker = "// vecnet-managed: written by `vecnet hook install --client pi`; rerun the installer to change it."

// piInstallRepo returns an install user chdir'ed into a disposable git
// repository, with pi's global directory isolated.
func piInstallRepo(t *testing.T) (*user, string) {
	t.Helper()
	isolateGitEnv(t)
	u := installUser(t)
	u.env["PI_CODING_AGENT_DIR"] = filepath.Join(filepath.Dir(u.conf), "pi-agent")
	root := filepath.Join(t.TempDir(), "pi repo")
	gitT(t, "init", "--quiet", root)
	root, err := platform.Canonical(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	return u, root
}

// piConfigOf extracts the VECNET object literal from an installed extension.
func piConfigOf(t *testing.T, body []byte) map[string]any {
	t.Helper()
	s := string(body)
	if !strings.HasPrefix(s, piMarker+"\n") {
		t.Fatalf("missing marker: %q", s[:min(len(s), 120)])
	}
	i := strings.Index(s, "const VECNET = ")
	j := strings.Index(s[i:], ";\n")
	if i < 0 || j < 0 {
		t.Fatalf("no VECNET config: %s", s)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(s[i+len("const VECNET = "):i+j]), &cfg); err != nil {
		t.Fatalf("VECNET config: %v", err)
	}
	return cfg
}

// The default target is <cwd>/.pi/extensions/vecnet-P.ts — pi loads project
// extensions only from its start directory — even from a subdirectory of
// the repository.
func TestHookInstallPiDefaultTarget(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	u, root := piInstallRepo(t)
	sub := filepath.Join(root, "sub")
	if err := cliFixtureMkdir(sub, 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	out, errs := installRun(t, u, "--client", "pi", "--profile", "p", "--write")
	if out != "" {
		t.Fatalf("write stdout=%q", out)
	}
	path := filepath.Join(sub, ".pi", "extensions", "vecnet-p.ts")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("extension not written: %v (stderr=%q)", err, errs)
	}
	cfg := piConfigOf(t, body)
	args, _ := json.Marshal(cfg["args"])
	if cfg["bin"] != "vecnet" || string(args) != `["hook","--client","pi","--profile","p"]` {
		t.Fatalf("config=%v", cfg)
	}
	env, _ := cfg["env"].(map[string]any)
	if conf, _ := env["VECNET_CONFIG"].(string); !filepath.IsAbs(conf) {
		t.Fatalf("VECNET_CONFIG not baked absolute: %v", cfg["env"])
	}
	for _, want := range []string{"wrote " + path, "pi: project extensions load only from the directory pi starts in", "/reload"} {
		if !strings.Contains(errs, want) {
			t.Fatalf("stderr lacks %q: %q", want, errs)
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".pi")); !os.IsNotExist(err) {
		t.Fatal("wrote to the repository root instead of the cwd")
	}
	// Idempotent.
	_, errs = installRun(t, u, "--client", "pi", "--profile", "p", "--write")
	if !strings.Contains(errs, "unchanged "+path) {
		t.Fatalf("rerun stderr=%q", errs)
	}
}

// Without --write (or with --dry-run) the installer prints a diff and
// writes nothing.
func TestHookInstallPiDryRun(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	for _, args := range [][]string{nil, {"--dry-run"}} {
		u, root := piInstallRepo(t)
		out, errs := installRun(t, u, append([]string{"--client", "pi", "--profile", "p"}, args...)...)
		if !strings.Contains(out, "+"+piMarker) || !strings.Contains(errs, "rerun with --write") {
			t.Fatalf("dry run out=%q errs=%q", out, errs)
		}
		if _, err := os.Stat(filepath.Join(root, ".pi")); !os.IsNotExist(err) {
			t.Fatal("dry run wrote")
		}
	}
}

// A cwd reached through a symlink still installs into the repository; a
// symlinked .pi is refused without --settings.
func TestHookInstallPiSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	u, root := piInstallRepo(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(link)
	installRun(t, u, "--client", "pi", "--profile", "p", "--write")
	if _, err := os.Stat(filepath.Join(root, ".pi", "extensions", "vecnet-p.ts")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, ".pi")); err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(root, "shared")
	if err := os.MkdirAll(shared, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shared, filepath.Join(root, ".pi")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	code, _, errs := u.run("hook", "install", "--bin", "vecnet", "--client", "pi", "--profile", "p", "--write")
	if code == 0 || !strings.Contains(errs, "is a symlink") {
		t.Fatalf("symlinked .pi: code=%d errs=%q", code, errs)
	}
	if _, err := os.Stat(filepath.Join(shared, "extensions")); !os.IsNotExist(err) {
		t.Fatal("wrote through a symlinked .pi")
	}
}

// --global writes into PI_CODING_AGENT_DIR/extensions; --settings takes a
// file or an existing directory.
func TestHookInstallPiGlobalAndSettings(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	u, _ := piInstallRepo(t)
	_, errs := installRun(t, u, "--client", "pi", "--profile", "p", "--global", "--write")
	global := filepath.Join(u.env["PI_CODING_AGENT_DIR"], "extensions", "vecnet-p.ts")
	if _, err := os.Stat(global); err != nil || strings.Contains(errs, "project extensions load only") {
		t.Fatalf("global: %v stderr=%q", err, errs)
	}
	dir := t.TempDir()
	installRun(t, u, "--client", "pi", "--profile", "q", "--settings", dir, "--write")
	if _, err := os.Stat(filepath.Join(dir, "vecnet-q.ts")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "mine.ts")
	installRun(t, u, "--client", "pi", "--profile", "q", "--settings", file, "--write")
	if body, err := os.ReadFile(file); err != nil || !strings.HasPrefix(string(body), piMarker) {
		t.Fatalf("settings file: %v", err)
	}
}

// --settings pointing at another profile's extension never replaces it:
// the marker makes it vecnet's file, but profile q would silently take over
// profile p's delivery. Rerunning for the same profile stays idempotent.
func TestHookInstallPiSettingsOtherProfileRefused(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	u, _ := piInstallRepo(t)
	owned := filepath.Join(t.TempDir(), "vecnet-p.ts")
	installRun(t, u, "--client", "pi", "--profile", "p", "--settings", owned, "--write")
	before, _ := os.ReadFile(owned)
	code, _, errs := u.run("hook", "install", "--bin", "vecnet", "--client", "pi", "--profile", "q", "--settings", owned, "--write")
	if code == 0 || !strings.Contains(errs, "extension for profile p") || !strings.Contains(errs, "vecnet-q.ts") {
		t.Fatalf("other profile: code=%d errs=%q", code, errs)
	}
	if after, _ := os.ReadFile(owned); !bytes.Equal(before, after) {
		t.Fatal("other profile's extension replaced")
	}
	// Same profile through an explicit name stays idempotent.
	_, errs = installRun(t, u, "--client", "pi", "--profile", "p", "--settings", owned, "--write")
	if !strings.Contains(errs, "unchanged "+owned) {
		t.Fatalf("rerun errs=%q", errs)
	}
}

// A file the installer did not write is never replaced, and a tracked
// project target is refused without --settings.
func TestHookInstallPiRefusals(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	u, root := piInstallRepo(t)
	path := filepath.Join(root, ".pi", "extensions", "vecnet-p.ts")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(path, []byte("export default () => {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	code, _, errs := u.run("hook", "install", "--bin", "vecnet", "--client", "pi", "--profile", "p", "--write")
	if code == 0 || !strings.Contains(errs, "was not written by vecnet") {
		t.Fatalf("foreign file: code=%d errs=%q", code, errs)
	}
	if body, _ := os.ReadFile(path); string(body) != "export default () => {}\n" {
		t.Fatal("foreign file replaced")
	}
	// Tracked target.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	installRun(t, u, "--client", "pi", "--profile", "p", "--write")
	gitT(t, "-C", root, "add", ".pi/extensions/vecnet-p.ts")
	code, _, errs = u.run("hook", "install", "--bin", "vecnet", "--client", "pi", "--profile", "p", "--write")
	if code == 0 || !strings.Contains(errs, "is tracked by git") || !strings.Contains(errs, ".git/info/exclude") {
		t.Fatalf("tracked: code=%d errs=%q", code, errs)
	}
	for _, args := range [][]string{{"--mcp"}, {"--auto-ack"}, {"--rollback", "x"}, {"--global", "--settings", "x.ts"}} {
		code, _, errs := u.run(append([]string{"hook", "install", "--bin", "vecnet", "--client", "pi", "--profile", "p"}, args...)...)
		if code != 2 && code != 1 || errs == "" {
			t.Fatalf("%v: code=%d errs=%q", args, code, errs)
		}
	}
	code, _, errs = u.run("hook", "install", "--bin", "vecnet", "--client", "claude", "--profile", "p", "--global")
	if code == 0 || !strings.Contains(errs, "--global requires --client pi") {
		t.Fatalf("--global for claude: code=%d errs=%q", code, errs)
	}
}

// --global expands a leading ~ in PI_CODING_AGENT_DIR exactly as pi does
// (config.js getAgentDir → normalizePath, whose tilde expansion defaults on),
// and refuses a relative agent dir: pi resolves that against the directory
// pi starts in, so writing it under the installer's cwd would be a directory
// pi never loads.
func TestHookInstallPiGlobalAgentDir(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	u, root := piInstallRepo(t)
	home := filepath.Join(t.TempDir(), "pi-home")
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	}
	u.env["PI_CODING_AGENT_DIR"] = "~/pi-agent-tilde"
	_, errs := installRun(t, u, "--client", "pi", "--profile", "p", "--global", "--write")
	want := filepath.Join(home, "pi-agent-tilde", "extensions", "vecnet-p.ts")
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("tilde not expanded to the home directory: %v (stderr=%q)", err, errs)
	}
	if _, err := os.Stat(filepath.Join(root, "~")); !os.IsNotExist(err) {
		t.Fatalf("literal ~ directory under the repo: %v", err)
	}
	u.env["PI_CODING_AGENT_DIR"] = "relative-agent"
	code, _, errs := u.run("hook", "install", "--bin", "vecnet", "--client", "pi", "--profile", "q", "--global", "--write")
	if code == 0 || !strings.Contains(errs, "PI_CODING_AGENT_DIR") || !strings.Contains(errs, "absolute") {
		t.Fatalf("relative agent dir: code=%d errs=%q", code, errs)
	}
	if _, err := os.Stat(filepath.Join(root, "relative-agent")); !os.IsNotExist(err) {
		t.Fatal("wrote a relative agent dir under the repo")
	}
}

// A tracked file whose path differs from the default target only in case is
// refused too: git's literal untracked probe misses it, but on a
// case-insensitive filesystem (Windows, macOS) both spellings are one file.
func TestHookInstallPiTrackedCaseVariantRefused(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	u, root := piInstallRepo(t)
	// A vecnet-written extension, tracked with a different case than the
	// default target installs to.
	odd := filepath.Join(root, ".PI", "Extensions", "vecnet-p.ts")
	installRun(t, u, "--client", "pi", "--profile", "p", "--settings", odd, "--write")
	before, _ := os.ReadFile(odd)
	gitT(t, "-C", root, "add", ".PI/Extensions/vecnet-p.ts")
	code, _, errs := u.run("hook", "install", "--bin", "vecnet", "--client", "pi", "--profile", "p", "--write")
	if code == 0 || !strings.Contains(errs, ".PI/Extensions/vecnet-p.ts") || !strings.Contains(errs, "case") {
		t.Fatalf("tracked case variant: code=%d errs=%q", code, errs)
	}
	if after, _ := os.ReadFile(odd); !bytes.Equal(before, after) {
		t.Fatal("tracked case-variant file replaced")
	}
	// Compare entry names exactly: on a case-insensitive filesystem (Windows,
	// macOS) the already-created `.PI` answers for `.pi` too, and the point
	// is that no second, differently spelled extension directory exists.
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() == ".pi" {
			t.Fatal("wrote a second extension beside the tracked one")
		}
	}
	// Without the tracked variant the same install proceeds.
	gitT(t, "-C", root, "rm", "--cached", "-q", ".PI/Extensions/vecnet-p.ts")
	installRun(t, u, "--client", "pi", "--profile", "p", "--write")
	if _, err := os.Stat(filepath.Join(root, ".pi", "extensions", "vecnet-p.ts")); err != nil {
		t.Fatal(err)
	}
}

// piExtensionLab installs an extension whose hook binary is script (a POSIX
// shell script) and runs harness (JavaScript source; argv[2] is the
// extension) with node against it, returning the harness's stdout.
func piExtensionLab(t *testing.T, script, harness string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake vecnet is a POSIX shell script")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	if out, err := exec.Command(node, "--experimental-strip-types", "-e", "1").CombinedOutput(); err != nil {
		t.Skipf("node cannot strip types: %s", out)
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	u, _ := piInstallRepo(t)
	dir := t.TempDir()
	fake := filepath.Join(dir, "fake-vecnet")
	if err := os.WriteFile(fake, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	ext := filepath.Join(dir, "vecnet-p.ts")
	code, out, errs := u.run("hook", "install", "--bin", fake, "--client", "pi", "--profile", "p", "--settings", ext, "--write")
	if code != 0 {
		t.Fatalf("install: %d %q %q", code, out, errs)
	}
	file := filepath.Join(dir, "harness.mjs")
	if err := os.WriteFile(file, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	run, err := exec.CommandContext(ctx, node, "--experimental-strip-types", "--no-warnings", file, ext).CombinedOutput()
	if err != nil {
		t.Fatalf("harness: %v %s", err, run)
	}
	return string(run)
}

// The generated extension drains an in-flight post-tool poll on
// session_shutdown: pi emits session_shutdown and awaits its handlers before
// invalidating the old extension API, so a poll that resolves after the run
// settled but during a reload must still store its result, not die with the
// stale instance. The session has a transcript (its aborted turn was
// persisted), so the drain stores through sendMessage.
func TestHookInstallPiExtensionShutdownDrain(t *testing.T) {
	// The reply is delayed, so the post-tool poll is still running when the
	// run settles and session_shutdown fires.
	script := "#!/bin/sh\nsleep 0.4\nprintf '{\"admitted\":true,\"additionalContext\":\"inbox for post-tool\"}\\n'\n"
	for _, tc := range []struct{ name, sessionFile string }{{"persisted", "file"}, {"fileless", "undefined"}} {
		t.Run(tc.name, func(t *testing.T) {
			sessionFile := tc.sessionFile
			run := piExtensionLab(t, script, `
import { pathToFileURL } from "node:url";
import { mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
const mod = await import(pathToFileURL(process.argv[2]).href);
const handlers = {};
const sent = [];
let stale = false;
const pi = {
  on: (ev, fn) => { handlers[ev] = fn; },
  sendMessage: (m, o) => { if (stale) throw new Error("stale after shutdown"); sent.push([m, o]); },
};
mod.default(pi);
const entries = [];
// The session ran and aborted a turn, so pi has written its transcript.
const file = join(mkdtempSync(join(tmpdir(), "vecnet-drain-")), "sess-1.jsonl");
writeFileSync(file, "{\"type\":\"session\"}\n");
const ctx = (mode) => ({ mode, sessionManager: { getSessionId: () => "sess-1", getSessionFile: () => `+sessionFile+`, getEntries: () => entries } });
// A tool ends; the poll is still in flight when the run settles, so the
// settle has nothing pending.
handlers.tool_execution_end({}, ctx("tui"));
await handlers.agent_settled({ aborted: true }, ctx("tui"));
if (sent.length !== 0) throw new Error("sent before the poll resolved: " + JSON.stringify(sent));
// pi emits session_shutdown and awaits its handlers before invalidating the
// API: the drain must wait for the poll and store the result.
await handlers.session_shutdown({ type: "session_shutdown", reason: "reload" }, ctx("tui"));
// After the emission pi invalidates the old API.
stale = true;
await new Promise((r) => setTimeout(r, 700));
console.log(JSON.stringify(sent));
`)
			var sent [][]map[string]any
			if err := json.Unmarshal(bytes.TrimSpace([]byte(run)), &sent); err != nil {
				t.Fatalf("harness output %q: %v", run, err)
			}
			if len(sent) != 1 {
				t.Fatalf("drain sent %d messages: %v", len(sent), sent)
			}
			if sent[0][0]["content"] != "inbox for post-tool" || sent[0][0]["customType"] != "vecnet" || sent[0][1] != nil {
				t.Fatalf("drained message=%v", sent)
			}
			if sent[0][0]["details"] == nil || sent[0][0]["details"].(map[string]any)["vecnetSteer"] == nil {
				t.Fatalf("drained message lost its steer id: %v", sent)
			}
		})
	}
}

// The generated extension, loaded by node against a fake pi API, spawns the
// configured binary with the documented payload and turns its output into
// a before_agent_start message and a steered post-tool message; print-mode
// and custom-message runs pass nothing through.
func TestHookInstallPiExtensionRuns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake vecnet is a POSIX shell script")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	if out, err := exec.Command(node, "--experimental-strip-types", "-e", "1").CombinedOutput(); err != nil {
		t.Skipf("node cannot strip types: %s", out)
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	u, _ := piInstallRepo(t)
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	fake := filepath.Join(dir, "fake-vecnet")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + log + "\nprintf 'ENV %s\\n' \"$VECNET_CONFIG\" >> " + log + "\ncat >> " + log + "\nprintf '{\"admitted\":true,\"additionalContext\":\"inbox for %s\"}\\n' \"$7\"\n"
	if err := os.WriteFile(fake, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	ext := filepath.Join(dir, "vecnet-p.ts")
	code, out, errs := u.run("hook", "install", "--bin", fake, "--client", "pi", "--profile", "p", "--settings", ext, "--write")
	if code != 0 {
		t.Fatalf("install: %d %q %q", code, out, errs)
	}
	harness := filepath.Join(dir, "harness.mjs")
	if err := os.WriteFile(harness, []byte(`
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[2]).href);
const handlers = {};
const sent = [];
const pi = { on: (ev, fn) => { handlers[ev] = fn; }, sendMessage: (m, o) => sent.push([m, o]) };
mod.default(pi);
const entries = [];
const ctx = (mode) => ({ mode, sessionManager: { getSessionId: () => "sess-1", getSessionFile: () => "/s/sess-1.jsonl", getEntries: () => entries } });
const results = {};
results.prompt = await handlers.before_agent_start({ messageType: "user", prompt: "hi" }, ctx("tui"));
results.custom = await handlers.before_agent_start({ messageType: "custom" }, ctx("tui"));
handlers.tool_execution_end({}, ctx("tui"));
handlers.tool_execution_end({}, ctx("tui")); // in flight: skipped
await new Promise((r) => setTimeout(r, 1500));
// An in-process subagent shares this module instance (pi loads one
// extension module per process), so its settle runs the same handler with
// its own ctx. A non-interactive settle must not re-store the interactive
// session's pending steer into the subagent's session.
handlers.agent_settled({}, ctx("print"));
handlers.agent_settled({}, ctx("json"));
results.afterSubagentSettles = sent.length;
// The steer was discarded (Esc): it never became a session entry, so the
// interactive session's settle handler stores it again, without a delivery
// mode.
handlers.agent_settled({ aborted: true }, ctx("tui"));
// A second settle has nothing pending.
handlers.agent_settled({}, ctx("tui"));
// Print mode never spawns the hook.
results.print = await handlers.before_agent_start({ messageType: "user", prompt: "hi" }, ctx("print"));
handlers.tool_execution_end({}, ctx("json"));
await new Promise((r) => setTimeout(r, 500));
results.sent = sent;
console.log(JSON.stringify(results));
`), 0644); err != nil {
		t.Fatal(err)
	}
	run, err := exec.Command(node, "--experimental-strip-types", "--no-warnings", harness, ext).CombinedOutput()
	if err != nil {
		t.Fatalf("harness: %v %s", err, run)
	}
	var got struct {
		Prompt struct {
			Message struct {
				CustomType, Content string
				Display             bool
			}
		}
		Custom               any
		Print                any
		AfterSubagentSettles int
		Sent                 [][]map[string]any
	}
	if err := json.Unmarshal(run, &got); err != nil {
		t.Fatalf("harness output %q: %v", run, err)
	}
	if got.Prompt.Message.CustomType != "vecnet" || got.Prompt.Message.Content != "inbox for user-prompt" || !got.Prompt.Message.Display || got.Custom != nil {
		t.Fatalf("prompt=%+v custom=%v", got.Prompt, got.Custom)
	}
	if got.AfterSubagentSettles != 1 {
		t.Fatalf("a non-interactive settle re-stored the steer: sent=%v", got.Sent)
	}
	if len(got.Sent) != 2 || got.Sent[0][0]["content"] != "inbox for post-tool" || got.Sent[0][1]["deliverAs"] != "steer" {
		t.Fatalf("sent=%v", got.Sent)
	}
	// The re-send is the same message (same steer id), stored while idle.
	if got.Sent[1][0]["content"] != "inbox for post-tool" || got.Sent[1][1] != nil || got.Print != nil {
		t.Fatalf("re-send=%v print=%v", got.Sent[1], got.Print)
	}
	d0, _ := got.Sent[0][0]["details"].(map[string]any)
	d1, _ := got.Sent[1][0]["details"].(map[string]any)
	if d0["vecnetSteer"] == nil || d0["vecnetSteer"] != d1["vecnetSteer"] {
		t.Fatalf("steer ids %v %v", d0, d1)
	}
	calls, _ := os.ReadFile(log)
	c := string(calls)
	pid := `"pid":`
	for _, want := range []string{"hook --client pi --profile p --event user-prompt", "hook --client pi --profile p --event post-tool", `"event":"user-prompt"`, `"session_id":"sess-1"`, `"session_file":"/s/sess-1.jsonl"`, `"mode":"tui"`, pid, "ENV " + u.conf} {
		if !strings.Contains(c, want) {
			t.Fatalf("calls lack %q:\n%s", want, c)
		}
	}
	if strings.Count(c, "--event post-tool") != 1 || strings.Count(c, "--event user-prompt") != 1 {
		t.Fatalf("post-tool not deduplicated while in flight:\n%s", c)
	}
}

// A post-tool poll that resolves while pi is idle (after the run settled) is
// stored as a session entry; /reload's shutdown handler reconciles against
// the entries before storing, so the reloaded session does not carry the
// delivery twice. The settle's re-store is likewise an entry, so the next
// prompt's pickup of the remembered handoff drops it.
func TestHookInstallPiExtensionReloadNoDuplicate(t *testing.T) {
	script := "#!/bin/sh\nif [ \"$7\" = \"post-tool\" ]; then printf '{\"admitted\":true,\"additionalContext\":\"inbox for post-tool\"}\\n'; else printf '{\"admitted\":true,\"additionalContext\":\"inbox for user-prompt\"}\\n'; fi\n"
	run := piExtensionLab(t, script, `
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[2]).href);
const wire = () => {
  const handlers = {};
  const sent = [];
  const pi = { on: (ev, fn) => { handlers[ev] = fn; }, sendMessage: (m, o) => sent.push([m, o]) };
  mod.default(pi);
  return { handlers, sent };
};
const entries = [];
const ctx = (mode) => ({ mode, sessionManager: { getSessionId: () => "sess-1", getSessionFile: () => "/s/sess-1.jsonl", getEntries: () => entries } });
const one = wire();
// The run settled before the poll resolved, and pi stored the steer as a
// session entry while idle.
one.handlers.tool_execution_end({}, ctx("tui"));
await new Promise((r) => setTimeout(r, 400));
entries.push({ type: "custom_message", details: { vecnetSteer: one.sent[0][0].details.vecnetSteer } });
// /reload: the drain reconciles with the entries and must not store again.
await one.handlers.session_shutdown({ type: "session_shutdown", reason: "reload" }, ctx("tui"));
if (one.sent.length !== 1) throw new Error("reload duplicated the stored delivery: " + JSON.stringify(one.sent));
// pi re-imports the module on /reload: a fresh instance, same module state.
const two = wire();
// A discarded steer: the settle stores it again for the next prompt.
two.handlers.tool_execution_end({}, ctx("tui"));
await new Promise((r) => setTimeout(r, 400));
await two.handlers.agent_settled({ aborted: true }, ctx("tui"));
if (two.sent.length !== 2 || two.sent[0][1]?.deliverAs !== "steer" || two.sent[1][1] != null) {
  throw new Error("settle did not re-store: " + JSON.stringify(two.sent));
}
entries.push({ type: "custom_message", details: { vecnetSteer: two.sent[1][0].details.vecnetSteer } });
const result = await two.handlers.before_agent_start({ messageType: "user" }, ctx("tui"));
console.log(JSON.stringify({ sent: [...one.sent, ...two.sent], content: result?.message?.content ?? null }));
`)
	var got struct {
		Sent    [][]map[string]any
		Content string
	}
	if err := json.Unmarshal(bytes.TrimSpace([]byte(run)), &got); err != nil {
		t.Fatalf("harness output %q: %v", run, err)
	}
	// The original steer, the second steer and its re-store, and nothing
	// else: neither the reload shutdown nor the next prompt duplicated the
	// stored delivery.
	if len(got.Sent) != 3 {
		t.Fatalf("sent=%v", got.Sent)
	}
	if got.Content != "inbox for user-prompt" {
		t.Fatalf("next prompt content=%q", got.Content)
	}
}

// A post-tool poll that resolves while pi replaces the session (/new,
// /resume, /fork) must not store into the outgoing transcript: pi abandons
// it with the outgoing session, and the hook has already recorded the
// delivery as shown. The shutdown handler carries it — and anything a settle
// re-stored earlier — to the session pi names, and that session's first
// prompt returns the carried text ahead of its own poll. pi re-invokes the
// same extension module's factory for the replacement session (only /reload
// re-imports the module), which the harness models by wiring a second
// instance. A delivery already stored in the destination (/fork copies the
// entries) is not delivered twice. A quit before the replacement's first
// prompt cannot store into the session file — pi writes a transcript only
// once a session holds a user or assistant entry, so sendMessage's entries
// would die with the process — so the handoff is kept in a durable sidecar
// beside that session file, and the session that finally opens the file (a
// fresh process, or a /reload) returns it on its first prompt. Expired
// handoffs, in memory and on disk, are never delivered.
func TestHookInstallPiExtensionSessionReplacement(t *testing.T) {
	delayed := "#!/bin/sh\nif [ \"$7\" = \"post-tool\" ]; then sleep 0.4; printf '{\"admitted\":true,\"additionalContext\":\"inbox for post-tool\"}\\n'; else printf '{\"admitted\":true,\"additionalContext\":\"inbox for user-prompt\"}\\n'; fi\n"
	fast := "#!/bin/sh\nif [ \"$7\" = \"post-tool\" ]; then printf '{\"admitted\":true,\"additionalContext\":\"inbox for post-tool\"}\\n'; else printf '{\"admitted\":true,\"additionalContext\":\"inbox for user-prompt\"}\\n'; fi\n"
	wire := `
import { pathToFileURL } from "node:url";
import { existsSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
const mod = await import(pathToFileURL(process.argv[2]).href);
const dir = mkdtempSync(join(tmpdir(), "vecnet-replace-"));
const file1 = join(dir, "sess-1.jsonl");
const file2 = join(dir, "sess-2.jsonl");
// The outgoing session conversed, so pi has written its transcript; the
// replacement never prompted, so no file exists for it yet.
writeFileSync(file1, "{\"type\":\"session\"}\n");
const wire = () => {
  const handlers = {};
  const sent = [];
  const state = { stale: false };
  const pi = {
    on: (ev, fn) => { handlers[ev] = fn; },
    sendMessage: (m, o) => { if (state.stale) throw new Error("stale after shutdown"); sent.push([m, o]); },
  };
  mod.default(pi);
  return { handlers, sent, state };
};
const entries1 = [];
const ctx1 = (mode) => ({ mode, sessionManager: { getSessionId: () => "sess-1", getSessionFile: () => file1, getEntries: () => entries1 } });
const entries2 = [];
const ctx2 = (mode) => ({ mode, sessionManager: { getSessionId: () => "sess-2", getSessionFile: () => file2, getEntries: () => entries2 } });
const replace = async (one) => {
  await one.handlers.session_shutdown({ type: "session_shutdown", reason: "new", targetSessionFile: file2 }, ctx1("tui"));
  one.state.stale = true;
};
`
	t.Run("in-flight poll carried to the replacement session", func(t *testing.T) {
		run := piExtensionLab(t, delayed, wire+`
const one = wire();
one.handlers.tool_execution_end({}, ctx1("tui"));
await replace(one);
// The outgoing session was sent nothing: storing there loses the delivery.
if (one.sent.length !== 0) throw new Error("stored into the outgoing session: " + JSON.stringify(one.sent));
const two = wire();
const result = await two.handlers.before_agent_start({ messageType: "user" }, ctx2("tui"));
console.log(JSON.stringify({ oldSent: one.sent, content: result?.message?.content ?? null }));
`)
		var got struct {
			OldSent [][]map[string]any
			Content string
		}
		if err := json.Unmarshal(bytes.TrimSpace([]byte(run)), &got); err != nil {
			t.Fatalf("harness output %q: %v", run, err)
		}
		if len(got.OldSent) != 0 {
			t.Fatalf("the outgoing session was written: %v", got.OldSent)
		}
		if !strings.Contains(got.Content, "inbox for post-tool") || !strings.Contains(got.Content, "inbox for user-prompt") {
			t.Fatalf("handoff or fresh poll lost: %q", got.Content)
		}
		if strings.Index(got.Content, "inbox for post-tool") > strings.Index(got.Content, "inbox for user-prompt") {
			t.Fatalf("carried delivery not ahead of the fresh poll: %q", got.Content)
		}
	})
	t.Run("settle's re-stored steer carried too", func(t *testing.T) {
		run := piExtensionLab(t, fast, wire+`
const one = wire();
one.handlers.tool_execution_end({}, ctx1("tui"));
await new Promise((r) => setTimeout(r, 400));
// Esc discarded the steer: the settle stores it again for the next prompt.
await one.handlers.agent_settled({ aborted: true }, ctx1("tui"));
if (one.sent.length !== 2) throw new Error("settle did not re-store: " + JSON.stringify(one.sent));
await replace(one);
const two = wire();
const result = await two.handlers.before_agent_start({ messageType: "user" }, ctx2("tui"));
console.log(JSON.stringify({ oldSent: one.sent, content: result?.message?.content ?? null }));
`)
		var got struct {
			OldSent [][]map[string]any
			Content string
		}
		if err := json.Unmarshal(bytes.TrimSpace([]byte(run)), &got); err != nil {
			t.Fatalf("harness output %q: %v", run, err)
		}
		if len(got.OldSent) != 2 || got.OldSent[0][1] == nil || got.OldSent[1][1] != nil {
			t.Fatalf("settle flow sent=%v", got.OldSent)
		}
		if !strings.Contains(got.Content, "inbox for post-tool") {
			t.Fatalf("re-stored steer lost across the switch: %q", got.Content)
		}
	})
	t.Run("a delivery already in the destination is not delivered twice", func(t *testing.T) {
		run := piExtensionLab(t, fast, wire+`
const one = wire();
one.handlers.tool_execution_end({}, ctx1("tui"));
await new Promise((r) => setTimeout(r, 400));
// pi stored the steer as an entry while idle, and /fork copied the entries
// into the destination session.
entries1.push({ type: "custom_message", details: { vecnetSteer: one.sent[0][0].details.vecnetSteer } });
entries2.push({ type: "custom_message", details: { vecnetSteer: one.sent[0][0].details.vecnetSteer } });
await replace(one);
const two = wire();
const result = await two.handlers.before_agent_start({ messageType: "user" }, ctx2("tui"));
console.log(JSON.stringify({ oldSent: one.sent, content: result?.message?.content ?? null }));
`)
		var got struct {
			OldSent [][]map[string]any
			Content string
		}
		if err := json.Unmarshal(bytes.TrimSpace([]byte(run)), &got); err != nil {
			t.Fatalf("harness output %q: %v", run, err)
		}
		if len(got.OldSent) != 1 {
			t.Fatalf("outgoing session sent=%v", got.OldSent)
		}
		if strings.Contains(got.Content, "inbox for post-tool") {
			t.Fatalf("a copied entry was delivered again: %q", got.Content)
		}
		if !strings.Contains(got.Content, "inbox for user-prompt") {
			t.Fatalf("fresh poll lost: %q", got.Content)
		}
	})
	t.Run("a quit before the first prompt keeps the handoff durable", func(t *testing.T) {
		run := piExtensionLab(t, delayed, wire+`
const one = wire();
one.handlers.tool_execution_end({}, ctx1("tui"));
await replace(one);
const two = wire();
// The user quits before prompting in the replacement session. pi would drop
// sendMessage's entries (no transcript yet), so nothing is sent: the handoff
// goes to the sidecar beside the session file instead.
await two.handlers.session_shutdown({ type: "session_shutdown", reason: "quit" }, ctx2("tui"));
const sidecar = file2 + ".vecnet-p.pending.json";
const persisted = existsSync(sidecar) ? JSON.parse(readFileSync(sidecar, "utf8")) : null;
// A later process opens that session file: its first prompt returns the
// persisted handoff, and the sidecar is consumed.
const three = wire();
const result = await three.handlers.before_agent_start({ messageType: "user" }, ctx2("tui"));
console.log(JSON.stringify({ oldSent: one.sent, newSent: two.sent, persisted, content: result?.message?.content ?? null, sidecarLeft: existsSync(sidecar) }));
`)
		var got struct {
			OldSent   [][]map[string]any
			NewSent   [][]map[string]any
			Persisted struct {
				At       float64 `json:"at"`
				Messages []struct {
					Content string `json:"content"`
					Details struct {
						VecnetSteer string `json:"vecnetSteer"`
					} `json:"details"`
				} `json:"messages"`
			} `json:"persisted"`
			Content     string `json:"content"`
			SidecarLeft bool   `json:"sidecarLeft"`
		}
		if err := json.Unmarshal(bytes.TrimSpace([]byte(run)), &got); err != nil {
			t.Fatalf("harness output %q: %v", run, err)
		}
		if len(got.OldSent) != 0 {
			t.Fatalf("the outgoing session was written: %v", got.OldSent)
		}
		if len(got.NewSent) != 0 {
			t.Fatalf("quit sent into a session with no transcript: %v", got.NewSent)
		}
		// The handoff is actually persisted, steer id and all.
		if got.Persisted.At == 0 || len(got.Persisted.Messages) != 1 {
			t.Fatalf("the handoff was not persisted: %+v", got.Persisted)
		}
		if m := got.Persisted.Messages[0]; m.Content != "inbox for post-tool" || m.Details.VecnetSteer == "" {
			t.Fatalf("persisted handoff lost its content or steer id: %+v", m)
		}
		if !strings.Contains(got.Content, "inbox for post-tool") {
			t.Fatalf("the later session missed the persisted handoff: %q", got.Content)
		}
		if got.SidecarLeft {
			t.Fatal("the sidecar was not consumed")
		}
	})
	t.Run("carry waits for explicit admission", func(t *testing.T) {
		script := `#!/bin/sh
case "$7:$VECNET_TEST_PHASE" in
post-tool:*) printf '{"additionalContext":"carried inbox","admitted":true}\n';;
user-prompt:denied) printf '{"additionalContext":"reserved for another session","admitted":false}\n';;
user-prompt:legacy) printf '{"additionalContext":"legacy response"}\n';;
user-prompt:admitted) printf '{"additionalContext":"","admitted":true}\n';;
esac
`
		piExtensionLab(t, script, wire+`
const one = wire();
one.handlers.tool_execution_end({}, ctx1("tui"));
await replace(one);
const sidecar = file2 + ".vecnet-p.pending.json";
writeFileSync(sidecar, JSON.stringify({ at: Date.now(), messages: [{ customType: "vecnet", content: "durable inbox", display: true, details: { vecnetSteer: "durable" } }] }));
const two = wire();
const prompt = async (phase, want, instance = two) => {
  process.env.VECNET_TEST_PHASE = phase;
  const response = await instance.handlers.before_agent_start({ messageType: "user" }, ctx2("tui"));
  const got = response?.message?.content;
  if (got !== want) throw new Error(phase + ": unexpected context: " + JSON.stringify(got));
};
await prompt("denied", "reserved for another session");
await prompt("silent", undefined);
await prompt("legacy", "legacy response");
if (!existsSync(sidecar)) throw new Error("denied prompt consumed sidecar");
// A denied prompt can have created the transcript. Reload must not stash
// unauthorized carry there, where pi would include it in the next prompt.
writeFileSync(file2, "{}");
await two.handlers.session_shutdown({ reason: "reload" }, ctx2("tui"));
if (two.sent.length) throw new Error("reload stored unadmitted carry");
const three = wire();
await prompt("admitted", "carried inbox\ndurable inbox", three);
await prompt("admitted", undefined, three);
if (existsSync(sidecar)) throw new Error("admitted prompt did not consume sidecar");
`)
	})
	t.Run("rejects malformed sidecars without reading their contents", func(t *testing.T) {
		piExtensionLab(t, fast, wire+`
import { symlinkSync, unlinkSync } from "node:fs";
import { execFileSync } from "node:child_process";
const sidecar = file2 + ".vecnet-p.pending.json";
const entry = JSON.stringify({ at: Date.now(), messages: [{ customType: "vecnet", content: "must not deliver", details: { vecnetSteer: "malformed" } }] });
const target = join(dir, "other.json");
const prompt = async () => {
  const result = await wire().handlers.before_agent_start({ messageType: "user" }, ctx2("tui"));
  if (result?.message?.content !== "inbox for user-prompt") throw new Error("malformed sidecar delivered: " + result?.message?.content);
};
execFileSync("mkfifo", [sidecar]);
try {
  await prompt();
  await wire().handlers.session_shutdown({ reason: "quit" }, ctx2("tui"));
  await wire().handlers.session_shutdown({ reason: "new", targetSessionFile: file1 }, ctx2("tui"));
} finally {
  if (existsSync(sidecar)) unlinkSync(sidecar);
}
writeFileSync(target, entry);
symlinkSync(target, sidecar);
await prompt();
if (readFileSync(target, "utf8") !== entry) throw new Error("symlink target changed");
if (existsSync(sidecar)) unlinkSync(sidecar);
writeFileSync(sidecar, entry);
// Sparse oversized file that is still valid JSON (trailing spaces).
import { appendFileSync } from "node:fs";
appendFileSync(sidecar, " ".repeat(2 * 1024 * 1024));
await prompt();
`)
	})
	t.Run("an expired handoff is not delivered", func(t *testing.T) {
		run := piExtensionLab(t, fast, wire+`
// Freeze the clock: the settle stores the steer with now, and a stale
// sidecar is planted beside the session file.
const start = Date.now();
let clock = start;
Date.now = () => clock;
const one = wire();
one.handlers.tool_execution_end({}, ctx1("tui"));
await new Promise((r) => setTimeout(r, 400));
await one.handlers.agent_settled({ aborted: true }, ctx1("tui"));
writeFileSync(file1 + ".vecnet-p.pending.json", JSON.stringify({ at: start - (31 * 60 * 1000), messages: [{ customType: "vecnet", content: "stale sidecar", display: true, details: { vecnetSteer: "stale-sidecar" } }] }));
// Half an hour past the TTL, neither the memory handoff nor the sidecar is
// delivered; the expired sidecar is dropped.
clock = start + (31 * 60 * 1000) + 1;
const two = wire();
const result = await two.handlers.before_agent_start({ messageType: "user" }, ctx1("tui"));
console.log(JSON.stringify({ content: result?.message?.content ?? null, sidecarLeft: existsSync(file1 + ".vecnet-p.pending.json") }));
`)
		var got struct {
			Content     string `json:"content"`
			SidecarLeft bool   `json:"sidecarLeft"`
		}
		if err := json.Unmarshal(bytes.TrimSpace([]byte(run)), &got); err != nil {
			t.Fatalf("harness output %q: %v", run, err)
		}
		if got.Content != "inbox for user-prompt" {
			t.Fatalf("expired handoff delivered: %q", got.Content)
		}
		if got.SidecarLeft {
			t.Fatal("the expired sidecar was not dropped")
		}
	})
}

// A paused profile prints its reason only on the hook's stderr. The extension
// shows that one line to the user, once a session and before the turn, and
// keeps it out of the session and away from the model.
func TestHookInstallPiExtensionShowsPause(t *testing.T) {
	const line = "vecnet: hook: profile p is paused: delivery dly_1 has no record of being displayed; print it with `vecnet --net p inbox`"
	script := "#!/bin/sh\nprintf '%s\\n' 'vecnet: hook: profile p bound to this pi session' '" + line + "' >&2\n"
	run := piExtensionLab(t, script, `
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[2]).href);
const shown = [], sent = [], returned = [];
const wire = () => {
  const handlers = {};
  mod.default({ on: (ev, fn) => { handlers[ev] = fn; }, sendMessage: (m) => sent.push(m) });
  return handlers;
};
const manager = { getSessionId: () => "s", getSessionFile: () => "/s/s.jsonl", getEntries: () => [] };
const ctx = (ui, mode = "tui") => ({ mode, ui, sessionManager: manager });
const ui = { notify: (text, type) => shown.push([text, type]) };
const prompt = async (h, c) => returned.push((await h.before_agent_start({ messageType: "user" }, c)) ?? null);
let h = wire();
h.tool_execution_end({}, ctx(ui)); // mid-turn: say nothing
await new Promise((r) => setTimeout(r, 700));
const midTurn = shown.length;
// A ctx that pi has invalidated throws; the prompt must go on.
await prompt(h, { mode: "tui", sessionManager: manager, get ui() { throw new Error("stale"); } });
await prompt(h, ctx(ui));
await prompt(h, ctx(ui));
h = wire(); // a new session
await prompt(h, ctx(ui));
console.log(JSON.stringify({ midTurn, shown, sent, returned }));
`)
	var got struct {
		MidTurn        int
		Shown          [][]string
		Sent, Returned []any
	}
	if err := json.Unmarshal([]byte(run), &got); err != nil {
		t.Fatalf("harness output %q: %v", run, err)
	}
	want := []string{line, "warning"}
	if got.MidTurn != 0 || len(got.Shown) != 2 || !slices.Equal(got.Shown[0], want) || !slices.Equal(got.Shown[1], want) {
		t.Fatalf("midTurn=%d shown=%q, want the line once per session", got.MidTurn, got.Shown)
	}
	if len(got.Sent) != 0 || len(got.Returned) != 4 || slices.ContainsFunc(got.Returned, func(v any) bool { return v != nil }) {
		t.Fatalf("the line reached the session: sent=%v returned=%v", got.Sent, got.Returned)
	}
}
