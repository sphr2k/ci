import pathlib
import subprocess
import tempfile
import unittest

SCRIPT = pathlib.Path(__file__).with_name("kairos-media.sh")
IMAGE = "example.invalid/kairos@sha256:" + "a" * 64


class MediaTests(unittest.TestCase):
    def test_invalid_inputs_fail_before_creating_output(self):
        for image, fmt, arch, size in [
            (IMAGE, "rpi4-raw", "arm64", "16000"),
            (IMAGE, "rpi4-raw", "amd64", "16000"),
            ("mutable:latest", "iso", "amd64", "16000"),
            (IMAGE, "raw", "arm64", "16000"),
            (IMAGE, "qcow2", "riscv64", "16000"),
            (IMAGE, "qcow2", "arm64", "0"),
            (IMAGE, "qcow2", "arm64", "200001"),
            (IMAGE, "qcow2", "arm64", "1;true"),
        ]:
            with self.subTest(fmt=fmt, arch=arch, size=size), tempfile.TemporaryDirectory() as tmp:
                output = pathlib.Path(tmp) / "out"
                result = subprocess.run(["bash", str(SCRIPT), image, fmt, arch, size, str(output)], capture_output=True)
                self.assertEqual(result.returncode, 2)
                self.assertFalse(output.exists())

    def test_no_overwrite(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = subprocess.run(["bash", str(SCRIPT), IMAGE, "qcow2", "arm64", "16000", tmp], capture_output=True)
            self.assertNotEqual(result.returncode, 0)

    def test_retains_upgrade_slots(self):
        source = SCRIPT.read_text()
        self.assertIn("--set disk.boot_active=true", source)
        self.assertNotIn("--set disk.no_recovery=true", source)
        self.assertNotIn("--set disk.state_slots=1", source)


if __name__ == "__main__":
    unittest.main()
