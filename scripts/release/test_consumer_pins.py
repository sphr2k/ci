"""Check the token scope and that the token never appears on a command line."""
import contextlib
import json
import re
import unittest
from unittest.mock import patch

import consumer_pins
import notify_autopilot
from test_notify_autopilot import BASE_ENV


class ConsumerPins(unittest.TestCase):
    def test_leases_exactly_the_configured_repositories(self):
        leases, runs = [], []

        @contextlib.contextmanager
        def lease(*args):
            leases.append(args)
            yield "ghs_secret"
        with patch.object(notify_autopilot, "installation_token", lease):
            consumer_pins.main({**BASE_ENV, "PATH": "/bin"}, run=lambda args, **kwargs: runs.append((args, kwargs)))
        repositories = json.loads(consumer_pins.CONFIG.read_text())["repositories"]
        self.assertEqual(leases[0][3:], (repositories, consumer_pins.PERMISSIONS))
        self.assertNotIn("sphr2k/cloud", repositories)
        (args, kwargs), = runs
        self.assertNotIn("ghs_secret", " ".join(args))
        self.assertTrue((consumer_pins.ROOT / "scripts/renovate/copier_update.py").is_file())
        self.assertEqual(kwargs["env"], {"PATH": "/bin", "RENOVATE_TOKEN": "ghs_secret"})

    def test_merges_only_where_green_checks_are_conclusive(self):
        config = json.loads(consumer_pins.CONFIG.read_text())
        # GitHub's own auto-merge ignores checks that a repository does not require.
        self.assertEqual((config["automerge"], config["platformAutomerge"]), (True, False))
        self.assertNotIn("ignoreTests", config)
        # Also a passing update sets the status, so a missing right shows before the first conflict.
        self.assertEqual(config["statusCheckWhen"], {"artifactError": "always"})
        manual = {name for rule in config["packageRules"] if rule["automerge"] is False for name in rule["matchRepositories"]}
        self.assertEqual(set(config["repositories"]) - manual, {"sphr2k/flareding", "sphr2k/neonops"})

    def test_finds_every_answers_file(self):
        manager, = json.loads(consumer_pins.CONFIG.read_text())["customManagers"]
        pattern = re.compile(manager["managerFilePatterns"][1].strip("/"))
        for name, expected in ((".copier-answers.yml", True), (".copier-answers.forge.yml", True), ("a/.copier-answers.yml", False)):
            self.assertEqual(bool(pattern.search(name)), expected, name)

    def test_finds_every_pin_but_not_the_kairos_ones(self):
        manager, = json.loads(consumer_pins.CONFIG.read_text())["customManagers"]
        patterns = [re.compile(item.replace("(?<", "(?P<")) for item in manager["matchStrings"]]
        pin = "a" * 40

        def found(text):
            return any(pattern.search(text) for pattern in patterns)
        for text in (f"uses: sphr2k/ci/.github/workflows/go.yml@{pin}",
                     f"uses: sphr2k/ci/.github/workflows/go-oci.yml@{pin}", f"ci_ref: {pin}", f"CI_REVISION: {pin}",
                     f"uses: sphr2k/ci/.github/actions/notify-autopilot@{pin}",
                     f"repository: sphr2k/ci\n          ref: {pin}"):
            self.assertTrue(found(text), text)
        self.assertFalse(found(f"uses: sphr2k/ci/.github/workflows/platform-kairos-release.yml@{pin}"))


if __name__ == "__main__":
    unittest.main()
