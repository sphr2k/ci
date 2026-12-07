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
