import { constants } from 'node:fs';
import { lstat, mkdtemp, mkdir, open, readdir, writeFile, rm, realpath } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { basename, dirname, join, resolve, relative, isAbsolute } from 'node:path';
import { beforeLaunch, cleanupGit, CommandRefusedError, definePlugin, hasMount, LaunchAborted, LaunchNotStarted, localPlatform, removeWorktree, unsavedWork } from '../../backend.ts';
import type { Backend, BackendCapabilities, BackendHealth, PluginContext, SessionRef, SessionHooks, SessionHandle, SessionState, TurnEvent, TurnInput, SendMode, LaunchSpec, SettleResult } from '../../backend.ts';
import { Bridge, fullAccessModes } from './bridge.ts';
import type { PaseoConfig, Agent, Preset } from './bridge.ts';
import { hash, parseCursor, finalBlock } from './transcript.ts';
export type { PaseoConfig } from './bridge.ts';

const units = ['paseo-bot.service', 'paseo-bridge-watch.service', 'paseo-cache-prune.service'];
const live = (a: Agent) => !a.archived && !a.archivedAt && !['archived', 'ended', 'settled', 'exited'].includes(a.status ?? '');
const owns = (name: string, tag: string) => tag.startsWith('vl-') && (name === tag || name.startsWith(`${tag} `));
const inside = (root: string, path: string) => { const rel = relative(root, path); return rel !== '' && rel !== '..' && !rel.startsWith('../') && !rel.startsWith('..\\') && !isAbsolute(rel); };

class PaseoBackend implements Backend {
  readonly id = 'paseo';
  readonly bridge: Bridge;
  readonly ctx: PluginContext;
  readonly config: PaseoConfig;
  constructor(config: PaseoConfig, ctx: PluginContext) { this.config = config; this.ctx = ctx; this.bridge = new Bridge(config, ctx); }
  save(ref: SessionRef) {
    if (typeof ref.extra?.tag === 'string') this.ctx.store.set(`ref:${ref.extra.tag}`, JSON.stringify(ref));
    if (ref.id) this.ctx.store.set(`id:${ref.id}`, JSON.stringify(ref));
  }
  stored(ref: SessionRef): SessionRef {
    const byTag = typeof ref.extra?.tag === 'string' ? this.ctx.store.get(`ref:${ref.extra.tag}`) : undefined;
    const raw = byTag ?? (ref.id ? this.ctx.store.get(`id:${ref.id}`) : undefined);
    if (!raw) return ref;
    const saved = JSON.parse(raw) as SessionRef;
    // Pre-launch provenance is stored with an empty id; never overwrite a discovered id with it.
    return saved.id ? saved : { ...saved, id: ref.id };
  }
  agentRef(agent: Agent): SessionRef {
    const tag = agent.name.split(' ')[0];
    const saved = this.ctx.store.get(`ref:${tag}`);
    const ref: SessionRef = saved ? JSON.parse(saved) : { backend: 'paseo', host: this.ctx.host, id: agent.id, extra: { tag, workspace: agent.cwd, branch: `launch/${tag.slice(3)}` } };
    ref.id = agent.id;
    return ref;
  }
  async capabilities(signal?: AbortSignal): Promise<BackendCapabilities> {
    const available = await this.bridge.json<Preset[]>(['preset', 'list'], { signal });
    if (!Array.isArray(available)) throw new Error('invalid_paseo_presets');
    // All at once: checkRoute itself lets only a few of them run at a time.
    const checked = await Promise.all(Object.entries(this.config.presets).map(async ([id, config]) => {
      const preset = available.find(p => p.name === config.preset && p.mode !== null && fullAccessModes.has(p.mode));
      return { id, preset: preset && (!config.route || (await this.ctx.checkRoute(config.route, signal)).ok) ? preset : undefined };
    }));
    const presets = [];
    for (const { id, preset } of checked) {
      if (!preset) continue;
      const slash = preset.provider_model.indexOf('/');
      presets.push({ id, provider: slash < 0 ? 'paseo' : preset.provider_model.slice(0, slash), model: slash < 0 ? preset.provider_model : preset.provider_model.slice(slash + 1), effort: preset.thinking, note: preset.description });
    }
    return { steer: false, queue: 'launcher', interrupt: true, approvals: 'none', questions: 'text-only', resume: 'transcript', backgroundTasks: 'opaque', attachments: false, workspace: 'launcher-dir', branchName: 'settable', permissionModes: presets.length ? ['full-access'] : [], presets };
  }
  async health(signal?: AbortSignal): Promise<BackendHealth> {
    const degraded: string[] = [];
    let version = 'paseo-bridge';
    try {
      await mkdir(this.config.workspace_root, { recursive: true });
      const result = await this.bridge.raw(['doctor'], { cwd: this.config.workspace_root, signal });
      const doctor = JSON.parse(result.stdout) as { ok: boolean; pin?: { version?: string }; checks?: Array<{ name: string; ok: boolean }> };
      if (doctor.pin?.version) version = this.ctx.redact(doctor.pin.version);
      for (const check of doctor.checks ?? []) if (!check.ok) degraded.push(this.ctx.redact(`doctor: ${check.name}`));
      if (!doctor.ok || result.code !== 0) degraded.push('doctor failed');
    } catch (error) { if (signal?.aborted) throw signal.reason; degraded.push(error instanceof CommandRefusedError ? error.message : 'doctor unavailable'); }
    if (process.platform === 'linux') try {
      const failed = await this.ctx.exec(['systemctl', '--user', 'is-failed', ...units], { timeoutMs: 90_000, signal });
      const states = failed.stdout.trim().split(/\r?\n/);
      if (states.length !== units.length || ![0, 1].includes(failed.code)) degraded.push('systemd unit status unavailable');
      units.forEach((unit, i) => { if (states[i] === 'failed') degraded.push(`${unit} failed`); });
      const bot = await this.ctx.exec(['systemctl', '--user', 'is-active', 'paseo-bot.service'], { timeoutMs: 90_000, signal });
      if (bot.code !== 0 || bot.stdout.trim() !== 'active') degraded.push('paseo-bot.service inactive');
    } catch { if (signal?.aborted) throw signal.reason; degraded.push('systemd unavailable'); }
    const routes = Object.values(this.config.presets).flatMap(preset => preset.route ? [this.ctx.checkRoute(preset.route, signal)] : []);
    for (const route of await Promise.all(routes)) if (!route.ok) degraded.push('preset route unavailable');
    return { ok: degraded.length === 0, degraded, version };
  }
  async launch(spec: LaunchSpec, hooks: SessionHooks, signal?: AbortSignal): Promise<SessionHandle> {
    if (signal?.aborted) throw new LaunchAborted('paseo_launch_aborted');
    const preset = this.config.presets[spec.preset];
    if (!preset || spec.permissionMode !== 'full-access') throw new Error('preset_not_allowed');
    let caps: BackendCapabilities;
    try { caps = await this.capabilities(signal); }
    catch (error) {
      if (signal?.aborted) throw new LaunchAborted('paseo_launch_aborted');
      throw beforeLaunch(error);
    }
    if (signal?.aborted) throw new LaunchAborted('paseo_launch_aborted'); // First: an aborted route check leaves its preset out.
    if (!caps.presets.some(p => p.id === spec.preset)) throw new Error('preset_not_allowed');
    if (!/^[A-Za-z0-9][A-Za-z0-9._-]*$/.test(spec.jobId) || spec.tag !== `vl-${spec.jobId}`) throw new Error('invalid_paseo_job');
    await mkdir(this.config.workspace_root, { recursive: true });
    if (signal?.aborted) throw new LaunchAborted('paseo_launch_aborted');
    // Resolve the trusted configured root before saving owned provenance;
    // cleanup must still refuse aliases supplied later through session refs.
    const workspace = resolve(await realpath(this.config.workspace_root), spec.jobId), branch = `launch/${spec.jobId}`;
    let base: string;
    let ref: SessionRef;
    try {
      base = await this.bridge.git(['-C', spec.project.repoRoot, 'rev-parse', '--verify', `${spec.project.baseRef}^{commit}`], signal);
      if (signal?.aborted) throw new LaunchAborted('paseo_launch_aborted');
      ref = { backend: 'paseo', host: this.ctx.host, id: '', extra: { tag: spec.tag, workspace, branch, base, repoRoot: spec.project.repoRoot } };
      this.save(ref); // Keep workspace provenance even if worktree creation or launch exits ambiguously.
      await this.bridge.git(['-C', spec.project.repoRoot, 'worktree', 'add', '-b', branch, workspace, spec.project.baseRef], signal);
    } catch (error) {
      if (signal?.aborted) throw new LaunchAborted('paseo_launch_aborted');
      throw beforeLaunch(error);
    }
    if (signal?.aborted) throw new LaunchAborted('paseo_launch_aborted');
    const dir = await mkdtemp(join(tmpdir(), 'vl-paseo-'));
    const prompt = join(dir, 'prompt');
    let settled = false, dispatched = false;
    try {
      if (process.platform === 'win32') localPlatform('write-private', prompt, { input: spec.prompt });
      else await writeFile(prompt, spec.prompt, { mode: 0o600 });
      // Nothing awaits between this check and paseo launch. Once sent, do not
      // cut off the bridge process: its answer is what names the agent to settle.
      if (signal?.aborted) throw new LaunchAborted('paseo_launch_aborted');
      dispatched = true;
      hooks.onPromptDispatched?.();
      const result = await this.bridge.json<{ agent_id: string | null; preset: string; mode: string | null }>([
        'launch', '--preset', preset.preset, ...(preset.service_tier ? ['--service-tier', preset.service_tier] : []),
        '--title', `${spec.tag} ${this.ctx.redact(spec.title)}`, '--message-file', prompt, '--cwd', workspace, '--no-worktree',
      ], { env: { ...spec.env } });
      if (!result.agent_id) throw new Error('launch_failed');
      ref.id = result.agent_id; ref.extra = { ...ref.extra, preset: result.preset, mode: result.mode };
      // The agent goes on without this note: its name has the tag, which is stored already, so findByTag and the sweep find it, also after a restart.
      try { this.save(ref); } catch { this.ctx.log.warn('paseo agent id not stored', { jobId: spec.jobId }); }
      if (result.preset !== preset.preset || result.mode === null || !fullAccessModes.has(result.mode)) {
        await new PaseoSession(this, ref, hooks).settle('lost');
        settled = true;
        throw new Error('preset_changed');
      }
      return new PaseoSession(this, ref, hooks);
    } catch (error) {
      if (!ref.id && error instanceof CommandRefusedError) {
        if (signal?.aborted) throw new LaunchAborted('paseo_launch_aborted');
        this.ctx.log.warn('launch refused by batch command limit', { jobId: spec.jobId, detail: error.message });
        throw new LaunchNotStarted(error.message);
      }
      if (!settled && dispatched) {
        // A failure behind the launch must not strand an agent whose ID we already know.
        const found = ref.id ? ref : await this.findByTag(spec.tag);
        if (found) await new PaseoSession(this, found, hooks).settle('lost');
      }
      throw error;
    } finally { await rm(dir, { recursive: true, force: true }); }
  }
  async reattach(ref: SessionRef, hooks: SessionHooks) {
    ref = this.stored(ref);
    const agent = (await this.bridge.agents(true)).find(a => a.id === ref.id);
    if (!agent || !live(agent)) return { found: 'none' } as const;
    if (ref.id) this.save(ref);
    return { found: 'live', handle: new PaseoSession(this, ref, hooks, agent.status) } as const;
  }
  async listOwned() { return (await this.bridge.agents()).filter(a => live(a) && a.name.startsWith('vl-')).map(a => this.agentRef(a)); }
  async findByTag(tag: string) {
    const refs = await this.listOwned();
    // A handoff already saved to the ledger wins over an older directory row.
    const saved = this.ctx.store.get(`ref:${tag}`);
    const preferred = saved ? (JSON.parse(saved) as SessionRef).id : undefined;
    return refs.find(r => r.extra?.tag === tag && r.id === preferred) ?? refs.find(r => owns(String(r.extra?.tag), tag)) ?? null;
  }
  async cleanupWorkspace(ref: SessionRef): Promise<{ removed: boolean; reason?: string; path?: string }> {
    // A launch that failed before any agent existed leaves only the tag in the
    // ledger job; the worktree's provenance was saved here when it was created.
    // Only that exact tag's record counts (never the id index: a failed launch has no id).
    if (typeof ref.extra?.workspace !== 'string' && typeof ref.extra?.tag === 'string' && ref.extra.tag.startsWith('vl-')) {
      const saved = this.ctx.store.get(`ref:${ref.extra.tag}`);
      if (saved) ref = JSON.parse(saved) as SessionRef;
    }
    const workspace = ref.extra?.workspace, branch = ref.extra?.branch;
    if (typeof workspace !== 'string' || typeof branch !== 'string' || !branch.startsWith('launch/')) return { removed: false, reason: 'missing_workspace_metadata' };
    let ws: string;
    try {
      if (await hasMount(workspace)) return { removed: false, reason: 'mounted_directory' };
      ws = await realpath(workspace);
    } catch (error) { return { removed: false, reason: (error as NodeJS.ErrnoException).code === 'ENOENT' ? 'missing_workspace_metadata' : 'workspace_unverifiable' }; }
    try {
      const root = await realpath(this.config.workspace_root);
      if (!inside(root, ws) || resolve(workspace) !== ws) return { removed: false, reason: 'outside_workspace_root' };
      // The job can have ended here while its settle kept failing. Without an answer from the bridge the agent may still run.
      const ids = [ref.id, this.stored(ref).id], tag = String(ref.extra?.tag ?? '');
      const agents = await this.bridge.agents(true).catch(() => undefined);
      if (!agents) return { removed: false, reason: 'unreachable' };
      if (agents.some(a => live(a) && (ids.includes(a.id) || owns(a.name, tag)))) return { removed: false, reason: 'session_not_settled' };
      const git = cleanupGit(this.ctx, ws);
      if (await git(['branch', '--show-current']) !== branch) return { removed: false, reason: 'branch_mismatch' };
      await git(['show-ref', '--verify', `refs/heads/${branch}`]);
      // By their records: "git worktree list" looks into every worktree, and never ends when one lies on a mount that hangs.
      const own = basename(await realpath(resolve(ws, await git(['rev-parse', '--git-dir'])))), names = await readdir(resolve(ws, await git(['rev-parse', '--git-common-dir']), 'worktrees'));
      for (const other of ['main-worktree', ...names.filter(name => name !== own).map(name => `worktrees/${name}`)]) {
        // Fails when that one is on no branch.
        if (await git(['symbolic-ref', '--quiet', `${other}/HEAD`]).catch(() => '') === `refs/heads/${branch}`) return { removed: false, reason: 'branch_checked_out_elsewhere' };
      }
      const unsaved = await unsavedWork(this.ctx, ws);
      if (unsaved) return { removed: false, reason: unsaved };
      const repo = typeof ref.extra?.repoRoot === 'string' ? ref.extra.repoRoot : ws;
      try { await removeWorktree(this.ctx, repo, ws); return { removed: true }; }
      catch { return { removed: false, reason: 'removal_failed', path: ws }; }
    } catch { return { removed: false, reason: 'workspace_unverifiable' }; }
  }
}

class PaseoSession implements SessionHandle {
  readonly backend: PaseoBackend;
  readonly ref: SessionRef;
  readonly hooks: SessionHooks;
  current: SessionState;
  lastActivity: string;
  private sends = 0;
  private wake?: () => void;
  constructor(backend: PaseoBackend, ref: SessionRef, hooks: SessionHooks, status = 'running') {
    this.backend = backend; this.ref = ref; this.hooks = hooks; this.lastActivity = backend.ctx.now().toISOString();
    this.current = status === 'idle' ? { kind: 'idle', since: this.lastActivity } : { kind: 'turn_running', turnId: ref.id, since: this.lastActivity };
  }
  state() { return this.current; }
  adopt(id?: string) {
    if (!id || id === this.ref.id) return false;
    const previous = this.ref.id; this.ref.id = id;
    this.backend.save(this.ref);
    this.backend.ctx.store.set(`id:${previous}`, JSON.stringify(this.ref));
    return true;
  }
  async send(input: TurnInput, mode: SendMode) {
    if (mode !== 'start') throw new Error('paseo_send_mode_unsupported');
    if (!input.items.length) throw new Error('paseo_empty_input');
    const tag = String(this.ref.extra?.tag ?? this.ref.id);
    const deliveryKey = (id: string) => `delivery:${tag}:${id}`;
    const seen = new Set<string>();
    const items = input.items.filter(i => {
      if (seen.has(i.deliveryId) || this.backend.ctx.store.get(deliveryKey(i.deliveryId))) return false;
      seen.add(i.deliveryId); return true;
    });
    if (!items.length) return { mode: 'start' } as const;
    const ids = items.map(i => i.deliveryId);
    const batchId = hash(JSON.stringify(ids));
    const key = `batch:${tag}:${batchId}`;
    if (this.backend.ctx.store.get(key)) return { mode: 'start' } as const;
    const tx = <T>(fn: () => T) => this.backend.ctx.store.tx ? this.backend.ctx.store.tx(fn) : fn();
    tx(() => {
      this.backend.ctx.store.set(key, 'attempted'); // Do not retry even if exec fails after dispatch.
      for (const id of ids) this.backend.ctx.store.set(deliveryKey(id), batchId);
    });
    try {
      await this.backend.bridge.json(['send', this.ref.id, '--text', items.map(i => i.text).join('\n\n')]);
    } catch (error) {
      if (error instanceof CommandRefusedError) {
        // No bridge process started: roll back this send's dedupe keys atomically so a split or retry is real.
        tx(() => {
          this.backend.ctx.store.delete(key);
          for (const id of ids) this.backend.ctx.store.delete(deliveryKey(id));
        });
        throw new Error(error.reason === 'too_long' ? 'input_too_large' : 'input_line_break_unsupported', { cause: error });
      }
      throw error;
    }
    // Count accepted sends. A failure reported again with no send in between is
    // the same failure (wait keeps reporting an inactive error); after new input
    // an identical error text is a new failed turn and must be emitted.
    const genKey = `send-gen:${tag}`;
    this.backend.ctx.store.set(genKey, String(Number(this.backend.ctx.store.get(genKey) ?? '0') + 1));
    this.lastActivity = this.backend.ctx.now().toISOString(); this.current = { kind: 'turn_running', turnId: batchId, since: this.lastActivity };
    this.sends++; this.wake?.();
    return { mode: 'start' } as const;
  }
  /**
   * What is left of a poll interval since `began`. wait returns at once for an agent that is idle or
   * waits for a permission, and each one starts several processes. A send after `sends` ends the pause.
   */
  private async pause(began: number, sends: number, signal?: AbortSignal): Promise<void> {
    const interval = this.backend.config.poll_ms ?? 3_000, left = Math.min(interval, interval - (this.backend.ctx.now().getTime() - began));
    if (left <= 0 || sends !== this.sends || signal?.aborted) return;
    const controller = new AbortController(), end = () => controller.abort();
    this.wake = end; signal?.addEventListener('abort', end, { once: true });
    try { await this.backend.ctx.sleep(left, controller.signal); }
    catch (error) { if (!controller.signal.aborted) throw error; }
    finally { signal?.removeEventListener('abort', end); if (this.wake === end) this.wake = undefined; }
  }
  async *turns(after?: { value: string }, signal?: AbortSignal) {
    let cursor = parseCursor(after?.value);
    const resetKey = `cursor-reset:${this.ref.extra?.tag ?? this.ref.id}`;
    // Persist the invalidated cursor before changing the agent id. The daemon
    // may crash after the ref is saved but before it persists the progress row.
    const resetRaw = this.backend.ctx.store.get(resetKey);
    const reset = resetRaw ? JSON.parse(resetRaw) as { target: string; cursor: string } : undefined;
    if (reset?.target === this.ref.id && reset.cursor === JSON.stringify(cursor)) cursor = { line: 0, last: '' };
    let emittedCursor = { ...cursor };
    let permissionNoted = false;
    while (!signal?.aborted && this.current.kind !== 'ended') {
      const began = this.backend.ctx.now().getTime(), sends = this.sends;
      const result = await this.backend.bridge.wait(this.ref.id, signal);
      if (signal?.aborted) return;
      if (result.agentId && result.agentId !== this.ref.id) {
        this.backend.ctx.store.set(resetKey, JSON.stringify({ target: result.agentId, cursor: JSON.stringify(emittedCursor) }));
        this.adopt(result.agentId);
        cursor = { line: 0, last: '' };
        emittedCursor = { ...cursor };
        yield { cursor: { value: JSON.stringify(cursor) }, event: { type: 'progress', turnId: this.ref.id, summary: 'Paseo capacity handoff adopted' } as TurnEvent };
      }
      if (result.status === 'timeout') continue;
      if (result.status === 'permission') {
        this.current = { kind: 'waiting_approval', requestIds: [] };
        if (!permissionNoted) {
          permissionNoted = true; this.backend.ctx.log.warn('waiting for permission in Paseo');
          emittedCursor = { ...cursor };
          yield { cursor: { value: JSON.stringify(cursor) }, event: { type: 'progress', turnId: this.ref.id, summary: 'waiting for permission in Paseo' } as TurnEvent };
        }
        await this.pause(began, sends, signal); continue;
      }
      permissionNoted = false;
      let text: string;
      const previousCursor = { ...emittedCursor };
      if (result.status === 'error') text = result.message || 'Paseo turn failed';
      else {
        const read = await this.backend.bridge.json<{ lines: string[] }>(['read', this.ref.id, '--after', String(cursor.line)], { signal });
        if (!Array.isArray(read.lines) || read.lines.some(s => typeof s !== 'string')) throw new Error('invalid_paseo_transcript');
        // wait reports idle on every poll, not just on a transition. An empty
        // reread cannot establish another completion after one was captured.
        if (cursor.last && this.current.kind === 'idle' &&
            read.lines.every(line => !line.trim() || line.trim() === 'No activity to display.')) {
          cursor.line += read.lines.length; await this.pause(began, sends, signal); continue;
        }
        text = finalBlock(read.lines, result.message); cursor.line += read.lines.length;
      }
      // Bind the hash to the agent generation: identical text and line counts
      // from both sides of a handoff must remain distinguishable on restart.
      // Hash the raw block so redaction cannot merge distinct completions.
      // An error with identical text is a different outcome and must finish
      // its own turn. The durable send generation separates turns across new
      // input: repeated idle polls of one turn dedupe, while a second turn
      // after a new send that ends with the same text is its own completion.
      const sendGen = this.backend.ctx.store.get(`send-gen:${this.ref.extra?.tag ?? this.ref.id}`) ?? '0';
      const last = hash(JSON.stringify(result.status === 'error' ? [this.ref.id, text, 'failed', sendGen] : [this.ref.id, text, sendGen]));
      const duplicate = last === cursor.last;
      text = this.backend.ctx.redact(text);
      cursor.last = last;
      if (!duplicate || this.current.kind !== 'idle') this.lastActivity = this.backend.ctx.now().toISOString();
      this.current = { kind: 'idle', since: this.lastActivity };
      if (!duplicate) {
        emittedCursor = { ...cursor };
        yield { cursor: { value: JSON.stringify(cursor) }, event: {
          type: 'turn_finished', turnId: `${this.ref.id}:${hash(JSON.stringify([previousCursor, last]))}`, at: this.lastActivity,
          outcome: result.status === 'error' ? 'failed' : 'completed', finalText: text, consumed: [], usage: { best_effort: 1 },
        } as TurnEvent };
      }
      if (result.status === 'error') return;
      if (duplicate) await this.pause(began, sends, signal);
    }
  }
  async interrupt(_reason: string) { await this.backend.bridge.json(['stop', this.ref.id]); }
  async activity() {
    const row = (await this.backend.bridge.agents(true)).find(a => a.id === this.ref.id);
    return { turnRunning: row ? !['idle', 'error', 'archived', 'ended', 'settled', 'exited'].includes(row.status ?? '') : true,
      openApprovals: this.current.kind === 'waiting_approval' ? 1 : 0, queuedInputs: 0,
      backgroundTasks: { known: 0, observable: false }, lastActivityAt: this.lastActivity };
  }
  async settle(_mode: 'wrapup' | 'requested' | 'cancel' | 'lost') {
    // First: an agent of which this launcher has no record can belong to another one, and is not even stopped.
    const extra = this.ref.extra ?? {};
    if (typeof extra.workspace !== 'string' || typeof extra.branch !== 'string' || typeof extra.base !== 'string') throw new Error('paseo_workspace_metadata_missing');
    const row = (await this.backend.bridge.agents(true)).find(a => a.id === this.ref.id);
    if (!row) throw new Error('paseo_session_missing');
    // Paseo stop is a no-op for inactive errors, and wait keeps reporting
    // their failure. Directory evidence is sufficient to try non-force settle;
    // the bridge still guards against a turn starting before archival.
    if (live(row) && row.status !== 'error') {
      if (row.status !== 'idle') await this.interrupt('settle');
      const waited = await this.backend.bridge.wait(this.ref.id, undefined, 30);
      this.adopt(waited.agentId);
      if (waited.status !== 'idle') {
        const failed = waited.status === 'error'
          ? (await this.backend.bridge.agents(true)).find(a => a.id === this.ref.id) : undefined;
        if (failed?.status !== 'error') throw new Error('paseo_settle_not_idle');
      }
    }
    const work = await this.work(extra.workspace, extra.branch, extra.base);
    await this.backend.bridge.json(['settle', this.ref.id, '--keep-worktree']);
    this.current = { kind: 'ended', reason: 'settled', resumable: true };
    return work;
  }
  /**
   * What Git tells about the work. The agent can have renamed or deleted its branch, or removed or damaged its workspace:
   * what Git then answers with an error is left out, and the summary says so. It throws only when Git gives no answer.
   * The agent can also put a link to a mount that hangs in many places here, and only Git has a time limit: the launcher
   * itself looks into a directory only when Git has answered from there.
   */
  private async work(workspace: string, branch: string, base: string): Promise<SettleResult> {
    const ask = (dir: string, ...args: string[]) => this.backend.bridge.ask(['-C', dir, ...args]);
    const commit = async (dir: string, ...args: string[]) => commitId(await ask(dir, ...args));
    const ref = `refs/heads/${branch}`, notes: string[] = [];
    let name: string | undefined = branch, repo = workspace;
    // Without its .git the workspace can lie in another repository, which then answers: only at the top of its files the way up is empty.
    // No path is asked for here: an agent can put line breaks into one, and what stands behind them would pass for the next answer.
    const [inside, up, id, full] = (await ask(workspace, 'rev-parse', '--is-inside-work-tree', '--show-cdup', '--revs-only', ref, '--symbolic-full-name', ref))?.split(/\r?\n/) ?? [];
    const isTop = inside === 'true' && up === '';
    // The full name is another one when only a tag has this name, or when the branch stands for another. show-ref takes it for nothing but a ref.
    let head = isTop && id ? full === ref ? commitId(id) : await commit(workspace, 'show-ref', '--verify', '--hash', ref) : undefined;
    const lastIn = (record: string) => commit(record, '--git-dir=.', 'show-ref', '--verify', '--hash', 'HEAD');
    const dir = !head && isTop ? await ask(workspace, 'rev-parse', '--absolute-git-dir') : undefined, mine = dir ? await lastIn(dir) : undefined;
    // Also when HEAD there resolves to nothing: the agent can make the branch stand for HEAD, which in the project is the operator's own commit.
    const own = !!dir && await isRecordOf(dir, workspace);
    if (!head && !own) {
      if (typeof this.ref.extra?.repoRoot === 'string') repo = this.ref.extra.repoRoot;
      head = await commit(repo, 'show-ref', '--verify', '--hash', ref);
    }
    if (!head) {
      name = undefined;
      const common = own ? dir : await ask(repo, 'rev-parse', '--git-common-dir');
      // The project's repository keeps the HEAD of a worktree in this record, also when the workspace is gone. A relative answer begins at the real directory.
      const record = own ? dir : common && join(resolve(await realpath(repo).catch(() => repo), common), 'worktrees', basename(workspace));
      const last = own ? mine : record ? await lastIn(record) : undefined;
      let on: string | undefined;
      if (record && last && (own || await isRecordOf(record, workspace))) {
        head = last;
        on = (await ask(record, '--git-dir=.', 'symbolic-ref', '--quiet', 'HEAD'))?.match(/^refs\/heads\/(.*)$/s)?.[1];
      }
      // The agent chose this name, and somebody can paste it into a shell.
      if (on && /^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$/.test(on)) name = on;
      if (head) notes.push(`Git does not find the branch ${branch}; its workspace was last at commit ${head}, ${name ? `on branch ${name}` : on ? 'on a branch with a long or unusual name, which is not given here' : 'on no branch'}`);
      else if (common) notes.push(`Git does not find the branch ${branch} or the last commit of its workspace`);
      else notes.push('Git cannot read the repository of the project, so the last commit is not known');
    }
    const dirty = isTop ? await ask(workspace, 'status', '--porcelain', '--untracked-files=normal', '--ignore-submodules=none') : undefined;
    // Not git log, which runs the gpg.program of the repository when log.showSignature is set. A list of 1000 is already too long for the job's status.
    const commits = head ? await ask(repo, 'rev-list', '--max-count=1000', `${base}..${head}`, '--') : undefined;
    if (head && commits === undefined) notes.push(`Git cannot list the commits up to ${head}`);
    const workspaceKept = dirty !== undefined || await lstat(workspace).then(() => true, error => (error as NodeJS.ErrnoException).code !== 'ENOENT');
    if (!workspaceKept) notes.push(`the workspace ${workspace} no longer exists`);
    else if (dirty === undefined) notes.push(`the workspace ${workspace} was not checked for uncommitted changes`);
    else if (dirty) notes.push(`uncommitted changes left in ${workspace}`);
    return { branch: name, headSha: head, commits: commits?.split('\n').filter(Boolean), workspaceKept,
      summary: notes.length ? this.backend.ctx.redact(notes.join('; ')) : undefined };
  }
}

const commitId = (text?: string) => text && /^[0-9a-f]{40,64}$/.test(text) ? text : undefined;
const MAX_NOTE_BYTES = 65_536;
/** Reads a small file that the agent can replace: a pipe would hold up the launcher, a device or a large file fill its memory, a link lead to a mount that hangs. */
async function readNote(path: string): Promise<string> {
  const file = await open(path, constants.O_RDONLY | (constants.O_NONBLOCK ?? 0) | (constants.O_NOFOLLOW ?? 0));
  try {
    if (!(await file.stat()).isFile()) throw new Error('not a file');
    const bytes = Buffer.alloc(MAX_NOTE_BYTES + 1);
    let n = 0;
    while (n < bytes.length) { const { bytesRead } = await file.read(bytes, n, bytes.length - n, null); if (!bytesRead) break; n += bytesRead; }
    if (n > MAX_NOTE_BYTES) throw new Error('too long');
    return bytes.subarray(0, n).toString('utf8');
  } finally { await file.close(); }
}
/** Whether this is the Git directory of the worktree at `workspace`. Its name does not tell: when worktrees/<job id> is taken, Git calls the job's own one <job id>1. */
async function isRecordOf(record: string, workspace: string): Promise<boolean> {
  const same = (a: string, b: string) => a === b || process.platform === 'win32' && a.toLowerCase() === b.toLowerCase();
  try {
    // Only compared, never looked up: the agent can name any place in that file. The launch made the workspace by its real path, and Git writes the real path too.
    const noted = dirname(resolve(record, (await readNote(join(record, 'gitdir'))).trimEnd()));
    return same(noted, workspace) || same(noted, join(await realpath(dirname(workspace)), basename(workspace)));
  } catch { return false; }
}

export const paseoPlugin = definePlugin<PaseoConfig>({
  id: 'paseo',
  configSchema: {
    type: 'object', additionalProperties: false, required: ['bridge_bin', 'workspace_root', 'presets'],
    properties: { bridge_bin: { type: 'string', minLength: 1 }, workspace_root: { type: 'string', minLength: 1 },
      wait_s: { type: 'number', exclusiveMinimum: 0 }, poll_ms: { type: 'integer', minimum: 1 }, presets: { type: 'object', additionalProperties: {
        type: 'object', additionalProperties: false, required: ['preset'], properties: {
          preset: { type: 'string', minLength: 1 }, service_tier: { type: 'string' }, route: {
            type: 'object', additionalProperties: false, required: ['base_url'], properties: { base_url: { type: 'string' }, key_file: { type: 'string' } },
          },
        },
      } },
    },
  },
  async create(config, ctx) { return new PaseoBackend(config, ctx); },
});
export default paseoPlugin;
