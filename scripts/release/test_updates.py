"""Check that the token never appears on a command line, and who may merge an update."""
import json
import re
import unittest

import updates


class Updates(unittest.TestCase):
    config = json.loads(updates.CONFIG.read_text())

    def test_token_only_reaches_renovate(self):
        runs = []
        updates.main({"GH_TOKEN": "ghs_secret", "PATH": "/bin"}, run=lambda args, **kwargs: runs.append((args, kwargs)))
        (args, kwargs), = runs
        self.assertNotIn("ghs_secret", " ".join(args))
        self.assertEqual(kwargs["env"], {"PATH": "/bin", "RENOVATE_TOKEN": "ghs_secret"})

    def test_the_owner_merges_major_versions_of_deployments_and_this_repository(self):
        waiting = [rule for rule in self.config["packageRules"] if rule.get("automerge") is False]
        self.assertEqual([(rule["matchRepositories"], rule.get("matchUpdateTypes")) for rule in waiting],
                         [(["sphr2k/cloud", "sphr2k/homelab"], ["major"]), (["sphr2k/ci"], None)])
        self.assertNotIn("ignoreTests", self.config)

    def test_finds_the_pinned_release_of_a_stack(self):
        pattern = re.compile(self.config["customManagers"][1]["matchStrings"][0].replace("(?<", "(?P<"))
        found = pattern.search('{\n  "artifact": "ghcr.io/sphr2k/mcp-release:stations-index-main@sha256:' + "a" * 64 + '"\n}')
        self.assertEqual((found["depName"], found["currentValue"]), ("ghcr.io/sphr2k/mcp-release", "stations-index-main"))


if __name__ == "__main__":
    unittest.main()
