import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import tofu_stack


class TofuStackTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        self.write("stacks/network/tofu/main.tf")
        self.write("stacks/gateway/tofu/main.tf")
        self.write("stacks/gateway/setup.py")
        self.write("stacks/feed/tofu/main.tf", 'module "worker" {\n  source  = "../../../modules/worker"\n}\n')
        self.write("stacks/feed/release-pin.json", "{}")
        self.write("stacks/network/stack.json", '{"cliConfig": "delivery/provider.tfrc"}')
        self.write("stacks/backend.tf", "terraform {}")
        self.write("modules/worker/main.tf", 'module "base" {\n  source = "../base"\n}\nx = { source = "example/provider" }\n')
        self.write("modules/base/main.tf")

    def write(self, path, text=""):
        file = self.root / path
        file.parent.mkdir(parents=True, exist_ok=True)
        file.write_text(text)

    def test_selects_the_stacks_that_use_a_changed_file(self):
        for changed, expected in (
            ("stacks/network/tofu/main.tf", ["network"]),
            ("stacks/gateway/config/portal.yaml", ["gateway"]),
            ("modules/worker/main.tf", ["feed"]),
            ("modules/base/main.tf", ["feed"]),
            ("delivery/deploy.py", ["feed", "gateway"]),
            ("delivery/provider.tfrc", ["feed", "gateway", "network"]),
            ("stacks/backend.tf", ["feed", "gateway", "network"]),
            (".github/workflows/stacks.yml", ["feed", "gateway", "network"]),
            ("README.md", []),
            ("stacks/network-old/tofu/main.tf", []),
        ):
            with self.subTest(changed):
                self.assertEqual(tofu_stack.select(self.root, [changed]), expected)

    def run_main(self, *arguments, stack):
        output = self.root / "output"
        output.write_text("")
        with patch.object(Path, "cwd", return_value=self.root), \
                patch.dict(os.environ, {"STACK": stack, "GITHUB_OUTPUT": str(output)}):
            tofu_stack.main(*arguments)
        return output.read_text()

    def test_reads_the_change_from_the_first_parent_unless_a_stack_is_named(self):
        def git(*arguments):
            subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@example.org", *arguments],
                           cwd=self.root, check=True, stdout=subprocess.DEVNULL)
        git("init", "-q")
        git("add", ".")
        git("commit", "-qm", "base")
        self.write("stacks/network/tofu/new.tf")
        (self.root / "stacks/feed/release-pin.json").unlink()
        git("add", ".")
        git("commit", "-qm", "change")
        self.assertEqual(self.run_main("select", stack=""), 'stacks=["feed", "network"]\n')
        self.assertEqual(self.run_main("select", stack="gateway"), 'stacks=["gateway"]\n')
        for unknown in ("absent", "../stacks/feed"):
            with self.subTest(unknown), self.assertRaises(SystemExit):
                self.run_main("select", stack=unknown)

    def setup_stack(self, stack, command):
        """Return the variables passed to OpenTofu."""
        exported = {}
        with patch.object(tofu_stack.forge, "export", exported.update), \
                patch.object(tofu_stack.release_pin, "references", return_value={"feed": "ref"}):
            self.run_main("setup", command, stack=stack)
        self.assertTrue((self.root / "stacks" / stack / "tofu/backend.tf").is_file())
        return exported

    def test_prepares_a_stack(self):
        self.assertEqual(self.setup_stack("network", "plan"),
                         {"TF_CLI_CONFIG_FILE": str(self.root / "delivery/provider.tfrc")})
        self.assertEqual(self.setup_stack("feed", "plan"), {"TF_VAR_worker_references": '{"feed": "ref"}'})
        self.assertEqual(self.setup_stack("feed", "apply"), {})

    def test_runs_the_own_setup_of_a_stack(self):
        self.write("stacks/gateway/setup.py", "import sys, forge\nsys.exit(sys.argv[1] != 'plan')\n")
        self.setup_stack("gateway", "plan")
        with self.assertRaises(subprocess.CalledProcessError):
            self.setup_stack("gateway", "apply")


if __name__ == "__main__":
    unittest.main()
