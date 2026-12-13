import hashlib
import json
import subprocess
import unittest
from unittest.mock import patch

from oci_bundles import ATTEMPTS, BUDGET, BUNDLE_TYPE, DELAY, bundles, fetch, oras


IMAGE = "ghcr.io/example/demo"
SUBJECT = "sha256:" + "a" * 64


def sha256(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


class OCIBundlesTest(unittest.TestCase):
    def registry(self, *, signed_subject=SUBJECT, layer_valid=True, referrer_present=True):
        layer = json.dumps({"mediaType": BUNDLE_TYPE}).encode()
        layer_digest = sha256(layer)
        manifest = json.dumps({
            "artifactType": BUNDLE_TYPE, "subject": {"digest": signed_subject},
            "layers": [{"mediaType": BUNDLE_TYPE, "digest": layer_digest}],
        }).encode()
        referrer_digest = sha256(manifest)
        referrers = [{"digest": referrer_digest}] if referrer_present else []
        return {
            ("discover", f"{IMAGE}@{SUBJECT}"): json.dumps({"digest": SUBJECT, "referrers": referrers}).encode(),
            ("manifest", f"{IMAGE}@{referrer_digest}"): manifest,
            ("blob", f"{IMAGE}@{layer_digest}"): layer if layer_valid else b"{}",
        }

    def fetch(self, registry):
        with patch("oci_bundles.oras", side_effect=lambda *args: registry[(args[0], args[-1])]):
            return bundles(IMAGE, SUBJECT)

    def result(self, code, stderr=b"", stdout=b""):
        return subprocess.CompletedProcess(("oras",), code, stdout, stderr)

    def test_stalled_discovery_fails_closed(self):
        with patch("oci_bundles.subprocess.run", side_effect=subprocess.TimeoutExpired("oras", 90)) as run:
            with self.assertRaisesRegex(ValueError, "OCI discover timed out"):
                bundles(IMAGE, SUBJECT)
            self.assertLessEqual(run.call_args_list[0].kwargs["timeout"], 90)
            self.assertEqual(run.call_count, ATTEMPTS)

    def test_transport_errors_are_retried(self):
        for stderr in (
            b'Error: Get "https://registry.example/v2/": dial tcp 192.0.2.1:443: connect: connection refused',
            b"Error: read tcp 192.0.2.2:1->192.0.2.1:443: read: connection reset by peer",
            b"Error: dial tcp 192.0.2.1:443: i/o timeout",
            b"Error: net/http: TLS handshake timeout",
            b"Error: response status code 503: Service Unavailable",
        ):
            with self.subTest(stderr=stderr), patch("oci_bundles.time.sleep") as sleep, \
                    patch("oci_bundles.subprocess.run",
                          side_effect=[self.result(1, stderr), self.result(0, stdout=b"data")]) as run:
                self.assertEqual(oras("manifest", "fetch", IMAGE), b"data")
                self.assertEqual(run.call_count, 2)
                sleep.assert_called_once_with(DELAY)

    def test_persistent_transport_error_fails_after_few_attempts(self):
        with patch("oci_bundles.time.sleep"), patch(
                "oci_bundles.subprocess.run", return_value=self.result(1, b"connect: connection refused")) as run:
            with self.assertRaises(subprocess.CalledProcessError):
                oras("manifest", "fetch", IMAGE)
            self.assertEqual(run.call_count, ATTEMPTS)

    def test_retries_stop_at_the_time_budget(self):
        with patch("oci_bundles.time.sleep"), patch("oci_bundles.time.monotonic", side_effect=[0, 0, BUDGET]), patch(
                "oci_bundles.subprocess.run", return_value=self.result(1, b"connect: connection refused")) as run:
            with self.assertRaises(subprocess.CalledProcessError):
                oras("manifest", "fetch", IMAGE)
            run.assert_called_once()

    def test_failed_checks_are_not_retried(self):
        for stderr in (
            b"Error: response status code 404: manifest unknown",
            b"Error: response status code 401: unauthorized",
            b"Error: mismatch digest: sha256:" + b"a" * 64,
        ):
            with self.subTest(stderr=stderr), patch("oci_bundles.time.sleep") as sleep, patch(
                    "oci_bundles.subprocess.run", return_value=self.result(1, stderr)) as run:
                with self.assertRaises(subprocess.CalledProcessError):
                    oras("manifest", "fetch", IMAGE)
                run.assert_called_once()
                sleep.assert_not_called()

    def test_content_digest_mismatch_is_not_retried(self):
        with patch("oci_bundles.subprocess.run", return_value=self.result(0, stdout=b"replaced")) as run:
            with self.assertRaisesRegex(ValueError, "content digest mismatch"):
                fetch(IMAGE, SUBJECT, "manifest", "fetch")
            run.assert_called_once()

    def test_reads_content_bound_to_the_exact_subject(self):
        self.assertEqual(self.fetch(self.registry()), [{"mediaType": BUNDLE_TYPE}])

    def test_rejects_missing_unrelated_and_replaced_evidence(self):
        for state, error in (
            ({"referrer_present": False}, "no Sigstore bundles"),
            ({"signed_subject": "sha256:" + "b" * 64}, "expected OCI subject"),
            ({"layer_valid": False}, "content digest mismatch"),
        ):
            with self.subTest(state=state), self.assertRaisesRegex(ValueError, error):
                self.fetch(self.registry(**state))
