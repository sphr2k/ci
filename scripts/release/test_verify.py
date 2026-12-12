"""Exercise the consumer path without contacting GitHub or the registry."""

import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import finalize
from test_finalize import ARCHIVES, CHILDREN, REPO, ROOTS, SHARED, SOURCE, VERSION
import verify


def release_attestation(*names):
    return json.dumps({"verificationResult": {"statement": {
        "predicate": {"repository": REPO, "tag": VERSION},
        "subject": [{"digest": {"sha1": SOURCE}}] + [
            {"name": name, "digest": {"sha256": "a" * 64}} for name in names
        ],
    }}})


class ReleaseVerificationTest(unittest.TestCase):
    def test_require_immutable_release_and_trusted_signer(self):
        record = {
            "schemaVersion": 1, "version": VERSION, "previousVersion": None,
            "sourceRevision": SOURCE, "sourceRef": "refs/heads/main", "breaking": False,
            "archives": ARCHIVES, "evidence": {"runId": "17", "runAttempt": "1"},
            "artifacts": {
                kind: {
                    "repository": finalize.artifact_repository(REPO, kind),
                    "digest": ROOTS[kind], "mediaType": finalize.INDEX_TYPE,
                    "platforms": CHILDREN[kind],
                    "signer": {"workflow": finalize.WORKFLOWS[kind], "revision": SHARED},
                }
                for kind in ROOTS
            },
        }
        release = {
            "draft": False, "prerelease": False, "immutable": True,
            "tag_name": VERSION, "target_commitish": SOURCE,
        }

        with tempfile.TemporaryDirectory() as work:
            directory = Path(work)
            (directory / "release.json").write_text(json.dumps(record))
            with (
                patch.object(finalize, "github", return_value=release),
                patch.object(verify.oci_record, "read", return_value=None),
                patch.object(finalize, "ensure_git_tag"),
                patch.object(finalize, "require_main_ancestor"),
                patch.object(finalize, "command", return_value=release_attestation("release.json")),
                patch.object(finalize, "alias_exists", return_value=True),
                patch.object(finalize, "verify_artifacts") as evidence,
            ):
                release["immutable"] = False
                with self.assertRaisesRegex(ValueError, "immutable"):
                    verify.verify(REPO, VERSION, "operator", {SHARED}, directory)

                release["immutable"] = True
                with self.assertRaisesRegex(ValueError, "untrusted"):
                    verify.verify(REPO, VERSION, "operator", {"f" * 40}, directory)
                evidence.assert_not_called()

                record["sourceRevision"] = "f" * 40
                (directory / "release.json").write_text(json.dumps(record))
                with self.assertRaisesRegex(ValueError, "release identity"):
                    verify.verify(REPO, VERSION, "operator", {SHARED}, directory)
                evidence.assert_not_called()

                record["sourceRevision"] = SOURCE
                (directory / "release.json").write_text(json.dumps(record))
                self.assertEqual(verify.verify(REPO, VERSION, "operator", {SHARED}, directory), record)
                evidence.assert_called_once()

    def test_record_prefers_oci_and_never_falls_back_on_invalid_signature(self):
        release = {"draft": False, "prerelease": False, "immutable": True,
                   "tag_name": VERSION, "target_commitish": SOURCE}
        record = {"version": VERSION, "sourceRevision": SOURCE, "recordSigner": SHARED}
        with (
            tempfile.TemporaryDirectory() as work,
            patch.object(finalize, "github", return_value=release),
            patch.object(finalize, "ensure_git_tag"),
            patch.object(finalize, "require_main_ancestor"),
            patch.object(finalize, "command", return_value=release_attestation("release.json")) as command,
            patch.object(verify.oci_record, "read", return_value=json.dumps(record).encode()) as read,
        ):
            path = Path(work) / "release.json"
            path.write_bytes(json.dumps(record).encode())
            self.assertEqual(verify.load_release_record(REPO, VERSION, path, {SHARED}), (record, SOURCE))
            self.assertEqual(json.loads(path.read_bytes()), record)
            self.assertEqual(command.call_count, 3)
            read.side_effect = ValueError("bad signature")
            command.reset_mock()
            with self.assertRaisesRegex(ValueError, "bad signature"):
                verify.load_release_record(REPO, VERSION, path, {SHARED})
            self.assertEqual(command.call_count, 3)
            read.side_effect = None
            read.return_value = None
            with self.assertRaisesRegex(ValueError, "required OCI release record"):
                verify.load_release_record(REPO, VERSION, path, {SHARED})
            record.pop("recordSigner")
            path.write_bytes(json.dumps(record).encode())
            read.reset_mock()
            self.assertEqual(verify.load_release_record(REPO, VERSION, path, {SHARED}), (record, SOURCE))
            read.assert_not_called()

    def test_asset_free_release_reads_only_verified_oci_bytes(self):
        release = {"draft": False, "prerelease": False, "immutable": True,
                   "tag_name": VERSION, "target_commitish": SOURCE}
        release["assets"] = []
        record = {"version": VERSION, "sourceRevision": SOURCE, "recordSigner": SHARED,
                  "recordDistribution": "oci-only"}
        data = (json.dumps(record, indent=2) + "\n").encode()
        with (
            tempfile.TemporaryDirectory() as work,
            patch.object(finalize, "github", return_value=release),
            patch.object(finalize, "ensure_git_tag"),
            patch.object(finalize, "require_main_ancestor"),
            patch.object(finalize, "command", return_value=release_attestation()) as command,
            patch.object(verify.oci_record, "read", return_value=data) as read,
        ):
            path = Path(work) / "release.json"
            self.assertEqual(verify.load_release_record(REPO, VERSION, path, {SHARED}), (record, SOURCE))
            self.assertEqual(path.read_bytes(), data)
            command.assert_called_once_with("gh", "release", "verify", VERSION, "--repo", REPO, "--format", "json")
            read.assert_called_once_with(REPO, VERSION, SOURCE, {SHARED})
            read.return_value = None
            with self.assertRaisesRegex(ValueError, "required OCI release record"):
                verify.load_release_record(REPO, VERSION, path, {SHARED})
            read.return_value = data
            command.return_value = release_attestation("unexpected.tar.gz")
            with self.assertRaisesRegex(ValueError, "unexpected legacy release assets"):
                verify.load_release_record(REPO, VERSION, path, {SHARED})
            command.reset_mock()
            record["evidence"] = {"transport": "ghcr-v1", "runId": "17", "runAttempt": "2"}
            read.return_value = json.dumps(record).encode()
            self.assertEqual(verify.load_release_record(REPO, VERSION, path, {SHARED}), (record, SOURCE))
            command.assert_not_called()
            read.side_effect = ValueError("invalid signature")
            with self.assertRaisesRegex(ValueError, "invalid signature"):
                verify.load_release_record(REPO, VERSION, path, {SHARED})
            command.assert_not_called()

    def test_require_exact_installer_result_when_configured(self):
        record = {"version": VERSION, "sourceRevision": SOURCE, "artifacts": {"cli": {"digest": ROOTS["cli"]}}}
        predicate = {"version": VERSION, "sourceRevision": SOURCE, "cliDigest": ROOTS["cli"], "result": "passed"}
        workflow = f"{REPO}/.github/workflows/release-installer-proof.yml"

        with patch.object(finalize, "command") as command:
            for attested in ([], [dict(predicate, result="failed")], [dict(predicate, sourceRevision="f" * 40)]):
                with self.subTest(attested=attested):
                    command.return_value = json.dumps([
                        {"verificationResult": {"statement": {"predicate": value}}} for value in attested
                    ])
                    with self.assertRaisesRegex(ValueError, "qualification"):
                        verify.verify_installer(REPO, workflow, Path("release.json"), record)
            command.return_value = json.dumps([{"verificationResult": {"statement": {"predicate": predicate}}}])
            verify.verify_installer(REPO, workflow, Path("release.json"), record)
            self.assertIn(workflow, command.call_args.args)
            self.assertIn("refs/heads/main", command.call_args.args)

    def test_registry_installer_binds_release_attempt(self):
        record = {"version": VERSION, "sourceRevision": SOURCE, "artifacts": {"cli": {"digest": ROOTS["cli"]}},
                  "evidence": {"transport": "ghcr-v1", "runId": "17", "runAttempt": "2"}}
        workflow = f"{REPO}/.github/workflows/release-installer-proof.yml"
        with patch.object(finalize, "command", return_value="[]") as command:
            with self.assertRaisesRegex(ValueError, "qualification"):
                verify.verify_installer(REPO, workflow, Path("release.json"), record)
            args = command.call_args.args
            self.assertTrue(args[1].endswith("registry_verify.py"))
            for key, value in (("--workflow", workflow), ("--run", "17"), ("--attempt", "2"),
                               ("--source", SOURCE), ("--revision", SOURCE), ("--predicate", verify.INSTALLER_PREDICATE)):
                self.assertEqual(args[args.index(key)+1], value)
            predicate = {"version": VERSION, "sourceRevision": SOURCE, "cliDigest": ROOTS["cli"], "result": "passed"}
            self.assertIn("--installer-qualification", args)
            predicate.update(publication={"runId": "17", "runAttempt": "2"},
                             qualification={"revision": SOURCE, "invocation": f"https://github.com/{REPO}/actions/runs/19/attempts/3"})
            command.return_value = json.dumps([{"verificationResult": {"statement": {"predicate": predicate}}}])
            verify.verify_installer(REPO, workflow, Path("release.json"), record)
            predicate["qualification"]["revision"] = "b"*40 if SOURCE != "b"*40 else "a"*40
            command.return_value = json.dumps([{"verificationResult": {"statement": {"predicate": predicate}}}])
            compare = {"status": "ahead", "merge_base_commit": {"sha": SOURCE}}
            with patch.object(finalize, "require_main_ancestor"), patch.object(finalize, "github") as api:
                api.side_effect = [compare, {"sha": "original"}, {"sha": "original"}]
                verify.verify_installer(REPO, workflow, Path("release.json"), record)
                api.side_effect = [compare, {"sha": "original"}, {"sha": "changed"}]
                with self.assertRaisesRegex(ValueError, "workflow changed"):
                    verify.verify_installer(REPO, workflow, Path("release.json"), record)
            predicate["qualification"]["revision"] = SOURCE
            command.return_value = json.dumps([{"verificationResult": {"statement": {"predicate": value}}}
                                               for value in (predicate, dict(predicate, result="failed"))])
            with self.assertRaisesRegex(ValueError, "conflicting"):
                verify.verify_installer(REPO, workflow, Path("release.json"), record)
