import subprocess
from pathlib import Path
import unittest


SCRIPT = Path(__file__).with_name("go-oci-image-name.sh")


class ImageNameTest(unittest.TestCase):
    def run_name(self, repository, name, coordinated):
        return subprocess.run(["bash", str(SCRIPT), repository, name, coordinated], text=True, capture_output=True)

    def test_existing_and_nested_packages(self):
        for repository, name, coordinated, expected in (
            ("Example/Project", "", "false", "ghcr.io/example/project"),
            ("sphr2k/platform", "forge", "false", "ghcr.io/sphr2k/platform/forge"),
            ("sphr2k/project", "", "true", "ghcr.io/sphr2k/project"),
            ("sphr2k/platform", "forge", "true", "ghcr.io/sphr2k/platform/forge"),
        ):
            with self.subTest(repository=repository, name=name):
                result = self.run_name(repository, name, coordinated)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.strip(), expected)

    def test_rejects_escape_and_invalid_mode(self):
        for repository, name, coordinated in (
            ("sphr2k/platform", "../forge", "false"),
            ("sphr2k/platform", "forge/other", "false"),
            ("sphr2k/platform", "Forge", "false"),
            ("sphr2k/platform/other", "forge", "false"),
            ("sphr2k/platform", "forge", "invalid"),
        ):
            with self.subTest(repository=repository, name=name, coordinated=coordinated):
                result = self.run_name(repository, name, coordinated)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout, "")


if __name__ == "__main__":
    unittest.main()
