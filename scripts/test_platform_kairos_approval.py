import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import platform_kairos as kairos


class Approval(unittest.TestCase):
    def test_candidate(self):
        workflow = (Path(__file__).resolve().parents[1] /
                    ".github/workflows/platform-kairos-approve.yml").read_text()
        for guard in ("github.ref_protected", "github.run_attempt == '1'",
                      "github.actor == github.repository_owner",
                      "github.triggering_actor == github.repository_owner",
                      "(contains(fromJSON('[\"edge\",\"podman\"]'), inputs.variant) && github.workflow_ref == 'sphr2k/platform/.github/workflows/kairos-edge-approve.yml@refs/heads/main'",
                      "(!contains(fromJSON('[\"edge\",\"podman\"]'), inputs.variant) && github.workflow_ref == 'sphr2k/platform/.github/workflows/kairos-approve.yml@refs/heads/main'"):
            self.assertIn(guard, workflow)
        for variant in ("generic", "rpi4", "edge", "podman"):
            with tempfile.TemporaryDirectory() as tmp, patch.dict(
                os.environ, VARIANT=variant, SOURCE="a"*40, DIGEST="sha256:"+"b"*64,
                RUN_ID="11", ATTEMPT="2", GITHUB_RUN_NUMBER="42", GITHUB_RUN_ID="13",
                GITHUB_REPOSITORY="sphr2k/platform", REVISION="c"*40,
                RUNNER_TEMP=tmp, GITHUB_ENV=tmp+"/env"
            ), patch("platform_kairos.subprocess.run") as verify:
                predicate = Path(tmp, "approval.json")
                verify.side_effect = subprocess.CalledProcessError(1, "verify")
                with self.assertRaises(subprocess.CalledProcessError):
                    kairos.main("approve")
                self.assertFalse(predicate.exists())
                verify.side_effect = None
                kairos.main("approve")
                data = json.loads(predicate.read_text())
                self.assertEqual((data["variant"], data["sequence"], data["run"], data["attempt"]),
                                 (variant, 42, "11", "2"))
                self.assertEqual(data["channel"], variant if variant in ("edge", "podman") else "k3s")
                self.assertEqual("-rpi4" in Path(tmp, "env").read_text(), variant == "rpi4")
