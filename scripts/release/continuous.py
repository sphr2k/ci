#!/usr/bin/env python3
"""Prepare, verify and promote digest-bound protected-main releases."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
from concurrent.futures import ThreadPoolExecutor
from types import SimpleNamespace

import finalize
import oci_record
import native_image

sys.path.insert(0, str(finalize.SCRIPTS))
import evidence
import registry_verify

SOURCE_REF = "refs/heads/main"
TEST_RESULT = "https://in-toto.io/attestation/test-result/v0.1"
PROVENANCE = "https://slsa.dev/provenance/v1"
SBOM = "https://spdx.dev/Document/v2.3"
VULNERABILITY = "https://sphr2k.github.io/ci/vulnerability-result/v1"
REPO = re.compile(r"[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+")
WORKFLOW = re.compile(r"[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+/\.github/workflows/[A-Za-z0-9_.-]+\.ya?ml")
NAME = re.compile(r"[a-z0-9]+(?:[._-][a-z0-9]+)*")
REGISTRY_PATH = re.compile(r"[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*")
ARTIFACT_TYPE = re.compile(r"application/[A-Za-z0-9][A-Za-z0-9.+-]*")
# Match validate_policy's maximum component inventory (32) so every component publishes or verifies in a single
# parallel wave without waiting on a second wave.
WORKERS = 32


def matches(pattern, value):
    return isinstance(value, str) and pattern.fullmatch(value) is not None


def parallel(function, items):
    """Run per-component work with at most WORKERS threads. Results keep input order; the first failure is raised."""
    with ThreadPoolExecutor(max_workers=min(len(items), WORKERS) or 1) as pool:
        futures = [pool.submit(function, item) for item in items]
        try:
            return [future.result() for future in futures]
        except BaseException:
            for future in futures:
                future.cancel()
            raise


def fields(value, expected, message):
    finalize.require(isinstance(value, dict) and set(value) == set(expected.split()), message)


def validate_signers(signers, *, shared_only=False):
    finalize.require(isinstance(signers, dict) and signers, "expected explicit signer policy")
    for workflow, revisions in signers.items():
        finalize.require(matches(WORKFLOW, workflow) and (not shared_only or workflow.startswith("sphr2k/ci/")) and
                         isinstance(revisions, list) and revisions and
                         all(matches(finalize.REVISION, revision) for revision in revisions), "invalid signer policy")


def validate_tests(tests, *, required):
    finalize.require(isinstance(tests, list) and (tests or not required) and all(matches(NAME, test) for test in tests) and
                     len(tests) == len(set(tests)), "invalid release test policy")


def scan_enabled(spec):
    if "vulnerabilityScan" not in spec:
        return True
    finalize.require(spec["vulnerabilityScan"] == "off", "invalid vulnerability scan policy")
    return False


def skipped_scan(inventory):
    return {"result": "SKIPPED", "threshold": "none", "scanner": "none",
            "sbomSha256": hashlib.sha256(inventory).hexdigest(), "reportSha256": hashlib.sha256(b"skipped").hexdigest()}


def require_scan_setting(spec):
    enabled = scan_enabled(spec)
    finalize.require(os.environ.get("RELEASE_VULNERABILITY_SCAN") == str(enabled).lower(), "scan setting differs from policy")
    return enabled


def require_vulnerability(predicate, spec, sboms):
    # A policy that turns the scan off still accepts an earlier real scan (reused components, the previous release).
    if not scan_enabled(spec) and predicate.get("result") == "SKIPPED":
        finalize.require(predicate == {**skipped_scan(b""), "sbomSha256": predicate.get("sbomSha256")} and
                         predicate["sbomSha256"] in sboms, "component vulnerability scan is not skipped by policy")
    else:
        finalize.require(predicate.get("result") == "PASSED" and predicate.get("threshold") == "high" and
                         predicate.get("sbomSha256") in sboms, "component vulnerability policy mismatch")


def validate_policy(repo, policy):
    fields(policy, "qualifiers components", "invalid release policy")
    validate_signers(policy["qualifiers"])
    components = policy["components"]
    finalize.require(isinstance(components, dict) and 0 < len(components) <= 32, "invalid component inventory")
    namespace = f"ghcr.io/{repo.lower()}"
    for name, spec in components.items():
        finalize.require(isinstance(spec, dict) and matches(NAME, name) and spec.get("kind") in ("runtime", "cli", "oci", "image"),
                         "unsupported component name or adapter")
        oci = spec["kind"] == "oci"
        image = spec["kind"] == "image"
        common = "kind repository builders reuseTests"
        fields({key: value for key, value in spec.items() if key != "vulnerabilityScan"},
               common + (" artifactType buildTests qualificationTests" if oci else
                         " platforms buildTests qualificationTests" if image else ""), "invalid component policy")
        repository = spec["repository"]
        finalize.require(isinstance(repository, str) and
                         repository.startswith(namespace) and
                         all(matches(REGISTRY_PATH, entry) for entry in repository.removeprefix("ghcr.io/").split("/")) and
                         repository[len(namespace):][:1] in ("", "-", "/") and
                         repository != oci_record.repository(repo), "invalid component repository")
        validate_signers(spec["builders"], shared_only=not oci)
        validate_tests(spec["reuseTests"], required=False)
        if image:
            finalize.require(spec["platforms"] == ["linux/amd64"], "unsupported image platforms")
            finalize.require(spec["reuseTests"] == [], "image reuse requires verified build input identity")
            validate_tests(spec["buildTests"], required=True)
            validate_tests(spec["qualificationTests"], required=True)
        if oci:
            finalize.require(matches(ARTIFACT_TYPE, spec["artifactType"]), "invalid component artifact type")
            validate_tests(spec["buildTests"], required=True)
            validate_tests(spec["qualificationTests"], required=True)


def validate_invocation(evidence, signers):
    fields(evidence, "workflow revision runId runAttempt", "invalid evidence invocation")
    workflow, revision = evidence["workflow"], evidence["revision"]
    finalize.require(matches(WORKFLOW, workflow) and matches(finalize.REVISION, revision) and
                     revision in signers.get(workflow, []), "untrusted evidence signer")
    for key in ("runId", "runAttempt"):
        finalize.checked_number(evidence[key])


def validate_identity(repo, record, qualifiers):
    fields(record, "schemaVersion profile sourceRepository sourceRef sourceRevision qualification artifacts",
           "invalid continuous release record fields")
    source = record["sourceRevision"]
    finalize.require(type(record["schemaVersion"]) is int and record["schemaVersion"] == 2 and
                     record["profile"] == "continuous" and record["sourceRepository"] == repo and
                     record["sourceRef"] == SOURCE_REF and matches(finalize.REVISION, source), "invalid continuous release identity")
    validate_invocation(record["qualification"], qualifiers)
    artifacts = record["artifacts"]
    finalize.require(isinstance(artifacts, dict) and 0 < len(artifacts) <= 32 and
                     all(matches(NAME, name) for name in artifacts), "invalid release components")


def validate_record(repo, record, policy):
    validate_policy(repo, policy)
    validate_identity(repo, record, policy["qualifiers"])
    source = record["sourceRevision"]
    artifacts = record["artifacts"]
    finalize.require(artifacts.keys() == policy["components"].keys(),
                     "incomplete or unexpected release components")
    for name, artifact in artifacts.items():
        spec = policy["components"][name]
        image = spec["kind"] == "image"
        fields(artifact, "repository digest mediaType build" + (" platforms" if image else ""), "invalid component descriptor")
        media_type = oci_record.MANIFEST_TYPE if spec["kind"] == "oci" else finalize.INDEX_TYPE
        if image:
            finalize.require(artifact["mediaType"] in (oci_record.MANIFEST_TYPE, finalize.INDEX_TYPE) and
                             isinstance(artifact["platforms"], dict) and
                             set(artifact["platforms"]) == set(spec["platforms"]) and
                             all(matches(finalize.DIGEST, value) for value in artifact["platforms"].values()),
                             "invalid image platform descriptors")
            media_type = artifact["mediaType"]
        finalize.require(artifact["repository"] == spec["repository"] and matches(finalize.DIGEST, artifact["digest"]) and
                         artifact["mediaType"] == media_type, "unexpected component repository, digest or media type")
        build = artifact["build"]
        fields(build, "sourceRevision transport signer", "invalid component build")
        transports = ("ghcr-v1",) if spec["kind"] in ("oci", "image") else ("legacy", "ghcr-v1")
        finalize.require(matches(finalize.REVISION, build["sourceRevision"]) and build["transport"] in transports,
                         "invalid component build source or evidence transport")
        validate_invocation(build["signer"], spec["builders"])
        if spec["kind"] in ("oci", "image"):
            finalize.require(build["signer"] != record["qualification"],
                             "OCI build and release qualification require distinct signers or invocations")
        finalize.require(build["sourceRevision"] == source or spec["reuseTests"], "component reuse is not qualified by policy")


def test_predicate(repo, source, invocation, tests):
    return {
        "result": "PASSED",
        "configuration": [{"uri": "git+https://github.com/" + repo, "digest": {"gitCommit": source}},
                          {"uri": f"{invocation['workflow']}@{invocation['revision']}"}],
        "url": f"https://github.com/{repo}/actions/runs/{invocation['runId']}/attempts/{invocation['runAttempt']}",
        "passedTests": sorted(tests), "warnedTests": [], "failedTests": [],
    }


def checked_predicates(results, image, digest, predicate_type):
    expected_subject = [{"name": image, "digest": {"sha256": digest.removeprefix("sha256:")}}]
    finalize.require(results, "missing qualification evidence")
    for result in results:
        verified = result["verificationResult"]
        statement = verified["statement"]
        finalize.require(statement["subject"] == expected_subject, "wrong qualification subject")
        finalize.require(statement["predicateType"] == predicate_type, "wrong qualification predicate type")
        yield statement["predicate"], verified["signature"]["certificate"] if predicate_type == PROVENANCE else None


def verify_test(repo, source, invocation, image, digest, tests):
    # Each call starts its own gh process. Without a pinned root, the in-process lock serializes them across pool threads.
    # The child inherits RELEASE_TRUSTED_ROOT from the environment, so it verifies against the same root.
    with registry_verify.verification_lock(os.environ.get(registry_verify.TRUSTED_ROOT_ENV)):
        output = finalize.command(
            sys.executable, "-B", str(finalize.SCRIPTS / "registry_verify.py"), "--oci", f"{image}@{digest}",
            "--repo", repo, "--ref", SOURCE_REF, "--source", source, "--workflow", invocation["workflow"],
            "--revision", invocation["revision"], "--run", invocation["runId"], "--attempt", invocation["runAttempt"],
            "--predicate", TEST_RESULT)
    results = json.loads(output)
    check_tests(results, image, digest, test_predicate(repo, source, invocation, tests))


def check_tests(results, image, digest, expected):
    for predicate, _ in checked_predicates(results, image, digest, TEST_RESULT):
        finalize.require(predicate == expected, "conflicting qualification evidence")


def verify_oci_artifact(repo, artifact, spec):
    image, digest = artifact["repository"], artifact["digest"]
    build = artifact["build"]
    source, signer = build["sourceRevision"], build["signer"]
    raw = subprocess.check_output(["oras", "manifest", "fetch", f"{image}@{digest}"])
    finalize.require(oci_record.digest_of(raw) == digest, "component manifest digest mismatch")
    manifest = json.loads(raw, object_pairs_hook=reject_duplicate_keys)
    finalize.require(manifest.get("schemaVersion") == 2 and manifest.get("mediaType") == oci_record.MANIFEST_TYPE and
                     manifest.get("artifactType") == spec["artifactType"] and manifest.get("layers"),
                     "unexpected OCI component artifact type or manifest")
    args = SimpleNamespace(oci=f"{image}@{digest}", file=None, repo=repo, ref=SOURCE_REF, source=source,
                           workflow=signer["workflow"], revision=signer["revision"], run=signer["runId"],
                           attempt=signer["runAttempt"], roots=None)
    with tempfile.TemporaryDirectory() as work:
        proofs = registry_verify.verify_all(args, Path(work), (PROVENANCE, TEST_RESULT, SBOM, VULNERABILITY))
    for predicate, certificate in checked_predicates(proofs[PROVENANCE], image, digest, PROVENANCE):
        evidence.verify_provenance(predicate, certificate, repo, source, f"{signer['workflow']}@{signer['revision']}")
    check_tests(proofs[TEST_RESULT], image, digest, test_predicate(repo, source, signer, spec["buildTests"]))
    inventory = "oci-inventory" in spec["qualificationTests"]
    sboms = set()
    for predicate, _ in checked_predicates(proofs[SBOM], image, digest, SBOM):
        finalize.require(predicate.get("spdxVersion") == "SPDX-2.3", "unexpected component SBOM version")
        if inventory:
            finalize.require(any(
                isinstance(package.get("versionInfo"), str) and package["versionInfo"].strip()
                and any(ref.get("referenceType") == "purl" and ref.get("referenceLocator", "").startswith("pkg:")
                        for ref in package.get("externalRefs", []))
                for package in predicate.get("packages", [])
            ), "missing versioned package inventory")
        canonical = json.dumps(predicate, sort_keys=True, separators=(",", ":")).encode()
        sboms.add(hashlib.sha256(canonical).hexdigest())
    finalize.require(len(sboms) == 1, "conflicting component SBOM evidence")
    for predicate, _ in checked_predicates(proofs[VULNERABILITY], image, digest, VULNERABILITY):
        if inventory:
            finalize.require(isinstance(predicate.get("scanner"), str) and predicate["scanner"].strip()
                             and re.fullmatch(r"[a-f0-9]{64}", predicate.get("reportSha256", "")),
                             "missing scanner or report digest")
        require_vulnerability(predicate, spec, sboms)
    return manifest, canonical


def image_evidence_args(repo, artifact, digest):
    image = artifact["repository"]
    build = artifact["build"]
    source, signer = build["sourceRevision"], build["signer"]
    return SimpleNamespace(oci=f"{image}@{digest}", file=None, repo=repo, ref=SOURCE_REF, source=source,
                           workflow=signer["workflow"], revision=signer["revision"], run=signer["runId"],
                           attempt=signer["runAttempt"], roots=None)


def verify_image_provenance(repo, artifact, digest):
    image = artifact["repository"]
    source, signer = artifact["build"]["sourceRevision"], artifact["build"]["signer"]
    args = image_evidence_args(repo, artifact, digest)
    with tempfile.TemporaryDirectory() as work:
        proofs = registry_verify.verify_all(args, Path(work), (PROVENANCE,))
    for predicate, certificate in checked_predicates(proofs[PROVENANCE], image, digest, PROVENANCE):
        evidence.verify_provenance(predicate, certificate, repo, source, f"{signer['workflow']}@{signer['revision']}")


def verify_image_evidence(repo, artifact, spec, digest):
    image = artifact["repository"]
    build = artifact["build"]
    source, signer = build["sourceRevision"], build["signer"]
    args = image_evidence_args(repo, artifact, digest)
    with tempfile.TemporaryDirectory() as work:
        proofs = registry_verify.verify_all(args, Path(work), (PROVENANCE, TEST_RESULT, SBOM, VULNERABILITY))
    for predicate, certificate in checked_predicates(proofs[PROVENANCE], image, digest, PROVENANCE):
        evidence.verify_provenance(predicate, certificate, repo, source, f"{signer['workflow']}@{signer['revision']}")
    check_tests(proofs[TEST_RESULT], image, digest, test_predicate(repo, source, signer, spec["buildTests"]))
    inventories = set()
    for predicate, _ in checked_predicates(proofs[SBOM], image, digest, SBOM):
        finalize.require(predicate.get("spdxVersion") == "SPDX-2.3" and any(
            isinstance(package.get("versionInfo"), str) and package["versionInfo"].strip() and
            any(ref.get("referenceType") == "purl" and ref.get("referenceLocator", "").startswith("pkg:")
                for ref in package.get("externalRefs", [])) for package in predicate.get("packages", [])),
            "missing image SPDX package inventory")
        inventories.add(json.dumps(predicate, sort_keys=True, separators=(",", ":")).encode())
    finalize.require(len(inventories) == 1, "conflicting image SBOM evidence")
    inventory, = inventories
    hashes = {hashlib.sha256(inventory).hexdigest()}
    for predicate, _ in checked_predicates(proofs[VULNERABILITY], image, digest, VULNERABILITY):
        finalize.require(isinstance(predicate.get("scanner"), str) and predicate["scanner"].strip() and
                         re.fullmatch(r"[a-f0-9]{64}", predicate.get("reportSha256", "")),
                         "missing image scanner or report digest")
        require_vulnerability(predicate, spec, hashes)
    return inventory


def is_ancestor(repo, previous, source):
    comparison = finalize.github(f"repos/{repo}/compare/{previous}...{source}")
    return comparison["status"] == "ahead" and comparison["merge_base_commit"]["sha"] == previous


def verify_existing_oci(repo, artifact, kind):
    """Verify the existing Go runtime or CLI evidence under its original policy."""
    build = artifact["build"]
    signer = build["signer"]
    environment = dict(os.environ, GITHUB_REPOSITORY=repo, GITHUB_REF=SOURCE_REF,
                       GITHUB_SHA=build["sourceRevision"], GITHUB_RUN_ID=signer["runId"],
                       GITHUB_RUN_ATTEMPT=signer["runAttempt"], EVIDENCE_TRANSPORT=build["transport"],
                       CLI_QUALIFICATION="native", RELEASE_CLI_ARCHIVES="", PYTHONDONTWRITEBYTECODE="1")
    finalize.command(str(finalize.SCRIPTS / "verify-oci.sh"), kind, artifact["repository"], artifact["digest"],
                     f"{signer['workflow']}@{signer['revision']}", signer["revision"],
                     env=environment, capture=False, output=sys.stderr)


def verify_components(repo, record, policy):
    source = record["sourceRevision"]

    def verify_one(item):
        name, artifact = item
        spec = policy["components"][name]
        image, digest = artifact["repository"], artifact["digest"]
        build = artifact["build"]
        original = build["sourceRevision"]
        reused = original != source
        if reused:
            finalize.require(is_ancestor(repo, original, source), "reused build is outside the release source history")
        verified = None
        if spec["kind"] == "oci":
            verified = verify_oci_artifact(repo, artifact, spec)
        elif spec["kind"] == "image":
            platforms = native_image.verify(image, digest, artifact["platforms"], artifact["mediaType"])
            if digest not in platforms.values():
                verify_image_provenance(repo, artifact, digest)
            for child in platforms.values():
                verify_image_evidence(repo, artifact, spec, child)
        else:
            verify_existing_oci(repo, artifact, "image" if spec["kind"] == "runtime" else "cli")
        current_tests = set(spec.get("qualificationTests", []))
        if reused:
            current_tests.update(spec["reuseTests"])
        if current_tests:
            verify_test(repo, source, record["qualification"], image, digest, sorted(current_tests))
        return name, verified

    # Each component is independent. Results keep the record order, and the first failure fails the record.
    return {name: verified for name, verified in parallel(verify_one, list(record["artifacts"].items()))
            if verified is not None}


def release_tests(record):
    return [f"release-component-{name}" for name in record["artifacts"]]


def verified_record(repo, digest, policy, source=None, *, predecessor=False):
    finalize.require(matches(finalize.DIGEST, digest), "expected immutable record digest")
    image = oci_record.repository(repo)
    record = read_record(oci_record.payload(image, digest))
    if predecessor:
        # A previous release can have a different inventory. Authenticate its
        # source before comparing history; never use its artifacts for promotion.
        validate_identity(repo, record, policy["qualifiers"])
    else:
        validate_record(repo, record, policy)
    actual = record["sourceRevision"]
    finalize.require(source is None or actual == source, "unexpected release source")
    verify_test(repo, actual, record["qualification"], image, digest, release_tests(record))
    return record


def verify(repo, reference, policy):
    source = reference.removeprefix("sha-") if reference.startswith("sha-") else None
    if reference == "main" or matches(finalize.REVISION, source):
        reference = oci_record.resolve(oci_record.repository(repo), reference)
        finalize.require(reference is not None, "continuous release alias does not exist")
    record = verified_record(repo, reference, policy, source)
    finalize.require_main_ancestor(repo, record["sourceRevision"])
    verify_components(repo, record, policy)
    return {
        "record": f"{oci_record.repository(repo)}@{reference}",
        "sourceRevision": record["sourceRevision"],
        "artifacts": {name: f"{spec['repository']}@{spec['digest']}" for name, spec in record["artifacts"].items()},
    }


def require_public_main(repo):
    source = os.environ.get("GITHUB_SHA", "")
    finalize.require(os.environ.get("GITHUB_ACTIONS") == "true" and os.environ.get("GITHUB_REPOSITORY") == repo and
                     os.environ.get("GITHUB_REF") == SOURCE_REF and os.environ.get("GITHUB_REF_PROTECTED") == "true" and
                     matches(finalize.REVISION, source), "expected protected-main Actions context")
    finalize.require(finalize.github(f"repos/{repo}")["private"] is False, "expected public source repository")
    return source


def promote(repo, digest, policy):
    source = require_public_main(repo)
    record = verified_record(repo, digest, policy, source)
    image = oci_record.repository(repo)
    immutable = "sha-" + source
    current = oci_record.resolve(image, "main")
    if current is not None and current != digest:
        previous = verified_record(repo, current, policy, predecessor=True)["sourceRevision"]
        finalize.require(is_ancestor(repo, previous, source), "stale or conflicting channel promotion")
    finalize.require_main_ancestor(repo, source, require_tip=True)
    existing = oci_record.resolve(image, immutable)
    finalize.require(existing in (None, digest), "immutable OCI release tag conflict")
    if existing is None:
        finalize.command("oras", "tag", f"{image}@{digest}", immutable, capture=False, output=sys.stderr)
    finalize.require(oci_record.resolve(image, immutable) == digest, "immutable tag failed digest readback")
    if current != digest:
        # GHCR tag updates are unconditional. This is safe with the workflow's
        # exclusive writer and also catches an unexpected concurrent change.
        finalize.require(oci_record.resolve(image, "main") == current, "main changed during release promotion")
        finalize.require_main_ancestor(repo, source, require_tip=True)
        finalize.command("oras", "tag", f"{image}@{digest}", "main", capture=False, output=sys.stderr)
    finalize.require(oci_record.resolve(image, "main") == digest, "main failed digest readback")
    return f"{image}@{digest}"


def reject_duplicate_keys(pairs):
    result = {}
    for key, value in pairs:
        finalize.require(key not in result, "duplicate JSON key")
        result[key] = value
    return result


def read_record(data):
    finalize.require(0 < len(data) <= oci_record.MAX_RECORD, "invalid release JSON size")
    return json.loads(data, object_pairs_hook=reject_duplicate_keys)


def sign_result(image, digest, signer, predicate):
    workflow, revision = signer["workflow"], signer["revision"]
    with tempfile.TemporaryDirectory() as work:
        path = Path(work).resolve() / "predicate.json"
        path.write_text(json.dumps(predicate))
        finalize.command(str(finalize.SCRIPTS / "registry/publish.sh"), image, digest,
                         workflow, revision, TEST_RESULT, str(path), capture=False, output=sys.stderr)


def stage(repo, record, policy, layout, digest, predicate):
    """Use only the prepared layout and qualification generated by this invocation."""
    signer = record["qualification"]
    workflow = signer["workflow"]
    revision = signer["revision"]
    finalize.require(workflow.startswith("sphr2k/ci/.github/workflows/") and workflow.endswith(".yml") and
                     os.environ.get("QUALIFIER_WORKFLOW") == workflow and os.environ.get("QUALIFIER_SHA") == revision and
                     os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted" and
                     os.environ.get("GITHUB_EVENT_NAME") in ("push", "workflow_dispatch"),
                     "unexpected qualification workflow or runner")
    image = oci_record.repository(repo)
    tag = "record-" + digest.removeprefix("sha256:")
    current = oci_record.resolve(image, tag)
    finalize.require(current in (None, digest), "conflicting record stage")
    if current is None:
        finalize.command("oras", "cp", "--from-oci-layout", f"{layout}:record", f"{image}:{tag}",
                         capture=False, output=sys.stderr)
    finalize.require(oci_record.resolve(image, tag) == digest, "staged record digest mismatch")
    finalize.require(oci_record.payload(image, digest) == finalize.record_text(record).encode(),
                     "staged release payload changed")
    sign_result(image, digest, signer, predicate)
    finalize.require(verified_record(repo, digest, policy, record["sourceRevision"]) == record,
                     "unexpected signed release record")
    return {"digest": digest}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repository", required=True)
    parser.add_argument("--policy", type=Path, required=True)
    sub = parser.add_subparsers(dest="operation", required=True)
    prepare = sub.add_parser("prepare", help="verify components and create an unsigned local OCI layout")
    staging = sub.add_parser("stage", help="prepare, stage and sign the record without advancing aliases")
    staging.add_argument("--record", type=Path, required=True)
    prepare.add_argument("--record", type=Path, required=True)
    prepare.add_argument("--layout", type=Path, required=True)
    inspect = sub.add_parser("verify", help="verify a pinned record or resolve main once")
    inspect.add_argument("--reference", required=True)
    publish = sub.add_parser("promote", help="advance aliases to an already signed registry digest")
    publish.add_argument("--digest", required=True)
    args = parser.parse_args()
    repo = args.repository
    finalize.require(matches(REPO, repo) and all(part not in (".", "..") for part in repo.split("/")), "invalid caller repository")
    policy = read_record(args.policy.read_bytes())
    if args.operation in ("prepare", "stage"):
        record = read_record(args.record.read_bytes())
        validate_record(repo, record, policy)
        source = require_public_main(repo)
        qualification = record["qualification"]
        finalize.require(record["sourceRevision"] == source and qualification["runId"] == os.environ.get("GITHUB_RUN_ID") and
                         qualification["runAttempt"] == os.environ.get("GITHUB_RUN_ATTEMPT"), "unexpected qualification source or invocation")
        finalize.require_main_ancestor(repo, source, require_tip=True)
        verify_components(repo, record, policy)
        with tempfile.TemporaryDirectory() as work:
            layout = args.layout.resolve() if args.operation == "prepare" else Path(work) / "layout"
            finalize.require(not layout.exists(), "record layout already exists")
            digest = oci_record.prepare_layout(Path(work), layout, finalize.record_text(record).encode())
            predicate = test_predicate(repo, source, qualification, release_tests(record))
            result = (stage(repo, record, policy, layout, digest, predicate) if args.operation == "stage"
                      else {"digest": digest, "predicate": predicate})
    elif args.operation == "verify":
        result = verify(repo, args.reference, policy)
    else:
        result = {"record": promote(repo, args.digest, policy)}
    print(json.dumps(result, sort_keys=True))


if __name__ == "__main__":
    with registry_verify.pinned_trusted_root():
        main()
