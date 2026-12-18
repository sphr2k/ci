from concurrent.futures import ThreadPoolExecutor
import json
import os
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
        def result(attempt):
            cert = {"runInvocationURI": f"https://github.com/example/product/actions/runs/321/attempts/{attempt}"}
            return {"verificationResult": {"signature": {"certificate": cert}}}

        self.args.file = None
        self.args.oci = self.image + "@sha256:" + "f" * 64
        kinds = (rv.PROVENANCE, "https://spdx.dev/Document/v2.3")
        with patch.object(rv.oci, "fetch", return_value=b"fixture"), \
                patch.object(rv.oci, "bundles", return_value=[{}]) as read, \
                patch.object(rv.subprocess, "check_output") as check:
            with patch.object(self.args, "run", ""), self.assertRaisesRegex(ValueError, "invalid invocation"):
                rv.verify_all(self.args, self.root, kinds)
            read.assert_not_called()
            check.side_effect = [json.dumps([result(2)]), json.dumps([result(1)])]
            with self.assertRaisesRegex(ValueError, "expected invocation"):
                rv.verify_all(self.args, self.root, kinds)
            read.assert_called_once()
            check.side_effect = [json.dumps([result(1), result(2)])] * 2
            accepted = rv.verify_all(self.args, self.root, kinds)
            self.assertEqual(read.call_count, 2)
            self.assertEqual(accepted, {kind: [result(2)] for kind in kinds})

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


class PinnedTrustedRoot(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name) / "pinned.jsonl"
        self.root.write_bytes(b'{"mediaType": "test"}\n')
        environment = patch.dict(os.environ)
        environment.start()
        self.addCleanup(environment.stop)
        os.environ.pop(rv.TRUSTED_ROOT_ENV, None)
        self.cert = {"runInvocationURI": "https://github.com/example/product/actions/runs/321/attempts/2"}
        self.ok = json.dumps([{"verificationResult": {"signature": {"certificate": self.cert}}}])
        self.args = SimpleNamespace(file=None, repo="example/product", workflow="example/ci/.github/workflows/go.yml",
                                    source="a"*40, revision="b"*40, ref="refs/heads/main", run="321", attempt="2",
                                    predicate=rv.PROVENANCE, roots=None)
        self.command = ["gh", "attestation", "verify", "artifact"]

    def test_pinned_root_reaches_every_verify_command_and_explicit_roots_win(self):
        other = self.root.with_name("explicit.jsonl")
        with patch.object(rv.subprocess, "check_output", return_value=self.ok) as call:
            os.environ[rv.TRUSTED_ROOT_ENV] = str(self.root)
            for kind in (rv.PROVENANCE, "https://spdx.dev/Document/v2.3"):
                self.args.predicate = kind
                rv.verify_predicate(self.args, list(self.command))
            self.args.roots = other
            rv.verify_predicate(self.args, list(self.command))
        roots = [c.args[0][c.args[0].index("--custom-trusted-root") + 1] for c in call.call_args_list]
        self.assertEqual(roots, [str(self.root), str(self.root), str(other)])

    def test_lock_is_taken_only_without_a_pinned_root(self):
        with patch.object(rv, "ATTESTATION_LOCK") as lock, patch.object(rv.subprocess, "check_output", return_value=self.ok) as call:
            rv.verify_predicate(self.args, list(self.command))
            lock.__enter__.assert_called_once()
            self.assertNotIn("--custom-trusted-root", call.call_args.args[0])
            os.environ[rv.TRUSTED_ROOT_ENV] = str(self.root)
            rv.verify_predicate(self.args, list(self.command))
            lock.__enter__.assert_called_once()
            self.assertIn("--custom-trusted-root", call.call_args.args[0])

    def test_top_level_pin_is_fetched_once_and_nested_callers_reuse_it(self):
        trusted = b'{"mediaType": "test"}\n'
        with patch.object(rv.subprocess, "check_output", return_value=trusted) as fetch:
            with rv.pinned_trusted_root() as outer:
                with rv.pinned_trusted_root() as inner:
                    self.assertEqual(inner, outer)
                    self.assertEqual(os.environ[rv.TRUSTED_ROOT_ENV], outer)
                    self.assertEqual(Path(outer).read_bytes(), trusted)
                fetch.assert_called_once_with(["gh", "attestation", "trusted-root"])
            self.assertNotIn(rv.TRUSTED_ROOT_ENV, os.environ)
            self.assertFalse(Path(outer).exists())

    def test_failed_or_empty_root_fetch_fails_closed(self):
        ran = []
        for outcome in ({"side_effect": subprocess.CalledProcessError(1, ["gh"])}, {"return_value": b""},
                        {"return_value": b"not json\n"}, {"return_value": b"[1]\n"}):
            with (
                self.subTest(outcome=outcome),
                patch.object(rv.subprocess, "check_output", **outcome),
                patch.object(rv.time, "sleep"),
            ):
                with self.assertRaises((subprocess.CalledProcessError, ValueError)):
                    with rv.pinned_trusted_root():
                        ran.append(True)
                self.assertNotIn(rv.TRUSTED_ROOT_ENV, os.environ)
        self.assertEqual(ran, [])

    def test_transient_root_fetch_failure_retries_and_succeeds(self):
        trusted = b'{"mediaType": "test"}\n'
        err = subprocess.CalledProcessError(1, ["gh"])
        with (
            patch.object(rv.subprocess, "check_output", side_effect=[err, err, trusted]) as fetch,
            patch.object(rv.time, "sleep") as sleep,
        ):
            with rv.pinned_trusted_root() as root:
                self.assertEqual(Path(root).read_bytes(), trusted)
        self.assertEqual(fetch.call_count, 3)
        self.assertEqual([c.args[0] for c in sleep.call_args_list], [2, 4])
