import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import reviewed_delivery


class ReviewedDeliveryTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        root = Path(temporary.name)
        cwd = Path.cwd()
        self.addCleanup(os.chdir, cwd)
        os.chdir(root)
        Path("delivery").mkdir()
        self.evidence = Path("delivery/evidence.py")
        self.evidence.write_text(
            "import json, os, pathlib\n"
            "assert 'GH_TOKEN' not in os.environ\n"
            "assert os.environ['DELIVERY_INSPECT_STATE'] == 'true'\n"
            "pathlib.Path(os.environ['DELIVERY_READBACK_PATH']).write_text("
            "json.dumps({'revision': os.environ['GITHUB_SHA']}))\n"
        )
        self.revision = "a" * 40
        self.env = {
            **os.environ,
            "GH_TOKEN": "fixture",
            "GITHUB_REPOSITORY": "example/infra",
            "GITHUB_SHA": self.revision,
            "GITHUB_OUTPUT": str(root / "output"),
            "RUNNER_TEMP": str(root),
            "DELIVERY_MODULE": "delivery.evidence",
            "DELIVERY_INSPECT_STATE": "true",
            "DELIVERY_APPROVED_EFFECTS": "",
        }

    def test_readback_runs_module_and_exports_one_evidence_path(self):
        with patch.object(reviewed_delivery, "current_main", return_value=self.revision), patch(
            "reviewed_delivery.subprocess.check_output", return_value=self.revision + "\n"
        ):
            self.assertEqual(reviewed_delivery.run("readback", self.env), 0)

        output = Path(self.env["GITHUB_OUTPUT"]).read_text()
        self.assertTrue(output.startswith("path="))
        artifact = Path(output.removeprefix("path=").strip())
        self.assertEqual(json.loads(artifact.read_text()), {"revision": self.revision})

    def test_readback_does_not_export_evidence_from_wrong_revision(self):
        self.evidence.write_text(self.evidence.read_text().replace("os.environ['GITHUB_SHA']", "'wrong'"))
        with patch.object(reviewed_delivery, "current_main", return_value=self.revision), patch(
            "reviewed_delivery.subprocess.check_output", return_value=self.revision + "\n"
        ):
            with self.assertRaisesRegex(ValueError, "dispatched revision"):
                reviewed_delivery.run("readback", self.env)
        self.assertFalse(Path(self.env["GITHUB_OUTPUT"]).exists())

    def test_rejects_stale_dispatch_before_module_execution(self):
        with patch.object(reviewed_delivery, "current_main", return_value="b" * 40), patch(
            "reviewed_delivery.subprocess.check_output", return_value=self.revision + "\n"
        ), patch("reviewed_delivery.subprocess.call") as invoke:
            with self.assertRaisesRegex(ValueError, "current main tip"):
                reviewed_delivery.run("rollout", self.env)
        invoke.assert_not_called()

    def test_rejects_mismatched_checkout_before_api_request(self):
        with patch.object(reviewed_delivery, "current_main") as current, patch(
            "reviewed_delivery.subprocess.check_output", return_value="b" * 40 + "\n"
        ):
            with self.assertRaisesRegex(ValueError, "must match the checkout"):
                reviewed_delivery.run("rollout", self.env)
        current.assert_not_called()

    def test_rejects_shell_input_and_invalid_approval(self):
        with self.assertRaisesRegex(ValueError, "Invalid delivery module"):
            reviewed_delivery.run("rollout", {**self.env, "DELIVERY_MODULE": "delivery.evidence; env"})
        with self.assertRaisesRegex(ValueError, "Invalid approved effects"):
            reviewed_delivery.run("rollout", {**self.env, "DELIVERY_APPROVED_EFFECTS": "bad"})

    def test_rollout_passes_approved_digest_to_module(self):
        env = {**self.env, "DELIVERY_APPROVED_EFFECTS": "b" * 64}
        with patch.object(reviewed_delivery, "current_main", return_value=self.revision), patch(
            "reviewed_delivery.subprocess.check_output", return_value=self.revision + "\n"
        ), patch("reviewed_delivery.subprocess.call", return_value=0) as invoke:
            self.assertEqual(reviewed_delivery.run("rollout", env), 0)
        self.assertEqual(invoke.call_args.args[0][-2:], ["-m", "delivery.evidence"])
        self.assertEqual(invoke.call_args.kwargs["env"]["DELIVERY_APPROVED_EFFECTS"], "b" * 64)
