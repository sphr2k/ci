"""Check the Worker package layout without building a Worker."""
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import worker_package


class Stage(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root, self.target = Path(temp.name) / "source", Path(temp.name) / "staged"

    def build(self, files, version="v1", name="demo", modules=None):
        output = self.root / f".cloudflare/output/{version}"
        worker = output / "workers/default"
        for path, data in files.items():
            (worker / path).parent.mkdir(parents=True, exist_ok=True)
            (worker / path).write_text(data)
        (output / "config.json").write_text("{}")
        (worker / "worker.config.json").write_text(json.dumps({
            "name": name, "env": {"TOKEN": {"type": "secret"}},
            "manifest": {"type": "complete" if modules else "partial", "mainModule": "index.js",
                         "modules": modules or {}}}))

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

    def test_takes_module_types_from_a_complete_manifest(self):
        modules = {"index.js": {"type": "esm"}, "python_modules/a.py": {"type": "data"}}
        self.build({"bundle/index.js": "", "bundle/python_modules/a.py": "", "bundle/index.js.map": ""},
                   modules={**modules, "index.js.map": {"type": "sourcemap"}})
        self.assertEqual(len(self.staged()), 4)
        config = self.target / ".cloudflare/output/v1/workers/default/worker.config.json"
        self.assertEqual(json.loads(config.read_text())["manifest"]["modules"], modules)

    def test_rejects_another_worker_module_type_or_output_version(self):
        for change in ({"name": "other"}, {"files": {"bundle/index.js": "", "bundle/a.txt": ""}}, {"version": "v2"}):
            with self.subTest(change), tempfile.TemporaryDirectory() as work:
                self.root, self.target = Path(work) / "source", Path(work) / "staged"
                self.build(change.pop("files", {"bundle/index.js": ""}), **change)
                with self.assertRaises(ValueError):
                    self.staged()


class Workers(unittest.TestCase):
    def names(self, *files):
        with patch.object(worker_package.subprocess, "check_output", return_value="".join(f"{file}\0" for file in files)):
            return worker_package.workers(Path("."), "owner/app")

    def test_names_follow_from_the_directories(self):
        self.assertEqual(self.names("cloudflare.config.ts"), {"app": "."})
        self.assertEqual(self.names("workers/a/cloudflare.config.ts", "workers/b/cloudflare.config.ts"),
                         {"a": "workers/a", "b": "workers/b"})
        for files in ((), ("x/a/cloudflare.config.ts", "y/a/cloudflare.config.ts")):
            with self.subTest(files), self.assertRaises(ValueError):
                self.names(*files)


if __name__ == "__main__":
    unittest.main()
