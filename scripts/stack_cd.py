"""One trusted main checkout, one selected root, one private saved plan."""
from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import shutil
import tempfile
import time


LOCK_TIMEOUT = "-lock-timeout=30s"


class Refused(Exception):
    pass


def require(ok, message):
    if not ok:
        raise Refused(message)


def command(args, cwd, env, data=None):
    result = subprocess.run(args, cwd=cwd, env=env, input=data or b"",
                            stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    require(result.returncode == 0, f"{Path(args[0]).name} failed during {args[1]}")
    return result.stdout


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()


def pin(root):
    path = root / "release-pin.json"
    if not path.exists():
        return None
    record = json.loads(path.read_bytes())
    require(set(record) == {"artifact"} and re.fullmatch(
        r"[a-z0-9.-]+(?::[0-9]+)?/[a-z0-9._/-]+:[A-Za-z0-9_.-]+@sha256:[a-f0-9]{64}",
        record["artifact"]), "invalid artifact pin")
    return record["artifact"]


def confirmation_changes(plan, markers, confirmations):
    """Recognize only the metadata pair attached to a changed release marker."""
    if not confirmations:
        return set(), set()
    require(isinstance(confirmations, dict) and confirmations.keys() <= markers.keys(),
            "unexpected confirmation contract")
    resources = {resource["address"]: resource for resource in plan["resource_changes"]}
    admitted = set()
    deferred = set()
    for marker, spec in confirmations.items():
        require(set(spec) == {"module", "worker", "program"}, "invalid confirmation contract")
        module = spec["module"]
        require(re.fullmatch(r"[a-zA-Z_][a-zA-Z0-9_]*", module)
                and isinstance(spec["program"], list) and spec["program"]
                and all(isinstance(arg, str) and arg for arg in spec["program"]),
                "invalid readback program")
        prefix = "module." + module
        read = prefix + ".data.external.active"
        state = prefix + ".terraform_data.confirmed"
        require(read not in admitted and state not in admitted, "duplicate confirmation address")
        declaration = plan["configuration"]["root_module"]["module_calls"][module]
        require(declaration.get("depends_on") in ([marker], [marker.split("[", 1)[0]]),
                "readback must follow its release marker")
        definitions = {item["address"]: item for item in declaration["module"]["resources"]}
        require(set(definitions) == {"data.external.active", "terraform_data.confirmed"}
                and not any(item.get("provisioners") for item in definitions.values()),
                "unexpected confirmation module resources")
        trigger = resources[marker]["change"]
        readback = resources.get(read)
        confirmation = resources[state]
        require(confirmation["mode"] == "managed" and confirmation["type"] == "terraform_data"
                and confirmation["provider_name"] == "terraform.io/builtin/terraform"
                and not confirmation.get("previous_address") and not confirmation["change"].get("importing"),
                "unexpected confirmation resource")
        change = confirmation["change"]
        unchanged = trigger["actions"] == ["no-op"]
        if unchanged and (readback is None or readback["change"]["actions"] == ["no-op"]):
            require(change["actions"] == ["no-op"]
                    and change["after"]["output"]["digest"] == markers[marker],
                    "unexpected confirmation change on unchanged release")
            continue
        require((unchanged or trigger["actions"] == ["delete", "create"]) and readback is not None
                and readback["mode"] == "data" and readback["type"] == "external"
                and readback["provider_name"] == "registry.opentofu.org/hashicorp/external"
                and readback.get("action_reason") == "read_because_dependency_pending"
                and not readback.get("previous_address") and not readback["change"].get("importing"),
                "expected deferred readback after marker replacement")
        checks = [check for check in plan.get("checks", [])
                  if check.get("address", {}).get("to_display") == read]
        require(len(checks) == 1 and checks[0]["status"] == "unknown"
                and checks[0]["address"].get("kind") == "resource"
                and checks[0]["address"].get("mode") == "data",
                "missing deferred readback postcondition")
        previous, after = change["before"], change["after"]
        query = {"digest": markers[marker], "worker": spec["worker"]}
        if unchanged:
            version = previous["input"]["version_id"]
            require(re.fullmatch(r"[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}", version),
                    "invalid previous confirmation version")
            query["version_id"] = version
        read_change = readback["change"]
        require(read_change["actions"] == ["read"] and read_change["before"] is None
                and read_change["after"] == {"program": spec["program"], "working_dir": None,
                                             "query": query}
                and read_change["after_unknown"] == {"id": True, "program": [False] * len(spec["program"]),
                                                     "query": {}, "result": True},
                "unexpected readback query or computed fields")
        require(change["actions"] == ["update"]
                and previous["input"] == previous["output"]
                and set(previous["input"]) == {"digest", "version_id"}
                and previous["input"]["digest"] == trigger["before"]["triggers_replace"][0]
                and previous["triggers_replace"] is None
                and after == {"id": previous["id"], "input": {}, "triggers_replace": None}
                and change["after_unknown"] == {"input": {"digest": True, "version_id": True}, "output": True},
                "unexpected confirmation state update")
        admitted.update((read, state))
        deferred.add(read)
    return admitted, deferred


def effects(plan, deferred=()):
    require(plan["format_version"].startswith("1.") and plan["errored"] is False
            and not plan.get("deferred_changes") and plan.get("complete", True),
            "incomplete plan")
    require(all(check["status"] == "pass" or
                (check["status"] == "unknown" and check.get("address", {}).get("to_display") in deferred
                 and check["address"].get("kind") == "resource" and check["address"].get("mode") == "data")
                for check in plan.get("checks", [])),
            "unresolved precondition or check")
    return {name: plan.get(name, default) for name, default in (
        ("resource_changes", []), ("resource_drift", []), ("output_changes", {}))}


def check_hooks(plan, markers, create_only):
    # The plan omits "when". Only the consumer can attest to the actual
    # provisioner declarations on the trusted main tree.
    resources = plan["configuration"]["root_module"].get("resources", [])
    local = {item["address"]: item for item in resources if item["mode"] == "managed"}
    for address in markers:
        declaration = address.split("[", 1)[0]
        require(declaration in local, "marker outside root")
        if local[declaration].get("provisioners"):
            require(isinstance(create_only, list) and declaration in create_only,
                    "unreviewed marker provisioner")


def automatic(changes, markers, admitted=()):
    """Only the first trigger (component digest) may change on local markers."""
    require(markers and not changes["resource_drift"], "missing releases or drift")
    require(all(c["actions"] == ["no-op"] for c in changes["output_changes"].values()),
            "unexpected output change")
    pending = dict(markers)
    for resource in changes["resource_changes"]:
        change = resource["change"]
        require(not resource.get("previous_address") and not change.get("importing"),
                "unexpected move or import")
        if resource["address"] in admitted:
            continue
        if change["actions"] == ["no-op"]:
            # A retry after a completed apply must still check the expected target.
            if resource["address"] in pending:
                digest = pending.pop(resource["address"])
                require(resource["mode"] == "managed" and resource["type"] == "terraform_data"
                        and resource["provider_name"] == "terraform.io/builtin/terraform"
                        and re.fullmatch(r"sha256:[a-f0-9]{64}", digest)
                        and change["after"]["triggers_replace"][0] == digest, "stale release marker")
            continue
        require(resource["address"] in pending and resource["mode"] == "managed"
                and resource["provider_name"] == "terraform.io/builtin/terraform"
                and resource["type"] == "terraform_data"
                and change["actions"] == ["delete", "create"]
                and change["replace_paths"] == [["triggers_replace"]],
                "unexpected resource action")
        old, new = change["before"], change["after"]
        first, *rest = old["triggers_replace"]
        digest = pending.pop(resource["address"])
        require(re.fullmatch(r"sha256:[a-f0-9]{64}", digest) and digest != first
                and new["triggers_replace"] == [digest, *rest]
                and old.get("input") == new.get("input") and old.get("output") == new.get("output")
                and all(k == "id" or not unknown(v) for k, v in change["after_unknown"].items()),
                "unexpected marker change")
    require(not pending, "incomplete release plan")


def unknown(value):
    if isinstance(value, dict):
        return any(map(unknown, value.values()))
    if isinstance(value, list):
        return any(map(unknown, value))
    return value is not False


@contextmanager
def revisions(source, environ, git, head, stack, preview, inspect_review):
    prefix = f"stacks/{environ['STACK']}/"
    clean = {k: environ[k] for k in ("PATH", "HOME")}
    apply = environ["APPLY"] == "true"
    if preview is not None:
        # The trusted caller already checked the PR actor, checks and release evidence.
        # Independently restrict materialization to one data file on the current main tree.
        require(not apply and environ["GITHUB_EVENT_NAME"] == "workflow_dispatch"
                and callable(inspect_review) and re.fullmatch("[0-9a-f]{40}", preview),
                "invalid preview context")
        parents = git("rev-list", "--parents", "-1", preview).split()
        require(len(parents) == 3 and parents[:2] == [preview, head], "wrong preview base")
        path = prefix + "release-pin.json"
        changed = git("diff", "--no-renames", "--name-only", "-z", head, preview)
        require(changed == path + "\0", "unexpected preview paths")
        target = source / path
        require(target.resolve() == target and target.is_file(), "invalid preview file")
        for rev in (head, preview):
            require(git("ls-tree", rev, "--", path).startswith("100644 blob ")
                    and int(git("cat-file", "-s", rev + ":" + path)) <= 4096,
                    "invalid preview blob")
        old = target.read_bytes()
        proposed = command(["git", "cat-file", "blob", preview + ":" + path], source, clean)
        original = pin(stack)
        try:
            target.write_bytes(proposed)
            candidate = pin(stack)
            require(original.rsplit("@", 1)[0] == candidate.rsplit("@", 1)[0] and original != candidate
                    and old.replace(original.encode(), candidate.encode()) == proposed, "not a digest-only preview")
            yield head, preview, [path]
            return
        finally:
            target.write_bytes(old)

    base = git("rev-parse", "HEAD^1")
    if environ["GITHUB_EVENT_NAME"] == "push":
        require(environ["BASE"] == base, "unexpected integration base")
    changed = git("diff", "--no-renames", "--name-only", "-z", base, head).rstrip("\0").split("\0")
    if environ["GITHUB_EVENT_NAME"] == "push" and not any(
            p.startswith((prefix, "modules/")) for p in changed):
        yield base, head, None
        return
    yield base, head, changed


def deploy(source, environ, current, *, preview=None, inspect_review=None):
    name = environ["STACK"]
    require(re.fullmatch(r"[a-z0-9][a-z0-9-]{0,62}", name), "invalid stack")
    require(environ["RUNNER_ENVIRONMENT"] == "github-hosted"
            and environ["GITHUB_REF"] == "refs/heads/main"
            and environ["GITHUB_EVENT_NAME"] in ("push", "workflow_dispatch")
            and environ["APPLY"] in ("true", "false"), "unexpected execution context")
    stack = source / "stacks" / name
    # Adopt existing roots without rewriting their relative paths.
    roots = [p for p in (stack, stack / "tofu") if (p / ".terraform.lock.hcl").is_file()]
    require(len(roots) == 1, "missing or ambiguous stack root")
    root = roots[0]
    require(not os.path.lexists(root / "errored.tfstate"), "unresolved local recovery state")
    binary = shutil.which("tofu", path=environ["PATH"])
    require(binary, "OpenTofu unavailable")
    lock = root / ".terraform.lock.hcl"
    require(root.resolve() == root and lock.is_file() and not lock.is_symlink(),
            "missing root or provider lock")
    head = environ["GITHUB_SHA"]
    clean = {k: environ[k] for k in ("PATH", "HOME")}
    def git(*args):
        return command(["git", *args], source, clean).decode().strip()
    require(re.fullmatch("[0-9a-f]{40}", head) and git("rev-parse", "HEAD") == head,
            "wrong checkout")
    git("ls-files", "--error-unmatch", str(lock.relative_to(source)))
    require(current() == head, "stale main")
    require(not git("status", "--porcelain", "--untracked-files=no"), "modified checkout")
    main = head
    apply = environ["APPLY"] == "true"
    with revisions(source, environ, git, head, stack, preview, inspect_review) as (base, head, changed):
        if changed is None:
            return "unaffected"
        intent = dict(stack=name, head=head, base=base, artifact=pin(stack), apply=apply)
        def adapter(operation, payload):
            return command([str(source / "delivery" / "stack"), operation], source,
                           environ, canonical(payload))
        # The consumer owns evidence verification, policy, approvals and scoped exchange.
        grant = json.loads(adapter("prepare", intent))
        require(grant["intent"] == intent and grant["mode"] in ("automatic", "reviewed"),
                "mismatched authorization")
        if preview is not None:
            require(grant["mode"] == "automatic", "preview requires automatic release policy")
        if intent["artifact"]:
            require(grant["verified"] == intent["artifact"], "unverified artifact")
        if grant["mode"] == "automatic":
            require(intent["artifact"] and changed == [f"stacks/{name}/release-pin.json"],
                    "automatic integration requires a pin-only change")
        require(isinstance(grant["environment"], dict)
                and all(re.fullmatch(r"[A-Z_][A-Za-z0-9_]*", key) and
                        key not in {"PATH", "HOME", "TF_WORKSPACE", "TF_CLI_CONFIG_FILE"}
                        and not key.startswith(("TF_CLI_ARGS", "LD_", "DYLD_", "ACTIONS_", "GITHUB_"))
                        for key in grant["environment"]), "unexpected credential environment")
        def fresh():
            require(type(grant["expires"]) is int and grant["expires"] > time.time() + 60,
                    "insufficient credential lifetime")
            require(current() == main, "stale main")
        fresh()
        with tempfile.TemporaryDirectory(prefix="stack-cd-") as directory:
            saved = Path(directory) / "plan"
            env = {**clean, **grant["environment"], "TF_IN_AUTOMATION": "1",
                   "TF_INPUT": "0", "TF_DATA_DIR": str(Path(directory) / "data")}
            def tofu(*args):
                return command([binary, *args], root, env)
            tofu("init", "-lockfile=readonly", "-input=false")
            tofu("validate")
            tofu("plan", "-input=false", LOCK_TIMEOUT, f"-out={saved}")
            checksum = hashlib.sha256(saved.read_bytes()).digest()
            plan = json.loads(tofu("show", "-json", str(saved)))
            if grant["mode"] == "automatic":
                admitted, deferred = confirmation_changes(plan, grant["markers"], grant.get("confirmations"))
                changes = effects(plan, deferred)
                check_hooks(plan, grant["markers"], grant.get("createOnly"))
                automatic(changes, grant["markers"], admitted)
            else:
                changes = effects(plan)
            review = dict(intent=intent, effects=changes, mode=grant["mode"])
            decision = json.loads(adapter("review", review))
            require(decision == {"approved": hashlib.sha256(canonical(review)).hexdigest()},
                    "unapproved plan")
            if inspect_review is not None:
                require(inspect_review(canonical(review)) is True, "consumer rejected plan comparison")
                fresh()
            if not apply:
                return "planned"
            fresh()
            require(hashlib.sha256(saved.read_bytes()).digest() == checksum, "changed saved plan")
            tofu("apply", "-input=false", LOCK_TIMEOUT, str(saved))
            adapter("readback", intent)
            return "verified"


if __name__ == "__main__":
    def main_sha():
        repo = os.environ["GITHUB_REPOSITORY"]
        return command(["gh", "api", f"repos/{repo}/git/ref/heads/main", "--jq", ".object.sha"],
                       Path.cwd(), os.environ).decode().strip()
    try:
        print(deploy(Path.cwd() / "source", os.environ, main_sha))
    except Refused as exc:
        sys.exit(str(exc))
    except Exception:
        sys.exit("invalid stack response or tooling failure")
