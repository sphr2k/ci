"""Sign a receipt for the module check, and verify it in the jobs that rely on it."""
import os
from pathlib import Path
import re
import subprocess
import sys
import time

SCRIPTS = Path(__file__).parent
WORKFLOW = "sphr2k/ci/.github/workflows/go-module-proof.yml"


def receipt(env):
    directory = env["DIRECTORY"]
    if not re.fullmatch(r"[a-zA-Z0-9_./-]+", directory) or directory.startswith("/") or ".." in directory:
        raise ValueError("invalid module directory")
    return ":".join(env[k] for k in ("GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT", "GITHUB_SHA", "DIRECTORY"))


def verify(value, path, env):
    if env["PROOF"] != value:
        sys.exit("::error title=Missing source proof::It belongs to another attempt, commit or module. "
                 "Evidence is bound to one attempt: use \"Re-run all jobs\".")
    command = [sys.executable, "-B", str(SCRIPTS / "registry_verify.py"), "--file", str(path),
               "--repo", env["GITHUB_REPOSITORY"], "--source", env["GITHUB_SHA"], "--ref", env["GITHUB_REF"],
               "--workflow", WORKFLOW, "--revision", env["REVISION"],
               "--run", env["GITHUB_RUN_ID"], "--attempt", env["GITHUB_RUN_ATTEMPT"]]
    # The registry can take a moment to list new evidence.
    for delay in (0, 3, 10):
        time.sleep(delay)
        if subprocess.run(command, stdout=subprocess.DEVNULL).returncode == 0:
            return
    sys.exit("The source proof has no valid signature")


def main(command, env):
    value = receipt(env)
    path = Path(env["RUNNER_TEMP"]) / "go-source-check.txt"
    path.write_text(value + "\n")
    if command == "verify":
        verify(value, path, env)
        return
    subprocess.run([str(SCRIPTS / "registry/publish.sh"), "--file", str(path), WORKFLOW, env["REVISION"]], check=True)
    with open(env["GITHUB_OUTPUT"], "a") as out:
        print("proof=" + value, file=out)


if __name__ == "__main__":
    main(sys.argv[1], os.environ)
