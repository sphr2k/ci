from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
from types import SimpleNamespace
import subprocess
import tempfile
import threading
import time
import unittest
from unittest.mock import patch

import registry_verify as rv


class RegistryVerifyTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.path = self.root / "archive.tar.gz"
        self.path.write_bytes(b"fixture")
        self.repo = "example/product"
        self.image, self.tag = rv.file_target(self.repo, self.path)
        self.args = SimpleNamespace(file=self.path, repo=self.repo, workflow="example/ci/.github/workflows/go.yml",
                                    source="a"*40, revision="b"*40, ref="refs/heads/main", run="321", attempt="2",
                                    predicate=rv.PROVENANCE, roots=None)

    def test_snapshot_requires_current_authorization_for_every_predicate(self):
        def result(attempt, kind):
            cert = {"runInvocationURI": f"https://github.com/example/product/actions/runs/321/attempts/{attempt}"}
            return {"verificationResult": {"signature": {"certificate": cert},
                                           "statement": {"predicateType": kind}}}

        self.args.file = None
        self.args.oci = self.image + "@sha256:" + "f" * 64
        kinds = (rv.PROVENANCE, "https://spdx.dev/Document/v2.3")
        with patch.object(rv.oci, "fetch", return_value=b"fixture"), \
                patch.object(rv.oci, "bundles", return_value=[{}]) as read, \
                patch.object(rv.subprocess, "check_output") as check:
            with patch.object(self.args, "run", ""), self.assertRaisesRegex(ValueError, "invalid invocation"):
                rv.verify_all(self.args, self.root, kinds)
            read.assert_not_called()
            # The SPDX evidence is only from the previous attempt, so the current invocation lacks it.
            check.side_effect = [json.dumps([result(2, kinds[0]), result(1, kinds[1])])]
            with self.assertRaisesRegex(ValueError, "expected invocation"):
                rv.verify_all(self.args, self.root, kinds)
            read.assert_called_once()
            check.reset_mock()
            check.side_effect = [json.dumps([result(1, kind) for kind in kinds] + [result(2, kind) for kind in kinds])]
            accepted = rv.verify_all(self.args, self.root, kinds)
            self.assertEqual(read.call_count, 2)
            self.assertEqual(check.call_count, 1)
            self.assertEqual(accepted, {kind: [result(2, kind)] for kind in kinds})

    def test_one_gh_call_selects_each_predicate_by_type(self):
        def result(kind):
            cert = {"runInvocationURI": "https://github.com/example/product/actions/runs/321/attempts/2"}
            return {"verificationResult": {"signature": {"certificate": cert}, "statement": {"predicateType": kind}}}

        kinds = (rv.PROVENANCE, "https://in-toto.io/attestation/test-result/v0.1", "https://spdx.dev/Document/v2.3",
                 "https://sphr2k.github.io/ci/vulnerability-result/v1")
        self.args.file = None
        self.args.oci = self.image + "@sha256:" + "f" * 64
        self.args.predicates = kinds
        with patch.object(rv.oci, "fetch", return_value=b"fixture"), \
                patch.object(rv.oci, "bundles", return_value=[{}]), \
                patch.object(rv.subprocess, "check_output",
                             return_value=json.dumps([result(kind) for kind in kinds])) as check:
            selected = rv.verify(self.args, self.root)
            check.assert_called_once()
            self.assertNotIn("--predicate-type", check.call_args.args[0])
            self.assertEqual(selected, {kind: [result(kind)] for kind in kinds})
            # A predicate absent from the single gh result fails the whole verification.
            check.return_value = json.dumps([result(kind) for kind in kinds[1:]])
            with self.assertRaisesRegex(ValueError, "missing verified evidence"):
                rv.verify(self.args, self.root)

    def test_file_lookup_binds_manifest_and_local_bytes(self):
        layer = {"digest": "sha256:" + self.tag[5:], "size": 7}
        data = {"schemaVersion": 2, "artifactType": rv.FILE_TYPE, "layers": [layer]}
        with patch.object(rv.oci, "oras", return_value=b"sha256:abc") as resolve, \
                patch.object(rv.oci, "fetch", side_effect=lambda *a: json.dumps(data)):
            self.assertEqual(rv.file_subject(self.repo, self.path), (self.image, "sha256:abc"))
            resolve.assert_called_once_with("resolve", self.image + ":" + self.tag)
            layer["digest"] = "sha256:" + "f"*64
            with self.assertRaises(ValueError):
                rv.file_subject(self.repo, self.path)

    def test_policy_and_attempt(self):
        cert = {"runInvocationURI": "https://github.com/example/product/actions/runs/321/attempts/2"}
        result = [{"verificationResult": {"signature": {"certificate": cert}}}]
        with patch.object(rv, "file_subject", return_value=(self.image, "digest")), \
                patch.object(rv.oci, "bundles", return_value=[{}]), \
                patch.object(rv.subprocess, "check_output", return_value=json.dumps(result)) as call:
            self.assertEqual(rv.verify(self.args, self.root), result)
            command, = call.call_args.args
            for flag, value in (("--repo", self.repo), ("--source-ref", self.args.ref),
                                ("--source-digest", self.args.source), ("--signer-digest", self.args.revision),
                                ("--signer-workflow", self.args.workflow), ("--predicate-type", rv.PROVENANCE),
                                ("--cert-oidc-issuer", "https://token.actions.githubusercontent.com")):
                self.assertEqual(command[command.index(flag)+1], value)
            self.assertIn("--bundle", command)
            self.assertIn("--deny-self-hosted-runners", command)
            self.args.attempt = "1"
            with self.assertRaises(ValueError):
                rv.verify(self.args, self.root)

    def test_missing_registry_receipt_never_queries_the_api(self):
        with patch.object(rv, "file_subject", side_effect=ValueError("missing")), \
                patch.object(rv.subprocess, "check_output") as call:
            with self.assertRaisesRegex(ValueError, "missing"):
                rv.verify(self.args, self.root)
            call.assert_not_called()

    def test_qualification_retry_authenticates_both_invocations(self):
        revision = "c"*40
        uri = "https://github.com/example/product/actions/runs/450/attempts/3"
        cert = dict(sourceRepositoryDigest=revision, buildSignerDigest=revision, runInvocationURI=uri)
        predicate = dict(sourceRevision=self.args.source, publication=dict(runId="321", runAttempt="2"),
                         qualification=dict(revision=revision, invocation=uri))
        result = {"verificationResult": {"signature": {"certificate": cert}, "statement": {"predicate": predicate}}}
        rv.installer_invocation(self.args, result)
        for obj, key, wrong in ((cert, "buildSignerDigest", "a"*40), (cert, "runInvocationURI", uri+"9"),
                                (predicate["publication"], "runAttempt", "3"), (predicate["publication"], "runId", "450"),
                                (predicate["qualification"], "revision", "d"*40), (predicate, "sourceRevision", "b"*40)):
            with self.subTest(key=key), patch.dict(obj, {key: wrong}), self.assertRaises(ValueError):
                rv.installer_invocation(self.args, result)


class AttestationSerialization(unittest.TestCase):
    def test_verifications_never_overlap_and_failures_propagate(self):
        cert = {"runInvocationURI": "https://github.com/example/product/actions/runs/321/attempts/2"}
        ok = json.dumps([{"verificationResult": {"signature": {"certificate": cert}}}])
        state = {"active": 0, "peak": 0}
        guard = threading.Lock()

        def check_output(command, **kwargs):
            with guard:
                state["active"] += 1
                state["peak"] = max(state["peak"], state["active"])
            try:
                time.sleep(0.05)
                if command[command.index("--predicate-type") + 1] == "fail":
                    raise subprocess.CalledProcessError(1, command)
                return ok
            finally:
                with guard:
                    state["active"] -= 1

        def args(predicate):
            return SimpleNamespace(file=None, repo="example/product", workflow="example/ci/.github/workflows/go.yml",
                                   source="a"*40, revision="b"*40, ref="refs/heads/main", run="321", attempt="2",
                                   predicate=predicate, roots=None)

        with patch.object(rv.subprocess, "check_output", side_effect=check_output), \
                ThreadPoolExecutor(max_workers=2) as pool:
            futures = [pool.submit(rv.verify_predicate, args(kind), ["gh", "attestation", "verify", "x"])
                       for kind in (rv.PROVENANCE, rv.PROVENANCE)]
            for future in futures:
                self.assertEqual(future.result()[0]["verificationResult"]["signature"]["certificate"], cert)
            self.assertEqual(state["peak"], 1)
            failing = pool.submit(rv.verify_predicate, args("fail"), ["gh", "attestation", "verify", "x"])
            with self.assertRaises(subprocess.CalledProcessError):
                failing.result()
            self.assertEqual(state["active"], 0)
            # The lock is released after a failure, so the next verification still runs.
            self.assertEqual(pool.submit(rv.verify_predicate, args(rv.PROVENANCE),
                                         ["gh", "attestation", "verify", "x"]).result()[0]["verificationResult"]["signature"]["certificate"], cert)
