import json
import unittest
from unittest.mock import patch

import publish_image


def index(*names):
    return json.dumps({"manifests": [{"digest": name} for name in names]}).encode()


class Publish(unittest.TestCase):
    def publish(self, platforms, combined=None, damaged=None):
        """Run publish against a fake registry and return its digest and commands."""
        archives = {"oci-archive:/d/amd64/image.tar": index("amd64", "amd64-provenance"),
                    "oci-archive:/d/arm64/image.tar": index("arm64", "arm64-provenance")}
        registry, commands = {}, []

        def run(*command):
            commands.append(command)
            if command[0] == "skopeo":
                registry[command[-1]] = damaged or archives[command[-2]]
            else:
                registry["docker://r/i:t"] = combined

        with patch("publish_image.run", run), \
                patch("publish_image.inspect", lambda ref: {**archives, **registry}[ref]):
            return publish_image.publish("r/i", "t", platforms, "/d"), commands

    def test_index_holds_exactly_the_tested_manifests(self):
        combined = index("amd64", "amd64-provenance", "arm64", "arm64-provenance")
        result, commands = self.publish("linux/amd64,linux/arm64", combined)
        self.assertEqual(result, publish_image.digest(combined))
        self.assertEqual([part.split("@")[0] for part in commands[-1][-2:]], ["r/i", "r/i"])

    def test_rejects_foreign_or_missing_manifests(self):
        for names in (("amd64", "amd64-provenance", "arm64"),
                      ("amd64", "amd64-provenance", "arm64", "arm64-provenance", "foreign")):
            with self.subTest(names), self.assertRaisesRegex(ValueError, "shared index"):
                self.publish("linux/amd64,linux/arm64", index(*names))

    def test_single_platform_keeps_its_own_index(self):
        result, commands = self.publish("linux/amd64")
        self.assertEqual(result, publish_image.digest(index("amd64", "amd64-provenance")))
        self.assertEqual([command[-1] for command in commands], ["docker://r/i:t"])

    def test_rejects_an_upload_that_differs_from_the_archive(self):
        with self.assertRaisesRegex(ValueError, "tested archive"):
            self.publish("linux/amd64", damaged=index("other"))


if __name__ == "__main__":
    unittest.main()
