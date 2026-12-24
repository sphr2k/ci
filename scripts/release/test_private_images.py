import datetime
import unittest

import private_images


class PrivateImagesTest(unittest.TestCase):
    def test_result_names_the_run_and_its_gates(self):
        env = {"GITHUB_SERVER_URL": "https://github.com", "GITHUB_REPOSITORY": "example/app", "GITHUB_RUN_ID": "7",
               "GITHUB_REF": "refs/heads/main", "GITHUB_SHA": "b" * 40, "GATES": "checks smoke"}
        now = datetime.datetime(2026, 1, 2, 3, 4, 5, tzinfo=datetime.timezone.utc)
        result = private_images.test_result("ghcr.io/example/app@sha256:" + "a" * 64, env, now)
        self.assertEqual(result["source"], {
            "repository": "https://github.com/example/app", "ref": "refs/heads/main", "commit": "b" * 40})
        self.assertEqual(result["ci"], {
            "provider": "github-actions", "buildId": "7", "buildUrl": "https://github.com/example/app/actions/runs/7",
            "completedAt": "2026-01-02T03:04:05Z", "passedTests": ["checks", "smoke"]})

    def test_reads_the_pushed_digests(self):
        digest = "sha256:" + "a" * 64
        self.assertEqual(private_images.pushed_images({
            "api": {"containerimage.digest": digest, "image.name": "ghcr.io/example/app:api-sha-1,ghcr.io/example/app:api"},
            "buildx.build.warnings": {}}), {"api": "ghcr.io/example/app@" + digest})


if __name__ == "__main__":
    unittest.main()
