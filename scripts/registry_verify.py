#!/usr/bin/env python3
"""Verify local bytes or a raw OCI manifest against GHCR referrer bundles."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import subprocess
import tempfile
from types import SimpleNamespace

import oci_bundles as oci

PROVENANCE = "https://slsa.dev/provenance/v1"
FILE_TYPE = "application/vnd.sphr2k.ci.file.v1"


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


def verify(args, work):
    return verify_predicate(args, verification_command(args, work))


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
    if args.file or getattr(args, "legacy_receipt", False) or getattr(args, "installer_qualification", False):
        raise ValueError("component snapshot verification requires an OCI subject")
    command = verification_command(args, work)
    return {kind: verify_predicate(SimpleNamespace(**{**vars(args), "predicate": kind}), command.copy())
            for kind in predicates}


def verification_command(args, work):
    if getattr(args, "legacy_receipt", False):
        # Only same-revision workflow callers select the historical receipt store.
        if not args.file or args.predicate != PROVENANCE:
            raise ValueError("legacy receipt lookup requires a provenance file")
        cmd = ["gh", "attestation", "verify", str(args.file)]
    else:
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
    return cmd


def verify_predicate(args, cmd):
    cmd.extend([
           "--repo", args.repo, "--source-ref", args.ref,
           "--signer-workflow", args.workflow, "--deny-self-hosted-runners",
           "--cert-oidc-issuer", "https://token.actions.githubusercontent.com",
           "--predicate-type", args.predicate, "--format", "json"])
    if args.roots:
        cmd.extend(["--custom-trusted-root", str(args.roots)])
    cmd.extend(["--source-digest", args.source, "--signer-digest", args.revision])
    results = json.loads(subprocess.check_output(cmd))
    if args.run:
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
    parser.add_argument("--legacy-receipt", action="store_true")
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
