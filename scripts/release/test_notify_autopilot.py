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

    def test_starts_the_autopilot(self):
        self.assertEqual(self.notify({"DELIVERY_REPOSITORY": "acme/cd"}), [
            ("https://api.github.com/repos/acme/cd/actions/workflows/autopilot.yml/dispatches", "ghs_fixture", {"ref": "main"})])

    def test_invalid_input_leases_nothing(self):
        for bad in ("", "acme/cd/extra", "../cd", "acme/.."):
            with self.subTest(bad), patch.object(notify_autopilot.forge, "leased") as leased:
                with self.assertRaises(notify_autopilot.forge.Denied):
                    notify_autopilot.notify({"DELIVERY_REPOSITORY": bad})
                leased.assert_not_called()


if __name__ == "__main__":
    unittest.main()
