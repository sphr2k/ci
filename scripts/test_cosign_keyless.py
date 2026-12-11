"""Exercise the public-first, GitHub-fallback Cosign wrapper with fake tools."""

import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().parent / "cosign-keyless.sh"
REF = "ghcr.io/example/demo@sha256:" + "a" * 64
PUBLIC_ROOT = {"certificateAuthorities": [{"subject": {"organization": "sigstore.dev"}}]}
GITHUB_ROOT = {"certificateAuthorities": [{"subject": {"organization": "GitHub, Inc."}}]}

# Each fake records its arguments; COSIGN_FAIL is a list of call numbers that fail.
FAKE_COSIGN = """#!/usr/bin/env bash
n=$(( $(wc -l < "$LOG" 2>/dev/null || echo 0) + 1 ))
printf 'cosign %s\\n' "$*" >> "$LOG"
for f in $COSIGN_FAIL; do [[ $f == "$n" ]] && exit 1; done
exit 0
"""
FAKE_GH = """#!/usr/bin/env bash
printf 'gh %s\\n' "$*" >> "$LOG"
printf '%s\\n' "$ROOTS"
"""


class CosignKeylessTest(unittest.TestCase):
    def run_script(self, *args, fail=(), roots=(PUBLIC_ROOT, GITHUB_ROOT)):
        with tempfile.TemporaryDirectory() as work:
            bin_dir = Path(work, "bin")
            bin_dir.mkdir()
            for name, body in (("cosign", FAKE_COSIGN), ("gh", FAKE_GH)):
                path = bin_dir / name
                path.write_text(body)
                path.chmod(0o755)
            log = Path(work, "log")
            env = dict(os.environ, PATH=f"{bin_dir}:{os.environ['PATH']}", LOG=str(log),
                       COSIGN_FAIL=" ".join(map(str, fail)), SIGSTORE_RETRY_DELAY="0",
                       ROOTS="\n".join(json.dumps(r) for r in roots))
            env.pop("SIGSTORE_TRUSTED_ROOTS", None)
            result = subprocess.run([str(SCRIPT), *args], env=env, capture_output=True, encoding="utf-8")
            calls = log.read_text().splitlines() if log.exists() else []
            return result, calls

    def test_sign_uses_public_sigstore_when_it_works(self):
        result, calls = self.run_script("sign", REF)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, [f"cosign sign --yes {REF}"])
        self.assertNotIn("::warning", result.stdout)

    def test_sign_falls_back_to_github_instance_after_three_public_failures(self):
        result, calls = self.run_script("sign", REF, fail=(1, 2, 3))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls[:3], [f"cosign sign --yes {REF}"] * 3)
        self.assertTrue(calls[3].startswith("gh attestation trusted-root"))
        self.assertRegex(calls[4], r"^cosign sign --yes --signing-config \S+/sigstore/github-signing-config\.json "
                                   r"--trusted-root \S+/github\.json " + REF.replace(".", r"\.") + "$")
        self.assertIn("::warning title=GitHub Sigstore fallback::", result.stdout)

    def test_sign_fails_when_both_instances_fail(self):
        result, calls = self.run_script("sign", REF, fail=(1, 2, 3, 5))
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(len([c for c in calls if c.startswith("cosign sign")]), 4)

    def test_verify_keeps_identity_policy_for_both_instances(self):
        policy = ["--certificate-oidc-issuer", "https://token.actions.githubusercontent.com",
                  "--certificate-identity", "https://github.com/o/r/.github/workflows/w.yml@refs/heads/main"]
        result, calls = self.run_script("verify", REF, *policy)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, [f"cosign verify {' '.join(policy)} {REF}"])

        result, calls = self.run_script("verify", REF, *policy, fail=(1,))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls[2], "cosign verify --trusted-root " + calls[2].split()[3] +
                         " --use-signed-timestamps --insecure-ignore-tlog=true --insecure-ignore-sct=true "
                         f"{' '.join(policy)} {REF}")

        result, _ = self.run_script("verify", REF, *policy, fail=(1, 3))
        self.assertNotEqual(result.returncode, 0)

    def test_rejects_mutable_reference_and_ambiguous_github_root(self):
        result, calls = self.run_script("sign", "ghcr.io/example/demo:latest")
        self.assertEqual(result.returncode, 2)
        self.assertEqual(calls, [])
        result, calls = self.run_script("verify", REF, fail=(1,), roots=(PUBLIC_ROOT,))
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(len([c for c in calls if c.startswith("cosign")]), 1)
        result, _ = self.run_script("verify", REF, fail=(1,), roots=(GITHUB_ROOT, GITHUB_ROOT))
        self.assertNotEqual(result.returncode, 0)


if __name__ == "__main__":
    unittest.main()
