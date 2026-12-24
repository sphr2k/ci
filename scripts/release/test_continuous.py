"""Check release policy and recovery without registry writes or signing."""

import copy
import hashlib
import json
import os
import subprocess
import threading
import time
import unittest
from concurrent.futures import ThreadPoolExecutor
from unittest.mock import patch

import continuous
import finalize
import oci_record


REPO = "owner/project"
IMAGE = oci_record.repository(REPO)
SOURCE = "a" * 40
PREVIOUS = "b" * 40
PIN = "c" * 40
RECORD = "sha256:" + "1" * 64
OLD_RECORD = "sha256:" + "2" * 64
RUNTIME = "sha256:" + "3" * 64
WORKER = "sha256:" + "4" * 64
QUALIFIER = f"{REPO}/.github/workflows/release.yml"
BUILDER = "sphr2k/ci/.github/workflows/go-oci.yml"
ALIAS = "sha-" + SOURCE


def invocation(workflow, run):
    return {"workflow": workflow, "revision": PIN, "runId": str(run), "runAttempt": "1"}


def fixture(*, single=False):
    components = {"web": (f"ghcr.io/{REPO}", RUNTIME, SOURCE)}
    if not single:
        components["worker"] = (f"ghcr.io/{REPO}/worker", WORKER, PREVIOUS)
    record = {
        "schemaVersion": 2, "profile": "continuous", "sourceRepository": REPO,
        "sourceRevision": SOURCE, "sourceRef": continuous.SOURCE_REF,
        "qualification": invocation(QUALIFIER, 100), "artifacts": {},
    }
    policy = {"qualifiers": {QUALIFIER: [PIN]}, "components": {}}
    for name, (repository, digest, source) in components.items():
        record["artifacts"][name] = {
            "repository": repository, "digest": digest, "mediaType": finalize.INDEX_TYPE,
            "build": {"sourceRevision": source, "transport": "ghcr-v1", "signer": invocation(BUILDER, 99)},
        }
        policy["components"][name] = {
            "kind": "runtime", "repository": repository, "builders": {BUILDER: [PIN]},
            "reuseTests": ["test-reused-artifact"],
        }
    return record, policy


class ContinuousReleaseTest(unittest.TestCase):
    def setUp(self):
        self.record, self.policy = fixture()

    def test_requires_exact_inventory_and_independent_signer_policy(self):
        continuous.validate_record(REPO, self.record, self.policy)
        for mutate, error in (
            (lambda r: r.update(sourceRepository="other/project"), "release identity"),
            (lambda r: r["qualification"].update(revision="f" * 40), "untrusted evidence signer"),
            (lambda r: r["artifacts"].pop("worker"), "incomplete"),
            (lambda r: r["artifacts"]["web"].update(digest="main"), "component repository, digest or media type"),
            (lambda r: r["artifacts"]["web"]["build"]["signer"].update(revision="f" * 40), "untrusted evidence signer"),
        ):
            with self.subTest(error):
                modified = copy.deepcopy(self.record)
                mutate(modified)
                with self.assertRaisesRegex(ValueError, error):
                    continuous.validate_record(REPO, modified, self.policy)
        self.policy["components"]["worker"]["reuseTests"] = []
        with self.assertRaisesRegex(ValueError, "reuse is not qualified"):
            continuous.validate_record(REPO, self.record, self.policy)

    def test_negatives_fail_closed_after_registry_verification(self):
        qualifier = self.record["qualification"]
        predicate = continuous.test_predicate(REPO, SOURCE, qualifier, continuous.release_tests(self.record))
        statement = {"subject": [{"name": IMAGE, "digest": {"sha256": RECORD[7:]}}],
                     "predicateType": continuous.TEST_RESULT, "predicate": predicate}
        conflict = copy.deepcopy(statement)
        conflict["predicate"]["failedTests"] = ["release-component-worker"]
        wrong_subject = copy.deepcopy(statement)
        wrong_subject["subject"][0]["digest"]["sha256"] = OLD_RECORD[7:]
        for statements, error in (([], "missing"), ([statement, conflict], "conflicting"),
                                  ([wrong_subject], "wrong qualification subject")):
            with self.subTest(error), patch.object(finalize, "command", return_value=json.dumps([
                {"verificationResult": {"statement": item}} for item in statements
            ])):
                with self.assertRaisesRegex(ValueError, error):
                    continuous.verify_test(REPO, SOURCE, qualifier, IMAGE, RECORD, continuous.release_tests(self.record))
        with patch.object(finalize, "command", return_value=json.dumps([
            {"verificationResult": {"statement": statement}}
        ])) as command:
            continuous.verify_test(REPO, SOURCE, qualifier, IMAGE, RECORD, continuous.release_tests(self.record))
        self.assertIn(f"{IMAGE}@{RECORD}", command.call_args.args)
        self.assertEqual(command.call_args.args[command.call_args.args.index("--source") + 1], SOURCE)
        self.assertEqual(command.call_args.args[command.call_args.args.index("--revision") + 1], PIN)

    def test_duplicate_fields_are_rejected(self):
        with self.assertRaisesRegex(ValueError, "duplicate JSON key"):
            continuous.read_record(b'{"profile":"continuous","profile":"versioned"}')

    def test_parallel_runs_up_to_policy_ceiling_in_one_wave(self):
        self.assertEqual(continuous.WORKERS, 32)
        self.assertEqual(continuous.parallel(lambda item: item, []), [])
        barrier = threading.Barrier(12, timeout=2)

        def work(item):
            barrier.wait()
            return item + 1

        self.assertEqual(continuous.parallel(work, list(range(12))), list(range(1, 13)))


class GenericOCIComponentTest(unittest.TestCase):
    def setUp(self):
        self.record, self.policy = fixture(single=True)
        self.artifact = self.record["artifacts"]["web"]
        self.spec = self.policy["components"]["web"]
        self.builder = invocation(f"{REPO}/.github/workflows/build-package.yml", 99)
        self.raw = json.dumps({
            "schemaVersion": 2, "mediaType": oci_record.MANIFEST_TYPE,
            "artifactType": "application/vnd.example.worker.v1+json",
            "layers": [{"digest": WORKER}],
        }).encode()
        self.artifact.update(mediaType=oci_record.MANIFEST_TYPE, digest=oci_record.digest_of(self.raw))
        self.artifact["build"].update(signer=self.builder, transport="ghcr-v1")
        self.spec.update(kind="oci", artifactType="application/vnd.example.worker.v1+json",
                         builders={self.builder["workflow"]: [PIN]}, buildTests=["package-tests"],
                         qualificationTests=["service-tests"])

    def test_adapter_requires_registry_native_evidence_and_current_tests(self):
        continuous.validate_record(REPO, self.record, self.policy)
        self.artifact["build"]["transport"] = "legacy"
        with self.assertRaisesRegex(ValueError, "invalid component build source or evidence transport"):
            continuous.validate_record(REPO, self.record, self.policy)

    def test_checks_artifact_type_original_provenance_and_vulnerability_link(self):
        sbom = {"spdxVersion": "SPDX-2.3"}
        sbom_hash = hashlib.sha256(json.dumps(sbom, sort_keys=True, separators=(",", ":")).encode()).hexdigest()
        vulnerability = {"result": "PASSED", "threshold": "high", "sbomSha256": sbom_hash}
        predicates = {
            continuous.PROVENANCE: {"provenance": "verified"},
            continuous.SBOM: sbom,
            continuous.VULNERABILITY: vulnerability,
            continuous.TEST_RESULT: continuous.test_predicate(REPO, SOURCE, self.builder, ["package-tests"]),
        }
        seen = []
        uri = f"https://github.com/{REPO}/actions/runs/99/attempts/1"
        image, digest = self.artifact["repository"], self.artifact["digest"]

        def oras(*command):
            self.assertEqual(command[-1], f"{image}@{digest}")
            return self.raw

        def output(command, *, timeout=None):
            if command[0] == "oras":
                return oras(*command)
            self.assertEqual(command[:3], ["gh", "attestation", "verify"])
            self.assertIn("--deny-self-hosted-runners", command)
            self.assertEqual(command[command.index("--source-digest") + 1], SOURCE)
            self.assertEqual(command[command.index("--signer-digest") + 1], PIN)
            kind = command[command.index("--predicate-type") + 1]
            seen.append((kind, command[command.index("--bundle") + 1]))

            def result(invocation, value):
                return {"verificationResult": {
                    "statement": {"subject": [{"name": image, "digest": {"sha256": digest[7:]}}],
                                  "predicateType": kind, "predicate": value},
                    "signature": {"certificate": {"runInvocationURI": invocation}},
                }}
            history = [result(uri.replace("/99/", f"/{n}/"), {"old": True}) for n in range(1, 42)]
            return json.dumps(history + [result(uri, predicates[kind])]).encode()

        with (
            patch.object(subprocess, "check_output", side_effect=output),
            patch.object(continuous.registry_verify.oci, "oras", side_effect=oras),
            patch.object(continuous.registry_verify.oci, "bundles", return_value=[{}]) as bundles,
            patch.object(continuous.evidence, "verify_provenance") as provenance,
        ):
            _, inventory = continuous.verify_oci_artifact(REPO, self.artifact, self.spec)
            self.assertEqual(json.loads(inventory), sbom)
            bundles.assert_called_once_with(image, digest)
            self.assertCountEqual([kind for kind, _ in seen], predicates)
            self.assertEqual(len({path for _, path in seen}), 1)
            provenance.assert_called_once_with({"provenance": "verified"}, {"runInvocationURI": uri}, REPO, SOURCE,
                                               f"{self.builder['workflow']}@{PIN}")
            with patch.dict(self.builder, runAttempt="2"), self.assertRaisesRegex(ValueError, "expected invocation"):
                continuous.verify_oci_artifact(REPO, self.artifact, self.spec)
            with patch.dict(predicates, {continuous.TEST_RESULT: {"old": True}}), self.assertRaisesRegex(ValueError, "conflicting"):
                continuous.verify_oci_artifact(REPO, self.artifact, self.spec)
            self.spec["qualificationTests"] = ["oci-inventory"]
            with self.assertRaisesRegex(ValueError, "missing versioned package"):
                continuous.verify_oci_artifact(REPO, self.artifact, self.spec)
            sbom["packages"] = [{"name": "sample", "versionInfo": "1.0.0", "externalRefs": [
                {"referenceType": "purl", "referenceLocator": "pkg:npm/sample@1.0.0"}]}]
            vulnerability["sbomSha256"] = hashlib.sha256(
                json.dumps(sbom, sort_keys=True, separators=(",", ":")).encode()).hexdigest()
            with self.assertRaisesRegex(ValueError, "missing scanner"):
                continuous.verify_oci_artifact(REPO, self.artifact, self.spec)
            vulnerability.update(scanner="fixture", reportSha256="a" * 64)
            continuous.verify_oci_artifact(REPO, self.artifact, self.spec)
            vulnerability["sbomSha256"] = "0" * 64
            with self.assertRaisesRegex(ValueError, "component vulnerability policy mismatch"):
                continuous.verify_oci_artifact(REPO, self.artifact, self.spec)
            self.spec["artifactType"] = "application/vnd.example.other.v1"
            with self.assertRaisesRegex(ValueError, "artifact type or manifest"):
                continuous.verify_oci_artifact(REPO, self.artifact, self.spec)


class PromotionTest(unittest.TestCase):
    def setUp(self):
        record, self.policy = fixture()
        previous, _ = fixture(single=True)
        previous["sourceRevision"] = PREVIOUS
        self.records = {RECORD: record, OLD_RECORD: previous}
        self.aliases = {"main": OLD_RECORD}
        self.tagged = []
        self.reject_tag = None
        self.lose_write = None
        self.tip = SOURCE
        self.ancestry = True
        patches = (
            patch.object(continuous, "require_public_main", return_value=SOURCE),
            patch.object(continuous, "verify_test"),
            patch.object(continuous, "is_ancestor", side_effect=lambda *args: self.ancestry),
            patch.object(finalize, "require_main_ancestor", side_effect=self.require_tip),
            patch.object(finalize, "command", side_effect=self.tag),
            patch.object(oci_record, "resolve", side_effect=lambda image, tag: self.aliases.get(tag)),
            patch.object(oci_record, "payload", side_effect=lambda image, digest: json.dumps(self.records[digest]).encode()),
        )
        for patcher in patches:
            patcher.start()
            self.addCleanup(patcher.stop)

    def require_tip(self, repo, source, require_tip):
        finalize.require(require_tip and source == self.tip, "protected main advanced")

    def tag(self, tool, operation, subject, alias, **kwargs):
        self.assertEqual((tool, operation), ("oras", "tag"))
        if alias == self.reject_tag:
            raise subprocess.CalledProcessError(1, "oras")
        if alias != self.lose_write:
            self.aliases[alias] = subject.split("@")[1]
        self.tagged.append(alias)

    def test_retry_finishes_existing_immutable_tag_and_is_idempotent(self):
        self.reject_tag = "main"
        with self.assertRaises(subprocess.CalledProcessError):
            continuous.promote(REPO, RECORD, self.policy)
        self.assertEqual(self.aliases, {ALIAS: RECORD, "main": OLD_RECORD})

        self.reject_tag = None
        self.assertEqual(continuous.promote(REPO, RECORD, self.policy), f"{IMAGE}@{RECORD}")
        self.assertEqual(continuous.promote(REPO, RECORD, self.policy), f"{IMAGE}@{RECORD}")
        self.assertEqual(self.tagged, [ALIAS, "main"])
        self.assertEqual(self.aliases[ALIAS], RECORD)

    def test_promote_skips_redundant_component_verification(self):
        with patch.object(continuous, "verified_record",
                          side_effect=[self.records[RECORD], self.records[OLD_RECORD]]) as verified:
            self.assertEqual(continuous.promote(REPO, RECORD, self.policy), f"{IMAGE}@{RECORD}")
        self.assertEqual(verified.call_args_list[0].args, (REPO, RECORD, self.policy, SOURCE))
        self.assertEqual(verified.call_args_list[1].args, (REPO, OLD_RECORD, self.policy))
        self.assertEqual(verified.call_args_list[1].kwargs, {"predecessor": True})

    def test_conflicting_commit_tag_is_never_overwritten(self):
        self.aliases[ALIAS] = OLD_RECORD
        with self.assertRaisesRegex(ValueError, "immutable OCI release tag conflict"):
            continuous.promote(REPO, RECORD, self.policy)
        self.assertEqual(self.tagged, [])

    def test_data_release_repeats_a_commit_in_its_own_channel(self):
        repeated = {**self.records[OLD_RECORD], "sourceRevision": SOURCE}
        self.aliases.update({"data-main": OLD_RECORD, ALIAS: OLD_RECORD})
        self.ancestry = False
        with patch.object(continuous, "verified_record", side_effect=[self.records[RECORD], repeated]):
            continuous.promote(REPO, RECORD, self.policy, "data-main")
        self.assertEqual((self.aliases["data-main"], self.aliases[ALIAS]), (RECORD, OLD_RECORD))
        with self.assertRaisesRegex(ValueError, "invalid release channel"):
            continuous.promote(REPO, RECORD, self.policy, "data")

    def test_stale_channel_or_tip_is_rejected_before_alias_writes(self):
        self.ancestry = False
        with self.assertRaisesRegex(ValueError, "stale or conflicting channel promotion"):
            continuous.promote(REPO, RECORD, self.policy)
        self.ancestry = True
        self.tip = PREVIOUS
        with self.assertRaisesRegex(ValueError, "protected main advanced"):
            continuous.promote(REPO, RECORD, self.policy)
        self.assertEqual(self.tagged, [])

    def test_immutable_and_moving_aliases_require_readback(self):
        self.lose_write = ALIAS
        with self.assertRaisesRegex(ValueError, "immutable tag failed digest readback"):
            continuous.promote(REPO, RECORD, self.policy)
        self.assertEqual(self.aliases, {"main": OLD_RECORD})
        self.lose_write = "main"
        with self.assertRaisesRegex(ValueError, "main failed digest readback"):
            continuous.promote(REPO, RECORD, self.policy)
        self.assertEqual(self.aliases, {ALIAS: RECORD, "main": OLD_RECORD})

    def test_unexpected_main_change_blocks_final_write(self):
        main_reads = iter((OLD_RECORD, WORKER))

        def resolve(image, tag):
            return next(main_reads) if tag == "main" else self.aliases.get(tag)

        with patch.object(oci_record, "resolve", side_effect=resolve):
            with self.assertRaisesRegex(ValueError, "main changed during release promotion"):
                continuous.promote(REPO, RECORD, self.policy)
        self.assertEqual(self.tagged, [ALIAS])


class TestVerification(unittest.TestCase):
    def test_test_attestations_never_overlap_and_failures_propagate(self):
        state = {"active": 0, "peak": 0}
        guard = threading.Lock()
        signer = {"workflow": "sphr2k/ci/.github/workflows/qualify-continuous.yml", "revision": PIN,
                  "runId": "100", "runAttempt": "1"}

        def command(*args, **kwargs):
            with guard:
                state["active"] += 1
                state["peak"] = max(state["peak"], state["active"])
            try:
                time.sleep(0.05)
                if "boom" in args:
                    raise subprocess.CalledProcessError(1, args)
                return "[]"
            finally:
                with guard:
                    state["active"] -= 1

        with patch.object(finalize, "command", side_effect=command), patch.object(continuous, "check_tests"), \
                ThreadPoolExecutor(max_workers=3) as pool:
            ok = [pool.submit(continuous.verify_test, REPO, SOURCE, signer, IMAGE, RECORD, ["t"]) for _ in range(2)]
            for future in ok:
                future.result()
            self.assertEqual(state["peak"], 1)
            failing = dict(signer, runId="boom")
            with self.assertRaises(subprocess.CalledProcessError):
                pool.submit(continuous.verify_test, REPO, SOURCE, failing, IMAGE, RECORD, ["t"]).result()
            self.assertEqual(state["active"], 0)

    def test_child_verification_inherits_the_pinned_root_and_skips_the_lock(self):
        signer = {"workflow": "sphr2k/ci/.github/workflows/qualify-continuous.yml", "revision": PIN,
                  "runId": "100", "runAttempt": "1"}
        seen = []

        def run(args, **kwargs):
            seen.append((args, os.environ.get(continuous.registry_verify.TRUSTED_ROOT_ENV), kwargs.get("env")))
            return subprocess.CompletedProcess(args, 0, stdout="[]")

        with patch.dict(os.environ), patch.object(finalize.subprocess, "run", side_effect=run), \
                patch.object(continuous, "check_tests"), patch.object(continuous.registry_verify, "ATTESTATION_LOCK") as lock:
            os.environ[continuous.registry_verify.TRUSTED_ROOT_ENV] = "/pinned/root.jsonl"
            continuous.verify_test(REPO, SOURCE, signer, IMAGE, RECORD, ["t"])
            lock.__enter__.assert_not_called()
            os.environ.pop(continuous.registry_verify.TRUSTED_ROOT_ENV)
            continuous.verify_test(REPO, SOURCE, signer, IMAGE, RECORD, ["t"])
            lock.__enter__.assert_called_once()
        (pinned_args, pinned_root, pinned_env), (_, unpinned_root, _) = seen
        self.assertTrue(pinned_args[2].endswith("registry_verify.py"))
        self.assertEqual(pinned_root, "/pinned/root.jsonl")
        self.assertIsNone(pinned_env)  # the child inherits os.environ, including the pin
        self.assertIsNone(unpinned_root)


class VulnerabilityScanPolicy(unittest.TestCase):
    def test_policy_binds_scan_setting_and_skip_evidence(self):
        sboms, passed = {"a" * 64}, {"result": "PASSED", "threshold": "high", "sbomSha256": "a" * 64}
        skipped = continuous.skipped_scan(b"x") | {"sbomSha256": "a" * 64}
        continuous.require_vulnerability(passed, {}, sboms)
        continuous.require_vulnerability(skipped, {"vulnerabilityScan": "off"}, sboms)
        continuous.require_vulnerability(passed, {"vulnerabilityScan": "off"}, sboms)  # an earlier real scan stays valid
        bad = dict(skipped, scanner="grype@1.0.0")
        for predicate, spec, message in ((bad, {}, "not skipped"), (bad, {"vulnerabilityScan": "off"}, "not skipped")):
            with self.assertRaisesRegex(ValueError, message):
                continuous.require_vulnerability(predicate, spec, sboms)


class ImageRecordPolicyTests(unittest.TestCase):
    def test_image_record_has_explicit_platform_digests_and_trusted_builder(self):
        record, policy = fixture(single=True)
        artifact = record["artifacts"]["web"]
        spec = policy["components"]["web"]
        spec.update(kind="image", platforms=["linux/amd64"], buildTests=["smoke-linux-amd64"],
                    qualificationTests=["image-inventory"], reuseTests=[])
        artifact.update(mediaType=oci_record.MANIFEST_TYPE, platforms={"linux/amd64": artifact["digest"]})
        artifact["build"]["transport"] = "ghcr-v1"
        continuous.validate_record(REPO, record, policy)
        for change in (lambda a: a.update(platforms={"linux/arm64": a["digest"]}),
                       lambda a: a["build"].update(transport="legacy"),
                       lambda a: a["build"]["signer"].update(revision="f" * 40)):
            bad = copy.deepcopy(record)
            change(bad["artifacts"]["web"])
            with self.assertRaises(ValueError):
                continuous.validate_record(REPO, bad, policy)

    def test_image_reuse_is_rejected_without_build_input_identity(self):
        record, policy = fixture(single=True)
        artifact = record["artifacts"]["web"]
        spec = policy["components"]["web"]
        spec.update(kind="image", platforms=["linux/amd64"], buildTests=["smoke-linux-amd64"],
                    qualificationTests=["image-inventory"], reuseTests=["oci-previous-release"])
        artifact.update(mediaType=oci_record.MANIFEST_TYPE, platforms={"linux/amd64": artifact["digest"]})
        artifact["build"]["transport"] = "ghcr-v1"
        with self.assertRaisesRegex(ValueError, "image reuse"):
            continuous.validate_record(REPO, record, policy)

    def test_child_evidence_verifies_each_exact_subject_and_rejects_mismatched_sbom(self):
        record, policy = fixture(single=True)
        artifact = record["artifacts"]["web"]
        spec = policy["components"]["web"]
        spec.update(kind="image", platforms=["linux/amd64"], buildTests=["smoke-linux-amd64"],
                    qualificationTests=["image-inventory"])
        artifact.update(mediaType=oci_record.MANIFEST_TYPE, platforms={"linux/amd64": artifact["digest"]})
        artifact["build"]["transport"] = "ghcr-v1"
        image, digest = artifact["repository"], artifact["digest"]
        sbom = {"spdxVersion": "SPDX-2.3", "packages": [{"versionInfo": "1", "externalRefs": [
            {"referenceType": "purl", "referenceLocator": "pkg:pypi/example@1"}]}]}
        canonical = json.dumps(sbom, sort_keys=True, separators=(",", ":")).encode()
        predicates = {continuous.PROVENANCE: {}, continuous.SBOM: sbom,
                      continuous.TEST_RESULT: continuous.test_predicate(REPO, SOURCE, artifact["build"]["signer"], spec["buildTests"])}
        def proof(kind):
            return [{"verificationResult": {"statement": {"subject": [{"name": image, "digest": {"sha256": digest[7:]}}],
                    "predicateType": kind, "predicate": predicates[kind]}, "signature": {"certificate": {}}}}]
        proofs = {kind: proof(kind) for kind in predicates}
        with patch.object(continuous.registry_verify, "verify_all", return_value=proofs), \
             patch.object(continuous.evidence, "verify_provenance"):
            self.assertEqual(continuous.verify_image_evidence(REPO, artifact, spec, digest), canonical)
            sbom["packages"] = []
            with self.assertRaises(ValueError):
                continuous.verify_image_evidence(REPO, artifact, spec, digest)
