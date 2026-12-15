"""Check the hosted builder boundary without credentials, network or signing."""
import copy
import hashlib
import json
import os
from pathlib import Path
import tarfile
import tempfile
import threading
import time
import unittest
from unittest.mock import patch

import continuous
import finalize
import oci_record
import package_build as build
import qualify
from test_continuous import fixture, invocation, PIN, PREVIOUS, REPO, SOURCE


class Builder(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.record, self.policy = fixture()
        self.record["qualification"] = invocation(qualify.WORKFLOW, 100)
        self.policy["qualifiers"] = {qualify.WORKFLOW: [PIN]}
        self.inventories = {}
        for name, spec in self.policy["components"].items():
            image = f"ghcr.io/{REPO}/{name}"
            spec.update(kind="oci", repository=image, builders={build.WORKFLOW: [PIN]},
                        buildTests=["oci-package-build"], qualificationTests=["oci-inventory"],
                        reuseTests=["oci-previous-release"], artifactType="application/vnd.example.package.v1")
            artifact = self.record["artifacts"][name]
            artifact.update(repository=image, mediaType=oci_record.MANIFEST_TYPE)
            artifact["build"].update(signer=invocation(build.WORKFLOW, 100), sourceRevision=SOURCE, transport="ghcr-v1")
            self.inventories[name] = json.dumps({"name": name}).encode()
        self.addCleanup(patch.stopall)
        patch.dict(os.environ, GITHUB_REPOSITORY=REPO, GITHUB_SHA=SOURCE, GITHUB_REF="refs/heads/main",
                   GITHUB_ACTIONS="true", GITHUB_REF_PROTECTED="true", RUNNER_ENVIRONMENT="github-hosted",
                   GITHUB_EVENT_NAME="push", GITHUB_RUN_ID="100", GITHUB_RUN_ATTEMPT="1",
                   GITHUB_OUTPUT=str(self.root / "output"), BUILDER_SHA=PIN, BUILDER_REF=f"{build.WORKFLOW}@{PIN}",
                   RELEASE_POLICY=json.dumps(self.policy), RELEASE_VULNERABILITY_SCAN="true").start()
        self.github = patch.object(finalize, "github", side_effect=lambda url: {
            f"repos/{REPO}": {"private": False},
            f"repos/{REPO}/branches/main": {"protected": True, "commit": {"sha": SOURCE}},
        }[url]).start()
        self.validate = patch.object(build.package_layout, "validate", return_value=self.inventories).start()
        self.command = patch.object(finalize, "command").start()
        self.resolve = patch.object(oci_record, "resolve").start()
        self.verify = patch.object(continuous, "verify_oci_artifact").start()
        self.scan = patch.object(qualify, "assess_inventory", side_effect=self.assessment).start()
        self.transfer()

    def transfer(self):
        self.payload = self.root / "download"
        self.payload.mkdir(exist_ok=True)
        record = self.root / "record.json"
        record.write_text(json.dumps(self.record))
        with tarfile.open(self.payload / "packages.tar", "w") as archive:
            archive.add(record, arcname="record.json")

    @staticmethod
    def assessment(data, scan=True):
        return dict(result="PASSED", threshold="high", scanner="grype@0.122.1",
                    sbomSha256=hashlib.sha256(data).hexdigest(), reportSha256="a" * 64)

    def test_only_exact_hosted_main_and_policy(self):
        build.main("prepare", self.root)
        self.assertEqual(json.loads((self.root / "qualification.json").read_bytes()), self.record["qualification"])
        for key in ("GITHUB_ACTIONS", "GITHUB_REF", "GITHUB_REF_PROTECTED", "GITHUB_EVENT_NAME",
                    "RUNNER_ENVIRONMENT", "BUILDER_SHA", "BUILDER_REF", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT"):
            with self.subTest(key), patch.dict(os.environ, {key: "wrong"}), self.assertRaises(ValueError):
                build.context()
        for change in ({"repository": "ghcr.io/owner/other"}, {"buildTests": ["fabricated"]},
                       {"builders": {build.WORKFLOW: [PREVIOUS]}}, {"qualificationTests": ["other"]}):
            with patch.dict(self.policy["components"]["web"], change), \
                    patch.dict(os.environ, RELEASE_POLICY=json.dumps(self.policy)), self.assertRaises(ValueError):
                build.context()
        self.github.side_effect = lambda _: {"private": True}
        with self.assertRaisesRegex(ValueError, "public"):
            build.context()
        self.command.assert_not_called()

    def test_no_reuse_or_partial_rerun(self):
        for changed in ({"sourceRevision": PREVIOUS}, {"signer": invocation(build.WORKFLOW, 98)}):
            with patch.dict(self.record["artifacts"]["web"]["build"], changed):
                self.transfer()
                with self.assertRaisesRegex(ValueError, "fresh builds"):
                    build.main("assess", self.payload)
        self.validate.assert_not_called()
        self.scan.assert_not_called()

    def previous(self):
        digest = "sha256:" + "d" * 64
        patch.dict(os.environ, REUSE_PREVIOUS="true", PREVIOUS_DIGEST=digest).start()
        self.resolve.return_value = digest
        artifact = self.record["artifacts"]["worker"]
        artifact["build"].update(sourceRevision=PREVIOUS, signer=invocation(build.WORKFLOW, 99))
        self.transfer()
        prior = copy.deepcopy(self.record)
        prior.update(sourceRevision=PREVIOUS, qualification=invocation(qualify.WORKFLOW, 99))
        prior["artifacts"]["web"]["build"].update(sourceRevision=PREVIOUS, signer=invocation(build.WORKFLOW, 99))
        self.prior = patch.object(build.package_previous, "prior", return_value=prior).start()
        self.ancestor = patch.object(continuous, "is_ancestor", return_value=True).start()
        self.verify.side_effect = lambda repo, artifact, spec: ({}, self.inventories[spec["repository"].split("/")[-1]])
        return digest

    def test_require_verified_cache_when_requested(self):
        digest = self.previous()
        with patch.object(build.package_previous, "prepare") as prepare:
            build.main("prepare", self.root)
            prepare.assert_called_once_with(self.root.resolve() / "previous", REPO, SOURCE, self.policy, digest)
            self.assertEqual((self.root / "output").read_text(), f"previous={digest}\n")
            self.resolve.return_value = None
            with self.assertRaisesRegex(ValueError, "expected a previous"):
                build.main("prepare", self.root)

    def test_mixed_set_scans_both_and_signs_only_current(self):
        digest = self.previous()
        results = self.scan_results()
        self.assertEqual(self.scan.call_count, 2)
        self.resolve.side_effect = lambda image, tag: digest if tag == "main" else results["web"]["digest"]
        self.publish(results)
        self.assertEqual(self.prior.call_count, 2)
        self.prior.assert_called_with(REPO, SOURCE, self.policy, digest)
        self.assertEqual(self.verify.call_count, 3)
        self.assertEqual(self.command.call_count, 4)
        for call in self.command.call_args_list:
            self.assertEqual(call.args[1], self.record["artifacts"]["web"]["repository"])
        self.assertEqual(json.loads((self.root / "output").read_text().removeprefix("record=")), self.record)

    def test_reject_modified_original_before_first_write(self):
        self.previous()
        results = self.scan_results()
        prior = self.prior.return_value["artifacts"]["worker"]
        with patch.dict(prior["build"], signer=invocation(build.WORKFLOW, 97)), self.assertRaisesRegex(
                ValueError, "unexpected reused"):
            self.publish(results)
        self.ancestor.return_value = False
        with self.assertRaisesRegex(ValueError, "unexpected reused"):
            self.publish(results)
        self.ancestor.return_value = True
        self.verify.side_effect = None
        self.verify.return_value = ({}, b"other")
        with self.assertRaisesRegex(ValueError, "inventory changed"):
            self.publish(results)
        self.command.assert_not_called()

    def test_all_reused_does_not_publish_and_rechecks_channel(self):
        self.previous()
        self.record["artifacts"] = self.prior.return_value["artifacts"]
        self.transfer()
        results = self.scan_results()
        self.resolve.return_value = "sha256:" + "a" * 64
        with self.assertRaisesRegex(ValueError, "previous release changed"):
            self.publish(results)
        self.assertFalse((self.root / "output").exists())
        self.command.assert_not_called()
        self.resolve.return_value = os.environ["PREVIOUS_DIGEST"]
        self.publish(results)
        self.command.assert_not_called()
        self.assertEqual(self.scan.call_count, 2)

    def test_scan_stops_before_output_or_signing(self):
        self.scan.side_effect = [self.assessment(b"one"), ValueError("scan failed")]
        with self.assertRaisesRegex(ValueError, "scan failed"):
            build.main("assess", self.payload)
        self.assertFalse((self.root / "output").exists())
        self.command.assert_not_called()

    def scan_results(self):
        build.main("assess", self.payload)
        results = json.loads((self.root / "output").read_text().removeprefix("results="))
        (self.root / "output").unlink()
        self.archive = results["archive"]
        return results["packages"]

    def publish(self, results):
        with patch.dict(os.environ, ASSESSMENTS=json.dumps({"archive": self.archive, "packages": results})):
            build.main("publish", self.payload)

    def test_archive_substitution_and_invalid_members(self):
        results = self.scan_results()
        self.archive = "f" * 64
        with self.assertRaisesRegex(ValueError, "differs from assessment"):
            self.publish(results)
        for name, kind in (("../outside", tarfile.REGTYPE), ("record.json", tarfile.SYMTYPE),
                           ("spdx/web.spdx.json", tarfile.LNKTYPE)):
            with tarfile.open(self.payload / "packages.tar", "w") as archive:
                entry = tarfile.TarInfo(name)
                entry.type = kind
                archive.addfile(entry)
            with self.assertRaisesRegex(ValueError, "invalid package archive member"):
                build.main("assess", self.payload)
        self.command.assert_not_called()

    def test_complete_set_checked_before_first_write(self):
        results = self.scan_results()
        for change in ({"digest": "sha256:" + "f" * 64}, {"scan": results["web"]["scan"]}):
            with patch.dict(results["worker"], change), self.assertRaisesRegex(ValueError, "assessment"):
                self.publish(results)
        for key in ("threshold", "reportSha256", "result", "scanner"):
            with patch.dict(results["worker"]["scan"], {key: "invalid"}), self.assertRaises(ValueError):
                self.publish(results)
        with self.assertRaisesRegex(ValueError, "assessment set"):
            self.publish({"web": results["web"]})
        self.resolve.assert_not_called()
        self.command.assert_not_called()
        self.assertFalse((self.root / "output").exists())

    def test_no_record_after_conflict_or_missing_evidence(self):
        results = self.scan_results()
        self.resolve.return_value = "sha256:" + "f" * 64
        with self.assertRaisesRegex(ValueError, "conflicting package"):
            self.publish(results)
        self.command.assert_not_called()
        self.resolve.return_value = results["web"]["digest"]
        self.verify.side_effect = ValueError("missing provenance")
        with self.assertRaisesRegex(ValueError, "missing provenance"):
            self.publish(results)
        self.assertFalse((self.root / "output").exists())

    def test_publish_four_original_predicates_then_read_back(self):
        results = self.scan_results()
        staged = {}
        signed = {}

        def command(*args, **kwargs):
            if args[0] == "oras":
                self.assertEqual(args[:3], ("oras", "cp", "--from-oci-layout"))
                ref, tag = args[4].split(":")
                staged[ref, tag] = args[3].split("@")[1]
                return
            self.assertTrue(args[0].endswith("/registry/publish.sh"))
            _, image, digest, workflow, revision, *extra = args
            self.assertEqual((workflow, revision), (build.WORKFLOW, PIN))
            self.assertEqual(staged[image, "build-" + digest[7:]], digest)
            kind, data = (extra[0], Path(extra[1]).read_bytes()) if extra else (continuous.PROVENANCE, None)
            signed.setdefault(image, {})[kind] = data

        def verify(repo, artifact, spec):
            image = artifact["repository"]
            name = image.split("/")[-1]
            self.assertEqual(set(signed[image]), {continuous.TEST_RESULT, continuous.SBOM,
                                                  continuous.VULNERABILITY, continuous.PROVENANCE})
            self.assertEqual(json.loads(signed[image][continuous.VULNERABILITY]), results[name]["scan"])
            self.assertEqual(json.loads(signed[image][continuous.TEST_RESULT]),
                             continuous.test_predicate(REPO, SOURCE, invocation(build.WORKFLOW, 100), build.TESTS))
            return {}, signed[image][continuous.SBOM]

        self.command.side_effect = command
        self.resolve.side_effect = lambda image, tag: staged.get((image, tag))
        self.verify.side_effect = verify
        self.publish(results)
        self.assertEqual(self.verify.call_count, 2)
        self.assertEqual(self.validate.call_count, 2)
        self.assertEqual(json.loads((self.root / "output").read_text().removeprefix("record=")), self.record)

    def publish_calls(self, workers, results):
        calls, staged = [], {}

        def command(*args, **kwargs):
            if args[0] == "oras":
                ref, tag = args[4].split(":")
                staged[ref, tag] = args[3].split("@")[1]
                return
            _, image, digest, _, _, *extra = args
            kind, path = extra if extra else (None, None)
            calls.append((image, digest, kind, Path(path).read_bytes() if path else None,
                          str(Path(path).parent) if path else None))

        self.command.side_effect = command
        self.resolve.side_effect = lambda image, tag: staged.get((image, tag))
        self.verify.side_effect = lambda repo, artifact, spec: (
            {}, self.inventories[artifact["repository"].split("/")[-1]])
        (self.root / "output").unlink(missing_ok=True)
        with patch.object(continuous, "WORKERS", workers):
            self.publish(results)
        return sorted(calls, key=lambda call: repr(call[:4])), (self.root / "output").read_text()

    def test_pooled_publish_matches_serial_output(self):
        results = self.scan_results()
        serial, serial_output = self.publish_calls(1, results)
        pooled, pooled_output = self.publish_calls(4, results)
        self.assertEqual(len(pooled), 8)
        self.assertEqual([call[:4] for call in pooled], [call[:4] for call in serial])
        self.assertEqual(pooled_output, serial_output)

    def test_components_never_share_a_temporary_predicate_path(self):
        results = self.scan_results()
        calls, _ = self.publish_calls(4, results)
        directories = {}
        for image, _, _, _, parent in calls:
            if parent is not None:
                directories.setdefault(image, set()).add(parent)
        self.assertEqual(len(directories), 2)
        self.assertTrue(all(len(parents) == 1 for parents in directories.values()))
        self.assertEqual(len({next(iter(parents)) for parents in directories.values()}), 2)

    def test_one_failing_component_fails_whole_publish(self):
        results = self.scan_results()
        staged = {}

        def command(*args, **kwargs):
            if args[0] == "oras":
                ref, tag = args[4].split(":")
                staged[ref, tag] = args[3].split("@")[1]
                return
            if args[1].endswith("/worker") and len(args) > 5:
                raise ValueError("registry write failed")

        self.command.side_effect = command
        self.resolve.side_effect = lambda image, tag: staged.get((image, tag))
        self.verify.side_effect = lambda repo, artifact, spec: ({}, self.inventories[artifact["repository"].split("/")[-1]])
        with self.assertRaisesRegex(ValueError, "registry write failed"):
            self.publish(results)
        self.assertFalse((self.root / "output").exists())


class Transfer(unittest.TestCase):
    def test_build_archive_through_both_jobs(self):
        from test_package_layout import Fixture, TYPE, SPDX

        with tempfile.TemporaryDirectory() as work:
            root = Path(work)
            data = Fixture(root / "package")
            download = root / "download"
            download.mkdir()
            env = dict(GITHUB_REPOSITORY=REPO, GITHUB_SHA=SOURCE, GITHUB_REF="refs/heads/main",
                       GITHUB_ACTIONS="true", GITHUB_REF_PROTECTED="true", RUNNER_ENVIRONMENT="github-hosted",
                       GITHUB_EVENT_NAME="push", GITHUB_RUN_ID="100", GITHUB_RUN_ATTEMPT="1",
                       GITHUB_OUTPUT=str(root / "output"), BUILDER_SHA=PIN, BUILDER_REF=f"{build.WORKFLOW}@{PIN}")
            with patch.dict(os.environ, env):
                data.record.update(schemaVersion=2, profile="continuous", sourceRef=continuous.SOURCE_REF,
                                   sourceRevision=SOURCE, sourceRepository=REPO,
                                   qualification=build.invocation(qualify.WORKFLOW))
                image = f"ghcr.io/{REPO}/demo"
                data.record["artifacts"]["demo"].update(repository=image, build={
                    "sourceRevision": SOURCE, "signer": build.invocation(build.WORKFLOW), "transport": "ghcr-v1"})
                data.policy.update(qualifiers={qualify.WORKFLOW: [PIN]})
                data.policy["components"]["demo"].update(
                    kind="oci", repository=image, artifactType=TYPE, builders={build.WORKFLOW: [PIN]},
                    reuseTests=[], buildTests=build.TESTS, qualificationTests=["oci-inventory"])
                os.environ["RELEASE_POLICY"] = json.dumps(data.policy)
                os.environ["RELEASE_VULNERABILITY_SCAN"] = "true"
                (data.root / "record.json").write_text(json.dumps(data.record))
                with tarfile.open(download / "artifact", "w", format=tarfile.USTAR_FORMAT) as tar:
                    for part in ("layout", "spdx", "record.json"):
                        tar.add(data.root / part, arcname=part)
                github = [{"private": False}, {"protected": True, "commit": {"sha": SOURCE}}]
                with patch.object(finalize, "github", side_effect=github * 2 + github[1:]), \
                        patch.object(qualify, "assess_inventory", side_effect=Builder.assessment) as scan, \
                        patch.object(build, "publish") as publisher:
                    build.main("assess", download)
                    scan.assert_called_once_with(json.dumps(SPDX, sort_keys=True, separators=(",", ":")).encode(), scan=True)
                    os.environ["ASSESSMENTS"] = (root / "output").read_text().removeprefix("results=")
                    (root / "output").unlink()
                    build.main("publish", download)
                    publisher.assert_called_once()
                    self.assertEqual(publisher.call_args.args[4]["demo"], scan.call_args.args[0])
                    self.assertEqual(json.loads((root / "output").read_text().removeprefix("record=")), data.record)


class Parallel(unittest.TestCase):
    def test_bounded_ordered_and_first_failure(self):
        active, peak, lock = [], [], threading.Lock()

        def work(number):
            with lock:
                active.append(number)
                peak.append(len(active))
            time.sleep(0.01)
            with lock:
                active.remove(number)
            if number in (5, 7):
                raise ValueError(f"failed {number}")
            return number * 2

        with patch.object(continuous, "WORKERS", 3), self.assertRaisesRegex(ValueError, "failed 5"):
            continuous.parallel(work, range(10))
        self.assertLessEqual(max(peak), 3)
        with patch.object(continuous, "WORKERS", 3):
            self.assertEqual(continuous.parallel(lambda number: number * 2, range(10)), [n * 2 for n in range(10)])
            self.assertEqual(continuous.parallel(lambda number: number, []), [])


class VulnerabilityScanBinding(unittest.TestCase):
    def test_skip_is_accepted_only_when_policy_turns_scan_off(self):
        record, policy = fixture()
        inventories = {name: b"{}" for name in record["artifacts"]}
        results = {n: {"digest": a["digest"], "scan": continuous.skipped_scan(inventories[n])} for n, a in record["artifacts"].items()}
        off = copy.deepcopy(policy)
        for spec in off["components"].values():
            spec["vulnerabilityScan"] = "off"
        build.check_assessments(record, inventories, results, off)
        with self.assertRaisesRegex(ValueError, "invalid package assessment"):  # the fixture policy is scan-on
            build.check_assessments(record, inventories, results, policy)
