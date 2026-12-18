#!/usr/bin/env python3
"""Verify local bytes or a raw OCI manifest against GHCR referrer bundles."""
import argparse
import contextlib
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import threading
import time
from types import SimpleNamespace

import oci_bundles as oci

ATTESTATION_LOCK = threading.Lock()
# Set by a top-level release process; its child processes inherit it and verify against the same fixed root.
TRUSTED_ROOT_ENV = "RELEASE_TRUSTED_ROOT"
ISSUER = "https://token.actions.githubusercontent.com"
PROVENANCE = "https://slsa.dev/provenance/v1"
FILE_TYPE = "application/vnd.sphr2k.ci.file.v1"


def verify_all(args, work, predicates):
    """Read one subject snapshot. Each predicate still requires its own gh verification."""
    for value in (args.source, args.revision):
        if not isinstance(value, str) or not re.fullmatch("[0-9a-f]{40}", value):
            raise ValueError("expected immutable source and signer revisions")
    for value in (args.run, args.attempt):
        if not isinstance(value, str) or not re.fullmatch("[1-9][0-9]*", value):
            raise ValueError("invalid invocation")
    if not predicates or len(set(predicates)) != len(predicates):
        raise ValueError("expected distinct predicate types")
    if args.file or getattr(args, "installer_qualification", False):
        raise ValueError("component snapshot verification requires an OCI subject")
    return verify(SimpleNamespace(**{**vars(args), "predicates": predicates}), work)


def fetch_trusted_root(directory):
    """Write gh's trusted root once to a private file. Any failure raises; verification never skips."""
    for attempt in range(3):
        try:
            data = subprocess.check_output(["gh", "attestation", "trusted-root"])
            break
        except subprocess.CalledProcessError:
            if attempt == 2:
                raise
            time.sleep(2 * (attempt + 1))
    entries = [json.loads(line) for line in data.splitlines() if line.strip()]
    if not entries or not all(isinstance(entry, dict) for entry in entries):
        raise ValueError("gh returned no trusted root")
    path = Path(directory) / "trusted_root.jsonl"
    path.write_bytes(data)
    return path


@contextlib.contextmanager
def pinned_trusted_root():
    """Pin one trusted root for this process and its children. A nested caller reuses the existing pin."""
    if os.environ.get(TRUSTED_ROOT_ENV):
        yield os.environ[TRUSTED_ROOT_ENV]
        return
    with tempfile.TemporaryDirectory() as directory:
        os.environ[TRUSTED_ROOT_ENV] = str(fetch_trusted_root(Path(directory)))
        try:
            yield os.environ[TRUSTED_ROOT_ENV]
        finally:
            del os.environ[TRUSTED_ROOT_ENV]


def verification_lock(root):
    """gh's shared trusted-root cache races without a pinned root. A fixed root needs no serialization."""
    return contextlib.nullcontext() if root else ATTESTATION_LOCK


def file_target(repo, path):
    with path.open("rb") as stream:
        hasher = hashlib.sha256()
        for block in iter(lambda: stream.read(1024 * 1024), b""):
            hasher.update(block)
        digest = hasher.hexdigest()
    return f"ghcr.io/{repo.lower()}-evidence", f"file-{digest}"


def file_subject(repo, path):
    image, tag = file_target(repo, path)
    digest = oci.oras("resolve", f"{image}:{tag}").decode().strip()
    manifest = json.loads(oci.fetch(image, digest, "manifest", "fetch"))
    layer, = manifest["layers"]
    if (manifest["schemaVersion"] != 2 or manifest["artifactType"] != FILE_TYPE or
            layer["digest"] != "sha256:" + tag.removeprefix("file-") or
            layer["size"] != path.stat().st_size):
        raise ValueError("file evidence manifest does not describe the expected bytes")
    return image, digest


def installer_invocation(args, result):
    """Match the signed qualification to its certificate and original release."""
    verified = result["verificationResult"]
    cert = verified["signature"]["certificate"]
    predicate = verified["statement"]["predicate"]
    revision = cert["sourceRepositoryDigest"]
    invocation = cert["runInvocationURI"]
    if (not re.fullmatch(r"[a-f0-9]{40}", revision)
            or cert["buildSignerDigest"] != revision
            or not re.fullmatch(rf"https://github.com/{re.escape(args.repo)}/actions/runs/[1-9][0-9]*/attempts/[1-9][0-9]*", invocation)
            or predicate.get("qualification") != {"revision": revision, "invocation": invocation}
            or predicate.get("publication") != {"runId": args.run, "runAttempt": args.attempt}
            or predicate.get("sourceRevision") != args.source):
        raise ValueError("installer invocation or publication mismatch")


def verify(args, work):
    if args.file:
        path = args.file
        image, digest = file_subject(args.repo, path)
    else:
        image, digest = args.oci.split("@")
        path = work / "manifest.json"
        path.write_bytes(oci.fetch(image, digest, "manifest", "fetch"))
    bundle = work / "evidence.jsonl"
    bundle.write_text("".join(json.dumps(b) + "\n" for b in oci.bundles(image, digest)))
    cmd = ["gh", "attestation", "verify", str(path), "--bundle", str(bundle)]
    cmd.extend([
           "--repo", args.repo, "--source-ref", args.ref,
    ])
    if getattr(args, "predicates", None):
        return {kind: verify_predicate(SimpleNamespace(**{**vars(args), "predicate": kind}), cmd.copy())
                for kind in args.predicates}
    return verify_predicate(args, cmd)


def verify_predicate(args, cmd):
    cmd.extend([
           "--signer-workflow", args.workflow, "--deny-self-hosted-runners",
           "--cert-oidc-issuer", ISSUER,
           "--predicate-type", args.predicate, "--format", "json"])
    root = args.roots or os.environ.get(TRUSTED_ROOT_ENV)
    if root:
        cmd.extend(["--custom-trusted-root", str(root)])
    installer = getattr(args, "installer_qualification", False)
    if installer:
        if (not args.file or args.ref != "refs/heads/main" or args.source != args.revision
                or args.workflow != f"{args.repo}/.github/workflows/release-installer-proof.yml"
                or args.predicate != "https://sphr2k.github.io/ci/installer-result/v1"):
            raise ValueError("unexpected installer verification policy")
    else:
        cmd.extend(["--source-digest", args.source, "--signer-digest", args.revision])
    with verification_lock(root):
        output = subprocess.check_output(cmd)
    results = json.loads(output)
    if installer:
        for result in results:
            installer_invocation(args, result)
    elif args.run:
        invocation = f"https://github.com/{args.repo}/actions/runs/{args.run}/attempts/{args.attempt}"
        results = [r for r in results if
                   r["verificationResult"]["signature"]["certificate"]["runInvocationURI"] == invocation]
    if not results:
        raise ValueError("missing verified evidence for the expected invocation")
    return results


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    subject = parser.add_mutually_exclusive_group(required=True)
    subject.add_argument("--file", type=Path)
    subject.add_argument("--oci")
    for option in ("repo", "workflow", "ref", "source", "revision", "run", "attempt"):
        parser.add_argument("--" + option, required=True)
    parser.add_argument("--predicate", default=PROVENANCE)
    parser.add_argument("--installer-qualification", action="store_true")
    parser.add_argument("--roots", type=Path)
    args = parser.parse_args()
    for value in (args.source, args.revision):
        if not re.fullmatch("[0-9a-f]{40}", value):
            parser.error("expected immutable source and signer revisions")
    for value in (args.run, args.attempt):
        if not re.fullmatch("[1-9][0-9]*", value):
            parser.error("invalid invocation")
    with tempfile.TemporaryDirectory() as root:
        print(json.dumps(verify(args, Path(root))))


if __name__ == "__main__":
    main()
