"""Exercise the package input validator against local layouts only."""

import json
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

from finalize import INDEX_TYPE
from oci_record import MANIFEST_TYPE, digest_of
import package_layout as layout


TYPE = "application/vnd.example.package.v1"
LAYER = "application/vnd.example.payload.v1"
SPDX = {
    "spdxVersion": "SPDX-2.3", "name": "fixture", "packages": [
        {"versionInfo": "1.0.0", "externalRefs": [
            {"referenceType": "purl", "referenceLocator": "pkg:npm/example@1.0.0"},
        ]},
    ],
}


def write(path, value):
    path.write_text(json.dumps(value, indent=2), encoding="utf-8")


class Fixture:
    def __init__(self, path):
        self.root = path
        self.layout = path / "layout"
        self.blobs = self.layout / "blobs/sha256"
        self.blobs.mkdir(parents=True)
        (path / "spdx").mkdir()
        write(self.layout / "oci-layout", {"imageLayoutVersion": "1.0.0"})
        self.config = self.blob(b"{}", layout.EMPTY_CONFIG, data="e30=")
        self.payload = self.blob(b"one payload", LAYER, annotations={layout.TITLE: "payload.bin"})
        self.manifest = {"schemaVersion": 2, "mediaType": MANIFEST_TYPE, "artifactType": TYPE,
                         "config": self.config, "layers": [self.payload]}
        self.index = {"schemaVersion": 2, "mediaType": INDEX_TYPE, "manifests": []}
        self.policy = {"components": {"demo": {"kind": "oci", "artifactType": TYPE}}}
        self.record = {"artifacts": {"demo": {"mediaType": MANIFEST_TYPE}}}
        write(path / "spdx/demo.spdx.json", SPDX)
        self.finish()

    def blob(self, content, media, **extra):
        digest = digest_of(content)
        (self.blobs / digest[7:]).write_bytes(content)
        return {"mediaType": media, "digest": digest, "size": len(content), **extra}

    def finish(self):
        for previous in self.index["manifests"]:
            (self.blobs / previous["digest"][7:]).unlink()
        descriptor = self.blob(json.dumps(self.manifest).encode(), MANIFEST_TYPE, artifactType=TYPE,
                               annotations={layout.REF_NAME: "demo"})
        self.index["manifests"] = [descriptor]
        self.record["artifacts"]["demo"]["digest"] = descriptor["digest"]
        write(self.layout / "index.json", self.index)
        write(self.root / "record.json", self.record)

    def validate(self):
        return layout.validate(self.root, self.record, self.policy)


class PackageLayoutTests(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.fixture = Fixture(Path(work.name))

    def test_canonical_inventory_and_empty_config(self):
        expected = json.dumps(SPDX, sort_keys=True, separators=(",", ":")).encode()
        self.assertEqual(self.fixture.validate(), {"demo": expected})
        del self.fixture.config["data"]
        self.fixture.finish()
        self.assertEqual(self.fixture.validate(), {"demo": expected})

    def test_same_size_payload_tamper(self):
        path = self.fixture.blobs / self.fixture.payload["digest"][7:]
        path.write_bytes(b"new payload")
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            self.fixture.validate()
        path.write_bytes(b"other size")
        with self.assertRaisesRegex(ValueError, "size mismatch"):
            self.fixture.validate()

    def test_missing_config_blob_even_when_inlined(self):
        (self.fixture.blobs / self.fixture.config["digest"][7:]).unlink()
        with self.assertRaisesRegex(ValueError, "missing OCI blob"):
            self.fixture.validate()

    def test_rejects_bad_fields_even_with_matching_manifest_digest(self):
        mutations = (
            ("inline layer", self.fixture.payload, "data", "e30=", "descriptor fields"),
            ("external layer", self.fixture.payload, "urls", ["https://example.invalid/blob"], "descriptor fields"),
            ("nested index", self.fixture.payload, "mediaType", INDEX_TYPE, "layer media type"),
            ("unsafe title", self.fixture.payload["annotations"], layout.TITLE, "../payload.bin", "unsafe OCI layer title"),
            ("unexpected config data", self.fixture.config, "data", "W10=", "empty OCI config"),
        )
        for name, value, key, new, error in mutations:
            with self.subTest(name):
                original = value.copy()
                value[key] = new
                self.fixture.finish()
                with self.assertRaisesRegex(ValueError, error):
                    self.fixture.validate()
                value.clear()
                value.update(original)
                self.fixture.finish()

    def test_index_name_must_match_component(self):
        self.fixture.index["manifests"][0]["annotations"][layout.REF_NAME] = "../demo"
        write(self.fixture.layout / "index.json", self.fixture.index)
        with self.assertRaisesRegex(ValueError, "unexpected or duplicate OCI component"):
            self.fixture.validate()

    def test_rejects_non_metadata_annotation_and_changed_record(self):
        annotation = self.fixture.index["manifests"][0]["annotations"]
        annotation[layout.CREATED] = "https://example.invalid/timestamp"
        write(self.fixture.layout / "index.json", self.fixture.index)
        with self.assertRaisesRegex(ValueError, "creation timestamp"):
            self.fixture.validate()
        write(self.fixture.root / "record.json", {"artifacts": {}})
        with self.assertRaisesRegex(ValueError, "record changed"):
            self.fixture.validate()

    def test_rejects_extra_files_and_blobs(self):
        extra = self.fixture.root / "unexpected.txt"
        extra.touch()
        with self.assertRaisesRegex(ValueError, "unexpected files"):
            self.fixture.validate()
        extra.unlink()
        self.fixture.blob(b"unreferenced", LAYER)
        with self.assertRaisesRegex(ValueError, "unreferenced OCI blob"):
            self.fixture.validate()

    def test_rejects_links(self):
        path = self.fixture.root / "spdx/demo.spdx.json"
        target = self.fixture.root / "record.json"
        path.unlink()
        path.symlink_to(target)
        with self.assertRaisesRegex(ValueError, "regular input file"):
            self.fixture.validate()
        path.unlink()
        path.hardlink_to(target)
        with self.assertRaisesRegex(ValueError, "regular input file"):
            self.fixture.validate()

    def test_rejects_invalid_spdx_and_duplicate_keys(self):
        path = self.fixture.root / "spdx/demo.spdx.json"
        write(path, {**SPDX, "packages": [{"versionInfo": "1.0.0", "externalRefs": [
            {"referenceType": "purl", "referenceLocator": "pkg:npm/example"},
        ]}]})
        with self.assertRaisesRegex(ValueError, "missing versioned package inventory"):
            self.fixture.validate()
        path.write_text('{"spdxVersion":"SPDX-2.3","spdxVersion":"SPDX-2.3"}')
        with self.assertRaisesRegex(ValueError, "duplicate JSON key"):
            self.fixture.validate()

    @unittest.skipUnless(shutil.which("oras"), "requires ORAS")
    def test_real_oras_multi_component_layout(self):
        with tempfile.TemporaryDirectory() as work:
            directory = Path(work)
            root = directory / "input"
            (root / "spdx").mkdir(parents=True)
            record = {"artifacts": {}}
            policy = {"components": {}}
            for name in ("demo", "peer"):
                (directory / "payload.bin").write_bytes(name.encode())
                subprocess.run(["oras", "push", "--oci-layout", "--artifact-type", TYPE,
                                "--export-manifest", "manifest.json", f"{root / 'layout'}:{name}", f"payload.bin:{LAYER}"],
                               cwd=directory, check=True, stdout=subprocess.DEVNULL)
                record["artifacts"][name] = {"mediaType": MANIFEST_TYPE,
                                            "digest": digest_of((directory / "manifest.json").read_bytes())}
                policy["components"][name] = {"kind": "oci", "artifactType": TYPE}
                write(root / "spdx" / f"{name}.spdx.json", SPDX)
            # ORAS creates a scratch ingest directory while writing a layout.
            # The packaged artifact only carries finalized OCI objects.
            ingest = root / "layout/ingest"
            if ingest.exists():
                ingest.rmdir()
            write(root / "record.json", record)
            self.assertEqual(set(layout.validate(root, record, policy)), {"demo", "peer"})
            digest = record["artifacts"]["demo"]["digest"]
            subprocess.run(["oras", "cp", "--from-oci-layout", "--to-oci-layout",
                            f"{root / 'layout'}@{digest}", "copied:demo"],
                           cwd=directory, check=True, stdout=subprocess.DEVNULL)
            resolved = subprocess.check_output(["oras", "resolve", "--oci-layout", "copied:demo"], cwd=directory)
            self.assertEqual(resolved.decode().strip(), digest)
