"""Validate the integrated source before invoking its reviewed delivery module."""

from hashlib import sha1
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
from urllib.request import HTTPRedirectHandler, Request, build_opener


SHA = re.compile(r"[a-f0-9]{40}")
MODULE = re.compile(r"[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*")
REPOSITORY = re.compile(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+")
STACK = re.compile(r"[a-z0-9][a-z0-9-]{0,62}")
DIGEST = re.compile(r"sha256:[a-f0-9]{64}")
MAX_PIN_BYTES = 4096
MAX_READBACK_BYTES = 16 * 1024 * 1024
# Gateway module output that reports the reviewed plan digest or an empty plan.
UNCHANGED = "Gateway Worker components and serving versions unchanged"
EFFECTS = re.compile(r"^Gateway reviewed effects SHA-256: ([a-f0-9]{64})$", re.MULTILINE)


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def github_object(repository, token, resource, accept="application/vnd.github+json"):
    request = Request(
        f"https://api.github.com/repos/{repository}/git/{resource}",
        headers={
            "Authorization": f"Bearer {token}",
            "Accept": accept,
            "Cache-Control": "no-cache",
        },
    )
    return build_opener(NoRedirect).open(request, timeout=15)


def current_main(repository, token):
    with github_object(repository, token, "ref/heads/main") as response:
        return json.load(response)["object"]["sha"]


def git_hash(kind, data):
    return sha1(f"{kind} {len(data)}\0".encode() + data).hexdigest()


def read_tree(repository, token, oid):
    if not SHA.fullmatch(oid):
        raise ValueError("Invalid tree object ID")
    with github_object(repository, token, f"trees/{oid}") as response:
        tree = json.load(response)
    if tree["truncated"] is not False or tree["sha"] != oid:
        raise ValueError("Incomplete tree response")
    entries = {}
    records = {}
    for entry in tree["tree"]:
        path, mode, kind, child = (entry[key] for key in ("path", "mode", "type", "sha"))
        if (
            path in entries or path in {"", ".", ".."} or "/" in path or "\0" in path
            or not SHA.fullmatch(child)
            or (mode, kind) not in {
                ("040000", "tree"), ("100644", "blob"), ("100755", "blob"),
                ("120000", "blob"), ("160000", "commit"),
            }
        ):
            raise ValueError("Invalid tree entry")
        entries[path] = (mode, kind, child)
        name = path.encode()
        # Git sorts a directory as though its name ends with a slash.
        key = name + b"/" if kind == "tree" else name
        records[key] = mode.lstrip("0").encode() + b" " + name + b"\0" + bytes.fromhex(child)
    if git_hash("tree", b"".join(records[key] for key in sorted(records))) != oid:
        raise ValueError("Tree response does not reproduce its Git object")
    return entries


def pin_bytes(repository, token, revision, desired, stack):
    roots = []
    for commit in (revision, desired):
        with github_object(repository, token, f"commits/{commit}") as response:
            data = json.load(response)
        if data["sha"] != commit:
            raise ValueError("Commit response does not match the requested revision")
        roots.append(data["tree"]["sha"])

    source, target = roots
    for name in ("stacks", stack, "release-pin.json"):
        before = read_tree(repository, token, source)
        after = before.copy() if source == target else read_tree(repository, token, target)
        source_mode, source_kind, source = before.pop(name)
        target_mode, target_kind, target = after.pop(name)
        expected = ("100644", "blob") if name == "release-pin.json" else ("040000", "tree")
        if before != after or (source_mode, source_kind) != expected or (target_mode, target_kind) != expected:
            raise ValueError("Only the selected regular release pin may differ")

    with github_object(repository, token, f"blobs/{target}", "application/vnd.github.raw+json") as response:
        data = response.read(MAX_PIN_BYTES + 1)
    if len(data) > MAX_PIN_BYTES or git_hash("blob", data) != target:
        raise ValueError("Invalid release pin blob")
    return data


def unique_object(pairs):
    result = dict(pairs)
    if len(result) != len(pairs):
        raise ValueError("Duplicate JSON key")
    return result


def pin_digest(data):
    pin = json.loads(data, object_pairs_hook=unique_object)
    artifact = pin.get("artifact") if isinstance(pin, dict) else None
    if not isinstance(artifact, str):
        raise ValueError("Release pin must identify an immutable artifact")
    reference, separator, digest = artifact.partition("@")
    if not reference or not separator or any(char.isspace() for char in reference) or not DIGEST.fullmatch(digest):
        raise ValueError("Release pin must identify an immutable artifact")
    return digest


def validate(env, mode):
    module = env["DELIVERY_MODULE"]
    revision = env["GITHUB_SHA"]
    repository = env["GITHUB_REPOSITORY"]
    if not (MODULE.fullmatch(module) and SHA.fullmatch(revision) and REPOSITORY.fullmatch(repository)):
        raise ValueError("Invalid delivery module, repository or revision")
    if mode == "rollout":
        approved = env["DELIVERY_APPROVED_EFFECTS"]
        if approved and not re.fullmatch(r"[a-f0-9]{64}", approved):
            raise ValueError("Invalid approved effects digest")
        auto = env.get("DELIVERY_AUTO_APPROVE", "false")
        if auto not in {"true", "false"} or (auto == "true" and approved):
            raise ValueError("Invalid auto-approve request")

    parts = module.split(".")
    if not Path(*parts).with_suffix(".py").is_file():
        raise ValueError("Delivery module must be a local Python file")

    head = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    if revision != head:
        raise ValueError("Dispatch revision must match the checkout")
    exact = env.get("DELIVERY_EXACT_SOURCE", "false")
    if exact not in {"true", "false"}:
        raise ValueError("Invalid exact-source mode")
    if exact == "true" and (
        env["GITHUB_EVENT_NAME"] != "workflow_dispatch"
        or env["GITHUB_REF"] != "refs/heads/delivery-executor"
        or not STACK.fullmatch(env["DELIVERY_STACK"])
    ):
        raise ValueError("Exact-source requires a delivery-executor dispatch and a stack slug")
    desired = current_main(repository, env["GH_TOKEN"])
    if not SHA.fullmatch(desired) or (exact == "false" and revision != desired):
        raise ValueError("Dispatch revision must match the checkout and current main tip in default mode")
    return desired if exact == "true" else None


def run(mode, env):
    desired = validate(env, mode)
    child_env = dict(env)
    child_env.pop("DELIVERY_DESIRED_SHA", None)
    child_env.pop("DELIVERY_PIN_PATH", None)
    if desired is None:
        return invoke(mode, env, child_env)

    repository, token = env["GITHUB_REPOSITORY"], env["GH_TOKEN"]
    data = pin_bytes(repository, token, env["GITHUB_SHA"], desired, env["DELIVERY_STACK"])
    digest = pin_digest(data)
    parent = Path(env["RUNNER_TEMP"]).resolve()
    for checkout in (Path.cwd(), (Path(env["GITHUB_WORKSPACE"]) / ".ci").resolve()):
        if parent.is_relative_to(checkout):
            raise ValueError("Release pin must be staged outside both checkouts")
    with tempfile.TemporaryDirectory(prefix="delivery-pin-", dir=parent) as directory:
        path = Path(directory) / "release-pin.json"
        path.write_bytes(data)
        child_env.update(DELIVERY_DESIRED_SHA=desired, DELIVERY_PIN_PATH=str(path))
        return invoke(mode, env, child_env, desired, digest)


def rollout_pass(env, child_env, command, desired, approved):
    # One module run with its output echoed; main is rechecked around it in exact-source mode.
    if desired is not None and current_main(env["GITHUB_REPOSITORY"], env["GH_TOKEN"]) != desired:
        raise ValueError("Current main changed before delivery module execution")
    lines = []
    with subprocess.Popen(command, env={**child_env, "DELIVERY_APPROVED_EFFECTS": approved},
                          stdout=subprocess.PIPE, text=True) as process:
        for line in process.stdout:
            print(line, end="", flush=True)
            lines.append(line)
        result = process.wait()
    if desired is not None and current_main(env["GITHUB_REPOSITORY"], env["GH_TOKEN"]) != desired:
        raise ValueError("Current main changed during delivery module execution")
    return result, "".join(lines)


def auto_approve(env, child_env, command, desired):
    # Plan, apply the digest that plan reported, then require an empty second plan.
    result, output = rollout_pass(env, child_env, command, desired, "")
    if result:
        return result
    digests = EFFECTS.findall(output)
    if not digests and UNCHANGED in output:
        return 0
    if len(digests) != 1:
        raise ValueError("Plan must report exactly one effects digest")
    result, _ = rollout_pass(env, child_env, command, desired, digests[0])
    if result:
        return result
    result, output = rollout_pass(env, child_env, command, desired, "")
    if result:
        return result
    if EFFECTS.search(output) or UNCHANGED not in output:
        raise ValueError("Second plan must report no changes")
    return 0


def invoke(mode, env, child_env, desired=None, digest=None):
    command = [sys.executable, "-ESB", "-m", env["DELIVERY_MODULE"]]
    if mode == "readback":
        del child_env["GH_TOKEN"]
        directory = Path(tempfile.mkdtemp(prefix="stack-readback-", dir=env["RUNNER_TEMP"]))
        path = directory / "readback.json"
        child_env["DELIVERY_READBACK_PATH"] = str(path)
    if mode == "rollout" and env.get("DELIVERY_AUTO_APPROVE") == "true":
        return auto_approve(env, child_env, command, desired)

    if desired is not None and current_main(env["GITHUB_REPOSITORY"], env["GH_TOKEN"]) != desired:
        raise ValueError("Current main changed before delivery module execution")
    result = subprocess.call(command, env=child_env)
    if desired is not None and current_main(env["GITHUB_REPOSITORY"], env["GH_TOKEN"]) != desired:
        raise ValueError("Current main changed during delivery module execution")
    if result or mode == "rollout":
        return result
    if path.is_symlink() or not path.is_file() or path.stat().st_size > MAX_READBACK_BYTES:
        raise ValueError("Readback must produce a bounded JSON file")
    with path.open(encoding="utf-8") as file:
        evidence = json.load(file, object_pairs_hook=unique_object if desired is not None else None)
        if not isinstance(evidence, dict) or evidence.get("revision") != env["GITHUB_SHA"]:
            raise ValueError("Readback must identify the dispatched revision")
    if desired is not None and (
        evidence.get("desired_revision") != desired or evidence.get("release_digest") != digest
    ):
        raise ValueError("Readback must identify the desired revision and staged release digest")
    with open(env["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
        print(f"path={path}", file=output)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(run(sys.argv[1], os.environ))
    except (KeyError, OSError, TypeError, ValueError, subprocess.SubprocessError):
        sys.exit("Delivery preflight or evidence validation failed")
