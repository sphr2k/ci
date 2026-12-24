import json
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
                         {"TF_CLI_CONFIG_FILE": str(self.root / "delivery/provider.tfrc"),
                          "TF_CLI_ARGS_init": "-backend-config=key=network/terraform.tfstate"})
        self.assertEqual(self.setup_stack("feed", "plan"), {"TF_VAR_worker_references": '{"feed": "ref"}',
                                                            "TF_CLI_ARGS_init": "-backend-config=key=feed/terraform.tfstate"})
        self.assertEqual(self.setup_stack("feed", "apply"),
                         {"TF_CLI_ARGS_init": "-backend-config=key=feed/terraform.tfstate"})

    def test_runs_the_own_setup_of_a_stack(self):
        self.write("stacks/gateway/setup.py", "import sys, forge\nsys.exit(sys.argv[1] != 'plan')\n")
        self.setup_stack("gateway", "plan")
        with self.assertRaises(subprocess.CalledProcessError):
            self.setup_stack("gateway", "apply")

    def test_applies_only_a_merged_and_planned_pull_request(self):
        env = {"GITHUB_REPOSITORY": "o/r", "GITHUB_SHA": "a", "PR_NUMBER": "7",
               "GITHUB_WORKFLOW_REF": "o/r/.github/workflows/stacks.yml@refs/heads/main"}

        def mode(event, pulls=(), conclusions=()):
            def github(endpoint):
                if endpoint.startswith("repos/o/r/actions/workflows/stacks.yml/runs?") and "head_sha=tip" in endpoint:
                    return {"workflow_runs": [{"conclusion": conclusion} for conclusion in conclusions]}
                return {"repos/o/r/commits/a/pulls": pulls, "repos/o/r/pulls/7": {"head": {"sha": "tip"}}}[endpoint]
            with patch.object(tofu_stack.finalize, "github", side_effect=github):
                return tofu_stack.mode({**env, "GITHUB_EVENT_NAME": event})
        merged = {"number": 7, "merged_at": "now", "merge_commit_sha": "a"}
        self.assertEqual(mode("pull_request"), {"command": "plan", "pr": "7"})
        self.assertEqual(mode("workflow_dispatch"), {"command": "plan", "dispatch": "true"})
        self.assertEqual(mode("push"), {"command": "plan"})
        self.assertEqual(mode("push", [{**merged, "merged_at": None}, {**merged, "merge_commit_sha": "b"}], ["success"]), {"command": "plan"})
        self.assertEqual(mode("push", [merged], ["failure"]), {"command": "plan"})
        self.assertEqual(mode("push", [merged], ["failure", "success"]), {"command": "apply", "pr": 7})

    def test_reviews_a_plan(self):
        def change(kind, *actions):
            return {"address": f"{kind}.x", "mode": "managed", "type": kind, "change": {"actions": list(actions)}}
        marker, worker = change("terraform_data", "delete", "create"), change("cloudflare_worker", "delete", "create")
        idle = change("cloudflare_worker", "no-op")

        def review(changes, labels=(), dispatch=False, outputs=None):
            """Return whether the plan was applied."""
            shown = json.dumps({"resource_changes": changes, "output_changes": outputs or {}})
            with patch.object(tofu_stack.subprocess, "run", return_value=unittest.mock.Mock(stdout=shown)) as run, \
                    patch.object(tofu_stack.finalize, "outputs") as applied:
                tofu_stack.review(self.root, labels, dispatch)
            self.assertEqual(run.call_count, 1 + applied.call_count)
            return applied.called
        self.assertFalse(review([marker, idle]))
        self.assertTrue(review([marker, idle], dispatch=True))
        for labels, dispatch in (((), False), (("other",), False), ((), True)):
            with self.assertRaises(SystemExit):
                review([worker], labels, dispatch)
        self.assertFalse(review([worker], ("allow-destroy",)))
        self.assertFalse(review([marker, change("cloudflare_worker", "update")], dispatch=True))
        self.assertFalse(review([marker], dispatch=True, outputs={"url": {"actions": ["update"]}}))


if __name__ == "__main__":
    unittest.main()
