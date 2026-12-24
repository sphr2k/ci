#!/usr/bin/env python3
"""Pin the newest release of every stack and start its rollout. Runs in a checkout of the deployment repository.

The channel tag of a release record is only a hint. tofu-stack.yml verifies the pinned record before it plans.
"""
import argparse
import base64
import json
import os
from pathlib import Path
import re
import time
import urllib.error
import urllib.request

import release_pin

WORKFLOW = "stacks.yml"
DIGEST = re.compile(r"sha256:[0-9a-f]{64}")


def github_api(repo: str, token: str):
    """Return a callable for GitHub REST API calls scoped to one repository."""
    def call(method: str, path: str, body=None):
        request = urllib.request.Request(
            f"https://api.github.com/repos/{repo}{path}",
            method=method,
            data=None if body is None else json.dumps(body).encode(),
            headers={
                "Authorization": "Bearer " + token,
                "Accept": "application/vnd.github+json",
            },
        )
        with urllib.request.urlopen(request, timeout=30) as response:
            raw = response.read()
        return json.loads(raw) if raw else None

    return call


def ghcr_client(image_repo: str):
    """Return helpers for an anonymous GHCR pull token: a tag's digest and JSON reads."""
    with urllib.request.urlopen(
        f"https://ghcr.io/token?service=ghcr.io&scope=repository:{image_repo}:pull", timeout=30
    ) as response:
        anonymous = json.load(response)["token"]

    def head_digest(tag: str) -> str:
        head = urllib.request.Request(
            f"https://ghcr.io/v2/{image_repo}/manifests/{tag}",
            method="HEAD",
            headers={
                "Authorization": "Bearer " + anonymous,
                "Accept": "application/vnd.oci.image.manifest.v1+json, application/vnd.oci.image.index.v1+json",
            },
        )
        with urllib.request.urlopen(head, timeout=30) as response:
            digest = response.headers["Docker-Content-Digest"]
        if not DIGEST.fullmatch(digest or ""):
            raise ValueError(f"unexpected digest for {image_repo}: {digest}")
        return digest

    def fetch_json(path: str, accept: str):
        request = urllib.request.Request(
            f"https://ghcr.io/v2/{image_repo}/{path}",
            headers={"Authorization": "Bearer " + anonymous, "Accept": accept},
        )
        with urllib.request.urlopen(request, timeout=30) as response:
            return json.load(response)

    return head_digest, fetch_json


def configured_components(portal: str) -> set[str]:
    """Extract managed server and standalone worker IDs from a portal.yaml document."""
    configured = set(
        re.findall(r"^  - id: ([a-z0-9-]+)\n(?:(?!  - id: ).*\n)*?    deployment: managed", portal, re.M)
    )
    if "\nworkers:\n" in portal:
        configured |= set(re.findall(r"^  - id: ([a-z0-9-]+)\n", portal.split("\nworkers:\n", 1)[1], re.M))
    configured.update(re.findall(r"^      containerImage: ([a-z0-9-]+)$", portal, re.M))
    return configured


def _pin_main(api, pin_file: str, message: str, content: str, wanted: str, sha: str):
    for attempt in range(3):
        try:
            return api("PUT", "/contents/" + pin_file, {
                "message": message, "branch": "main", "sha": sha, "content": content,
            })["commit"]["sha"]
        except urllib.error.HTTPError as error:
            if error.code < 500 or attempt == 2:
                raise
            time.sleep(10 * (attempt + 1))
            now = api("GET", "/contents/" + pin_file + "?ref=main")
            if json.loads(base64.b64decode(now["content"]))["artifact"] == wanted:
                return None  # the failed write had landed
            sha = now["sha"]


def _open_or_update_pr(
    api, repo: str, stack_name: str, pin_file: str, portal_config: str,
    branch: str, message: str, content: str, wanted: str, current: dict,
    unknown: list[str], missing: list[str],
) -> None:
    try:
        api("GET", "/git/ref/heads/" + branch)
    except urllib.error.HTTPError as error:
        if error.code != 404:
            raise
        main_sha = api("GET", "/git/ref/heads/main")["object"]["sha"]
        api("POST", "/git/refs", {"ref": "refs/heads/" + branch, "sha": main_sha})
        branch_pin = current
        branch_pinned = json.loads(base64.b64decode(current["content"]))["artifact"]
    else:
        branch_pin = api("GET", f"/contents/{pin_file}?ref={branch}")
        branch_pinned = json.loads(base64.b64decode(branch_pin["content"]))["artifact"]

    if branch_pinned != wanted:
        api("PUT", "/contents/" + pin_file, {
            "message": message, "branch": branch, "sha": branch_pin["sha"], "content": content,
        })

    owner = repo.split("/", 1)[0]
    prs = api("GET", f"/pulls?state=open&head={owner}:{branch}&base=main")
    if prs:
        print(f"PR already open for {stack_name} on {branch}")
        return

    details = []
    if unknown:
        details.append(f"- Components in release missing from `{portal_config}`: {', '.join(unknown)}")
    if missing:
        details.append(f"- Components declared in `{portal_config}` missing from release: {', '.join(missing)}")
    body = (
        f"Release `{wanted}` components differ from `{portal_config}` for stack `{stack_name}`.\n\n"
        + "\n".join(details)
        + f"\n\nUpdate `{portal_config}` in this pull request before merging."
    )
    api("POST", "/pulls", {"title": message, "head": branch, "base": "main", "body": body})
    print(f"opened PR for {stack_name} on {branch}")


def process_stack(root: Path, stack_name: str, *, repo: str, api, ghcr_factory=ghcr_client) -> None:
    """Resolve the newest release for one stack and either pin+dispatch or open/update a PR."""
    pins = release_pin.pinned(root)
    release_repo, channel = pins[stack_name]
    pin_file = f"stacks/{stack_name}/release-pin.json"
    portal_config = release_pin.config(root, stack_name).get("portalConfig")
    if portal_config:
        portal_config = f"stacks/{stack_name}/{portal_config}"
    declared = release_pin.components(root, stack_name)
    # Components of the same release that other stacks roll out.
    claimed = {component for name, pin in pins.items() if name != stack_name and pin == pins[stack_name]
               for component in release_pin.components(root, name)}

    image_repo = f"{release_repo}-release"
    image = f"ghcr.io/{image_repo}:{channel}"
    head_digest, fetch_json = ghcr_factory(image_repo)
    latest = head_digest(channel)
    if not DIGEST.fullmatch(latest):
        raise ValueError(f"unexpected digest for {image_repo}: {latest}")

    current = api("GET", f"/contents/{pin_file}?ref=main")
    pinned = json.loads(base64.b64decode(current["content"]))["artifact"]
    wanted = f"{image}@{latest}"
    release = latest[7:19]

    unknown: list[str] = []
    missing: list[str] = []
    manifest = fetch_json(f"manifests/{latest}", "application/vnd.oci.image.manifest.v1+json")
    record = fetch_json(f"blobs/{manifest['layers'][0]['digest']}", "application/json")
    components = set(record["artifacts"])
    if declared - components:
        print(f"::warning::{stack_name}: release {release} does not contain "
              + ", ".join(sorted(declared - components)) + "; not pinned")
        return
    if portal_config:
        portal = base64.b64decode(api("GET", f"/contents/{portal_config}?ref=main")["content"]).decode()
        configured = configured_components(portal)
        unknown = sorted(components - configured - claimed)
        missing = sorted(configured - components)
        if unknown:
            print(f"::warning::{stack_name}: release {release} has undeclared components in {portal_config}: "
                  + ", ".join(unknown))
        if missing:
            print(f"::warning::{stack_name}: release {release} is missing declared components in {portal_config}: "
                  + ", ".join(missing))

    message = f"chore({stack_name}): pin release {release}"
    content = base64.b64encode((json.dumps({"artifact": wanted}, indent=2) + "\n").encode()).decode()

    if unknown or missing:
        if pinned == wanted:
            print(f"{stack_name}: {wanted} is already pinned on main and components differ; nothing to do")
            return
        _open_or_update_pr(
            api, repo, stack_name, pin_file, portal_config, f"autopilot/{stack_name}-release-{release}", message, content, wanted, current, unknown, missing
        )
        return

    main_sha = None
    if pinned != wanted:
        main_sha = _pin_main(api, pin_file, message, content, wanted, current["sha"])
        print("pinned", wanted)

    main_sha = main_sha or api("GET", "/git/ref/heads/main")["object"]["sha"]
    # The run-name of a dispatched run is its stack.
    runs = api("GET", f"/actions/workflows/{WORKFLOW}/runs?branch=main&event=workflow_dispatch&per_page=100")["workflow_runs"]
    runs = [run for run in runs if run["display_title"] == stack_name]
    if runs and runs[0]["status"] != "completed":
        print(f"a {stack_name} run is in progress, nothing to start")
    elif runs and runs[0]["head_sha"] == main_sha:
        print("main", main_sha[:7], "was already dispatched by run", runs[0]["id"], runs[0]["conclusion"])
    else:
        api("POST", f"/actions/workflows/{WORKFLOW}/dispatches", {"ref": "main", "inputs": {"stack": stack_name}})
        print(f"dispatched {stack_name} for", main_sha[:7])


def main(argv=None, *, env=None, root: Path | None = None, api_factory=github_api, ghcr_factory=ghcr_client) -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--stack", default="", help="Only this stack. Empty takes every stack with a release")
    stack = parser.parse_args(argv).stack
    env = os.environ if env is None else env
    root = root or Path.cwd()
    stacks = list(release_pin.pinned(root))
    if stack and stack not in stacks:
        raise SystemExit(f"autopilot: no stack {stack!r} with a release")
    api = api_factory(env["REPO"], env["GITHUB_TOKEN"])
    for name in [stack] if stack else stacks:
        process_stack(root, name, repo=env["REPO"], api=api, ghcr_factory=ghcr_factory)


if __name__ == "__main__":
    main()
