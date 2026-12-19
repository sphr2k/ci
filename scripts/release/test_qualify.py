import copy
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import continuous
import finalize
import oci_record
import qualify
from test_continuous import fixture, invocation, PIN, PREVIOUS, REPO, SOURCE, RECORD


class Qualification(unittest.TestCase):
    def setUp(self):
        self.record, self.policy = fixture()
        self.record["qualification"] = invocation(qualify.WORKFLOW, 100)
        self.policy["qualifiers"] = {qualify.WORKFLOW: [PIN]}
        for name, spec in self.policy["components"].items():
            repo = f"ghcr.io/{REPO}/{name}"
            spec.update(kind="oci", repository=repo, artifactType="application/vnd.example.worker.v1",
                        buildTests=["build-check"], qualificationTests=["oci-inventory"],
                        reuseTests=["oci-previous-release"])
            artifact = self.record["artifacts"][name]
            artifact.update(repository=repo, mediaType=oci_record.MANIFEST_TYPE)
            artifact["build"]["transport"] = "ghcr-v1"
        self.prior = copy.deepcopy(self.record)
        self.prior["sourceRevision"] = PREVIOUS
        self.addCleanup(patch.stopall)
        patch.dict(os.environ, GITHUB_RUN_ID="100", GITHUB_RUN_ATTEMPT="1", GITHUB_EVENT_NAME="push", RELEASE_VULNERABILITY_SCAN="true",
                   RUNNER_ENVIRONMENT="github-hosted", QUALIFIER_WORKFLOW=qualify.WORKFLOW, QUALIFIER_SHA=PIN).start()
        patch.object(continuous, "require_public_main", return_value=SOURCE).start()
        self.tip = patch.object(qualify, "require_main_ancestor").start()
        self.previous = patch.object(continuous, "verified_record", return_value=self.prior).start()
        self.resolve = patch.object(oci_record, "resolve", return_value=RECORD).start()
        self.ancestor = patch.object(continuous, "is_ancestor", return_value=True).start()
        self.build = patch.object(continuous, "verify_oci_artifact").start()
        self.build.return_value = ({"manifest": True}, b"verified inventory")
        self.assess = patch.object(qualify, "assess_inventory").start()
        self.blobs = patch.object(qualify, "verify_blobs").start()
        self.sign = patch.object(continuous, "sign_result").start()
        self.verify = patch.object(continuous, "verify_test").start()

    def qualify(self):
        qualify.qualify(REPO, self.record, self.policy)

    def test_combine_requires_exact_distinct_image_components(self):
        image = copy.deepcopy(self.record["artifacts"]["web"])
        spec = copy.deepcopy(self.policy["components"]["web"])
        spec.pop("artifactType")
        spec.update(kind="image", repository=f"ghcr.io/{REPO}/resolver", platforms=["linux/amd64"],
                    buildTests=["smoke-linux-amd64"], qualificationTests=["image-inventory"], reuseTests=[])
        image.update(repository=spec["repository"], platforms={"linux/amd64": image["digest"]})
        self.policy["components"]["resolver"] = spec
        combined = qualify.combine(REPO, self.record, {"resolver": image}, self.policy)
        self.assertEqual(combined["artifacts"]["resolver"], image)
        self.assertNotIn("resolver", self.record["artifacts"])
        for additions in ({}, {"web": image}, {"resolver": dict(image, digest="latest")}):
            with self.assertRaises(ValueError):
                qualify.combine(REPO, self.record, additions, self.policy)

    def test_mixed_candidates_enter_through_workflow_inputs_and_stage_together(self):
        image = self.record["artifacts"].pop("web")
        spec = self.policy["components"]["web"]
        spec.pop("artifactType")
        spec.update(kind="image", platforms=["linux/amd64"], buildTests=["smoke-linux-amd64"],
                    qualificationTests=["image-inventory"], reuseTests=[])
        image["platforms"] = {"linux/amd64": image["digest"]}
        env = {"GITHUB_REPOSITORY": REPO, "RELEASE_RECORD": json.dumps(self.record),
               "RELEASE_POLICY": json.dumps(self.policy), "RELEASE_CANDIDATES": json.dumps({"web": image})}
        with patch.dict(os.environ, env), \
             patch.object(continuous.native_image, "verify", return_value=image["platforms"]), \
             patch.object(continuous, "verify_image_evidence", return_value=b"image inventory"), \
             patch.object(oci_record, "prepare_layout", return_value=RECORD), \
             patch.object(continuous, "stage", return_value={"digest": RECORD}) as stage, \
             patch("sys.stdout", new_callable=io.StringIO) as out:
            qualify.main(["--stage"])
            self.assertEqual(json.loads(out.getvalue()), {"digest": RECORD})
            self.assertEqual(set(stage.call_args.args[1]["artifacts"]), {"web", "worker"})
            self.assertEqual(self.sign.call_count, 2)
            self.assertEqual(self.verify.call_count, 2)

    def test_mixed_image_and_worker_are_verified_before_signing(self):
        image = self.record["artifacts"]["web"]
        spec = self.policy["components"]["web"]
        spec.pop("artifactType")
        spec.update(kind="image", platforms=["linux/amd64"], buildTests=["smoke-linux-amd64"],
                    qualificationTests=["image-inventory"], reuseTests=[])
        self.policy["components"]["worker"]["vulnerabilityScan"] = "off"
        image["platforms"] = {"linux/amd64": image["digest"]}
        with patch.object(continuous.native_image, "verify", return_value=image["platforms"]) as registry, \
             patch.object(continuous, "verify_image_evidence", return_value=b"image inventory") as verify:
            self.qualify()
            registry.assert_called_once_with(image["repository"], image["digest"], image["platforms"], image["mediaType"])
            verify.assert_called_once_with(REPO, image, spec, image["digest"])
            self.assess.assert_any_call(b"image inventory", scan=True)
            self.assess.assert_any_call(b"verified inventory", scan=False)
            self.sign.reset_mock()
            with patch.dict(os.environ, RELEASE_VULNERABILITY_SCAN="false"), self.assertRaisesRegex(ValueError, "scan setting"):
                self.qualify()
            self.sign.assert_not_called()
            verify.side_effect = ValueError("bad image evidence")
            self.sign.reset_mock()
            with self.assertRaisesRegex(ValueError, "bad image evidence"):
                self.qualify()
            self.sign.assert_not_called()

    def test_mixed_runtime_uses_existing_verifier_before_staging(self):
        go_record, go_policy = fixture(single=True)
        self.record["artifacts"]["web"] = go_record["artifacts"]["web"]
        self.policy["components"]["web"] = go_policy["components"]["web"]
        env = {"GITHUB_REPOSITORY": REPO, "RELEASE_RECORD": json.dumps(self.record),
               "RELEASE_POLICY": json.dumps(self.policy), "RELEASE_CANDIDATES": "{}"}
        with patch.dict(os.environ, env), \
             patch.object(finalize, "command") as command, \
             patch.object(oci_record, "prepare_layout", return_value=RECORD), \
             patch.object(continuous, "stage", return_value={"digest": RECORD}) as stage, \
             patch("sys.stdout", new_callable=io.StringIO):
            qualify.main(["--stage"])
            runtime = self.record["artifacts"]["web"]
            self.assertEqual(command.call_count, 1)
            self.assertEqual(command.call_args.args[1:4], ("image", runtime["repository"], runtime["digest"]))
            self.assertEqual(command.call_args.kwargs["env"]["EVIDENCE_TRANSPORT"], "legacy")
            self.assertEqual(command.call_args.kwargs["env"]["GITHUB_SHA"], SOURCE)
            self.assertEqual(set(stage.call_args.args[1]["artifacts"]), {"web", "worker"})
            self.assertEqual(self.sign.call_count, 1)  # Only the Worker gets a new inventory claim.
            self.assertEqual(self.verify.call_count, 1)
            runtime["build"]["transport"] = "ghcr-v1"
            env["RELEASE_RECORD"] = json.dumps(self.record)
            with patch.dict(os.environ, env):
                qualify.main(["--stage"])
            self.assertEqual(command.call_args.kwargs["env"]["EVIDENCE_TRANSPORT"], "ghcr-v1")
            command.side_effect = ValueError("bad Go evidence")
            self.sign.reset_mock()
            stage.reset_mock()
            with self.assertRaisesRegex(ValueError, "bad Go evidence"):
                qualify.main(["--stage"])
            self.sign.assert_not_called()
            stage.assert_not_called()

    def test_runtime_reuse_requires_existing_caller_test_evidence(self):
        go_record, go_policy = fixture(single=True)
        runtime = go_record["artifacts"]["web"]
        runtime["build"]["sourceRevision"] = PREVIOUS
        self.record["artifacts"]["web"] = runtime
        self.prior["artifacts"]["web"] = copy.deepcopy(runtime)
        self.policy["components"]["web"] = go_policy["components"]["web"]
        with patch.object(finalize, "command"):
            self.qualify()
            self.verify.assert_any_call(REPO, SOURCE, self.record["qualification"], runtime["repository"],
                                        runtime["digest"], ["test-reused-artifact"])
            self.assertEqual(self.sign.call_count, 1)
            self.verify.side_effect = ValueError("missing caller reuse proof")
            self.sign.reset_mock()
            with self.assertRaisesRegex(ValueError, "missing caller reuse proof"):
                self.qualify()
            self.sign.assert_not_called()

    def test_exact_results(self):
        self.qualify()
        self.assertEqual(self.tip.call_count, 2)
        self.assertEqual(self.blobs.call_count, 2)
        self.assertEqual(self.verify.call_count, 2)
        self.assertEqual(self.assess.call_count, 2)
        self.assess.assert_called_with(b"verified inventory", scan=True)
        self.previous.assert_called_once_with(REPO, RECORD, self.policy, predecessor=True)
        # Components sign concurrently, so match each call to its component by digest.
        by_digest = {call.args[1]: call.args for call in self.sign.call_args_list}
        self.assertEqual(len(by_digest), 2)
        for name in ("web", "worker"):
            image, digest, signer, predicate = by_digest[self.record["artifacts"][name]["digest"]]
            tests = ["oci-inventory"] + (["oci-previous-release"] if name == "worker" else [])
            self.assertEqual(predicate, continuous.test_predicate(REPO, SOURCE, signer, tests))
            self.verify.assert_any_call(REPO, SOURCE, signer, image, digest, tests)

    def test_reused_inventory_fails_before_any_signature(self):
        self.assess.side_effect = [None, ValueError("new advisory")]
        with self.assertRaisesRegex(ValueError, "new advisory"):
            self.qualify()
        self.sign.assert_not_called()

    def test_before_signing(self):
        for key in ("QUALIFIER_SHA", "QUALIFIER_WORKFLOW", "GITHUB_EVENT_NAME", "RUNNER_ENVIRONMENT",
                    "GITHUB_RUN_ATTEMPT", "GITHUB_RUN_ID"):
            with patch.dict(os.environ, {key: "wrong"}), self.assertRaises(ValueError):
                self.qualify()
        self.build.assert_not_called()
        for item, change in [(self.policy["components"]["worker"], {"qualificationTests": ["fabricated"]}),
                             (self.prior["artifacts"]["worker"]["build"]["signer"], {"runId": "123"}),
                             (self.prior["artifacts"]["worker"], {"digest": RECORD})]:
            with patch.dict(item, change), self.assertRaises(ValueError):
                self.qualify()
        self.ancestor.return_value = False
        with self.assertRaises(ValueError):
            self.qualify()
        self.ancestor.return_value = True
        self.resolve.side_effect = [RECORD, None]
        with self.assertRaises(ValueError):
            self.qualify()
        self.sign.assert_not_called()

    def test_missing_original_or_partial_readback(self):
        self.build.side_effect = [self.build.return_value, ValueError("unverified build")]
        with self.assertRaisesRegex(ValueError, "unverified build"):
            self.qualify()
        self.sign.assert_not_called()
        self.build.side_effect = None
        self.verify.side_effect = ValueError("missing readback")
        with self.assertRaisesRegex(ValueError, "missing readback"):
            self.qualify()
        self.assertGreaterEqual(self.sign.call_count, 1)

    def test_one_failing_component_fails_whole_qualification(self):
        def verify_one(repo, artifact, spec):
            if artifact["repository"].endswith("/worker"):
                raise ValueError("worker readback failed")
            return ({"manifest": True}, b"verified inventory")

        self.build.side_effect = verify_one
        with self.assertRaisesRegex(ValueError, "worker readback failed"):
            self.qualify()
        self.sign.assert_not_called()
        self.verify.assert_not_called()

    def test_pooled_results_match_serial_order_and_signatures(self):
        outcomes = []
        for workers in (1, 4):
            for mock in (self.sign, self.verify, self.assess, self.build):
                mock.reset_mock()
            with patch.object(continuous, "WORKERS", workers):
                self.qualify()
            outcomes.append((sorted(map(str, self.sign.call_args_list)), sorted(map(str, self.verify.call_args_list)),
                             sorted(map(str, self.assess.call_args_list)), self.build.call_count))
        self.assertEqual(outcomes[0], outcomes[1])
        self.assertEqual(outcomes[0][3], 2)

    def test_stage_prepares_and_stages_record_without_reverify(self):
        expected_predicate = continuous.test_predicate(
            REPO, SOURCE, self.record["qualification"], continuous.release_tests(self.record))
        seen = {}

        def fake_prepare(root, layout, data):
            seen["root"] = root
            seen["layout"] = layout
            seen["data"] = data
            return RECORD

        with (
            patch.object(oci_record, "prepare_layout", side_effect=fake_prepare) as prepare,
            patch.object(continuous, "stage", return_value={"digest": RECORD}) as stage,
            patch.object(continuous, "verify_components") as verify_components,
        ):
            self.assertEqual(qualify.qualify(REPO, self.record, self.policy, stage=True), {"digest": RECORD})
        verify_components.assert_not_called()
        prepare.assert_called_once()
        self.assertEqual(seen["data"], finalize.record_text(self.record).encode())
        self.assertEqual(seen["layout"], seen["root"] / "layout")
        stage.assert_called_once_with(REPO, self.record, self.policy, seen["layout"], RECORD, expected_predicate)

    def test_cli_stage_prints_digest_json_and_default_skips_staging(self):
        env = {
            "GITHUB_REPOSITORY": REPO,
            "RELEASE_RECORD": json.dumps(self.record),
            "RELEASE_POLICY": json.dumps(self.policy),
        }
        with (
            patch.dict(os.environ, env),
            patch.object(oci_record, "prepare_layout", return_value=RECORD) as prepare,
            patch.object(continuous, "stage", return_value={"digest": RECORD}) as stage,
        ):
            with patch("sys.stdout", new_callable=io.StringIO) as out:
                qualify.main([])
            self.assertEqual(out.getvalue(), "")
            prepare.assert_not_called()
            stage.assert_not_called()

            with patch("sys.stdout", new_callable=io.StringIO) as out:
                qualify.main(["--stage"])
            self.assertEqual(out.getvalue().strip(), json.dumps({"digest": RECORD}, sort_keys=True))
            prepare.assert_called_once()
            stage.assert_called_once()

    def test_signing_failure_blocks_staging(self):
        self.verify.side_effect = ValueError("missing readback")
        with (
            patch.object(oci_record, "prepare_layout") as prepare,
            patch.object(continuous, "stage") as stage,
            self.assertRaisesRegex(ValueError, "missing readback"),
        ):
            qualify.qualify(REPO, self.record, self.policy, stage=True)
        prepare.assert_not_called()
        stage.assert_not_called()


class Assessment(unittest.TestCase):
    def test_scanner_receives_only_inventory_and_database(self):
        with tempfile.TemporaryDirectory() as db, patch.dict(os.environ, GRYPE_DB_CACHE_DIR=db, GH_TOKEN="fixture"):
            report = {"descriptor": {"name": "grype", "version": "0.122.1", "db": {"status": {"valid": True}}}, "matches": []}

            def run(args, cwd, env, **kwargs):
                self.assertEqual(args[1:4], ["sbom:inventory.json", "--fail-on", "high"])
                self.assertNotIn("GH_TOKEN", env)
                self.assertEqual(env["GRYPE_DB_AUTO_UPDATE"], "false")
                self.assertEqual(Path(cwd, "inventory.json").read_bytes(), b"verified")
                return subprocess.CompletedProcess(args, 0, stdout=json.dumps(report))

            with patch.object(subprocess, "run", side_effect=run):
                qualify.assess_inventory(b"verified")
                for change in ({"matches": [{"vulnerability": {"severity": "High"}}]},
                               {"ignoredMatches": [{}]}, {"descriptor": {"name": "grype", "version": "0.122.1", "db": {"status": {"valid": False}}}}):
                    with patch.dict(report, change), self.assertRaises(ValueError):
                        qualify.assess_inventory(b"verified")
            for code in (1, 2):
                with patch.object(subprocess, "run", return_value=subprocess.CompletedProcess([], code)), self.assertRaises(ValueError):
                    qualify.assess_inventory(b"verified")


class SkippedAssessment(unittest.TestCase):
    def test_skipped_scan_runs_no_scanner(self):
        with patch.object(subprocess, "run") as run:
            self.assertEqual(qualify.assess_inventory(b"verified", scan=False), continuous.skipped_scan(b"verified"))
        run.assert_not_called()


class PackageBytes(unittest.TestCase):
    @unittest.skipUnless(shutil.which("oras"), "requires ORAS")
    def test_real_layout(self):
        with tempfile.TemporaryDirectory() as work:
            root = Path(work)
            (root / "worker").write_bytes(b"fixture")
            subprocess.run(["oras", "push", "--oci-layout", "--artifact-type", "application/vnd.example.worker.v1",
                            "--export-manifest", "manifest.json", "layout:record", "worker:application/octet-stream"],
                           cwd=root, stdout=subprocess.DEVNULL, check=True)
            manifest = json.loads((root / "manifest.json").read_bytes())
            native = subprocess.run

            def local(args, **kw):
                self.assertEqual(args[:3], ["oras", "blob", "fetch"])
                return native(args[:3] + ["--oci-layout"] + args[3:], **kw)

            with patch.object(subprocess, "run", local):
                image = str(root / "layout")
                qualify.verify_blobs(image, manifest)
                for obj, change in [(manifest["config"], {"data": "YWJj"}),
                                    (manifest["layers"][0], {"size": 1}),
                                    (manifest["layers"][0], {"urls": ["https://example.invalid"]})]:
                    with patch.dict(obj, change), self.assertRaises(ValueError):
                        qualify.verify_blobs(image, manifest)

