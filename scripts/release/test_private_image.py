import datetime
import unittest

import private_image


class PrivateImageTest(unittest.TestCase):
    def test_result_names_the_run_and_its_gates(self):
        env = {"GITHUB_SERVER_URL": "https://github.com", "GITHUB_REPOSITORY": "example/app", "GITHUB_RUN_ID": "7",
               "GITHUB_REF": "refs/heads/main", "GITHUB_SHA": "b" * 40, "GATES": "checks smoke"}
        now = datetime.datetime(2026, 1, 2, 3, 4, 5, tzinfo=datetime.timezone.utc)
        result = private_image.test_result("ghcr.io/example/app@sha256:" + "a" * 64, env, now)
        self.assertEqual(result["source"], {
            "repository": "https://github.com/example/app", "ref": "refs/heads/main", "commit": "b" * 40})
        self.assertEqual(result["ci"], {
            "provider": "github-actions", "buildId": "7", "buildUrl": "https://github.com/example/app/actions/runs/7",
            "completedAt": "2026-01-02T03:04:05Z", "passedTests": ["checks", "smoke"]})

    def test_digest_belongs_to_the_pushed_repository(self):
        digest = "@sha256:" + "a" * 64
        self.assertEqual(private_image.pushed_image("ghcr.io/example/app:sha-1", ["ghcr.io/other/app" + digest, "ghcr.io/example/app" + digest]),
                         "ghcr.io/example/app" + digest)
        with self.assertRaises(SystemExit):
            private_image.pushed_image("ghcr.io/example/app:sha-1", [])


if __name__ == "__main__":
    unittest.main()
