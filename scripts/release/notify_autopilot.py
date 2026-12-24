#!/usr/bin/env python3
"""Dispatch a target GitHub workflow using a short-lived Forge-brokered installation token."""

import os
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "actions/forge"))
import forge  # noqa: E402

DEFAULT_REPOSITORY = "sphr2k/cloud"
DEFAULT_WORKFLOW = "autopilot.yml"
DEFAULT_REF = "main"

REPOSITORY = re.compile(r"[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+")
WORKFLOW = re.compile(r"[A-Za-z0-9][A-Za-z0-9_.-]*\.ya?ml|[1-9][0-9]*")
REF = re.compile(r"[A-Za-z0-9_][A-Za-z0-9_./-]*")
STACK = re.compile(r"[a-z0-9][a-z0-9-]{0,62}")


def require(condition, message):
    if not condition:
        raise ValueError(message)


def validate_inputs(env):
    target_repo = env.get("TARGET_REPOSITORY") or DEFAULT_REPOSITORY
    require(isinstance(target_repo, str) and REPOSITORY.fullmatch(target_repo) is not None and
            all(part not in (".", "..") for part in target_repo.split("/")), "invalid TARGET_REPOSITORY")

    target_workflow = env.get("TARGET_WORKFLOW") or DEFAULT_WORKFLOW
    require(isinstance(target_workflow, str) and WORKFLOW.fullmatch(target_workflow) is not None and
            ".." not in target_workflow, "invalid TARGET_WORKFLOW")

    target_ref = env.get("TARGET_REF") or DEFAULT_REF
    require(isinstance(target_ref, str) and REF.fullmatch(target_ref) is not None and
            ".." not in target_ref and "//" not in target_ref and
            not target_ref.endswith(("/", ".")), "invalid TARGET_REF")

    target_stack = env.get("TARGET_STACK", "")
    require(isinstance(target_stack, str) and (target_stack == "" or STACK.fullmatch(target_stack) is not None),
            "invalid TARGET_STACK")

    return target_repo, target_workflow, target_ref, target_stack


def notify(env):
    target_repo, target_workflow, target_ref, target_stack = validate_inputs(env)
    dispatch_url = f"https://api.github.com/repos/{target_repo}/actions/workflows/{target_workflow}/dispatches"
    dispatch_payload = {"ref": target_ref, **({"inputs": {"stack": target_stack}} if target_stack else {})}
    with forge.leased(env, ["github"]) as credentials:
        forge.call("dispatch", dispatch_url, credentials["GH_TOKEN"], dispatch_payload)


if __name__ == "__main__":
    try:
        notify(os.environ)
    except (forge.Denied, ValueError) as error:
        sys.exit(f"autopilot notification failed: {error}")
