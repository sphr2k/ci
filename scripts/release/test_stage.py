"""Simulate registry and signer boundaries only. Never issue real credentials."""
import json
from pathlib import Path
import os
import subprocess
import unittest
from unittest.mock import patch

import continuous
import finalize
import oci_record
from test_continuous import fixture, REPO, IMAGE, PIN, RECORD, SOURCE, invocation


class RecordStaging(unittest.TestCase):
    def setUp(self):
        self.workflow = "sphr2k/ci/.github/workflows/qualify.yml"
        self.record, self.policy = fixture()
        self.record["qualification"] = invocation(self.workflow, 100)
        self.policy["qualifiers"] = {self.workflow: [PIN]}
        self.predicate = continuous.test_predicate(REPO, SOURCE, self.record["qualification"],
                                                   continuous.release_tests(self.record))
        self.addCleanup(patch.stopall)
        patch.dict(os.environ, QUALIFIER_WORKFLOW=self.workflow, QUALIFIER_SHA=PIN,
                   RUNNER_ENVIRONMENT="github-hosted", GITHUB_EVENT_NAME="push").start()
        self.resolve = patch.object(oci_record, "resolve", return_value=RECORD).start()
        self.payload = patch.object(oci_record, "payload", return_value=finalize.record_text(self.record).encode()).start()
        self.verify = patch.object(continuous, "verified_record", return_value=self.record).start()
        self.run = patch.object(finalize, "command", side_effect=self.command).start()

    def command(self, *args, **kwargs):
        if args[0] == "oras":
            self.assertEqual(args, ("oras", "cp", "--from-oci-layout", "layout:record", IMAGE + ":record-" + RECORD[7:]))
        else:
            self.assertTrue(args[0].endswith("/registry/publish.sh"))
            self.assertEqual(args[1:-1], (IMAGE, RECORD, self.workflow, PIN, continuous.TEST_RESULT))
            self.assertEqual(json.loads(Path(args[-1]).read_text()), self.predicate)

    def stage(self):
        return continuous.stage(REPO, self.record, self.policy, "layout", RECORD, self.predicate)

    def test_digest_stage_only(self):
        self.resolve.side_effect = [None, RECORD]
        self.assertEqual(self.stage(), {"digest": RECORD})
        self.assertEqual(self.run.call_count, 2)
        self.verify.assert_called_once_with(REPO, RECORD, self.policy, SOURCE)

    def test_upload_retries_a_registry_error(self):
        self.resolve.side_effect = [None, RECORD]
        failed = subprocess.CalledProcessError(1, "oras")
        self.run.side_effect = [failed, failed, None, None]
        with patch.object(finalize.time, "sleep"):
            self.assertEqual(self.stage(), {"digest": RECORD})
        self.assertEqual([call.args[0] for call in self.run.call_args_list[:3]], ["oras"] * 3)

    def test_upload_gives_up(self):
        self.resolve.side_effect = [None]
        self.run.side_effect = subprocess.CalledProcessError(1, "oras")
        with patch.object(finalize.time, "sleep"), self.assertRaises(subprocess.CalledProcessError):
            self.stage()
        self.assertEqual(self.run.call_count, 4)

    def test_existing_stage(self):
        self.stage()
        self.assertEqual(self.run.call_count, 1)
        self.assertNotEqual(self.run.call_args.args[0], "oras")

    def test_deny(self):
        for key in ("QUALIFIER_WORKFLOW", "QUALIFIER_SHA", "RUNNER_ENVIRONMENT", "GITHUB_EVENT_NAME"):
            with patch.dict(os.environ, {key: "wrong"}), self.assertRaises(ValueError):
                self.stage()
        self.resolve.assert_not_called()
        self.resolve.return_value = "sha256:" + "0" * 64
        with self.assertRaises(ValueError):
            self.stage()
        self.resolve.return_value = RECORD
        self.payload.return_value = b"{}"
        with self.assertRaises(ValueError):
            self.stage()
        self.run.assert_not_called()

    def test_no_unverified_result(self):
        self.verify.return_value = {}
        with self.assertRaises(ValueError):
            self.stage()

