import hashlib
import json
import subprocess
import unittest
from unittest.mock import patch

from oci_bundles import BUNDLE_TYPE, bundles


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

    def test_stalled_discovery_fails_closed(self):
        with patch("oci_bundles.subprocess.check_output", side_effect=subprocess.TimeoutExpired("oras", 90)) as run:
            with self.assertRaisesRegex(ValueError, "OCI discover timed out"):
                bundles(IMAGE, SUBJECT)
            self.assertEqual(run.call_args.kwargs["timeout"], 90)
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
