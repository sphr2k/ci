#!/usr/bin/env python3
"""Find the stacks that a run plans or applies, and prepare one of them.

A stack is a directory `stacks/<name>` with its OpenTofu root in `tofu/`. What every root needs, such as the
backend, is in `stacks/*.tf`. A stack with a `release-pin.json` rolls out that release. Optional are:

- `setup.py`, which prepares what only this stack needs,
- `stack.json` with `components` and `portalConfig` for its release (see release/release_pin.py) and `cliConfig`,
  the path of the OpenTofu CLI configuration.
"""
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys

SCRIPTS = Path(__file__).resolve().parent
sys.path[:0] = [str(SCRIPTS / "release"), str(SCRIPTS.parent / "actions/forge")]
import forge  # noqa: E402
import release_pin  # noqa: E402

NAME = re.compile(r"[a-z0-9][a-z0-9-]{0,62}")
MODULE = re.compile(r'^\s*source\s*=\s*"(\.\.?/[^"]+)"', re.M)
CALLER = ".github/workflows/stacks.yml"


def modules(directory):
    """Return the local modules of an OpenTofu directory, including those they use themselves."""
    found, open_directories = set(), [directory]
    while open_directories:
        current = open_directories.pop()
        for file in current.glob("*.tf"):
            for source in MODULE.findall(file.read_text()):
                module = (current / source).resolve()
                if module not in found:
                    found.add(module)
                    open_directories.append(module)
    return found


def used_paths(root, stack):
    """Return what a stack depends on: files, and directories with a trailing slash."""
    directory = root / "stacks" / stack
    paths = {CALLER, f"stacks/{stack}/", *(f"stacks/{file.name}" for file in root.glob("stacks/*.tf"))}
    paths |= {f"{module.relative_to(root)}/" for module in modules(directory / "tofu")}
    if "cliConfig" in release_pin.config(root, stack):
        paths.add(release_pin.config(root, stack)["cliConfig"])
    # The scripts that roll out a release.
    if (directory / "release-pin.json").is_file() or (directory / "setup.py").is_file():
        paths.add("delivery/")
    return paths


def select(root, changed):
    """Return the stacks that use one of the changed files."""
    stacks = sorted(path.parent.name for path in root.glob("stacks/*/tofu") if NAME.fullmatch(path.parent.name))
    return [stack for stack in stacks
            if any(file == path or path.endswith("/") and file.startswith(path)
                   for path in used_paths(root, stack) for file in changed)]


def changed_files(root):
    """Compare with the first parent. In a pull request that is main, on main it is the state before the merge."""
    diff = ["git", "diff", "--name-only", "--no-renames", "-z", "HEAD^1", "HEAD"]
    return subprocess.run(diff, cwd=root, check=True, stdout=subprocess.PIPE, text=True).stdout.split("\0")[:-1]


def setup(root, stack, command):
    """Complete the stack's OpenTofu root and verify the pinned release for a plan. An apply uses the saved plan."""
    directory, settings = root / "stacks" / stack, release_pin.config(root, stack)
    for shared in root.glob("stacks/*.tf"):
        shutil.copy(shared, directory / "tofu")
    if command == "plan" and (directory / "release-pin.json").is_file():
        forge.export({"TF_VAR_worker_references": json.dumps(release_pin.references(root, stack), sort_keys=True)})
    if "cliConfig" in settings:
        forge.export({"TF_CLI_CONFIG_FILE": str(root / settings["cliConfig"])})
    if (directory / "setup.py").is_file():
        subprocess.run([sys.executable, "-B", directory / "setup.py", command], check=True,
                       env={**os.environ, "PYTHONPATH": str(SCRIPTS.parent / "actions/forge")})


def main(command, *arguments):
    root = Path.cwd()
    if command == "select":
        named = os.environ["STACK"]
        if named and not (NAME.fullmatch(named) and (root / "stacks" / named / "tofu").is_dir()):
            sys.exit("::error::unknown stack")
        stacks = [named] if named else select(root, changed_files(root))
        print("Stacks:", ", ".join(stacks) or "none")
        with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
            output.write(f"stacks={json.dumps(stacks)}\n")
    elif command == "setup":
        setup(root, os.environ["STACK"], *arguments)
    else:
        sys.exit("usage: tofu_stack.py select | setup plan|apply")


if __name__ == "__main__":
    main(*sys.argv[1:])
