"""Check the Worker package layout without building a Worker."""
import json
from pathlib import Path
import tempfile
import unittest

import worker_package


class Stage(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root, self.target = Path(temp.name) / "source", Path(temp.name) / "staged"

    def build(self, files, version="v1", name="demo"):
        output = self.root / f".cloudflare/output/{version}"
        worker = output / "workers/default"
        for path, data in files.items():
            (worker / path).parent.mkdir(parents=True, exist_ok=True)
            (worker / path).write_text(data)
        (output / "config.json").write_text("{}")
        (worker / "worker.config.json").write_text(json.dumps({
            "name": name, "env": {"TOKEN": {"type": "secret"}},
            "manifest": {"type": "partial", "mainModule": "index.js", "modules": {}}}))

    def staged(self):
        worker_package.stage(self.root, self.target, "demo")
        return sorted(p.relative_to(self.target).as_posix() for p in self.target.rglob("*") if p.is_file())

    def test_lists_every_module_and_drops_maps_metadata_and_bindings(self):
        self.build({"bundle/index.js": "", "bundle/index.js.map": "", "bundle/lib/a.wasm": "", "bundle/.vite/m.json": "",
                    "assets/index.html": "", "assets/app.js.map": ""})
        worker = ".cloudflare/output/v1/workers/default/"
        self.assertEqual(self.staged(), [
            ".cloudflare/output/v1/config.json", worker + "assets/index.html", worker + "bundle/index.js",
            worker + "bundle/lib/a.wasm", worker + "worker.config.json"])
        config = json.loads((self.target / worker / "worker.config.json").read_text())
        self.assertEqual(config, {"name": "demo", "manifest": {
            "type": "complete", "mainModule": "index.js",
            "modules": {"index.js": {"type": "esm"}, "lib/a.wasm": {"type": "wasm"}}}})

    def test_assets_are_optional_and_v0_is_supported(self):
        self.build({"bundle/index.js": ""}, version="v0")
        self.assertEqual(len(self.staged()), 3)

    def test_rejects_another_worker_module_type_or_output_version(self):
        for change in ({"name": "other"}, {"files": {"bundle/index.js": "", "bundle/a.txt": ""}}, {"version": "v2"}):
            with self.subTest(change), tempfile.TemporaryDirectory() as work:
                self.root, self.target = Path(work) / "source", Path(work) / "staged"
                self.build(change.pop("files", {"bundle/index.js": ""}), **change)
                with self.assertRaises(ValueError):
                    self.staged()


if __name__ == "__main__":
    unittest.main()
