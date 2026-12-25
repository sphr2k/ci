import io
import json
from pathlib import Path
import tarfile
import tempfile
import unittest

import wrap_image_archive as wrapper


class WrapImageArchiveTests(unittest.TestCase):
    def archive(self, path, platform, **descriptor):
        index = {"schemaVersion": 2, "mediaType": wrapper.INDEX, "manifests": [{
            "mediaType": wrapper.MANIFEST, "digest": "sha256:" + "1" * 64,
            "size": 1, "platform": platform, **descriptor}]}
        with tarfile.open(path, "w") as archive:
            data = json.dumps(index).encode()
            entry = tarfile.TarInfo("index.json")
            entry.size = len(data)
            archive.addfile(entry, io.BytesIO(data))
        return data

    def test_wrap_binds_unchanged_original_index(self):
        with tempfile.TemporaryDirectory() as work:
            path = str(Path(work) / "image.tar")
            original = self.archive(path, {"os": "linux", "architecture": "amd64"})
            wrapper.wrap(path)
            with tarfile.open(path) as archive:
                outer = json.load(archive.extractfile("index.json"))
                descriptor = outer["manifests"][0]
                self.assertEqual(descriptor["mediaType"], wrapper.INDEX)
                self.assertEqual(archive.extractfile("blobs/sha256/" + descriptor["digest"][7:]).read(), original)
                self.assertEqual(descriptor["size"], len(original))

    def test_build_time_does_not_change_the_digest(self):
        digests = set()
        with tempfile.TemporaryDirectory() as work:
            for second in range(2):
                path = str(Path(work) / f"{second}.tar")
                self.archive(path, {"os": "linux", "architecture": "amd64"}, annotations={
                    "org.opencontainers.image.created": f"2026-01-01T00:00:0{second}Z"})
                wrapper.wrap(path)
                with tarfile.open(path) as archive:
                    digests.add(json.load(archive.extractfile("index.json"))["manifests"][0]["digest"])
        self.assertEqual(len(digests), 1)

    def test_wrong_platform_preserves_archive(self):
        with tempfile.TemporaryDirectory() as work:
            path = str(Path(work) / "image.tar")
            self.archive(path, {"os": "linux", "architecture": "arm64"})
            before = Path(path).read_bytes()
            with self.assertRaises(ValueError):
                wrapper.wrap(path)
            self.assertEqual(Path(path).read_bytes(), before)
