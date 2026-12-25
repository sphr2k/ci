import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import evidence
from evidence import predicate


REPO = "example/demo"
SOURCE = "https://github.com/" + REPO
REF = "refs/heads/main"
COMMIT = "a" * 40
WORKFLOW = "sphr2k/ci/.github/workflows/go-oci.yml@" + "b" * 40
BUILDER = "https://github.com/" + WORKFLOW
IMAGE = "ghcr.io/" + REPO
SUBJECT = "sha256:" + "c" * 64
RUN = "1234"
ATTEMPT = "2"
INVOCATION = f"{SOURCE}/actions/runs/{RUN}/attempts/{ATTEMPT}"
TEST_RESULT = "https://in-toto.io/attestation/test-result/v0.1"
SPDX = "https://spdx.dev/Document/v2.3"
PROVENANCE = "https://slsa.dev/provenance/v1"


def verified_statement(kind, value, invocation=INVOCATION):
    return {
        "verificationResult": {
            "signature": {"certificate": {
                "runInvocationURI": invocation,
                "buildSignerURI": BUILDER,
                "buildSignerDigest": WORKFLOW.partition("@")[2],
                "buildConfigURI": f"{SOURCE}/.github/workflows/ci.yml@{REF}",
                "sourceRepositoryURI": SOURCE,
                "sourceRepositoryRef": REF,
                "sourceRepositoryDigest": COMMIT,
            }},
            "statement": {
                "predicateType": kind,
                "subject": [{"name": IMAGE, "digest": {"sha256": SUBJECT.removeprefix("sha256:")}}],
                "predicate": value,
            },
        }
    }


def provenance():
    return {
        "buildDefinition": {
            "buildType": "https://actions.github.io/buildtypes/workflow/v1",
            "externalParameters": {"workflow": {
                "path": ".github/workflows/ci.yml", "repository": SOURCE, "ref": REF,
            }},
            "resolvedDependencies": [{"uri": f"git+{SOURCE}@{REF}", "digest": {"gitCommit": COMMIT}}],
        },
        "runDetails": {"builder": {"id": BUILDER}, "metadata": {"invocationId": INVOCATION}},
    }


class EvidencePolicyTest(unittest.TestCase):
    def verify(self, kind, statements):
        with tempfile.TemporaryDirectory() as work:
            data = Path(work) / "verified.json"
            data.write_text(json.dumps(statements))
            return subprocess.run(
                [sys.executable, Path(__file__).with_name("evidence.py"), "verify",
                 "image", "linux/amd64", REPO, COMMIT, RUN, ATTEMPT, WORKFLOW,
                 IMAGE, SUBJECT, kind, data],
                capture_output=True, text=True, check=False,
            )

    def test_docker_image_evidence_only_claims_the_executed_smoke(self):
        for platform in ("index", "linux/amd64"):
            evidence = predicate("docker-image", platform, REPO, COMMIT, RUN, ATTEMPT, WORKFLOW)
            self.assertEqual(evidence["passedTests"], ["smoke-linux-amd64"])
        with self.assertRaises(ValueError):
            predicate("docker-image", "linux/arm64", REPO, COMMIT, RUN, ATTEMPT, WORKFLOW)
        self.assertIn("check", predicate("image", "index", REPO, COMMIT, RUN, ATTEMPT, WORKFLOW)["passedTests"])

    def test_linux_qualification_claims_only_started_platforms(self):
        def passed(platform):
            return predicate("cli", platform, REPO, COMMIT, RUN, ATTEMPT, WORKFLOW)["passedTests"]
        self.assertEqual(passed("linux/arm64"), ["smoke-linux-arm64"])
        self.assertEqual(passed("darwin/arm64"), ["archive-validation-darwin-arm64"])
        self.assertEqual(passed("index"), [
            "archive-validation-darwin-amd64", "archive-validation-darwin-arm64", "check", "smoke-linux-amd64", "smoke-linux-arm64"])

    def test_provider_claims_its_own_tests_and_only_started_platforms(self):
        def passed(platform):
            return predicate("provider", platform, REPO, COMMIT, RUN, ATTEMPT, WORKFLOW)["passedTests"]
        self.assertEqual(passed("linux/arm64"), ["smoke-linux-arm64"])
        self.assertEqual(passed("darwin/arm64"), ["archive-validation-darwin-arm64"])
        self.assertEqual(passed("index"), [
            "archive-validation-darwin-arm64", "check", "provider-check", "smoke-linux-amd64", "smoke-linux-arm64"])

    def test_archive_is_read_by_its_kind_and_digest(self):
        def read(kind, name, data=b"payload"):
            artifact_type, layer_type, _ = evidence.ARCHIVES[kind]
            manifest = json.dumps({
                "schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json", "artifactType": artifact_type,
                "layers": [{"mediaType": layer_type, "digest": "sha256:" + hashlib.sha256(b"payload").hexdigest(), "size": 7,
                            "annotations": {"org.opencontainers.image.title": name}}]}).encode()

            def oras(command, *args):
                if command == "manifest":
                    return manifest
                Path(args[2]).write_bytes(data)
            with tempfile.TemporaryDirectory() as work, patch.object(evidence.oci_bundles, "oras", side_effect=oras):
                return evidence.archive(kind, IMAGE, "sha256:" + hashlib.sha256(manifest).hexdigest(), work).name
        self.assertEqual(read("cli", "app_linux_amd64.tar.gz"), "app_linux_amd64.tar.gz")
        self.assertEqual(read("provider", "p_0.1.0_linux_amd64.zip"), "p_0.1.0_linux_amd64.zip")
        for args in (("provider", "p.tar.gz"), ("provider", "../p.zip"), ("cli", "a.tar.gz", b"changed")):
            with self.subTest(args), self.assertRaises(ValueError):
                read(*args)

    def test_selects_current_attempt_from_reproducible_artifact_evidence(self):
        current = predicate("image", "linux/amd64", REPO, COMMIT, RUN, ATTEMPT, WORKFLOW)
        earlier = predicate("image", "linux/amd64", REPO, COMMIT, RUN, "1", WORKFLOW)
        result = self.verify(TEST_RESULT, [
            verified_statement(TEST_RESULT, earlier, earlier["url"]),
            verified_statement(TEST_RESULT, current),
        ])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout), [current])

    def test_stale_or_missing_authenticated_invocation_does_not_qualify(self):
        for invocation in (None, INVOCATION.replace("/1234/", "/9999/"), INVOCATION.replace("/attempts/2", "/attempts/1")):
            with self.subTest(invocation=invocation):
                result = self.verify(SPDX, [verified_statement(SPDX, {"spdxVersion": "SPDX-2.3"}, invocation)])
                self.assertNotEqual(result.returncode, 0)

    def test_sbom_readback_excludes_historical_predicates(self):
        current = {"spdxVersion": "SPDX-2.3", "name": "current SBOM"}
        older = {"spdxVersion": "SPDX-2.3", "name": "historical SBOM"}
        result = self.verify(SPDX, [
            verified_statement(SPDX, current),
            verified_statement(SPDX, older, INVOCATION.replace("/attempts/2", "/attempts/1")),
        ])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout), [current])

    def test_conflicting_current_test_result_is_rejected(self):
        current = predicate("image", "linux/amd64", REPO, COMMIT, RUN, ATTEMPT, WORKFLOW)
        result = self.verify(TEST_RESULT, [
            verified_statement(TEST_RESULT, current),
            verified_statement(TEST_RESULT, dict(current, warnedTests=["smoke-linux-amd64"])),
        ])
        self.assertNotEqual(result.returncode, 0)

    def test_github_provenance_matches_certificate_claims(self):
        result = self.verify(PROVENANCE, [verified_statement(PROVENANCE, provenance())])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout), [provenance()])

    def test_a_workflow_called_at_main_is_known_by_its_commit(self):
        def result(ref, revision=WORKFLOW.partition("@")[2]):
            value, signer = provenance(), BUILDER.partition("@")[0] + "@" + ref
            value["runDetails"]["builder"]["id"] = signer
            statement = verified_statement(PROVENANCE, value)
            statement["verificationResult"]["signature"]["certificate"] |= {"buildSignerURI": signer, "buildSignerDigest": revision}
            return self.verify(PROVENANCE, [statement]).returncode
        self.assertEqual(result("refs/heads/main"), 0)
        self.assertNotEqual(result("refs/heads/other"), 0)
        self.assertNotEqual(result("refs/heads/main", "d" * 40), 0)

    def test_github_provenance_rejects_mismatched_metadata(self):
        for field in ("type", "commit", "workflow", "builder", "run"):
            with self.subTest(field=field):
                value = provenance()
                if field == "type":
                    value["buildDefinition"]["buildType"] = "https://example.test/other-build-type"
                elif field == "commit":
                    value["buildDefinition"]["resolvedDependencies"][0]["digest"]["gitCommit"] = "d" * 40
                elif field == "workflow":
                    value["buildDefinition"]["externalParameters"]["workflow"]["path"] = ".github/workflows/other.yml"
                elif field == "builder":
                    value["runDetails"]["builder"]["id"] = "https://example.test/other-builder"
                else:
                    value["runDetails"]["metadata"]["invocationId"] = INVOCATION.replace("/attempts/2", "/attempts/1")
                result = self.verify(PROVENANCE, [verified_statement(PROVENANCE, value)])
                self.assertNotEqual(result.returncode, 0)
