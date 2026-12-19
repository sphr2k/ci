import os
from pathlib import Path
import re
import subprocess
import tempfile
import textwrap
import unittest


WORKFLOW = Path(__file__).resolve().parents[1] / ".github/workflows/platform-kairos-release.yml"


def script_after(marker):
    text = WORKFLOW.read_text()
    section = text.split(marker, 1)[1]
    match = re.search(r"        run: \|\n((?:          [^\n]*\n)+)", section)
    if not match:
        raise ValueError(f"missing run block after {marker}")
    return textwrap.dedent(match.group(1))


class PlatformKairosWorkflowTest(unittest.TestCase):
    def run_script(self, script, values, directory):
        env = dict(os.environ, GITHUB_OUTPUT=str(directory / "output"), **values)
        return subprocess.run(["bash", "-euo", "pipefail", "-c", script], cwd=directory, env=env, capture_output=True)

    def test_variant_and_repository_are_constrained(self):
        script = script_after("      - id: variant\n")
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)
            cases = [
                ("sphr2k/platform", "generic", "image-name=kairos-k3s\n"),
                ("sphr2k/platform", "rpi4", "image-name=kairos-k3s-rpi4\n"),
                ("sphr2k/platform", "other", None),
                ("sphr2k/other", "rpi4", None),
            ]
            for repo, variant, expected in cases:
                with self.subTest(repo=repo, variant=variant):
                    (path / "output").unlink(missing_ok=True)
                    result = self.run_script(script, {"GITHUB_REPOSITORY": repo, "VARIANT": variant}, path)
                    self.assertEqual(result.returncode == 0, expected is not None)
                    if expected:
                        self.assertIn(expected, (path / "output").read_text())
                    else:
                        self.assertFalse((path / "output").exists())

    def test_signing_rejects_mismatched_identity_before_publishing(self):
        script = script_after("      - name: Attest and verify the exact candidate\n")
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)
            signer = path / ".ci/scripts/registry/publish.sh"
            signer.parent.mkdir(parents=True)
            signer.write_text("#!/bin/sh\nprintf '%s\\n' \"$@\" > called\n")
            signer.chmod(0o755)
            valid = {"GITHUB_REPOSITORY": "sphr2k/platform", "IMAGE_NAME": "kairos-k3s-rpi4", "IMAGE": "ghcr.io/sphr2k/platform/kairos-k3s-rpi4", "DIGEST": "sha256:" + "a" * 64, "REVISION": "b" * 40}
            for change in ({"IMAGE": "ghcr.io/sphr2k/platform/kairos-k3s"}, {"IMAGE_NAME": "other"}, {"GITHUB_REPOSITORY": "sphr2k/other"}):
                with self.subTest(change=change):
                    result = self.run_script(script, {**valid, **change}, path)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertFalse((path / "called").exists())
            result = self.run_script(script, valid, path)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn(valid["DIGEST"], (path / "called").read_text())
            self.assertIn(valid["DIGEST"], (path / "output").read_text())
            (path / "output").unlink()
            signer.write_text("#!/bin/sh\nexit 1\n")
            result = self.run_script(script, valid, path)
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse((path / "output").exists())


if __name__ == "__main__":
    unittest.main()
