import contextlib
import unittest
from unittest.mock import patch

import announce


class AnnounceTest(unittest.TestCase):
    def test_starts_the_update_run_with_a_leased_token(self):
        leases, calls = [], []

        @contextlib.contextmanager
        def leased(_, types):
            leases.append(types)
            yield {"GH_TOKEN": "ghs_fixture"}
        with patch.object(announce.forge, "leased", leased), \
                patch.object(announce.forge, "call", lambda *args: calls.append(args[1:])):
            announce.announce({})
        self.assertEqual((leases, calls), ([["github"]], [(announce.UPDATES, "ghs_fixture", {"ref": "main"})]))


if __name__ == "__main__":
    unittest.main()
