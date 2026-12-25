import datetime
import io
import json
from pathlib import Path
import stat
import tempfile
import unittest
from unittest.mock import patch
import urllib.error

import state_backup

NOW = datetime.datetime(2026, 1, 2, 3, 4, 5, tzinfo=datetime.timezone.utc)
ENV = {"AWS_ACCESS_KEY_ID": "id", "AWS_SECRET_ACCESS_KEY": "secret", "AWS_SESSION_TOKEN": "token"}


class StateBackupTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.copies = self.root / "state-backup"
        (self.root / ".terraform").mkdir()
        self.backend("demo/terraform.tfstate")

    def backend(self, key):
        (self.root / ".terraform/terraform.tfstate").write_text(json.dumps({"backend": {"type": "s3", "config": {
            "bucket": "states", "key": key, "endpoints": {"s3": "https://example.test"}}}}))

    def pull(self):
        raw = b'{"serial": 7, "lineage": "x", "encrypted_data": "y"}'
        with patch.object(state_backup.urllib.request, "urlopen", return_value=io.BytesIO(raw)) as send:
            state_backup.pull(self.root, "demo", self.copies, ENV)
        request = send.call_args.args[0]
        self.assertEqual((request.method, request.full_url), ("GET", "https://example.test/states/demo/terraform.tfstate"))
        self.assertIsNone(request.get_header("If-none-match"))
        return raw

    def test_refuses_a_state_outside_the_stack_directory(self):
        for key in ("prd/terraform.tfstate", "demo-2/terraform.tfstate", "_backup/demo/terraform.tfstate"):
            self.backend(key)
            with self.subTest(key=key), self.assertRaises(SystemExit):
                state_backup.target(self.root, "demo")

    def test_pull_copies_the_stored_bytes_and_keeps_them_private(self):
        raw = self.pull()
        copy, = self.copies.iterdir()
        self.assertRegex(copy.name, r"^\d{8}T\d{6}Z-7\.tfstate$")
        self.assertEqual(copy.read_bytes(), raw)
        self.assertEqual(stat.S_IMODE(copy.stat().st_mode), 0o600)

    def test_push_writes_a_new_object_below_the_backup_directory(self):
        self.pull()
        copy, = self.copies.iterdir()
        with patch.object(state_backup.urllib.request, "urlopen") as send:
            state_backup.push(self.root, "demo", self.copies, ENV)
        request = send.call_args.args[0]
        self.assertEqual(request.full_url, "https://example.test/states/_backup/demo/" + copy.name)
        self.assertEqual((request.method, request.get_header("If-none-match")), ("PUT", "*"))

    def test_push_reports_a_refused_write(self):
        self.pull()
        refused = urllib.error.HTTPError("https://example.test", 403, "", {}, None)
        with patch.object(state_backup.urllib.request, "urlopen", side_effect=refused) as send, \
                self.assertRaisesRegex(SystemExit, "HTTP 403"):
            state_backup.push(self.root, "demo", self.copies, ENV)
        self.assertEqual(send.call_count, 1)

    def test_push_accepts_its_own_object_after_a_lost_response(self):
        self.pull()
        exists = urllib.error.HTTPError("https://example.test", 412, "", {}, None)
        with patch.object(state_backup.time, "sleep"), \
                patch.object(state_backup.urllib.request, "urlopen", side_effect=[TimeoutError(), exists]) as send:
            state_backup.push(self.root, "demo", self.copies, ENV)
        self.assertEqual(send.call_count, 2)

    def test_signature_is_stable(self):
        request = state_backup.signed("PUT", "https://example.test", "/states/_backup/demo/a", ENV, NOW, b"{}")
        self.assertRegex(request.get_header("Authorization"),
                         r"^AWS4-HMAC-SHA256 Credential=id/20260102/auto/s3/aws4_request, "
                         r"SignedHeaders=host;if-none-match;x-amz-content-sha256;x-amz-date;x-amz-security-token, "
                         r"Signature=[0-9a-f]{64}$")


if __name__ == "__main__":
    unittest.main()
