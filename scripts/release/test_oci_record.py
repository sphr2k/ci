"""Exercise the digest-bound record reader without a registry."""

import json
import subprocess
import unittest
from unittest.mock import patch

import oci_record
from test_finalize import REPO, SHARED, SOURCE, VERSION


class OCIReleaseRecordTest(unittest.TestCase):
    def test_hashes_manifest_and_layer_before_accepting_payload(self):
        data = b'{"version":"v1.2.3"}'
        layer_digest = oci_record.digest_of(data)
        manifest = json.dumps({
            "schemaVersion": 2, "mediaType": oci_record.MANIFEST_TYPE,
            "artifactType": oci_record.ARTIFACT_TYPE,
            "layers": [{"mediaType": "application/json", "digest": layer_digest, "size": len(data),
                        "annotations": {"org.opencontainers.image.title": "release.json"}}],
        }).encode()
        digest = oci_record.digest_of(manifest)
        image = oci_record.repository(REPO)
        with patch.object(oci_record.oci_bundles, "oras", side_effect=[manifest, data]) as fetch:
            self.assertEqual(oci_record.payload(image, digest), data)
            self.assertEqual(fetch.call_args_list[0].args[-1], f"{image}@{digest}")
            self.assertEqual(fetch.call_args_list[1].args[-1], f"{image}@{layer_digest}")
        with patch.object(oci_record.oci_bundles, "oras", side_effect=[manifest, b"other"]):
            with self.assertRaisesRegex(ValueError, "layer digest mismatch"):
                oci_record.payload(image, digest)
        with patch.object(oci_record.oci_bundles, "oras", return_value=b"other"):
            with self.assertRaisesRegex(ValueError, "manifest digest mismatch"):
                oci_record.payload(image, digest)

    def test_signature_is_bound_to_source_and_reviewed_signer(self):
        record = json.dumps({"version": VERSION, "sourceRevision": SOURCE,
                             "sourceRef": "refs/heads/main", "recordSigner": SHARED}).encode()
        with (
            patch.object(oci_record, "resolve", return_value="sha256:" + "a" * 64),
            patch.object(oci_record, "payload", return_value=record),
            patch.object(oci_record, "signature") as signature,
        ):
            with self.assertRaisesRegex(ValueError, "untrusted"):
                oci_record.read(REPO, VERSION, SOURCE, {"f" * 40})
            with self.assertRaisesRegex(ValueError, "identity mismatch"):
                oci_record.read(REPO, VERSION, "f" * 40, {SHARED})
            signature.assert_not_called()
            self.assertEqual(oci_record.read(REPO, VERSION, SOURCE, {SHARED}), record)
            self.assertEqual(signature.call_args.args[-3:], (REPO, SOURCE, SHARED))

    def test_product_records_cannot_stand_in_for_each_other(self):
        record = json.dumps({"product": "platform", "version": VERSION, "sourceRevision": SOURCE,
                             "sourceRef": "refs/heads/main", "recordSigner": SHARED}).encode()
        with (
            patch.object(oci_record, "resolve", return_value="sha256:" + "a" * 64) as resolve,
            patch.object(oci_record, "payload", return_value=record),
            patch.object(oci_record, "signature"),
        ):
            self.assertEqual(oci_record.read(REPO, f"platform/{VERSION}", SOURCE, {SHARED}), record)
            self.assertEqual(resolve.call_args.args[1], f"platform-{VERSION}")
            for tag in (VERSION, f"forge/{VERSION}"):
                with self.assertRaisesRegex(ValueError, "identity mismatch"):
                    oci_record.read(REPO, tag, SOURCE, {SHARED})

    def test_only_exact_registry_not_found_allows_legacy_lookup(self):
        image = oci_record.repository(REPO)
        prefix = f"Error response from registry: failed to resolve digest: {image}:{VERSION}: "
        with patch.object(subprocess, "run", return_value=subprocess.CompletedProcess([], 1, b"", (prefix + "not found\n").encode())):
            self.assertIsNone(oci_record.resolve(image, VERSION))
        with patch.object(subprocess, "run", return_value=subprocess.CompletedProcess([], 1, b"", (prefix + "forbidden\n").encode())):
            with self.assertRaisesRegex(RuntimeError, "forbidden"):
                oci_record.resolve(image, VERSION)

    def test_resolve_retries_a_transport_error(self):
        image = oci_record.repository(REPO)
        digest = "sha256:" + "a" * 64
        with patch.object(oci_record.oci_bundles.time, "sleep"), patch.object(subprocess, "run", side_effect=[
                subprocess.CompletedProcess([], 1, b"", b"Error: connect: connection refused"),
                subprocess.CompletedProcess([], 0, digest.encode() + b"\n", b"")]) as run:
            self.assertEqual(oci_record.resolve(image, VERSION), digest)
            self.assertEqual(run.call_count, 2)

    def test_registry_transport_never_retries_with_a_legacy_signature(self):
        record = {"version": VERSION, "sourceRevision": SOURCE, "sourceRef": "refs/heads/main",
                  "recordSigner": SHARED, "evidence": {"transport": "ghcr-v1", "runId": "123", "runAttempt": "1"}}
        with (
            patch.object(oci_record, "resolve", return_value="sha256:" + "a" * 64),
            patch.object(oci_record, "payload", side_effect=lambda *a: json.dumps(record).encode()),
            patch.object(oci_record, "signature") as legacy,
            patch("finalize.command", side_effect=subprocess.CalledProcessError(1, "gh")) as verify,
        ):
            with self.assertRaises(subprocess.CalledProcessError):
                oci_record.read(REPO, VERSION, SOURCE, {SHARED})
            self.assertIn(oci_record.SIGNER, verify.call_args.args)
            record["evidence"]["transport"] = "unknown"
            with self.assertRaisesRegex(ValueError, "unsupported evidence"):
                oci_record.read(REPO, VERSION, SOURCE, {SHARED})
            legacy.assert_not_called()
