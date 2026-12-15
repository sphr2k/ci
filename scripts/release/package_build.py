"""Build or reuse authenticated OCI packages. Do not execute package contents in assessment or publication."""
import hashlib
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
import package_previous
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
            and os.environ["BUILDER_REF"] == f"{WORKFLOW}@{revision}"
            and os.environ["RUNNER_ENVIRONMENT"] == "github-hosted"
            and os.environ["GITHUB_EVENT_NAME"] in ("push", "workflow_dispatch"), "unexpected build context")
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
    previous = None
    if os.environ.get("REUSE_PREVIOUS") == "true":
        previous = package_previous.prior(repo, source, policy, os.environ["PREVIOUS_DIGEST"])
    reused = {}
    for name, artifact in record["artifacts"].items():
        build = artifact["build"]
        if build["sourceRevision"] == source:
            require(build["signer"] == invocation(WORKFLOW), "expected fresh builds from this invocation")
            continue
        require(previous is not None, "expected fresh builds without a previous release")
        require(artifact == previous["artifacts"][name] and release.is_ancestor(repo, build["sourceRevision"], source),
                "unexpected reused component")
        _, reused[name] = release.verify_oci_artifact(repo, artifact, policy["components"][name])
    inventories = package_layout.validate(root, record, policy)
    require(all(inventories[name] == data for name, data in reused.items()), "reused inventory changed")
    return record, inventories


def assess(record, inventories, policy):
    return {name: {"digest": artifact["digest"], "scan": qualify.assess_inventory(
                inventories[name], scan=release.require_scan_setting(policy["components"][name]))}
            for name, artifact in record["artifacts"].items()}


def check_assessments(record, inventories, results, policy):
    require(isinstance(results, dict) and results.keys() == record["artifacts"].keys(), "assessment set mismatch")
    for name, item in results.items():
        release.fields(item, "digest scan", "invalid package assessment")
        scan = item["scan"]
        release.fields(scan, "result threshold scanner sbomSha256 reportSha256", "invalid scan fields")
        require(item["digest"] == record["artifacts"][name]["digest"], "invalid package assessment")
        if release.scan_enabled(policy["components"][name]):
            require(scan["result"] == "PASSED" and scan["threshold"] == "high"
                    and scan["sbomSha256"] == hashlib.sha256(inventories[name]).hexdigest()
                    and re.fullmatch(r"grype@[0-9]+[.][0-9]+[.][0-9]+", scan["scanner"])
                    and re.fullmatch(r"[a-f0-9]{64}", scan["reportSha256"]), "invalid package assessment")
        else:
            require(scan == release.skipped_scan(inventories[name]), "invalid package assessment")


def publish(root, repo, policy, record, inventories, results):
    check_assessments(record, inventories, results, policy)
    signer = invocation(WORKFLOW)
    tests = release.test_predicate(repo, record["sourceRevision"], signer, TESTS)

    def publish_component(item):
        name, artifact = item
        image, digest = artifact["repository"], artifact["digest"]
        tag = "build-" + digest[7:]
        current = oci_record.resolve(image, tag)
        require(current in (None, digest), "conflicting package stage")
        if current is None:
            finalize.command("oras", "cp", "--from-oci-layout", f"{root / 'layout'}@{digest}",
                             f"{image}:{tag}", capture=False)
        require(oci_record.resolve(image, tag) == digest, "stage readback mismatch")
        command = (str(finalize.SCRIPTS / "registry/publish.sh"), image, digest, WORKFLOW, signer["revision"])
        finalize.command(*command, capture=False)
        with tempfile.TemporaryDirectory() as work:  # private to this component; never shared across workers
            for kind, body in ((release.TEST_RESULT, json.dumps(tests).encode()),
                               (release.SBOM, inventories[name]),
                               (release.VULNERABILITY, json.dumps(results[name]["scan"]).encode())):
                path = Path(work) / "predicate.json"
                path.write_bytes(body)
                finalize.command(*command, kind, str(path), capture=False)
        _, inventory = release.verify_oci_artifact(repo, artifact, policy["components"][name])
        require(inventory == inventories[name], "unexpected inventory readback")

    release.parallel(publish_component, [(name, artifact) for name, artifact in record["artifacts"].items()
                                         if artifact["build"]["sourceRevision"] == record["sourceRevision"]])


def output(name, value):
    with open(os.environ["GITHUB_OUTPUT"], "a") as stream:
        print(name + "=" + json.dumps(value, separators=(",", ":"), sort_keys=True), file=stream)


def main(operation, location):
    repo, source, policy = context()
    root = Path(location).resolve()
    if operation == "prepare":
        if os.environ.get("REUSE_PREVIOUS") == "true":
            digest = oci_record.resolve(oci_record.repository(repo), "main")
            require(digest is not None, "expected a previous release")
            package_previous.prepare(root / "previous", repo, source, policy, digest)
            with open(os.environ["GITHUB_OUTPUT"], "a") as stream:
                print("previous=" + digest, file=stream)
        (root / "policy.json").write_text(json.dumps(policy))
        (root / "qualification.json").write_text(json.dumps(invocation(qualify.WORKFLOW)))
        return
    require(operation in ("assess", "publish"), "unsupported operation")
    receipt = None
    if operation == "publish":
        receipt = release.read_record(os.environ["ASSESSMENTS"].encode())
        release.fields(receipt, "archive packages", "invalid assessment output")
        require(re.fullmatch(r"[a-f0-9]{64}", receipt["archive"]), "invalid archive checksum")
    with tempfile.TemporaryDirectory() as work:
        target = Path(work)
        digest = unpack(root, target, receipt["archive"] if receipt is not None else None)
        record, inventories = candidate(target, repo, source, policy)
        if operation == "assess":
            output("results", {"archive": digest, "packages": assess(record, inventories, policy)})
        else:
            publish(target, repo, policy, record, inventories, receipt["packages"])
            finalize.require_main_ancestor(repo, source, require_tip=True)
            if os.environ.get("REUSE_PREVIOUS") == "true":
                require(oci_record.resolve(oci_record.repository(repo), "main") == os.environ["PREVIOUS_DIGEST"],
                        "previous release changed")
            output("record", record)


def unpack(download, target, expected):
    """Treat the Actions payload as data. Never restore links, permissions or arbitrary paths."""
    archive, = download.iterdir()
    limit = 512 * 1024 * 1024
    require(archive.is_file() and not archive.is_symlink() and 0 < archive.stat().st_size <= limit,
            "expected one bounded archive")
    with archive.open("rb") as stream:
        digest = hashlib.file_digest(stream, "sha256").hexdigest()
    require(expected is None or expected == digest, "artifact differs from assessment")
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
    return digest


if __name__ == "__main__":
    with release.registry_verify.pinned_trusted_root():
        main(*sys.argv[1:])
