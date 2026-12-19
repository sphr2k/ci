import json
import os
from pathlib import Path
import subprocess
import tempfile
import textwrap
import unittest


class Approval(unittest.TestCase):
    def test_candidate(self):
        workflow = (Path(__file__).resolve().parents[1] /
                    ".github/workflows/platform-kairos-approve.yml").read_text()
        for guard in ("github.ref_protected", "github.run_attempt == '1'",
                      "github.actor == github.repository_owner",
                      "github.triggering_actor == github.repository_owner",
                      "sphr2k/platform/.github/workflows/kairos-approve.yml@refs/heads/main"):
            self.assertIn(guard, workflow)
        script = textwrap.dedent(workflow.split("run: |\n", 1)[1].split("      - run: npm", 1)[0])
        for variant, fail in [("generic", False), ("rpi4", False), ("other", False), ("generic", True)]:
            with tempfile.TemporaryDirectory() as tmp:
                env = dict(os.environ, VARIANT=variant, SOURCE="a"*40, DIGEST="sha256:"+"b"*64,
                           RUN_ID="11", ATTEMPT="2", GITHUB_RUN_NUMBER="42", GITHUB_RUN_ID="13",
                           GITHUB_SERVER_URL="https://github.com", GITHUB_REPOSITORY="sphr2k/platform",
                           RUNNER_TEMP=tmp, GITHUB_ENV=tmp+"/env")
                result = subprocess.run(["bash", "-c", "python3() { return %d; }\n" % fail + script],
                                        env=env, cwd=tmp, check=False)
                predicate = Path(tmp, "approval.json")
                if fail or variant == "other":
                    self.assertNotEqual(result.returncode, 0)
                    self.assertFalse(predicate.exists())
                    continue
                self.assertEqual(result.returncode, 0)
                data = json.loads(predicate.read_text())
                self.assertEqual((data["variant"], data["sequence"], data["run"], data["attempt"]),
                                 (variant, 42, "11", "2"))
                self.assertEqual("-rpi4" in Path(tmp, "env").read_text(), variant == "rpi4")
