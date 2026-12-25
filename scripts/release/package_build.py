"""Build OCI packages. Publication never executes package contents."""
import json
import os
from pathlib import Path
import re
import shutil
import sys
import tarfile
import tempfile

import continuous as release
import finalize
from finalize import require
import oci_record
import package_layout
import qualify

WORKFLOW = "sphr2k/ci/.github/workflows/build-oci-packages.yml"
TESTS = ["oci-package-build"]


def invocation(workflow):
    return dict(workflow=workflow, revision=os.environ["BUILDER_SHA"],
                runId=finalize.checked_number(os.environ["GITHUB_RUN_ID"]),
                runAttempt=finalize.checked_number(os.environ["GITHUB_RUN_ATTEMPT"]))


def context():
    repo = os.environ["GITHUB_REPOSITORY"]
    revision = os.environ["BUILDER_SHA"]
    require(release.matches(release.REPO, repo) and all(part not in (".", "..") for part in repo.split("/"))
            and release.matches(finalize.REVISION, revision)
            and os.environ["BUILDER_REF"] in release.evidence.signer_refs(f"{WORKFLOW}@{revision}")
            and os.environ["RUNNER_ENVIRONMENT"] == "github-hosted"
            and os.environ["GITHUB_EVENT_NAME"] in release.RELEASE_EVENTS, "unexpected build context")
    source = release.require_public_main(repo)
    finalize.require_main_ancestor(repo, source, require_tip=True)
    policy = release.read_record(os.environ["RELEASE_POLICY"].encode())
    release.validate_policy(repo, policy)
    release.validate_invocation(invocation(qualify.WORKFLOW), policy["qualifiers"])
    for name, spec in policy["components"].items():
        require(spec["kind"] == "oci" and spec["repository"] == f"ghcr.io/{repo.lower()}/{name}"
                and spec["buildTests"] == TESTS and spec["qualificationTests"] == ["oci-inventory"]
                and spec["reuseTests"] in ([], ["oci-previous-release"]), "unsupported package policy")
        release.validate_invocation(invocation(WORKFLOW), spec["builders"])
    return repo, source, policy


def candidate(root, repo, source, policy):
    path = root / "record.json"
    require(path.is_file() and not path.is_symlink() and path.stat().st_size <= oci_record.MAX_RECORD,
            "missing or invalid release input")
    record = release.read_record(path.read_bytes())
    release.validate_record(repo, record, policy)
    require(record["sourceRevision"] == source and record["qualification"] == invocation(qualify.WORKFLOW),
            "unexpected qualification")
    for artifact in record["artifacts"].values():
        require(artifact["build"]["sourceRevision"] == source and artifact["build"]["signer"] == invocation(WORKFLOW),
                "expected fresh builds from this invocation")
    inventories = package_layout.validate(root, record, policy)
    return record, inventories


def publish(root, repo, policy, record, inventories):
    signer = invocation(WORKFLOW)
    tests = release.test_predicate(repo, record["sourceRevision"], signer, TESTS)

    def publish_component(item):
        name, artifact = item
        image, digest = artifact["repository"], artifact["digest"]
        tag = "build-" + digest[7:]
        current = oci_record.resolve(image, tag)
        require(current in (None, digest), "conflicting package stage")
        if current is None:
            finalize.upload(f"{root / 'layout'}@{digest}", f"{image}:{tag}")
        require(oci_record.resolve(image, tag) == digest, "stage readback mismatch")
        command = (str(finalize.SCRIPTS / "registry/publish.sh"), image, digest, WORKFLOW, signer["revision"])
        finalize.command(*command, capture=False)
        with tempfile.TemporaryDirectory() as work:  # private to this component; never shared across workers
            for kind, body in ((release.TEST_RESULT, json.dumps(tests).encode()),
                               (release.SBOM, inventories[name]),
                               (release.VULNERABILITY, json.dumps(release.skipped_scan(inventories[name])).encode())):
                path = Path(work) / "predicate.json"
                path.write_bytes(body)
                finalize.command(*command, kind, str(path), capture=False)
        _, inventory = release.verify_oci_artifact(repo, artifact, policy["components"][name])
        require(inventory == inventories[name], "unexpected inventory readback")

    release.parallel(publish_component, list(record["artifacts"].items()))


def main(operation, location):
    repo, source, policy = context()
    root = Path(location).resolve()
    if operation == "prepare":
        (root / "policy.json").write_text(json.dumps(policy))
        (root / "qualification.json").write_text(json.dumps(invocation(qualify.WORKFLOW)))
        return
    require(operation == "publish", "unsupported operation")
    with tempfile.TemporaryDirectory() as work:
        target = Path(work)
        unpack(root, target)
        record, inventories = candidate(target, repo, source, policy)
        publish(target, repo, policy, record, inventories)
        finalize.require_main_ancestor(repo, source, require_tip=True)
    finalize.outputs({"record": json.dumps(record, separators=(",", ":"), sort_keys=True)})


def unpack(download, target):
    """Treat the Actions payload as data. Never restore links, permissions or arbitrary paths."""
    archive, = download.iterdir()
    limit = 512 * 1024 * 1024
    require(archive.is_file() and not archive.is_symlink() and 0 < archive.stat().st_size <= limit,
            "expected one bounded archive")
    directories = {"layout", "layout/blobs", "layout/blobs/sha256", "spdx"}
    seen = set()
    with tarfile.open(archive, "r:") as contents:
        for member in contents:
            name = member.name
            require(name not in seen and len(seen) < 160, "duplicate or excessive archive members")
            seen.add(name)
            if member.isdir() and name in directories:
                continue
            require(member.isreg() and not member.issparse() and 0 < member.size <= limit
                    and (name in {"record.json", "layout/index.json", "layout/oci-layout"}
                         or re.fullmatch(r"layout/blobs/sha256/[0-9a-f]{64}", name)
                         or re.fullmatch(r"spdx/[a-z0-9][a-z0-9_.-]*[.]spdx[.]json", name)),
                    "invalid package archive member")
            limit -= member.size
            path = target / name
            path.parent.mkdir(parents=True, exist_ok=True)
            with contents.extractfile(member) as source, path.open("xb") as dest:
                shutil.copyfileobj(source, dest)


if __name__ == "__main__":
    with release.registry_verify.pinned_trusted_root():
        main(*sys.argv[1:])
