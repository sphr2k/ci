"""Check package assembly without registry, signing or syft."""
import json
import os
from pathlib import Path
import subprocess
import tarfile
import tempfile
import unittest
from unittest.mock import patch

import finalize
import oci_package
import package_build
import package_layout
import qualify
import worker_policy
from test_continuous import invocation, PIN, REPO


class Assemble(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.work = Path(temp.name).resolve()
        self.root = self.work / "source"
        (self.root / "workers/demo").mkdir(parents=True)
        (self.root / "workers/demo/bun.lock").write_text("{}")
        self.payload = self.work / "payload"
        (self.payload / "lib").mkdir(parents=True)
        (self.payload / "index.js").write_text("code")
        (self.payload / "lib/a.wasm").write_bytes(b"\0")
        git = ["git", "-c", "user.name=t", "-c", "user.email=t@example.invalid"]
        for args in (["init", "-q"], ["add", "."], ["commit", "-qm", "x"]):
            subprocess.run([*git, *args], cwd=self.root, check=True)
        self.policy = worker_policy.derive(REPO, ["demo"], [], PIN)
        (self.work / "policy.json").write_text(json.dumps(self.policy))
        (self.work / "qualification.json").write_text(json.dumps(invocation(qualify.WORKFLOW, 100)))
        # Stands in for syft. It reports the files it was given.
        syft = self.work / "bin/syft"
        syft.parent.mkdir()
        syft.write_text("""#!/usr/bin/env python3
import json, os, pathlib, sys
scan = pathlib.Path(sys.argv[2].removeprefix("dir:"))
files = sorted(p.relative_to(scan).as_posix() for p in scan.rglob("*") if p.is_file())
print(json.dumps({"spdxVersion": "SPDX-2.3", "files": files, "packages": [{
    "name": "dep", "versionInfo": "1.0.0", "sourceInfo": os.environ.get("LEAK") or f"from {scan}/input/bun.lock, /bundle/index.js",
    "externalRefs": [{"referenceType": "purl", "referenceLocator": "pkg:npm/dep@1.0.0"}]}]}))
""")
        syft.chmod(0o755)
        environment = patch.dict(os.environ, GITHUB_REPOSITORY=REPO, PATH=f"{syft.parent}:{os.environ['PATH']}")
        environment.start()
        self.addCleanup(environment.stop)

    def assemble(self, name="out", directory="workers/demo"):
        output = self.work / name
        return output, oci_package.assemble(self.root, {"demo": (self.payload, directory)}, output,
                                            self.work / "policy.json", self.work / "qualification.json")

    def test_publish_job_accepts_the_package(self):
        output, record = self.assemble()
        transfer, unpacked = self.work / "transfer", self.work / "unpacked"
        transfer.mkdir()
        unpacked.mkdir()
        with tarfile.open(transfer / "packages.tar", "w", format=tarfile.USTAR_FORMAT) as archive:
            for part in ("layout", "spdx", "record.json"):
                archive.add(output / part, arcname=part)
        package_build.unpack(transfer, unpacked)
        inventories = package_layout.validate(unpacked, record, self.policy)
        spdx = json.loads(inventories["demo"])
        self.assertEqual(spdx["files"], ["bundle/index.js", "bundle/lib/a.wasm", "input/bun.lock"])
        self.assertEqual(spdx["packages"][0]["sourceInfo"], "from input/bun.lock, bundle/index.js")
        self.assertEqual(record["artifacts"]["demo"]["build"]["signer"], invocation(package_build.WORKFLOW, 100))
        self.assertEqual((output / "record.json").read_text(), finalize.record_text(record))
        manifest = json.loads((output / "layout/blobs/sha256" / record["artifacts"]["demo"]["digest"][7:]).read_text())
        self.assertEqual(manifest["layers"][0]["mediaType"],
                         "application/vnd.mcp-gateway.worker-build-output.layer.v1.tar+gzip")

    def test_same_files_give_the_same_package(self):
        _, first = self.assemble("first", ".")
        os.utime(self.payload / "index.js", (0, 0))
        _, second = self.assemble("second", ".")
        self.assertEqual(first, second)

    def test_rejects_links_leaks_and_missing_packages(self):
        for leak in ("/home/user/checkout", "https://user:token@example.invalid/x", "ghp_" + "a" * 36):
            with self.subTest(leak), patch.dict(os.environ, LEAK=leak), self.assertRaisesRegex(ValueError, "local path"):
                self.assemble(f"leak-{len(leak)}")
        (self.payload / "link").symlink_to("/etc/hosts")
        with self.assertRaisesRegex(ValueError, "unsupported file"):
            self.assemble("link")
        with self.assertRaisesRegex(ValueError, "differ from the policy"):
            oci_package.assemble(self.root, {}, self.work / "none", self.work / "policy.json",
                                 self.work / "qualification.json")


if __name__ == "__main__":
    unittest.main()
