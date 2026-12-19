"""Qualify prebuilt OCI packages without executing or rebuilding their contents."""
import argparse
import base64
import copy
import hashlib
import json
import os
import re
from pathlib import Path
import subprocess
import tempfile

import continuous as release
import oci_record
from finalize import DIGEST, record_text, require, require_main_ancestor


WORKFLOW = "sphr2k/ci/.github/workflows/qualify-continuous.yml"


def combine(repo, record, additions, policy):
    require(isinstance(record, dict) and isinstance(record.get("artifacts"), dict) and
            isinstance(additions, dict), "invalid candidate inventory")
    require(not (record["artifacts"].keys() & additions.keys()), "duplicate component name")
    combined = copy.deepcopy(record)
    combined["artifacts"].update(copy.deepcopy(additions))
    release.validate_record(repo, combined, policy)
    subjects = [(item["repository"], item["digest"]) for item in combined["artifacts"].values()]
    require(len(subjects) == len(set(subjects)), "duplicate component subject")
    return combined


def verify_blobs(image, manifest):
    layers = manifest["layers"]
    require(isinstance(layers, list) and layers, "expected package layers")
    with tempfile.TemporaryDirectory() as directory:
        for index, blob in enumerate([manifest["config"], *layers]):
            digest, size = blob["digest"], blob["size"]
            require(release.matches(DIGEST, digest) and type(size) is int and size >= 0
                    and not blob.get("urls"), "invalid package descriptor")
            if "data" in blob:
                data = base64.b64decode(blob["data"], validate=True)
                require(len(data) == size and oci_record.digest_of(data) == digest, "invalid embedded blob")
                continue
            path = Path(directory) / str(index)
            subprocess.run(["oras", "blob", "fetch", "--output", str(path), f"{image}@{digest}"],
                           check=True, stdout=subprocess.DEVNULL, timeout=180)
            with path.open("rb") as stream:
                require(path.stat().st_size == size and
                        "sha256:" + hashlib.file_digest(stream, "sha256").hexdigest() == digest,
                        "package blob differs from descriptor")
            path.unlink()


def assess_inventory(spdx, scan=True):
    """Scan only the authenticated SPDX bytes with the job's freshly prepared database."""
    if not scan:
        return release.skipped_scan(spdx)
    with tempfile.TemporaryDirectory() as work:
        (Path(work) / "inventory.json").write_bytes(spdx)
        env = dict(PATH=os.environ["PATH"], HOME=work,
                   GRYPE_DB_CACHE_DIR=str(Path(os.environ["GRYPE_DB_CACHE_DIR"]).resolve(strict=True)),
                   GRYPE_DB_AUTO_UPDATE="false", GRYPE_CHECK_FOR_APP_UPDATE="false",
                   GRYPE_DB_VALIDATE_BY_HASH_ON_START="true", GRYPE_DB_VALIDATE_AGE="true")
        result = subprocess.run(["grype", "sbom:inventory.json", "--fail-on", "high", "-o", "json", "-q"],
                                env=env, cwd=work, capture_output=True, timeout=300)
        require(result.returncode == 0, "inventory scan failed or reached the high severity threshold")
        report = json.loads(result.stdout)
        scanner = report["descriptor"]
        status = scanner["db"]["status"]
        require(scanner["name"] == "grype" and status["valid"] is True and
                re.fullmatch(r"[0-9]+[.][0-9]+[.][0-9]+", scanner["version"]) and
                isinstance(report["matches"], list) and not report.get("ignoredMatches") and
                all(match["vulnerability"]["severity"].lower() not in ("critical", "high")
                    for match in report["matches"]), "invalid or failing inventory assessment")
        canonical = json.dumps(report, sort_keys=True, separators=(",", ":")).encode()
        return {"result": "PASSED", "threshold": "high", "scanner": "grype@" + scanner["version"],
                "sbomSha256": hashlib.sha256(spdx).hexdigest(),
                "reportSha256": hashlib.sha256(canonical).hexdigest()}


def qualify(repo, record, policy, *, stage=False):
    release.validate_record(repo, record, policy)
    needs_scan = any(release.scan_enabled(spec) for spec in policy["components"].values())
    require(os.environ.get("RELEASE_VULNERABILITY_SCAN") == str(needs_scan).lower(),
            "scan setting differs from policy")
    source = release.require_public_main(repo)
    signer = record["qualification"]
    require(source == record["sourceRevision"] and os.environ["RUNNER_ENVIRONMENT"] == "github-hosted"
            and os.environ["GITHUB_EVENT_NAME"] in ("push", "workflow_dispatch")
            and os.environ["QUALIFIER_WORKFLOW"] == WORKFLOW
            and signer == dict(workflow=WORKFLOW, revision=os.environ["QUALIFIER_SHA"],
                               runId=os.environ["GITHUB_RUN_ID"], runAttempt=os.environ["GITHUB_RUN_ATTEMPT"]),
            "unexpected qualification context")
    require_main_ancestor(repo, source, require_tip=True)
    image = oci_record.repository(repo)
    previous = prior_digest = None
    if any(artifact["build"]["sourceRevision"] != source for artifact in record["artifacts"].values()):
        prior_digest = oci_record.resolve(image, "main")
        require(prior_digest is not None, "reuse requires a prior release")
        previous = release.verified_record(repo, prior_digest, policy, predecessor=True)
        require(release.is_ancestor(repo, previous["sourceRevision"], source), "stale release base")

    def qualify_component(item):
        name, artifact = item
        spec = policy["components"][name]
        scan = release.scan_enabled(spec)
        package = artifact["repository"]
        kind = spec["kind"]
        original = artifact["build"]["sourceRevision"]
        if kind == "runtime":
            if original != source:
                require(previous["artifacts"].get(name) == artifact and
                        release.is_ancestor(repo, original, source), "unverified reuse identity")
            release.verify_existing_oci(repo, artifact, "image")
            if original != source:
                # Caller-owned reuse tests must already be signed; never assert them here.
                release.verify_test(repo, source, signer, package, artifact["digest"], sorted(spec["reuseTests"]))
            return package, artifact["digest"], None
        inventory_test = {"oci": "oci-inventory", "image": "image-inventory"}.get(kind)
        require(inventory_test is not None and package.startswith(f"ghcr.io/{repo.lower()}/")
                and spec["qualificationTests"] == [inventory_test]
                and spec["reuseTests"] in ([], ["oci-previous-release"]),
                "unsupported package qualification")
        tests = [inventory_test]
        if original != source:
            require(previous["artifacts"].get(name) == artifact and
                    release.is_ancestor(repo, original, source), "unverified reuse identity")
            tests.append("oci-previous-release")
        if kind == "image":
            platforms = release.native_image.verify(package, artifact["digest"], artifact["platforms"], artifact["mediaType"])
            if artifact["digest"] not in platforms.values():
                release.verify_image_provenance(repo, artifact, artifact["digest"])
            for child in platforms.values():
                spdx = release.verify_image_evidence(repo, artifact, spec, child)
                assess_inventory(spdx, scan=scan)
        else:
            manifest, spdx = release.verify_oci_artifact(repo, artifact, spec)
            verify_blobs(package, manifest)
            assess_inventory(spdx, scan=scan)
        return package, artifact["digest"], tests

    # Results keep the record order, so the signing loop below is deterministic.
    results = release.parallel(qualify_component, list(record["artifacts"].items()))

    # Never sign a partial inventory or label an unexecuted caller test as passing.
    require(len({(p, d) for p, d, _ in results}) == len(results), "duplicate component subject")
    require_main_ancestor(repo, source, require_tip=True)
    if previous is not None:
        require(oci_record.resolve(image, "main") == prior_digest, "prior release changed")
    def sign_component(item):
        package, digest, tests = item
        if tests is None:
            return
        release.sign_result(package, digest, signer, release.test_predicate(repo, source, signer, tests))
        release.verify_test(repo, source, signer, package, digest, tests)  # gh verification is serialized here

    # Each component signs into its own repository. Any failure fails the qualification, as before.
    release.parallel(sign_component, results)
    if not stage:
        return None
    with tempfile.TemporaryDirectory() as work:
        layout = Path(work) / "layout"
        digest = oci_record.prepare_layout(Path(work), layout, record_text(record).encode())
        predicate = release.test_predicate(repo, source, signer, release.release_tests(record))
        return release.stage(repo, record, policy, layout, digest, predicate)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--stage", action="store_true",
                        help="prepare, stage and sign the release record after component qualification")
    args = parser.parse_args(argv)
    repo = os.environ["GITHUB_REPOSITORY"]
    policy = release.read_record(os.environ["RELEASE_POLICY"].encode())
    record = combine(repo, release.read_record(os.environ["RELEASE_RECORD"].encode()),
                     release.read_record(os.environ.get("RELEASE_CANDIDATES", "{}").encode()), policy)
    result = qualify(repo, record, policy, stage=args.stage)
    if args.stage:
        print(json.dumps({"digest": result["digest"]}, sort_keys=True))


if __name__ == "__main__":
    with release.registry_verify.pinned_trusted_root():
        main()
