"""Validate the integrated source before invoking its reviewed delivery module."""

import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
from urllib.request import HTTPRedirectHandler, Request, build_opener


SHA = re.compile(r"[a-f0-9]{40}")
MODULE = re.compile(r"[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*")
REPOSITORY = re.compile(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+")
MAX_READBACK_BYTES = 16 * 1024 * 1024


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def current_main(repository, token):
    request = Request(
        f"https://api.github.com/repos/{repository}/git/ref/heads/main",
        headers={"Authorization": f"Bearer {token}", "Accept": "application/vnd.github+json"},
    )
    with build_opener(NoRedirect).open(request, timeout=15) as response:
        return json.load(response)["object"]["sha"]


def validate(env, mode):
    module = env["DELIVERY_MODULE"]
    revision = env["GITHUB_SHA"]
    repository = env["GITHUB_REPOSITORY"]
    if not (MODULE.fullmatch(module) and SHA.fullmatch(revision) and REPOSITORY.fullmatch(repository)):
        raise ValueError("Invalid delivery module, repository or revision")
    if mode == "rollout":
        approved = env["DELIVERY_APPROVED_EFFECTS"]
        if approved and not re.fullmatch(r"[a-f0-9]{64}", approved):
            raise ValueError("Invalid approved effects digest")

    parts = module.split(".")
    if not Path(*parts).with_suffix(".py").is_file():
        raise ValueError("Delivery module must be a local Python file")

    head = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    if revision != head or revision != current_main(repository, env["GH_TOKEN"]):
        raise ValueError("Dispatch revision must match the checkout and current main tip")


def run(mode, env):
    validate(env, mode)
    command = [sys.executable, "-ESB", "-m", env["DELIVERY_MODULE"]]
    if mode == "rollout":
        return subprocess.call(command, env=env)

    child_env = dict(env)
    del child_env["GH_TOKEN"]
    directory = Path(tempfile.mkdtemp(prefix="stack-readback-", dir=env["RUNNER_TEMP"]))
    path = directory / "readback.json"
    child_env["DELIVERY_READBACK_PATH"] = str(path)
    result = subprocess.call(command, env=child_env)
    if result:
        return result
    if path.is_symlink() or not path.is_file() or path.stat().st_size > MAX_READBACK_BYTES:
        raise ValueError("Readback must produce a bounded JSON file")
    with path.open(encoding="utf-8") as file:
        evidence = json.load(file)
        if not isinstance(evidence, dict) or evidence.get("revision") != env["GITHUB_SHA"]:
            raise ValueError("Readback must identify the dispatched revision")
    with open(env["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
        print(f"path={path}", file=output)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(run(sys.argv[1], os.environ))
    except (KeyError, OSError, ValueError, subprocess.SubprocessError):
        sys.exit("Delivery preflight or evidence validation failed")
