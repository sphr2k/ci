import contextlib
import unittest
from unittest.mock import patch

import notify_autopilot


class NotifyAutopilotTest(unittest.TestCase):
    def notify(self, env):
        leases, calls = [], []

        @contextlib.contextmanager
        def leased(_, types):
            leases.append(types)
            yield {"GH_TOKEN": "ghs_fixture"}
        with patch.object(notify_autopilot.forge, "leased", leased), \
                patch.object(notify_autopilot.forge, "call", lambda *args: calls.append(args[1:])):
            notify_autopilot.notify(env)
        self.assertEqual(leases, [["github"]])
        return calls

    def test_default_target(self):
        self.assertEqual(self.notify({}), [
            ("https://api.github.com/repos/sphr2k/cloud/actions/workflows/autopilot.yml/dispatches", "ghs_fixture", {"ref": "main"})])

    def test_explicit_target_and_stack_input(self):
        self.assertEqual(
            self.notify({"TARGET_REPOSITORY": "acme/cd", "TARGET_WORKFLOW": "deploy.yaml", "TARGET_REF": "release",
                         "TARGET_STACK": "mcp-prod"}),
            [("https://api.github.com/repos/acme/cd/actions/workflows/deploy.yaml/dispatches", "ghs_fixture",
              {"ref": "release", "inputs": {"stack": "mcp-prod"}})])

    def test_invalid_input_leases_nothing(self):
        for bad in ({"TARGET_REPOSITORY": "sphr2k/cloud/extra"}, {"TARGET_REPOSITORY": "../cloud"},
                    {"TARGET_WORKFLOW": "../autopilot.yml"}, {"TARGET_WORKFLOW": "autopilot.sh"},
                    {"TARGET_REF": "main..other"}, {"TARGET_REF": "/main"},
                    {"TARGET_STACK": "INVALID_STACK"}, {"TARGET_STACK": "a" * 64}):
            with self.subTest(bad=bad), patch.object(notify_autopilot.forge, "leased") as leased:
                with self.assertRaises(ValueError):
                    notify_autopilot.notify(bad)
                leased.assert_not_called()


if __name__ == "__main__":
    unittest.main()
