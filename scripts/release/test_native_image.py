"""Validate immutable native OCI image bytes before accepting their evidence."""
import json
import unittest
from unittest.mock import patch

import native_image


def encoded(value):
    return json.dumps(value, separators=(",", ":")).encode()


def descriptor(data, media):
    return {"mediaType": media, "digest": native_image.digest(data), "size": len(data)}


class NativeImageTests(unittest.TestCase):
    def setUp(self):
        self.config = encoded({"os": "linux", "architecture": "amd64"})
        self.layer = b"layer bytes"
        self.manifest = encoded({"schemaVersion": 2, "mediaType": native_image.MANIFEST,
                                 "config": descriptor(self.config, native_image.CONFIG),
                                 "layers": [descriptor(self.layer, native_image.LAYER)]})
        child = descriptor(self.manifest, native_image.MANIFEST)
        child["platform"] = {"os": "linux", "architecture": "amd64"}
        self.index = encoded({"schemaVersion": 2, "mediaType": native_image.INDEX, "manifests": [child]})
        self.blobs = {native_image.digest(data): data for data in
                      (self.index, self.manifest, self.config, self.layer)}
        self.fetch = patch.object(native_image, "fetch", side_effect=lambda image, digest, kind: self.blobs[digest])
        self.fetch.start()
        self.addCleanup(self.fetch.stop)

    def test_single_manifest_and_index_bind_exact_runtime(self):
        expected = {"linux/amd64": native_image.digest(self.manifest)}
        for root in (self.index, self.manifest):
            result = native_image.verify("ghcr.io/a/b", native_image.digest(root), expected)
            self.assertEqual(result, expected)

    def test_rejects_record_media_type_different_from_root(self):
        expected = {"linux/amd64": native_image.digest(self.manifest)}
        with self.assertRaises(ValueError):
            native_image.verify("ghcr.io/a/b", native_image.digest(self.index), expected,
                                native_image.MANIFEST)

    def test_rejects_changed_or_missing_blobs_and_wrong_platform(self):
        expected = {"linux/amd64": native_image.digest(self.manifest)}
        self.blobs[native_image.digest(self.layer)] = b"tampered"
        with self.assertRaises(ValueError):
            native_image.verify("ghcr.io/a/b", native_image.digest(self.index), expected)
        self.blobs[native_image.digest(self.layer)] = self.layer
        with self.assertRaises(ValueError):
            native_image.verify("ghcr.io/a/b", native_image.digest(self.index), {"linux/arm64": native_image.digest(self.manifest)})

    def test_rejects_extra_platform_and_unbound_child(self):
        idx = json.loads(self.index)
        idx["manifests"].append(dict(idx["manifests"][0]))
        bad = encoded(idx)
        self.blobs[native_image.digest(bad)] = bad
        with self.assertRaises(ValueError):
            native_image.verify("ghcr.io/a/b", native_image.digest(bad), {"linux/amd64": native_image.digest(self.manifest)})
        with self.assertRaises(ValueError):
            native_image.verify("ghcr.io/a/b", native_image.digest(self.index), {"linux/amd64": "sha256:" + "0" * 64})

    def test_rejects_non_object_platform_and_layer(self):
        idx = json.loads(self.index)
        idx["manifests"][0]["platform"] = None
        bad = encoded(idx)
        self.blobs[native_image.digest(bad)] = bad
        with self.assertRaises(ValueError):
            native_image.verify("ghcr.io/a/b", native_image.digest(bad), {"linux/amd64": native_image.digest(self.manifest)})

    def test_rejects_duplicate_config_keys(self):
        config = b'{"os":"linux","os":"linux","architecture":"amd64"}'
        manifest = json.loads(self.manifest)
        manifest["config"] = descriptor(config, native_image.CONFIG)
        raw = encoded(manifest)
        self.blobs.update({native_image.digest(config): config, native_image.digest(raw): raw})
        with self.assertRaises(ValueError):
            native_image.verify("ghcr.io/a/b", native_image.digest(raw), {"linux/amd64": native_image.digest(raw)})

    def test_rejects_artifact_manifest_instead_of_runtime_image(self):
        manifest = json.loads(self.manifest)
        manifest["artifactType"] = "application/vnd.example.payload"
        raw = encoded(manifest)
        self.blobs[native_image.digest(raw)] = raw
        with self.assertRaises(ValueError):
            native_image.verify("ghcr.io/a/b", native_image.digest(raw), {"linux/amd64": native_image.digest(raw)})

    def test_rejects_descriptor_size_mismatch(self):
        manifest = json.loads(self.manifest)
        manifest["layers"][0]["size"] += 1
        raw = encoded(manifest)
        self.blobs[native_image.digest(raw)] = raw
        with self.assertRaises(ValueError):
            native_image.verify("ghcr.io/a/b", native_image.digest(raw), {"linux/amd64": native_image.digest(raw)})
