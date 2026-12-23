#!/usr/bin/env python3
"""Open pull requests that move the sphr2k/ci pins of its consumers. Renovate runs with a short-lived Forge token.

A pull request opened with a job's own token would start no checks.
"""
import json
import os
from pathlib import Path
import subprocess

import notify_autopilot as forge

CONFIG = Path(__file__).resolve().parents[2] / ".github/renovate/consumers.json"
RENOVATE = ("ghcr.io/renovatebot/renovate:45.49.6"
            "@sha256:912af70bc66d1204339576df0100dede11b13dad290f748544c4f2afd23697b6")
PERMISSIONS = {"contents": "write", "pull_requests": "write", "workflows": "write"}


def main(env, run=subprocess.run):
    origin, *_, oidc_url, oidc_token = forge.validate_inputs(env)
    repositories = json.loads(CONFIG.read_text())["repositories"]
    with forge.installation_token(origin, oidc_url, oidc_token, repositories, PERMISSIONS) as token:
        run(["docker", "run", "--rm", "--env", "RENOVATE_TOKEN", "--env", "RENOVATE_CONFIG_FILE=/config.json",
             "--volume", f"{CONFIG}:/config.json:ro", RENOVATE],
            env={"PATH": env["PATH"], "RENOVATE_TOKEN": token}, check=True, timeout=1500)


if __name__ == "__main__":
    main(os.environ)
