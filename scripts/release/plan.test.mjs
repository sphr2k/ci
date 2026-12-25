import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { delimiter, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import test from 'node:test';
import { planImages, releasePolicy, validateTitle } from './plan.mjs';

const plan = (previous, changes) => {
  const { version, breaking } = releasePolicy(previous, changes);
  return { version, breaking };
};

test('starts at v0.1.0, then skips commits that do not alter shipped inputs', () => {
  assert.deepEqual(plan(undefined, []), { version: 'v0.1.0', breaking: false });
  assert.deepEqual(plan('v0.1.0', []), { version: '', breaking: false });
});

test('shipping fixes, refactors, dependencies and legacy commits bump patch', () => {
  for (const message of ['fix: repair call', 'perf(cli): cache state', 'chore(deps): update package',
    'ci: change shipped flags', 'refactor: migrate renderer', 'Merge older PR']) {
    assert.deepEqual(plan('v0.1.0', [message]), { version: 'v0.1.1', breaking: false });
  }
});

test('conventional features and breaks use the pre-1.0 and stable policies', () => {
  assert.deepEqual(plan('v0.1.1', ['fix: repair call', 'feat: add command']), { version: 'v0.2.0', breaking: false });
  for (const message of ['fix(api)!: remove field', 'feat!: replace API\n\nMigrate before updating']) {
    assert.deepEqual(plan('v0.2.3', [message]), { version: 'v0.3.0', breaking: true });
    assert.deepEqual(plan('v1.2.3', [message]), { version: 'v2.0.0', breaking: true });
  }
});

test('the changelog that an update quotes neither breaks nor fills the release', () => {
  const update = `fix(deps): update module to v94\n\nBREAKING CHANGE: \`Edit\` is renamed\n${'* note\n'.repeat(9000)}`;
  const { version, breaking, commits } = releasePolicy('v1.2.3', [update]);
  assert.deepEqual({ version, breaking }, { version: 'v1.2.4', breaking: false });
  assert.deepEqual(commits.map(commit => [commit.header, commit.notes]), [['fix(deps): update module to v94', []]]);
});

test('pull request titles use the same Conventional Commits parser', () => {
  assert.doesNotThrow(() => validateTitle('feat(runtime)!: migrate identity'));
  assert.doesNotThrow(() => validateTitle('chore(deps): update build input'));
  for (const title of ['new feature', 'feat: ', 'unrecognized: attempt']) {
    assert.throws(() => validateTitle(title));
  }
});

test('plans from first-parent shipped history and recovers a draft before new versions', () => {
  const dir = mkdtempSync(join(tmpdir(), 'release-plan-'));
  try {
    const git = (...args) => execFileSync('git', args, { cwd: dir, encoding: 'utf8' }).trim();
    const commit = (name, message) => {
      writeFileSync(join(dir, name), message);
      git('add', '--', name);
      git('-c', 'user.name=Release fixture', '-c', 'user.email=fixture@example.test',
        '-c', 'commit.gpgSign=false', 'commit', '--quiet', '-m', message);
      return git('rev-parse', 'HEAD');
    };
    git('init', '--quiet');
    const base = commit('product.go', 'feat: first release');
    git('tag', 'v0.1.0');
    const docs = commit('README.md', 'feat: describe deployment');
    const shipped = commit('product.go', 'fix(deps): repair runtime linkage');
    writeFileSync(join(dir, 'gh'), '#!/bin/sh\nprintf "%s" "$MAIN_RESPONSE"\n', { mode: 0o755 });
    const inventory = [{ id: 1, tag_name: 'v0.1.0', target_commitish: base, immutable: true,
      draft: false, prerelease: false }];
    const run = (checkout, main = checkout, product = '') => {
      git('checkout', '--quiet', '--detach', checkout);
      const output = join(dir, 'output');
      writeFileSync(output, '');
      execFileSync(process.execPath, [fileURLToPath(new URL('./plan.mjs', import.meta.url))], {
        cwd: dir,
        env: { ...process.env, PATH: `${dir}${delimiter}${process.env.PATH}`, GITHUB_REPOSITORY: 'example/product',
          GITHUB_SHA: checkout, GITHUB_REF: 'refs/heads/main', GITHUB_EVENT_NAME: 'push', GITHUB_OUTPUT: output,
          MAIN_RESPONSE: JSON.stringify({ protected: true, commit: { sha: main } }),
          PRODUCT: product, SHIPPED_PATHS: '["product.go"]', RELEASE_INVENTORY: JSON.stringify(inventory) },
      });
      return readFileSync(output, 'utf8');
    };
    assert.equal(run(docs), 'mode=none\n');
    assert.match(run(shipped), /^mode=build\nversion=v0\.1\.1\n/);
    assert.equal(run(docs, shipped), 'mode=none\n');
    // Each named product has its own history.
    assert.match(run(shipped, shipped, 'forge'), /^mode=build\nversion=v0\.1\.0\n/);
    git('tag', 'forge/v0.3.0', docs);
    inventory.push({ id: 3, tag_name: 'forge/v0.3.0', target_commitish: docs, immutable: true,
      draft: false, prerelease: false });
    assert.match(run(shipped, shipped, 'forge'), /^mode=build\nversion=v0\.3\.1\nprevious-version=v0\.3\.0\n/);
    assert.match(run(shipped), /^mode=build\nversion=v0\.1\.1\n/);
    inventory.push({ id: 2, tag_name: 'v0.1.1', target_commitish: docs, immutable: false,
      draft: true, prerelease: false });
    const recovery = 'mode=recover\nversion=v0.1.1\nrelease-id=2\n';
    assert.equal(run(shipped), recovery);
    assert.equal(run(docs, shipped), recovery);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test('images get their next version from the last release and the shipped commits', () => {
  const directory = mkdtempSync(join(tmpdir(), 'plan-images-'));
  const previousDirectory = process.cwd();
  const git = (...args) => execFileSync('git', ['-c', 'user.name=t', '-c', 'user.email=t@example.com', ...args],
    { cwd: directory, encoding: 'utf8' }).trim();
  const commit = (file, message) => {
    writeFileSync(join(directory, file), message);
    git('add', '.');
    git('commit', '-qm', message);
    return git('rev-parse', 'HEAD');
  };
  try {
    git('init', '-q', '-b', 'main');
    const first = commit('app', 'feat: start');
    process.chdir(directory);
    const paths = ['.', ':(exclude)README.md'];
    assert.equal(planImages([''], first, paths).version, 'v0.1.0');
    assert.equal(planImages([], first, paths, 'v1.0.0').version, 'v1.0.0');
    git('tag', 'v1.0.0');
    assert.equal(planImages(['v1.0.0'], first, paths).version, '');
    const docs = commit('README.md', 'docs: explain');
    assert.equal(planImages(['v1.0.0'], docs, paths).version, '');
    const fix = commit('app', 'fix: repair');
    const plan = planImages(['images-abc', 'v1.0.0'], fix, paths);
    assert.deepEqual(plan, { version: 'v1.0.1', previous: 'v1.0.0', breaking: false, notes: '- fix: repair' });
    assert.equal(planImages(['v1.0.0'], commit('app', 'feat!: replace'), paths).version, 'v2.0.0');
    git('tag', 'v1.0.1', fix);
    assert.equal(planImages(['v1.0.0', 'v1.0.1'], first, paths).version, '');
  } finally {
    process.chdir(previousDirectory);
    rmSync(directory, { recursive: true });
  }
});
