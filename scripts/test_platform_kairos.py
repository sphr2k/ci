import json
import os
from pathlib import Path
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import platform_kairos as kairos

SOURCE, DIGEST = "b" * 40, "sha256:" + "a" * 64


class PlatformKairosTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.temp = Path(directory.name)
        self.output = self.temp / "output"
        self.environment(GITHUB_REPOSITORY="sphr2k/platform", GITHUB_OUTPUT=str(self.output), RUNNER_TEMP=str(self.temp),
                         GITHUB_RUN_ID="13", GITHUB_RUN_NUMBER="42", REVISION="c" * 40, SOURCE=SOURCE)

    def environment(self, **values):
        environment = patch.dict(os.environ, values)
        environment.start()
        self.addCleanup(environment.stop)

    def registry(self, images, runs=({"id": 11, "run_attempt": 2},)):
        """Answer GitHub and the registry. Return the other commands."""
        commands = []

        def run(command, **options):
            if command[:2] == ["oras", "resolve"]:
                return SimpleNamespace(returncode=0 if command[2] in images else 1, stdout=images.get(command[2], ""))
            commands.append([str(part) for part in command])
            return SimpleNamespace(returncode=0)

        for name, answer in (("run", run), ("check_output", lambda *a, **k: json.dumps({"workflow_runs": list(runs)}))):
            replaced = patch.object(kairos.subprocess, name, side_effect=answer)
            replaced.start()
            self.addCleanup(replaced.stop)
        return commands

    def test_changes_select_variants(self):
        cluster, everything = ["generic", "rpi4"], list(kairos.PROFILES)
        for files, expected in (
            (["projects/kairos/Dockerfile"], cluster),
            (["projects/kairos/edge/Dockerfile"], ["edge", "podman"]),
            (["projects/kairos/podman/oem.yaml"], ["podman"]),
            (["projects/kairos/podman/oem.yaml", "projects/kairos/platform-agent.service"], [*cluster, "podman"]),
            (["projects/kairos/docker-bake.hcl"], everything),
            ([".github/workflows/kairos.yml"], everything),
            (["projects/kairos/README.md", "projects/platform/go.mod", "docker-bake.hcl"], []),
        ):
            with self.subTest(files):
                self.assertEqual(kairos.affected(files), expected)

    def test_manual_run_builds_everything(self):
        self.environment(GITHUB_EVENT_NAME="workflow_dispatch")
        kairos.main("plan")
        self.assertEqual(json.loads(self.output.read_text().removeprefix("variants=")), list(kairos.PROFILES))

    def test_attests_only_the_image_of_the_variant(self):
        commands = self.registry({})
        self.environment(VARIANT="edge", DIGEST=DIGEST, IMAGE="ghcr.io/sphr2k/platform/kairos-k3s")
        with self.assertRaises(ValueError):
            kairos.main("attest")
        self.assertEqual(commands, [])
        self.environment(IMAGE="ghcr.io/sphr2k/platform/kairos-edge")
        kairos.main("attest")
        self.assertIn(DIGEST, commands[0])

    def test_approves_every_image_of_the_commit(self):
        root = "ghcr.io/sphr2k/platform/kairos-"
        # The second attempt rebuilt only the edge image.
        commands = self.registry({f"{root}k3s:candidate-11-1": DIGEST, f"{root}edge:candidate-11-1": "sha256:" + "d" * 64,
                                  f"{root}edge:candidate-11-2": DIGEST})
        kairos.main("approve")
        self.assertEqual(["registry_verify" in " ".join(command) for command in commands], [True, True, False, False])
        for variant, channel, attempt in (("generic", "k3s", "1"), ("edge", "edge", "2")):
            approval = json.loads((self.temp / f"approval-{variant}.json").read_text())
            self.assertEqual(approval, {
                "channel": channel, "variant": variant, "sequence": 42, "source": SOURCE, "run": "11", "attempt": attempt,
                "approvalRun": "https://github.com/sphr2k/platform/actions/runs/13"})
        self.assertFalse((self.temp / "approval-rpi4.json").exists())

    def test_approves_nothing_without_a_verified_build(self):
        self.registry({})
        with self.assertRaisesRegex(ValueError, "no Kairos build"):
            kairos.main("approve")
        with patch.object(kairos, "candidate", side_effect=subprocess.CalledProcessError(1, "verify")), \
                self.assertRaises(subprocess.CalledProcessError):
            kairos.main("approve")
        self.assertEqual(list(self.temp.glob("approval-*")), [])

    def test_only_the_owner_approves(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/platform-kairos-approve.yml").read_text()
        for guard in ("github.ref_protected", "github.run_attempt == '1'", "github.actor == github.repository_owner",
                      "github.triggering_actor == github.repository_owner",
                      "github.workflow_ref == 'sphr2k/platform/.github/workflows/kairos-approve.yml@refs/heads/main'"):
            self.assertIn(guard, workflow)

    def test_media_verifies_the_image_first(self):
        for variant, arch in (("edge", "amd64"), ("podman", "arm64")):
            with self.subTest(variant):
                image = f"ghcr.io/sphr2k/platform/kairos-{variant}"
                commands = self.registry({f"{image}:candidate-11-2": DIGEST})
                self.environment(VARIANT=variant)
                kairos.main("media")
                self.assertIn(f"{image}@{DIGEST}", commands[0])
                self.assertIn("qemu-utils", commands[-2])
                self.assertEqual(commands[-1][1:4], [f"{image}@{DIGEST}", "qcow2", arch])


if __name__ == "__main__":
    unittest.main()
