"""Exercise the previous package handoff without contacting a registry."""

import json
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import continuous as release
import finalize
import oci_record
import package_layout
import package_previous as previous
from test_package_layout import LAYER, SPDX, TYPE


REPO = "owner/project"
IMAGE = oci_record.repository(REPO)
PACKAGE = f"ghcr.io/{REPO}/demo"
SOURCE = "a" * 40
PREVIOUS = "b" * 40
REVISION = "c" * 40
RECORD = "sha256:" + "1" * 64
MANIFEST = "sha256:" + "2" * 64
BUILD = "sphr2k/ci/.github/workflows/build-oci-packages.yml"
QUALIFY = "sphr2k/ci/.github/workflows/qualify-continuous.yml"
CANONICAL = json.dumps(SPDX, sort_keys=True, separators=(",", ":")).encode()


def invocation(workflow):
    return {"workflow": workflow, "revision": REVISION, "runId": "42", "runAttempt": "1"}


def fixture(digest=MANIFEST):
    spec = {"kind": "oci", "repository": PACKAGE, "artifactType": TYPE, "builders": {BUILD: [REVISION]},
            "buildTests": ["oci-package-build"], "qualificationTests": ["oci-inventory"], "reuseTests": []}
    artifact = {"repository": PACKAGE, "mediaType": oci_record.MANIFEST_TYPE, "digest": digest,
                "build": {"transport": "ghcr-v1", "sourceRevision": PREVIOUS, "signer": invocation(BUILD)}}
    record = {"schemaVersion": 2, "profile": "continuous", "sourceRepository": REPO,
              "sourceRevision": PREVIOUS, "sourceRef": release.SOURCE_REF, "qualification": invocation(QUALIFY),
              "artifacts": {"demo": artifact}}
    return record, {"qualifiers": {QUALIFY: [REVISION]}, "components": {"demo": spec}}


class PriorTest(unittest.TestCase):
    def setUp(self):
        self.record, self.policy = fixture()

    def inputs(self, channel=None):
        return (
            patch.object(oci_record, "resolve", return_value=RECORD, side_effect=channel),
            patch.object(oci_record, "payload", return_value=json.dumps(self.record).encode()),
            patch.object(release, "verify_test"),
            patch.object(release, "is_ancestor", return_value=True),
        )

    def test_authenticates_the_complete_policy_without_component_io(self):
        resolve, payload, evidence, ancestry = self.inputs()
        with resolve as find, payload as read, evidence as verify, ancestry as ancestor, \
                patch.object(release, "verify_components") as components:
            self.assertEqual(previous.prior(REPO, SOURCE, self.policy, RECORD), self.record)
        self.assertEqual(find.call_args_list, [unittest.mock.call(IMAGE, "main")] * 2)
        read.assert_called_once_with(IMAGE, RECORD)
        verify.assert_called_once_with(REPO, PREVIOUS, self.record["qualification"], IMAGE, RECORD,
                                      ["release-component-demo"])
        ancestor.assert_called_once_with(REPO, PREVIOUS, SOURCE)
        components.assert_not_called()

    def test_rejects_bad_identity_before_registry_access(self):
        for repo, source, digest in (("--flag/project", SOURCE, RECORD), (REPO, "main", RECORD), (REPO, SOURCE, "main")):
            with self.subTest(repo=repo, source=source, digest=digest), patch.object(oci_record, "resolve") as resolve:
                with self.assertRaisesRegex(ValueError, "invalid previous release identity"):
                    previous.prior(repo, source, self.policy, digest)
                resolve.assert_not_called()
        self.policy["components"]["demo"]["repository"] = "https://example.invalid/payload"
        with patch.object(oci_record, "resolve") as resolve:
            with self.assertRaisesRegex(ValueError, "invalid component repository"):
                previous.prior(REPO, SOURCE, self.policy, RECORD)
            resolve.assert_not_called()

    def test_rejects_main_conflicts_and_changes(self):
        for channel in ([MANIFEST], [RECORD, MANIFEST]):
            with self.subTest(channel=channel):
                resolve, payload, evidence, ancestry = self.inputs(channel)
                with resolve, payload, evidence, ancestry, self.assertRaisesRegex(ValueError, "not current on main"):
                    previous.prior(REPO, SOURCE, self.policy, RECORD)

    def test_rejects_equal_or_diverged_source(self):
        resolve, payload, evidence, ancestry = self.inputs()
        with resolve, payload, evidence, ancestry as compare:
            with self.assertRaisesRegex(ValueError, "strict source ancestor"):
                previous.prior(REPO, PREVIOUS, self.policy, RECORD)
            compare.assert_not_called()
            compare.return_value = False
            with self.assertRaisesRegex(ValueError, "strict source ancestor"):
                previous.prior(REPO, SOURCE, self.policy, RECORD)

    def test_rejects_changed_inventory_and_untrusted_signer(self):
        info = self.policy["components"]
        info["peer"] = {**info["demo"], "repository": f"ghcr.io/{REPO}/peer"}
        resolve, payload, evidence, ancestry = self.inputs()
        with resolve, payload, evidence as verify, ancestry:
            with self.assertRaisesRegex(ValueError, "incomplete or unexpected release components"):
                previous.prior(REPO, SOURCE, self.policy, RECORD)
            verify.assert_not_called()
        del info["peer"]
        self.policy["qualifiers"][QUALIFY] = ["d" * 40]
        resolve, payload, evidence, ancestry = self.inputs()
        with resolve, payload, evidence as verify, ancestry:
            with self.assertRaisesRegex(ValueError, "untrusted evidence signer"):
                previous.prior(REPO, SOURCE, self.policy, RECORD)
            verify.assert_not_called()


class PrepareTest(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.work = Path(scratch.name).resolve()
        self.target = self.work / "previous"
        self.record, self.policy = fixture()
        self.manifest = {"schemaVersion": 2, "mediaType": oci_record.MANIFEST_TYPE, "artifactType": TYPE,
                         "config": {"mediaType": package_layout.EMPTY_CONFIG, "digest": oci_record.digest_of(b"{}"), "size": 2},
                         "layers": [{"mediaType": LAYER, "digest": MANIFEST, "size": 5}]}

    def test_rejects_unsafe_graph_before_copy_or_directory_creation(self):
        self.manifest["layers"][0]["urls"] = ["https://example.invalid/blob"]
        with (patch.object(previous, "prior", return_value=self.record),
              patch.object(release, "verify_components", return_value={"demo": (self.manifest, CANONICAL)}),
              patch.object(finalize, "command") as command):
            with self.assertRaisesRegex(ValueError, "descriptor fields"):
                previous.prepare(self.target, REPO, SOURCE, self.policy, RECORD)
        command.assert_not_called()
        self.assertFalse(self.target.exists())

    def test_bad_readback_cleans_only_the_new_directory(self):
        with (patch.object(previous, "prior", return_value=self.record),
              patch.object(release, "verify_components", return_value={"demo": (self.manifest, CANONICAL)}),
              patch.object(finalize, "command", side_effect=[None, RECORD]) as command):
            with self.assertRaisesRegex(ValueError, "copied package digest differs"):
                previous.prepare(self.target, REPO, SOURCE, self.policy, RECORD)
        self.assertEqual(command.call_args_list[0].args, ("oras", "cp", "--to-oci-layout", f"{PACKAGE}@{MANIFEST}",
                                                        f"{self.target / 'layout'}:demo"))
        self.assertFalse(self.target.exists())
        self.assertTrue(self.work.is_dir())

    def test_rejects_existing_or_ambiguous_destinations(self):
        self.target.mkdir()
        occupied = self.target / "keep"
        occupied.touch()
        with patch.object(previous, "prior") as read:
            for path in (self.target, Path("relative"), self.work / "unsafe:tag", self.work / "unsafe@digest"):
                with self.subTest(path=path), self.assertRaisesRegex(ValueError, "new absolute"):
                    previous.prepare(path, REPO, SOURCE, self.policy, RECORD)
            read.assert_not_called()
        self.assertTrue(occupied.exists())

    @unittest.skipUnless(shutil.which("oras"), "requires ORAS")
    def test_real_oras_copy_reads_back_verified_layout_and_inventory(self):
        (self.work / "payload.bin").write_bytes(b"fixture payload")
        layout = self.work / "source"
        subprocess.run(["oras", "push", "--oci-layout", "--artifact-type", TYPE, "--export-manifest", "manifest.json",
                        f"{layout}:demo", f"payload.bin:{LAYER}"], cwd=self.work, check=True, stdout=subprocess.DEVNULL)
        raw = (self.work / "manifest.json").read_bytes()
        digest = oci_record.digest_of(raw)
        record, policy = fixture(digest)
        command = finalize.command

        def local(*args, **kwargs):
            if args[:2] == ("oras", "cp"):
                self.assertEqual(args[2:4], ("--to-oci-layout", f"{PACKAGE}@{digest}"))
                args = (*args[:2], "--from-oci-layout", args[2], f"{layout}@{digest}", args[-1])
            return command(*args, **kwargs)

        with (patch.object(previous, "prior", return_value=record),
              patch.object(release, "verify_components", return_value={"demo": (json.loads(raw), CANONICAL)}) as proofs,
              patch.object(finalize, "require_main_ancestor") as tip,
              patch.object(finalize, "command", side_effect=local),
              patch.object(oci_record, "resolve", return_value=RECORD) as channel):
            self.assertEqual(previous.prepare(self.target, REPO, SOURCE, policy, RECORD), record)
        proofs.assert_called_once_with(REPO, record, policy)
        tip.assert_called_once_with(REPO, SOURCE, require_tip=True)
        channel.assert_called_once_with(IMAGE, "main")
        self.assertEqual(package_layout.validate(self.target, record, policy), {"demo": CANONICAL})
