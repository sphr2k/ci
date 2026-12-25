#!/usr/bin/env python3
"""Start the update run of this repository after a release or a rollout, with a short-lived token from Forge."""
import os
from pathlib import Path
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "actions/forge"))
import forge  # noqa: E402

UPDATES = "https://api.github.com/repos/sphr2k/ci/actions/workflows/updates.yml/dispatches"


def announce(env):
    with forge.leased(env, ["github"]) as credentials:
        forge.call("dispatch", UPDATES, credentials["GH_TOKEN"], {"ref": "main"})


if __name__ == "__main__":
    try:
        announce(os.environ)
    except forge.Denied as error:
        sys.exit(f"starting the update run failed: {error}")
