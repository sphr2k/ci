#!/usr/bin/env python3
"""Render a deployment repository with platformctl, publish the result to its GitOps repository and wait for Argo CD.

`platform.yaml` names the GitOps repository. PLATFORMCTL_IMAGE in the environment of `mise.toml` pins platformctl.

A pull request runs the plan. If it is an update, it may merge only while main is what is published and the last
rollout was healthy. While a branch is published from a working tree, updates therefore wait.

A merge publishes. If Argo CD does not become healthy, the previous state is published again. main then differs from it,
so updates wait until a person has merged a fix.
"""
import base64
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tarfile
import tempfile
import time
import urllib.request

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "actions/forge"))
import forge  # noqa: E402

IMAGE = re.compile(r"(ghcr\.io/[a-z0-9_./-]+):v[0-9.]+@(sha256:[0-9a-f]{64})")
REPOSITORY = re.compile(r"https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+\.git")
UPDATE = "renovate/"
MINUTES = 25


def run(*command, **options):
    return subprocess.run(command, check=True, text=True, **options)


def read(*command, **options):
    return run(*command, stdout=subprocess.PIPE, **options).stdout.strip()


def install(directory):
    """Install the pinned platformctl. The digest covers the index, the manifest and the archive."""
    match = IMAGE.fullmatch(read("mise", "exec", "--", "printenv", "PLATFORMCTL_IMAGE"))
    if not match:
        sys.exit("::error::PLATFORMCTL_IMAGE in mise.toml must name a version and its digest")
    image, digest = match.groups()
    manifest = json.loads(read("oras", "manifest", "fetch", "--platform", "linux/amd64", f"{image}@{digest}"))
    layer, = manifest["layers"]
    archive = directory / "platformctl.tar.gz"
    run("oras", "blob", "fetch", "--output", str(archive), f"{image}@{layer['digest']}")
    with tarfile.open(archive) as content:
        content.extract("platformctl", directory, filter="data")
    archive.unlink()
    return directory / "platformctl"


def clone(directory, token):
    """Clone the GitOps repository. The token stays out of the arguments and of the clone."""
    settings = json.loads(read("mise", "exec", "--", "yq", "-o=json", ".cluster.gitops", "platform.yaml"))
    if not REPOSITORY.fullmatch(settings["repository"]):
        sys.exit("::error::unexpected GitOps repository")
    basic = forge.mask(base64.b64encode(f"x-access-token:{token}".encode()).decode())
    os.environ.update(GIT_CONFIG_COUNT="3", GIT_CONFIG_KEY_0=f"http.{settings['repository']}.extraheader",
                      GIT_CONFIG_VALUE_0=f"Authorization: Basic {basic}",
                      GIT_CONFIG_KEY_1="user.name", GIT_CONFIG_VALUE_1="github-actions[bot]",
                      GIT_CONFIG_KEY_2="user.email", GIT_CONFIG_VALUE_2="41898282+github-actions[bot]@users.noreply.github.com")
    run("git", "clone", "--quiet", "--branch", settings["revision"], settings["repository"], str(directory))
    os.environ["GITOPS_REPO"] = str(directory)


def platformctl(cli, command, root, *arguments):
    run(str(cli), "homelab", command, "gitops", "--repo-root", str(root), "--platform-file", str(root / "platform.yaml"),
        "--non-interactive", *arguments)


def published(cli, root, gitops, scratch):
    """Return what differs between the source and the published state."""
    platformctl(cli, "plan", root, "--output", str(scratch))
    run("rm", "-r", str(gitops / "rendered"))
    run("cp", "-R", f"{scratch}/.", str(gitops))
    changes = read("git", "-C", str(gitops), "status", "--porcelain")
    run("git", "-C", str(gitops), "reset", "--quiet", "--hard")
    run("git", "-C", str(gitops), "clean", "--quiet", "-ffd")
    return changes


def last_rollout(env):
    """Return the conclusion of the newest finished run of this workflow on main."""
    workflow = env["GITHUB_WORKFLOW_REF"].split("/.github/workflows/")[1].split("@")[0]
    runs = forge.call("runs", f"https://api.github.com/repos/{env['GITHUB_REPOSITORY']}/actions/workflows/{workflow}/runs"
                              "?branch=main&event=push&status=completed&per_page=1", env["GITHUB_TOKEN"])["workflow_runs"]
    return runs[0]["conclusion"] if runs else "success"


def waiting(applications, revision):
    """Return the applications that are not synced and healthy at the revision."""
    found = []
    for application in applications:
        status = application.get("status", {})
        sync, health = status.get("sync", {}), status.get("health", {}).get("status")
        if (sync.get("revision"), sync.get("status"), health) != (revision, "Synced", "Healthy"):
            found.append(f"{application['metadata']['name']}: {sync.get('status')}, {health}, {str(sync.get('revision'))[:8]}")
    return found if applications else ["no applications"]


def wait(env, revision):
    """Tell whether every application became healthy at the revision in time."""
    deadline, last = time.time() + MINUTES * 60, None
    while True:
        try:
            token = forge.identity(env, "argocd-status")
            request = urllib.request.Request(env["ARGOCD_STATUS_URL"], headers={"Authorization": f"Bearer {token}"})
            with urllib.request.urlopen(request, timeout=20) as response:
                state = waiting(json.load(response)["items"], revision)
        except (OSError, forge.Denied) as error:  # The rollout may be restarting the gateway.
            state = [f"unreachable: {error}"]
        if state != last:
            print(time.strftime("%H:%M:%S"), "\n         ".join(state) or "all applications healthy", flush=True)
            last = state
        if not state:
            return True
        if time.time() > deadline:
            return False
        time.sleep(15)


def go_back(env, previous, revision):
    """Publish the previous state as a new commit and say what happened. A newer state of somebody else stays."""
    if previous == revision:
        return "This rollout changed nothing, so there is nothing to go back to."
    with tempfile.TemporaryDirectory() as temporary, forge.leased(env, ["github"]) as credentials:
        gitops = Path(temporary) / "gitops"
        clone(gitops, credentials["GH_TOKEN"])
        git = ("git", "-C", str(gitops))
        if read(*git, "rev-parse", "HEAD") != revision:
            return "Somebody has published a newer state, which stays."
        commit = read(*git, "commit-tree", previous + "^{tree}", "-p", revision, "-m",
                      f"rollback: {revision[:8]} did not become healthy")
        run(*git, "push", "--quiet", "origin", f"{commit}:refs/heads/{read(*git, 'branch', '--show-current')}")
    return f"The state of {previous[:8]} is published again as {commit[:8]}."


def plan(env, cli, root, gitops, scratch):
    if env["BRANCH"].startswith(UPDATE):
        if last_rollout(env) != "success":
            sys.exit("::error::The last rollout failed. Updates wait until one succeeds.")
        run("git", "worktree", "add", "--quiet", "--detach", str(scratch / "main"), "HEAD^1")
        if changes := published(cli, scratch / "main", gitops, scratch / "base"):
            sys.exit(f"::error::main is not what is published. Updates wait until it is.\n{changes}")
    run("mise", "run", "check", env={**os.environ, "PLATFORMCTL": str(cli)})
    platformctl(cli, "plan", root)


def main(command, env):
    root = Path.cwd()
    with tempfile.TemporaryDirectory() as temporary, forge.leased(env, ["github"]) as credentials:
        scratch = Path(temporary)
        cli, gitops = install(scratch), scratch / "gitops"
        clone(gitops, credentials["GH_TOKEN"])
        if command == "plan":
            plan(env, cli, root, gitops, scratch)
            return
        previous = read("git", "-C", str(gitops), "rev-parse", "HEAD")
        platformctl(cli, "apply", root, "--yes")
        revision = read("git", "-C", str(gitops), "rev-parse", "HEAD")
    if not wait(env, revision):
        sys.exit(f"::error::Argo CD did not become healthy at {revision[:8]}. {go_back(env, previous, revision)} "
                 "Updates wait until a rollout succeeds.")


if __name__ == "__main__":
    try:
        main(sys.argv[1], os.environ)
    except forge.Denied as error:
        sys.exit(f"::error::{error}")
