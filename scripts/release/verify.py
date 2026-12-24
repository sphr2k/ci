#!/usr/bin/env python3
"""Verify a published coordinated release against caller-supplied signer policy."""

import argparse
import json
from pathlib import Path
import re
import sys
import tempfile

import finalize
import oci_record


INSTALLER_PREDICATE = "https://sphr2k.github.io/ci/installer-result/v1"


def verify_installer(repo, workflow, path, record):
    evidence = record.get("evidence", {})
    if evidence.get("transport") == "ghcr-v1":
        # Authenticate the publication and the later qualification independently.
        results = json.loads(finalize.command(
            sys.executable, str(finalize.SCRIPTS / "registry_verify.py"),
            "--installer-qualification", "--file", str(path), "--repo", repo, "--workflow", workflow,
            "--ref", "refs/heads/main", "--source", record["sourceRevision"],
            "--revision", record["sourceRevision"], "--predicate", INSTALLER_PREDICATE,
            "--run", evidence["runId"], "--attempt", evidence["runAttempt"],
        ))
    else:
        results = json.loads(finalize.command(
            "gh", "attestation", "verify", str(path), "--repo", repo,
            "--signer-workflow", workflow, "--source-ref", "refs/heads/main",
            "--predicate-type", INSTALLER_PREDICATE, "--deny-self-hosted-runners",
            "--format", "json",
        ))
    expected = {
        "version": record["version"], "sourceRevision": record["sourceRevision"],
        "cliDigest": record["artifacts"]["cli"]["digest"], "result": "passed",
    }
    if evidence.get("transport") == "ghcr-v1":
        finalize.require(results, "missing installer qualification")
        for result in results:
            predicate = result["verificationResult"]["statement"]["predicate"]
            qualification = predicate.get("qualification", {})
            finalize.require(predicate == dict(expected, qualification=qualification,
                             publication={"runId": evidence["runId"], "runAttempt": evidence["runAttempt"]}),
                             "conflicting installer qualification")
            revision = qualification["revision"]
            if revision != record["sourceRevision"]:
                # A recovery run may be later, but must execute the same reviewed
                # installer workflow on a descendant of the release on main.
                finalize.require_main_ancestor(repo, revision)
                source = record["sourceRevision"]
                compare = finalize.github(f"repos/{repo}/compare/{source}...{revision}")
                finalize.require(compare["status"] == "ahead" and compare["merge_base_commit"]["sha"] == source,
                                 "installer revision is not a release descendant")
                endpoint = f"repos/{repo}/contents/.github/workflows/release-installer-proof.yml"
                original = finalize.github(f"{endpoint}?ref={source}")["sha"]
                current = finalize.github(f"{endpoint}?ref={revision}")["sha"]
                finalize.require(original == current, "installer workflow changed since publication")
    else:
        finalize.require(any(r["verificationResult"]["statement"]["predicate"] == expected for r in results),
                         "missing matching installer qualification")


def managed_assets(repo, tag, source):
    verified = json.loads(finalize.command("gh", "release", "verify", tag, "--repo", repo, "--format", "json"))
    return finalize.attested_assets(verified, repo, tag, source)


def load_release_record(repo, tag, path, signer_revisions=None):
    """Return the authenticated record and protected source without loading binaries."""
    release = finalize.github(f"repos/{repo}/releases/tags/{tag}")
    source = release["target_commitish"]
    finalize.require(
        release["draft"] is False and release["prerelease"] is False and
        release["immutable"] is True and release["tag_name"] == tag and
        finalize.REVISION.fullmatch(source),
        "expected the published immutable release at an exact source commit",
    )
    finalize.ensure_git_tag(repo, tag, source)
    finalize.require_main_ancestor(repo, source)
    # An asset-free immutable release is eligible only with an independently
    # authenticated registry record. A missing or corrupt record is fatal.
    if release.get("assets") == []:
        data = oci_record.read(repo, tag, source, signer_revisions)
        finalize.require(data is not None, "required OCI release record is missing")
        record = json.loads(data)
        finalize.require(record.get("recordDistribution") == "oci-only", "expected registry-only release record")
        if record.get("evidence", {}).get("transport") != "ghcr-v1":
            finalize.require(not managed_assets(repo, tag, source), "unexpected legacy release assets")
        path.write_bytes(data)
        return record, source
    assets = managed_assets(repo, tag, source)
    finalize.require(sum(name == "release.json" for name, _ in assets) == 1,
                     "missing or duplicate attested GitHub release record")
    # GHCR can return access denied for a repository that does not exist.
    # Select the format using signed release evidence, never that error.
    finalize.command(
        "gh", "release", "download", tag, "--repo", repo,
        "--pattern", "release.json", "--dir", str(path.parent),
    )
    finalize.command("gh", "release", "verify-asset", tag, str(path), "--repo", repo)
    expected = path.read_bytes()
    record = json.loads(expected)
    finalize.require("recordDistribution" not in record, "unexpected GitHub copy of registry-only record")
    if "recordSigner" in record:
        data = oci_record.read(repo, tag, source, signer_revisions)
        finalize.require(data is not None, "required OCI release record is missing")
        finalize.require(data == expected, "OCI release record differs from the attested GitHub copy")
        path.write_bytes(data)
        record = json.loads(data)
    return record, source


def validate_record(repo, version, binary, signer_revisions, record, source, product=""):
    if signer_revisions is None:
        signer_revisions = {artifact["signer"]["revision"] for artifact in record["artifacts"].values()}
        for revision in signer_revisions:
            finalize.require(finalize.REVISION.fullmatch(revision), "invalid Shared CI signer revision")
            finalize.require_main_ancestor("sphr2k/ci", revision)
    finalize.validate_record(record, repo, version, source, signer_revisions, binary, product)


def verify(repo, version, binary, signer_revisions, directory, installer_workflow=None, product=""):
    path = directory / "release.json"
    record, source = load_release_record(repo, finalize.release_tag(product, version), path, signer_revisions)
    validate_record(repo, version, binary, signer_revisions, record, source, product)
    if installer_workflow:
        verify_installer(repo, installer_workflow, path, record)
    for name, artifact in record["artifacts"].items():
        finalize.require(finalize.alias_exists(artifact, finalize.artifact_tag(name, version)), "published OCI tag is missing")
    finalize.verify_artifacts(repo, record, output=sys.stderr)
    return record


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repository", required=True, help="GitHub release repository in owner/name form")
    parser.add_argument("--version", required=True)
    parser.add_argument("--product", default="", help="product name in a repository with several products")
    parser.add_argument("--binary", required=True)
    signers = parser.add_mutually_exclusive_group(required=True)
    signers.add_argument("--signer-revision", action="append")
    signers.add_argument("--protected-shared-ci-main", action="store_true",
                         help="Require signers from protected main in sphr2k/ci")
    parser.add_argument("--record-only", action="store_true", help="read authenticated release metadata without verifying the binary indices")
    parser.add_argument("--record-output", type=Path, help="write the exact authenticated JSON bytes")
    parser.add_argument("--installer-workflow", help="Require a passing installer attestation from this source workflow")
    args = parser.parse_args()
    finalize.require(re.fullmatch(r"[\w.-]+/[\w.-]+", args.repository) and
                     finalize.VERSION.fullmatch(args.version) and
                     (not args.product or finalize.NAME.fullmatch(args.product)) and finalize.BINARY.fullmatch(args.binary) and
                     all(finalize.REVISION.fullmatch(revision) for revision in (args.signer_revision or [])),
                     "invalid caller-supplied release policy")
    finalize.require(not (args.record_only and args.installer_workflow),
                     "record-only does not check installer qualification")
    if args.installer_workflow:
        finalize.require(re.fullmatch(
            re.escape(args.repository) + r"/\.github/workflows/[\w.-]+\.ya?ml", args.installer_workflow,
        ), "installer workflow must belong to the release source repository")
    with tempfile.TemporaryDirectory() as work:
        policy = None if args.protected_shared_ci_main else set(args.signer_revision)
        if args.record_only:
            record, source = load_release_record(args.repository, finalize.release_tag(args.product, args.version), Path(work) / "release.json", policy)
            validate_record(args.repository, args.version, args.binary, policy, record, source, args.product)
        else:
            record = verify(args.repository, args.version, args.binary, policy, Path(work), args.installer_workflow, args.product)
        if args.record_output:
            with args.record_output.open("xb") as output:
                output.write((Path(work) / "release.json").read_bytes())
    print(json.dumps(record, separators=(",", ":")))


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, TypeError) as error:
        sys.exit(f"Release verification failed: {error}")
