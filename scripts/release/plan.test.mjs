import assert from 'node:assert/strict';
import test from 'node:test';
import { releasePolicy, validateTitle } from './plan.mjs';

const plan = (previous, changes, approve = false) => {
  const { version, breaking } = releasePolicy(previous, changes, approve);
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
  for (const message of ['fix(api)!: remove field', 'refactor(api): remove field\n\nBREAKING CHANGE: new API',
    'feat!: replace API\n\nBREAKING-CHANGE: migrate before updating']) {
    assert.deepEqual(plan('v0.2.3', [message]), { version: 'v0.3.0', breaking: true });
    assert.deepEqual(plan('v1.2.3', [message]), { version: 'v2.0.0', breaking: true });
  }
});

test('manual approval can only perform the one-time transition with shipped changes', () => {
  assert.deepEqual(plan('v0.9.4', ['fix: correct output'], true), { version: 'v1.0.0', breaking: false });
  for (const [previous, changes] of [[undefined, ['feat: first']], ['v0.9.4', []], ['v1.0.0', ['feat: second']]]) {
    assert.throws(() => plan(previous, changes, true));
  }
});

test('pull request titles use the same Conventional Commits parser', () => {
  assert.doesNotThrow(() => validateTitle('feat(runtime)!: migrate identity'));
  assert.doesNotThrow(() => validateTitle('chore(deps): update build input'));
  for (const title of ['new feature', 'feat: ', 'unrecognized: attempt']) {
    assert.throws(() => validateTitle(title));
  }
});
