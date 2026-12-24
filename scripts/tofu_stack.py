#!/usr/bin/env python3
"""Find the stacks that a run plans or applies, and prepare one of them.

A stack is a directory `stacks/<name>` with its OpenTofu root in `tofu/`. It may bring its own `setup.py`.
One with only a `stack.json` uses the shared `delivery/stack.py`.
"""
import json
import os
from pathlib import Path
import re
import subprocess
import sys

NAME = re.compile(r"[a-z0-9][a-z0-9-]{0,62}")
MODULE = re.compile(r'^\s*source\s*=\s*"(\.\.?/[^"]+)"', re.M)
CALLER = ".github/workflows/stacks.yml"


def setup_script(root, stack):
    directory = root / "stacks" / stack
    if (directory / "setup.py").is_file():
        return directory / "setup.py"
    return root / "delivery/stack.py" if (directory / "stack.json").is_file() else None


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
    paths = {CALLER, f"stacks/{stack}/"}
    paths |= {f"{module.relative_to(root)}/" for module in modules(root / "stacks" / stack / "tofu")}
    if setup_script(root, stack):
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
        script = setup_script(root, os.environ["STACK"])
        if script:
            sys.exit(subprocess.run([script, *arguments]).returncode)
    else:
        sys.exit("usage: tofu_stack.py select | setup plan|apply")


if __name__ == "__main__":
    main(*sys.argv[1:])
