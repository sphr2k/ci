"""Exercise both Sigstore policies against public GHCR subjects, then disconnect."""
import base64
import copy
import json
import os
from pathlib import Path
import subprocess
import tempfile
from types import SimpleNamespace
from unittest.mock import patch

import registry_verify as rv

FIXTURES = [
    ("ci-registry-probe", "0fc1dab3dbd76d8e56c2ffb7c76acb63190d8bcc6848077c9447f9c09bcfe62a",
     "ci", "refs/heads/probe/cli-evidence", "4d6040f20b75e16abb7e3747af3395b40542f829",
     "cli-fixture", "b35e893cff195c716a3818b263af1baca2fe905b", "49006457103", "timestampVerificationData"),
    ("incus-ops-cli", "e575dbf0d27750ece07f3f93454b3ca0e03cb0c21157411a46b9b1227a68ce7a",
     "incus-ops", "refs/heads/main", "3f68fb7e666652c7d4978f9bcc9fcb332abaec92",
     "go-cli", "b8e126d2f0b9b29626af87eef5e22c8c745a9f13", "49003601526", "tlogEntries"),
]


def check(work, roots, image, digest, repo, ref, source, workflow, revision, run, proof):
    image = "ghcr.io/sphr2k/" + image
    digest = "sha256:" + digest
    args = SimpleNamespace(oci=image + "@" + digest, file=None, repo="sphr2k/" + repo, ref=ref,
                           workflow=f"sphr2k/ci/.github/workflows/{workflow}.yml", source=source,
                           revision=revision, run=run, attempt="1", predicate=rv.PROVENANCE, roots=roots)
    raw = rv.oci.fetch(image, digest, "manifest", "fetch")
    bundles = rv.oci.bundles(image, digest)
    # Select a fixture only. Every positive control goes through real gh verification.
    bundle = next(b for b in bundles if proof in b["verificationMaterial"] and
                  json.loads(base64.b64decode(b["dsseEnvelope"]["payload"]))["predicateType"] == rv.PROVENANCE)

    def rejected(label):
        try:
            rv.verify(args, work)
        except subprocess.CalledProcessError as error:
            if error.cmd[0] != "gh" or error.returncode != 1 or label in ("run", "attempt"):
                raise
            return
        except ValueError as error:
            if label not in ("run", "attempt") or "expected invocation" not in str(error):
                raise
            return
        raise RuntimeError(f"{image} unexpectedly accepted {label}")

    offline = {key: "http://127.0.0.1:1" for key in ("HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy")}
    offline.update(NO_PROXY="", no_proxy="")
    with patch.dict(os.environ, offline), patch.object(rv.oci, "fetch", return_value=raw) as fetch, \
            patch.object(rv.oci, "bundles", return_value=[bundle]) as read:
        rv.verify(args, work)
        for key, wrong in (("repo", "sphr2k/other"), ("ref", "refs/heads/other"), ("source", "a"*40),
                           ("workflow", "sphr2k/ci/.github/workflows/other.yml"), ("revision", "b"*40),
                           ("run", "1"), ("attempt", "2"), ("predicate", "https://example.org/other")):
            with patch.object(args, key, wrong):
                rejected(key)
        with patch.object(rv, "ISSUER", "https://untrusted.example"):
            rejected("incorrect OIDC issuer")
        fetch.return_value = raw + b" "
        rejected("different subject bytes")
        fetch.return_value = raw
        broken = copy.deepcopy(bundle)
        del broken["verificationMaterial"][proof]
        read.return_value = [broken]
        rejected("absent " + proof)
        broken = copy.deepcopy(bundle)
        evidence = broken["verificationMaterial"][proof]
        if proof == "tlogEntries":
            evidence[0]["inclusionPromise"]["signedEntryTimestamp"] = "AAAA"
            evidence[0]["inclusionProof"]["checkpoint"]["envelope"] = "invalid"
        else:
            evidence["rfc3161Timestamps"][0]["signedTimestamp"] = "AAAA"
        read.return_value = [broken]
        rejected("corrupt " + proof)
        broken = copy.deepcopy(bundle)
        broken["dsseEnvelope"]["signatures"][0]["sig"] = "AAAA"
        read.return_value = [broken]
        rejected("invalid signature")
        read.return_value = [bundle]
        rv.verify(args, work)
        print(f"{image} passed offline controls and rejection tests", flush=True)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as temp:
        directory = Path(temp)
        root = directory / "roots.jsonl"
        root.write_bytes(subprocess.check_output(["gh", "attestation", "trusted-root"]))
        for fixture in FIXTURES:
            check(directory, root, *fixture)
