from pathlib import Path
import unittest
from unittest.mock import patch

import go_module_proof
from go_module_proof import receipt

ENV = dict(GITHUB_RUN_ID="9", GITHUB_RUN_ATTEMPT="2", GITHUB_SHA="a"*40, DIRECTORY="projects/example",
           GITHUB_REPOSITORY="example/project", GITHUB_REF="refs/heads/main", REVISION="b"*40)


class Receipt(unittest.TestCase):
    def test_exact_scope(self):
        self.assertEqual(receipt(ENV), "9:2:" + "a"*40 + ":projects/example")
        for invalid in ("", "/tmp", "../other", "x:y", "a\nproof=x"):
            with self.assertRaises(ValueError):
                receipt(dict(ENV, DIRECTORY=invalid))

    def test_accepts_only_a_signed_proof_of_this_attempt(self):
        with patch.object(go_module_proof.subprocess, "run") as run, patch.object(go_module_proof.time, "sleep"):
            for proof, codes, accepted in ((receipt(ENV), [1, 0], True), (receipt(ENV), [1, 1, 1], False),
                                           (receipt(dict(ENV, GITHUB_RUN_ATTEMPT="1")), [], False), ("", [], False)):
                with self.subTest(proof=proof, codes=codes):
                    run.reset_mock()
                    run.side_effect = [unittest.mock.Mock(returncode=code) for code in codes]
                    check = lambda: go_module_proof.verify(receipt(ENV), Path("proof"), dict(ENV, PROOF=proof))
                    if accepted:
                        check()
                    else:
                        self.assertRaises(SystemExit, check)
                    self.assertEqual(run.call_count, len(codes))
