#!/usr/bin/env python3
"""Start the autopilot of the deployment repository with a short-lived token from Forge."""
import os
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "actions/forge"))
import forge  # noqa: E402

REPOSITORY = re.compile(r"[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_][A-Za-z0-9_.-]*")


def notify(env):
    repository = env["DELIVERY_REPOSITORY"]
    forge.require(REPOSITORY.fullmatch(repository), "invalid DELIVERY_REPOSITORY")
    with forge.leased(env, ["github"]) as credentials:
        forge.call("dispatch", f"https://api.github.com/repos/{repository}/actions/workflows/autopilot.yml/dispatches",
                   credentials["GH_TOKEN"], {"ref": "main"})


if __name__ == "__main__":
    try:
        notify(os.environ)
    except forge.Denied as error:
        sys.exit(f"autopilot notification failed: {error}")
