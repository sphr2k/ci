#!/usr/bin/env python3
"""Bring a consumer's template files to the sphr2k/ci revision that Renovate has just written into its pins.

Renovate runs this in the consumer's checkout, after it changed the files and before it commits them. A failure
becomes the status renovate/artifacts on the pull request, which keeps it from being merged.
"""
from pathlib import Path
import re
import subprocess
import sys

COPIER = ("copier", "update", "--defaults", "--quiet")
PIN = re.compile(r"^ci_ref: ([0-9a-f]{40})$", re.M)


def git(*args):
    return subprocess.run(["git", "-c", "user.name=ci", "-c", "user.email=ci@localhost", *args], check=True,
                          stdout=subprocess.PIPE, text=True).stdout


def update(answers, copier=COPIER):
    """Merge the template at the answers' own ci_ref into the checkout. Return the files that conflict."""
    revision = PIN.search(Path(answers).read_text())
    if revision is None:
        raise ValueError(f"{answers} has no ci_ref")
    subprocess.run([*copier, "--answers-file", answers, "--vcs-ref", revision[1]], check=True)
    # Copier reports conflicts only in the index and exits with 0.
    return git("diff", "--name-only", "--diff-filter=U").split()


def commit():
    """Copier needs a clean checkout. These commits never leave this run."""
    git("add", "--all")
    git("commit", "--quiet", "--no-verify", "--allow-empty", "--message", "update")
    return git("rev-parse", "HEAD").strip()


def main(copier=COPIER):
    base = git("rev-parse", "HEAD").strip()
    pins = commit()
    done = False
    try:
        for answers in git("ls-files", ".copier-answers*.yml").split():
            if conflicts := update(answers, copier):
                print(f"The template of {answers} conflicts with changes in {', '.join(conflicts)}. "
                      "Run copier update by hand.", file=sys.stderr)
                return 1
            commit()
        done = True
    finally:
        if not done:
            # Renovate commits what it finds, also after a failure. Leave only its own pins, no conflict markers.
            git("reset", "--quiet", "--hard", pins)
            git("clean", "--quiet", "--force", "-d")
        git("reset", "--quiet", base)
    return 0


if __name__ == "__main__":
    sys.exit(main())
