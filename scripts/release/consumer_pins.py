#!/usr/bin/env python3
"""Open pull requests that move sphr2k/ci's consumers to its current revision: their pins and their template files.

Renovate runs with a short-lived Forge token.

A pull request opened with a job's own token would start no checks.
"""
import json
import os
from pathlib import Path
import subprocess

import notify_autopilot as forge

ROOT = Path(__file__).resolve().parents[2]
CONFIG = ROOT / ".github/renovate/consumers.json"
RENOVATE = ("ghcr.io/renovatebot/renovate:45.49.6"
            "@sha256:912af70bc66d1204339576df0100dede11b13dad290f748544c4f2afd23697b6")
# copier_update.py runs in the container after every change to a consumer's pins.
COMMAND = "install-tool python 3.15.1 && install-tool copier 9.19.2 && exec renovate"
# Without the status of a failed template update, the second run would merge the pull request.
PERMISSIONS = {"contents": "write", "pull_requests": "write", "statuses": "write", "workflows": "write"}


def main(env, run=subprocess.run):
    origin, *_, oidc_url, oidc_token = forge.validate_inputs(env)
    repositories = json.loads(CONFIG.read_text())["repositories"]
    with forge.installation_token(origin, oidc_url, oidc_token, repositories, PERMISSIONS) as token:
        run(["docker", "run", "--rm", "--env", "RENOVATE_TOKEN", "--env", "RENOVATE_CONFIG_FILE=/config.json",
             "--volume", f"{CONFIG}:/config.json:ro", "--volume", f"{ROOT / 'scripts/renovate'}:/ci:ro",
             RENOVATE, "bash", "-ec", COMMAND],
            env={"PATH": env["PATH"], "RENOVATE_TOKEN": token}, check=True, timeout=1500)


if __name__ == "__main__":
    main(os.environ)
