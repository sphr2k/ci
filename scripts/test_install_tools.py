import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class InstallToolsTests(unittest.TestCase):
    def test_locked_tool_name_and_executable_name(self):
        with tempfile.TemporaryDirectory() as work:
            root = Path(work)
            mise = root / "mise"
            mise.write_text("""#!/bin/sh
case "$*" in
  trust|"install --locked opentofu gh"|"install --locked missing") exit 0 ;;
  "which tofu"|"which gh") echo "$TOOLS/$2" ;;
  *) exit 1 ;;
esac
""")
            mise.chmod(0o755)
            for binary in ("tofu", "gh"):
                (root / binary).symlink_to(mise)
            output = root / "github-path"
            env = dict(os.environ, PATH=work + os.pathsep + os.defpath, TOOLS=work, GITHUB_PATH=str(output))
            script = Path(__file__).with_name("install-tools.sh").resolve()
            subprocess.run([script, "opentofu", "gh"], env=env, check=True)
            self.assertEqual(output.read_text().splitlines(), [work, work])
            output.unlink()
            result = subprocess.run([script, "missing"], env=env)
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse(output.exists())
