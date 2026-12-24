import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import platform_kairos as kairos


class PlatformKairosWorkflowTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.output = Path(tmp.name, "output")
        self.env = dict(GITHUB_REPOSITORY="sphr2k/platform", GITHUB_OUTPUT=str(self.output),
                        RUNNER_TEMP=tmp.name, VARIANT="edge", DIGEST="sha256:" + "a"*64,
                        SOURCE="b"*40, RUN_ID="11", ATTEMPT="2", REVISION="c"*40,
                        IMAGE="ghcr.io/sphr2k/platform/kairos-edge")

    def test_variant_and_repository_are_constrained(self):
        for variant, name in [("generic", "kairos-k3s"), ("rpi4", "kairos-k3s-rpi4"), ("edge", "kairos-edge"), ("podman", "kairos-podman")]:
            with patch.dict(os.environ, self.env, VARIANT=variant):
                kairos.main("configure")
                self.assertIn(f"image-name={name}\n", self.output.read_text())
                self.output.unlink()
        for change in (dict(VARIANT="other"), dict(GITHUB_REPOSITORY="other/repo")):
            with patch.dict(os.environ, self.env, **change), self.assertRaises(ValueError):
                kairos.main("configure")
            self.assertFalse(self.output.exists())

    @patch("platform_kairos.subprocess.run")
    def test_attestation(self, run):
        with patch.dict(os.environ, self.env, IMAGE="ghcr.io/sphr2k/platform/kairos-k3s"):
            with self.assertRaises(ValueError):
                kairos.main("attest")
            run.assert_not_called()
        with patch.dict(os.environ, self.env):
            run.side_effect = subprocess.CalledProcessError(1, "sign")
            with self.assertRaises(subprocess.CalledProcessError):
                kairos.main("attest")
            self.assertFalse(self.output.exists())
            run.side_effect = None
            kairos.main("attest")
            self.assertIn(self.env["DIGEST"], self.output.read_text())
            self.assertIn(self.env["DIGEST"], run.call_args.args[0])

    @patch("platform_kairos.subprocess.run")
    def test_media_verifies_image_before_qcow2(self, run):
        for variant, arch in (("edge", "amd64"), ("podman", "arm64")):
            run.reset_mock()
            with self.subTest(variant=variant), patch.dict(os.environ, self.env, VARIANT=variant):
                kairos.main("media")
                verify = run.call_args_list[0].args[0]
                self.assertIn(self.env["REVISION"], verify)
                self.assertIn(f"ghcr.io/sphr2k/platform/kairos-{variant}@{self.env['DIGEST']}", verify)
                self.assertIn("qemu-utils", run.call_args_list[-2].args[0])
                self.assertEqual(run.call_args.args[0][2:4], ["qcow2", arch])
