import copy
import unittest

from source_reuse import matches


class SourceReuseTest(unittest.TestCase):
    def setUp(self):
        self.proof = {"schema": 1, "tree": "a" * 40, "directory": "src", "checker": "b" * 40,
                      "runner": "ubuntu24:20261201", "suites": ["analysis", "race"],
                      "commit": "c" * 40, "run": "123", "attempt": "1"}
        self.expected = {k: self.proof[k] for k in ("tree", "directory", "checker", "runner")}
        self.verified = [{"verificationResult": {"signature": {"certificate": {
            "runInvocationURI": "https://github.com/o/r/actions/runs/123/attempts/1"}}}}]

    def test_exact_inputs_and_authenticated_invocation(self):
        self.assertTrue(matches(self.proof, self.expected, self.verified, "o/r", 123, 1))

    def test_any_input_mismatch_forces_rerun(self):
        for key in self.expected:
            with self.subTest(key=key):
                changed = dict(self.expected, **{key: "different"})
                self.assertFalse(matches(self.proof, changed, self.verified, "o/r", 123, 1))

    def test_foreign_stale_or_missing_proof_forces_rerun(self):
        for evidence in ([], [{}], self.verified):
            with self.subTest(evidence=evidence):
                self.assertFalse(matches(self.proof, self.expected, evidence, "o/r", 123, 2))
        for key in ("tree", "checker", "commit", "run", "attempt", "suites"):
            proof = copy.deepcopy(self.proof)
            del proof[key]
            self.assertFalse(matches(proof, self.expected, self.verified, "o/r", 123, 1))


if __name__ == "__main__":
    unittest.main()

class DiscoveryTest(unittest.TestCase):
    def test_signed_matching_run_is_selected_and_verifier_failure_reruns(self):
        import io
        import json
        import os
        import subprocess
        import zipfile
        from unittest.mock import patch
        import source_reuse

        proof = {"schema": 1, "tree": "a" * 40, "directory": "src", "checker": "b" * 40,
                 "runner": "ubuntu24:1", "suites": ["analysis", "race"], "commit": "c" * 40,
                 "run": "123", "attempt": "1"}
        signed = [{"verificationResult": {"signature": {"certificate": {
            "runInvocationURI": "https://github.com/o/r/actions/runs/123/attempts/1"}}}}]
        zip_data = io.BytesIO()
        with zipfile.ZipFile(zip_data, "w") as archive:
            archive.writestr("source-proof.json", json.dumps(proof))
        def command(args, **kwargs):
            target = args[-1]
            if args[1].endswith("registry_verify.py"):
                self.assertNotIn("--legacy-receipt", args)
                for flag, value in (("--run", "123"), ("--attempt", "1"), ("--source", "c"*40),
                                    ("--ref", "refs/pull/1/merge"), ("--revision", "b"*40)):
                    self.assertEqual(args[args.index(flag)+1], value)
                return json.dumps(signed).encode()
            if target.endswith("/pulls?per_page=100"):
                return json.dumps([{"number": 1, "merged_at": "date", "merge_commit_sha": "d" * 40,
                                    "head": {"sha": "e" * 40}}]).encode()
            if "actions/runs?" in target:
                return json.dumps({"workflow_runs": [{"id": 123, "run_attempt": 1, "status": "completed",
                    "conclusion": "success", "pull_requests": [{"number": 1}]}]}).encode()
            if target.endswith("/artifacts?per_page=100"):
                return json.dumps({"artifacts": [{"name": "go-source-proof-1", "id": 55,
                    "expired": False, "size_in_bytes": len(zip_data.getvalue())}]}).encode()
            if target.endswith("/artifacts/55/zip"):
                return zip_data.getvalue()
            raise AssertionError(args)
        env = {"GITHUB_REPOSITORY": "o/r", "GITHUB_SHA": "d" * 40, "SOURCE_TREE": "a" * 40,
               "DIRECTORY": "src", "SHARED_REVISION": "b" * 40, "RUNNER_IMAGE": "ubuntu24:1"}
        with patch.dict(os.environ, env), patch("subprocess.check_output", side_effect=command):
            self.assertTrue(source_reuse.main())
        def failure(args, **kwargs):
            if args[1].endswith("registry_verify.py"):
                raise subprocess.CalledProcessError(1, args)
            return command(args, **kwargs)
        with patch.dict(os.environ, env), patch("subprocess.check_output", side_effect=failure):
            self.assertFalse(source_reuse.main())
