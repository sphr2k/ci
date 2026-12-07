import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class GrypeDBTest(unittest.TestCase):
    def test_import_only_accepts_a_current_upstream_archive(self):
        script = Path(__file__).with_name("grype-db.sh")
        content = b"fixture database archive"
        checksum = "sha256:" + hashlib.sha256(content).hexdigest()
        with tempfile.TemporaryDirectory() as work:
            directory = Path(work)
            archive = directory / "database.tar.zst"
            archive.write_bytes(content)
            marker = directory / "imported"
            grype = directory / "grype"
            grype.write_text(
                '#!/bin/sh\ncase "$2" in\n list) printf "%s\\n" "$LISTING" ;;\n'
                ' import) touch "$MARKER" ;;\n *) exit 2 ;;\nesac\n'
            )
            grype.chmod(0o755)
            for status, digest, valid in (
                ("inactive", checksum, False),
                ("active", "sha256:" + "0" * 64, False),
                ("active", checksum, True),
            ):
                with self.subTest(status=status, digest=digest):
                    result = subprocess.run(
                        ["bash", script, "import", archive], check=False,
                        env=dict(os.environ, PATH=f"{work}:{os.environ['PATH']}", MARKER=str(marker),
                                 LISTING=json.dumps([{"status": status, "schemaVersion": "v6.1.10", "checksum": digest}])),
                    )
                    self.assertEqual(result.returncode == 0, valid)
                    self.assertEqual(marker.exists(), valid)
