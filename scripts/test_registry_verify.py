import json
from pathlib import Path
from types import SimpleNamespace
import tempfile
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
