import { execFileSync, spawnSync } from 'node:child_process';
import { appendFileSync } from 'node:fs';
import { pathToFileURL } from 'node:url';
import conventionalCommits from 'conventional-changelog-conventionalcommits';
import { CommitParser } from 'conventional-commits-parser';
import semver from 'semver';

const parser = new CommitParser(conventionalCommits().parser);
const stable = /^v(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)$/;
const sha = /^[a-f0-9]{40}$/;
const productName = /^[a-z0-9]+(?:-[a-z0-9]+)*$/;
const conventionalTypes = new Set([
  'build', 'chore', 'ci', 'docs', 'feat', 'fix', 'perf', 'refactor', 'revert',
  'security', 'style', 'test',
]);

export function validateTitle(title) {
  const { type, subject } = parser.parse(title);
  if (!conventionalTypes.has(type?.toLowerCase()) || !subject?.trim()) {
    throw new Error('Use a Conventional Commit pull request title, such as fix(cli): validate output.');
  }
}

export function releasePolicy(previous, changes, approveV1) {
  const commits = changes.map(message => parser.parse(message));
  const breaking = commits.some(commit => commit.notes.length > 0);
  if (approveV1) {
    if (!previous || semver.major(previous) !== 0 || !commits.length) {
      throw new Error('The one-time v1 approval requires an existing 0.x release and shipped changes.');
    }
    return { version: 'v1.0.0', breaking, commits };
  }
  if (!previous) return { version: 'v0.1.0', breaking, commits };
  if (!commits.length) return { version: '', breaking: false, commits };

  // Paths determine whether a commit changes shipping inputs. Other changes
  // (including refactors, security/build changes and legacy merges) bump patch.
  const feature = commits.some(commit => commit.type?.toLowerCase() === 'feat');
  const bump = breaking && semver.major(previous) > 0 ? 'major' :
    breaking || feature ? 'minor' : 'patch';
  return { version: `v${semver.inc(previous, bump)}`, breaking, commits };
}

function run(command, args) {
  return execFileSync(command, args, { encoding: 'utf8', maxBuffer: 8 * 1024 * 1024 }).trimEnd();
}
const git = (...args) => run('git', args);
const gh = (...args) => run('gh', ['api', ...args]);

function ancestor(older, newer) {
  return spawnSync('git', ['merge-base', '--is-ancestor', older, newer]).status === 0;
}

// Releases and tags of a named product are PRODUCT/vX.Y.Z. Planning uses the plain version.
function stableHistory(releases, head, prefix) {
  const tagNames = git('tag', '--list', `${prefix}v*`).split('\n').filter(Boolean)
    .map(tag => tag.slice(prefix.length)).filter(tag => stable.test(tag));
  const stableNames = new Set(releases.map(release => release.tag_name));
  if (tagNames.some(tag => !stableNames.has(tag)) || stableNames.size !== releases.length) {
    throw new Error('The product tag/release inventory contains an untracked or duplicate version.');
  }
  for (const release of releases) {
    const source = release.target_commitish;
    if (release.prerelease || !sha.test(source) || !ancestor(source, head)) {
      throw new Error(`Invalid product release identity for ${release.tag_name}.`);
    }
    if (tagNames.includes(release.tag_name)) {
      const tagged = git('rev-parse', `refs/tags/${prefix}${release.tag_name}^{commit}`);
      if (tagged !== source) throw new Error(`Product tag conflict for ${release.tag_name}.`);
    } else if (!release.draft) {
      throw new Error(`Published release ${release.tag_name} has no Git tag.`);
    }
    if (!release.draft && !release.immutable) {
      throw new Error(`Published product release ${release.tag_name} is mutable.`);
    }
  }
  return releases.sort((left, right) => semver.rcompare(left.tag_name, right.tag_name));
}

function output(values) {
  appendFileSync(process.env.GITHUB_OUTPUT, Object.entries(values)
    .map(([key, value]) => `${key}=${value}\n`).join(''));
}

function notesFor(commits) {
  if (!commits.length) return 'Initial verified product release.';
  const lines = commits.flatMap(commit => [
    `- ${commit.header}`,
    ...commit.notes.map(note => `  - **Breaking change** ${note.text.replaceAll('\n', ' ')}`),
  ]);
  const notes = lines.join('\n');
  if (notes.length > 28_000) throw new Error('Release notes exceed the supported reservation size.');
  return notes;
}

function plan() {
  const { GITHUB_REPOSITORY: repo, GITHUB_SHA: source, GITHUB_REF: ref,
    GITHUB_EVENT_NAME: event, APPROVE_V1: approveV1, SHIPPED_PATHS: rawPaths, PRODUCT: product = '' } = process.env;
  if (product && !productName.test(product)) throw new Error('Invalid product name.');
  const prefix = product && `${product}/`;
  if (!/^[\w.-]+\/[\w.-]+$/.test(repo) || !sha.test(source) || ref !== 'refs/heads/main' ||
      !['push', 'schedule', 'workflow_dispatch'].includes(event) || git('rev-parse', 'HEAD') !== source) {
    throw new Error('Release planning requires the protected main workflow checkout.');
  }
  const main = JSON.parse(gh(`repos/${repo}/branches/main`));
  if (!main.protected || !sha.test(main.commit.sha)) throw new Error('Release branch must be protected.');
  const releases = JSON.parse(process.env.RELEASE_INVENTORY)
    .filter(release => release.tag_name.startsWith(prefix))
    .map(release => ({ ...release, tag_name: release.tag_name.slice(prefix.length) }))
    .filter(release => stable.test(release.tag_name));
  if (main.commit.sha !== source) {
    // A rerun for the original source may recover its own reservation. It
    // must not allocate a new version while protected main has moved on.
    const drafts = releases.filter(release => release.draft);
    if (drafts.length === 1 && drafts[0].target_commitish === source) {
      return output({ mode: 'recover', version: drafts[0].tag_name, 'release-id': drafts[0].id });
    }
    return output({ mode: 'none' });
  }

  const history = stableHistory(releases, source, prefix);
  const unfinished = history.filter(release => release.draft);
  const previous = history.find(release => !release.draft);
  if (unfinished.length > 1 || unfinished.length && history[0] !== unfinished[0]) {
    throw new Error('Resolve conflicting product release reservations before building another release.');
  }
  if (unfinished.length) {
    const draft = unfinished[0];
    return output({ mode: 'recover', version: draft.tag_name, 'release-id': draft.id });
  }

  const paths = JSON.parse(rawPaths);
  if (!Array.isArray(paths) || !paths.length || !paths.every(path => typeof path === 'string')) {
    throw new Error('Configure the shipped build-input paths.');
  }
  const changed = [];
  if (previous) {
    for (const commit of git('rev-list', '--first-parent', '--reverse',
      `${previous.target_commitish}..${source}`).split('\n').filter(Boolean)) {
      if (git('diff', '--name-only', `${commit}^1`, commit, '--', ...paths)) {
        changed.push(git('show', '-s', '--format=%B', commit));
      }
    }
  }
  const release = releasePolicy(previous?.tag_name, changed, event === 'workflow_dispatch' && approveV1 === 'true');
  if (!release.version) return output({ mode: 'none' });
  output({ mode: 'build', version: release.version, 'previous-version': previous?.tag_name ?? '',
    breaking: release.breaking, notes: Buffer.from(notesFor(release.commits)).toString('base64') });
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  if (process.argv[2] === 'title') validateTitle(process.env.PR_TITLE);
  else plan();
}
