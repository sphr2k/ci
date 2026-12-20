import unittest

from go_module_proof import receipt


class Receipt(unittest.TestCase):
    def test_exact_scope(self):
        env = dict(GITHUB_RUN_ID="9", GITHUB_RUN_ATTEMPT="2", GITHUB_SHA="a"*40, DIRECTORY="projects/example")
        self.assertEqual(receipt(env), "9:2:" + "a"*40 + ":projects/example")
        for invalid in ("", "/tmp", "../other", "x:y", "a\nproof=x"):
            with self.assertRaises(ValueError):
                receipt(dict(env, DIRECTORY=invalid))
