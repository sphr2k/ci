import json
import unittest
from unittest.mock import patch

import image_build
import native_image
from test_continuous import PIN, REPO, SOURCE, invocation


class ImageBuildTests(unittest.TestCase):
    def test_published_bake_output_must_match_reviewed_repository(self):
        self.assertEqual(image_build.WORKFLOW, "sphr2k/ci/.github/workflows/docker-oci.yml")
        with self.assertRaisesRegex(ValueError, "published image differs"):
            image_build.candidate(REPO, SOURCE, self.signer, "resolver", self.spec, self.digest,
                                  "ghcr.io/other/image")

    def setUp(self):
        self.signer = invocation(image_build.WORKFLOW, 100)
        self.spec = {
            "kind": "image", "repository": f"ghcr.io/{REPO}/resolver",
            "builders": {image_build.WORKFLOW: [PIN]}, "reuseTests": [],
            "platforms": ["linux/amd64"], "buildTests": ["smoke-linux-amd64"],
            "qualificationTests": ["image-inventory"],
        }
        self.manifest = json.dumps({"schemaVersion": 2, "mediaType": native_image.MANIFEST}).encode()
        self.digest = native_image.digest(self.manifest)

    def test_candidate_binds_exact_registry_manifest_and_original_invocation(self):
        with patch.object(native_image, "fetch", return_value=self.manifest), \
             patch.object(native_image, "verify", return_value={"linux/amd64": self.digest}) as verify:
            artifact = image_build.candidate(REPO, SOURCE, self.signer, "resolver", self.spec, self.digest)
        verify.assert_called_once_with(self.spec["repository"], self.digest,
                                       {"linux/amd64": self.digest}, native_image.MANIFEST)
        self.assertEqual(artifact["build"], {"sourceRevision": SOURCE, "transport": "ghcr-v1", "signer": self.signer})
        self.assertEqual(artifact["digest"], self.digest)

    def test_rejects_untrusted_builder_and_misleading_manifest(self):
        with patch.object(native_image, "fetch", return_value=self.manifest), \
             patch.object(native_image, "verify", return_value={"linux/amd64": self.digest}):
            with self.assertRaises(ValueError):
                image_build.candidate(REPO, SOURCE, dict(self.signer, revision="f" * 40), "resolver", self.spec, self.digest)
            with self.assertRaises(ValueError):
                image_build.candidate(REPO, SOURCE, self.signer, "resolver", self.spec, "sha256:" + "0" * 64)

    def test_index_must_have_exactly_one_bound_amd64_runtime(self):
        child = "sha256:" + "1" * 64
        index = {"schemaVersion": 2, "mediaType": native_image.INDEX,
                 "manifests": [{"digest": child, "platform": {"os": "linux", "architecture": "amd64"}}]}
        raw = json.dumps(index).encode()
        with patch.object(native_image, "fetch", return_value=raw), \
             patch.object(native_image, "verify", return_value={"linux/amd64": child}):
            artifact = image_build.candidate(REPO, SOURCE, self.signer, "resolver", self.spec, native_image.digest(raw))
            self.assertEqual(artifact["platforms"], {"linux/amd64": child})
            index["manifests"].append(index["manifests"][0])
            raw = json.dumps(index).encode()
            with patch.object(native_image, "fetch", return_value=raw), self.assertRaises(ValueError):
                image_build.candidate(REPO, SOURCE, self.signer, "resolver", self.spec, native_image.digest(raw))
