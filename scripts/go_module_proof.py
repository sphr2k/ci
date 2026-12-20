"""Publish a module check receipt only from the isolated signing job."""
import os
from pathlib import Path
import re
import subprocess


def receipt(env):
    directory = env["DIRECTORY"]
    if not re.fullmatch(r"[a-zA-Z0-9_./-]+", directory) or directory.startswith("/") or ".." in directory:
        raise ValueError("invalid module directory")
    return ":".join(env[k] for k in ("GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT", "GITHUB_SHA", "DIRECTORY"))


if __name__ == "__main__":
    value = receipt(os.environ)
    path = Path(os.environ["RUNNER_TEMP"]) / "go-source-check.txt"
    path.write_text(value + "\n")
    subprocess.run([str(Path(__file__).parent / "registry/publish.sh"), "--file", str(path),
                    "sphr2k/ci/.github/workflows/go-module-proof.yml", os.environ["REVISION"]], check=True)
    with open(os.environ["GITHUB_OUTPUT"], "a") as out:
        print("proof=" + value, file=out)
