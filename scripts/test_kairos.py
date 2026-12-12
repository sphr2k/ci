import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class ApprovalTest(unittest.TestCase):
    def test_exact_approval_invocation_and_subject(self):
        image = "ghcr.io/sphr2k/incus-ops/kairos"
        run = "https://github.com/sphr2k/incus-ops/actions/runs/42"
        predicate = {"sequence": 3, "channel": "standalone", "approvalRun": run}
        subject = {"name": image, "digest": {"sha256": "a"*64}}
        statement = {"subject": [subject], "predicate": predicate,
                     "predicateType": "https://github.com/sphr2k/ci/blob/main/docs/evidence.md#kairos-deployment-approval-v1"}
        cert = {"runInvocationURI": run + "/attempts/1"}
        results = [{"verificationResult": {"statement": statement, "signature": {"certificate": cert}}}]
        with tempfile.TemporaryDirectory() as work:
            gh = Path(work) / "gh"
            gh.write_text("""#!/bin/bash
set -eu
[[ "$*" == *"--bundle-from-oci"* && "$*" == *"--deny-self-hosted-runners"* &&
   "$*" == *"kairos-approve.yml"* && "$*" == *"--signer-digest $SIGNER"* ]] || exit 1
echo "$RESULT"
""")
            gh.chmod(0o755)
            def accepted():
                signer = "b"*40
                env = dict(os.environ, PATH=work+":"+os.environ["PATH"], SIGNER=signer, RESULT=json.dumps(results))
                return not subprocess.run([str(Path(__file__).with_name("verify-kairos.sh")),
                                           image, "sha256:"+"a"*64, signer, "approve"], env=env).returncode
            self.assertTrue(accepted())
            for obj, key, wrong in ((cert, "runInvocationURI", run+"1/attempts/1"),
                                    (predicate, "channel", "cluster"), (predicate, "sequence", 0),
                                    (predicate, "sequence", 1.5), (subject, "name", image+"-ingress"),
                                    (subject["digest"], "sha256", "d"*64), (statement, "predicateType", "other")):
                with self.subTest(key=key, wrong=wrong):
                    old = obj[key]
                    obj[key] = wrong
                    self.assertFalse(accepted())
                    obj[key] = old
