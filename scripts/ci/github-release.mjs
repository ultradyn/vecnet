// Puts the tested package on a GitHub Release after npm has accepted it.
//
// Every release starts as a draft whose notes say that it is not finished, and the
// notes change only when its package is there. So whatever stops this step leaves an
// honest draft behind. When only time runs out, the step ends with a warning: npm has
// the package, and a person finishes the draft (README.md, "npm publication recovery").
import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { appendFileSync, readFileSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

export class Slow extends Error {}

export function runGh(args, ms) {
  const result = spawnSync('gh', args, {
    encoding: 'utf8', timeout: Math.ceil(ms), killSignal: 'SIGKILL', maxBuffer: 64 << 20, stdio: ['ignore', 'pipe', 'inherit'],
  });
  const name = `gh ${args.slice(0, 2).join(' ')}`;
  if (result.error?.code === 'ETIMEDOUT') throw new Slow(`${name} took too long`);
  if (result.error) throw result.error;
  if (result.status !== 0) throw new Error(`${name} failed (${result.signal ?? `exit code ${result.status}`})`);
  return result.stdout;
}

export function githubRelease({ tag, tarball, npmTag, state, repo, run, runDeadline }, {
  cwd = process.cwd(), gh = runGh, now = Date.now, started = now(), log = console.log, summary = () => {},
} = {}) {
  if (state !== 'pending' && state !== 'verified') {
    throw new Error('Expected explicit pending or verified npm publication state');
  }
  // The step has 14 s, or what the run has left less 3 s (budget.mjs). The rest is
  // for its start, for ending a command and for writing the summary.
  const deadline = Math.min(started + 12_000, runDeadline ? runDeadline - 4_500 : Infinity);
  const call = (...args) => {
    const ms = deadline - now();
    if (ms <= 0) throw new Slow('no time is left for GitHub');
    const output = gh(args, ms);
    if (args[0] === 'release' && output) log(output.trim());
    return output;
  };
  const unfinished = `This draft is not finished, and ${tarball} may be missing here. npm accepted ${tag}: do not republish this version or rerun its workflow. The controller must upload the tested artifact of this run if it is missing, and verify the public tarball against it before finalizing this draft or installing.`;
  const pending = `npm accepted the upload for ${tag}, but it is not yet verified visible in the public registry. This draft does not establish npm availability. Do not republish this version. The controller must verify the public tarball against the tested artifact before finalizing this draft or installing.`;
  const join = (...parts) => parts.filter(Boolean).join('\n\n');
  const without = (text, part) => text.replaceAll(part, '').trim();

  // The list also has the drafts. "gh release view" ends with the same code when there
  // is no release and when GitHub does not answer well.
  const found = [];
  for (let page = 1, full = true; full; page++) {
    const list = JSON.parse(call('api', `repos/{owner}/{repo}/releases?per_page=100&page=${page}`));
    // A new release moves the others on, so one can stand on two pages.
    found.push(...list.filter(({ id, tag_name }) => tag_name === tag && !found.some(known => known.id === id)));
    full = list.length === 100;
  }
  if (found.length > 1) throw new Error(`There are ${found.length} GitHub Releases for ${tag}; controller review required`);
  const [release] = found;
  const files = ['SHA256SUMS', tarball].filter(name => {
    const digest = release && `sha256:${createHash('sha256').update(readFileSync(path.join(cwd, 'dist', name))).digest('hex')}`;
    return !release?.assets.some(asset => asset.name === name && asset.state === 'uploaded' && asset.digest === digest);
  }).map(name => `dist/${name}`);

  if (release && !release.draft) {
    if (state === 'pending') throw new Error('npm visibility is pending but the GitHub Release is already public; controller review required');
    // To replace a file GitHub deletes the old one first.
    if (files.length) throw new Error(`The GitHub Release ${tag} is public without the tested ${files.join(' and ')}; controller review required`);
    log(`The GitHub Release ${tag} is public and has the tested files`);
    return;
  }

  // An edit names no draft state, so it cannot take back a release that somebody has
  // published since the list was read.
  let notes, missing = files;
  if (release) {
    notes = without(release.body ?? '', unfinished);
    const marked = join(unfinished, notes);
    if (files.length && release.body !== marked) call('release', 'edit', tag, '--notes', marked);
  } else {
    notes = JSON.parse(call('api', '--method', 'POST', 'repos/{owner}/{repo}/releases/generate-notes', '-f', `tag_name=${tag}`)).body;
    call('release', 'create', tag, 'dist/SHA256SUMS', '--draft', '--verify-tag', '--title', tag,
      '--notes', join(unfinished, notes), ...(npmTag === 'next' ? ['--prerelease'] : []));
    missing = [`dist/${tarball}`];
  }
  try {
    if (missing.length) call('release', 'upload', tag, ...missing, '--clobber');
    // Existing drafts require controller verification of public tarball bytes.
    // Matching npm metadata alone must not finalize them automatically.
    const last = state === 'pending' ? join(pending, without(notes, pending)) : notes;
    if (!release && state === 'verified') call('release', 'edit', tag, '--draft=false', '--notes', last);
    else if (missing.length || last !== release.body) call('release', 'edit', tag, '--notes', last);
  } catch (error) {
    if (!(error instanceof Slow)) throw error;
    log(`::warning title=GitHub Release ${tag} is not finished::${error.message}. The release stays a draft; see the summary.`);
    summary(`## GitHub Release ${tag} is not finished\n\n${error.message}. ${unfinished}\n\nThis downloads the tested artifact and uploads it. The other steps are in scripts/ci/README.md, "npm publication recovery".\n\n\`\`\`bash\ngh run download ${run} --repo ${repo} --name npm-release --dir dist\ngh release upload ${tag} dist/SHA256SUMS dist/${tarball} --clobber --repo ${repo}\n\`\`\`\n`);
  }
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const { TAG: tag, TARBALL: tarball, NPM_TAG: npmTag, NPM_STATE: state, GH_REPO: repo, GITHUB_RUN_ID: run, CI_RUN_DEADLINE, GITHUB_STEP_SUMMARY } = process.env;
  try {
    githubRelease({ tag, tarball, npmTag, state, repo, run, runDeadline: Number(CI_RUN_DEADLINE) }, {
      started: Date.now() - process.uptime() * 1000,
      summary: text => { if (GITHUB_STEP_SUMMARY) appendFileSync(GITHUB_STEP_SUMMARY, text); },
    });
  } catch (error) { console.error(error.message); process.exitCode = 1; }
}
