import contextlib
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import gitops


def application(name, revision="new", sync="Synced", health="Healthy"):
    return {"metadata": {"name": name}, "status": {"sync": {"revision": revision, "status": sync}, "health": {"status": health}}}


class Gitops(unittest.TestCase):
    def test_every_application_has_to_be_healthy_at_the_revision(self):
        self.assertEqual(gitops.waiting([application("a"), application("b")], "new"), [])
        for other in (application("b", revision="old"), application("b", sync="OutOfSync"), application("b", health="Progressing"),
                      {"metadata": {"name": "b"}}):
            self.assertEqual(len(gitops.waiting([application("a"), other], "new")), 1)
        self.assertTrue(gitops.waiting([], "new"))

    def allowed(self, branch, rollout="success", changes=""):
        """Tell whether the check of a pull request passes, and whether it rendered main."""
        with patch.object(gitops, "last_rollout", return_value=rollout), patch.object(gitops, "run"), \
                patch.object(gitops, "published", return_value=changes) as published, patch.object(gitops, "platformctl"):
            try:
                gitops.plan({"BRANCH": branch}, "cli", Path("root"), Path("gitops"), Path("scratch"))
            except SystemExit:
                return False, published.called
            return True, published.called

    def test_an_update_waits_until_main_is_published_and_healthy(self):
        self.assertEqual(self.allowed("renovate/app"), (True, True))
        self.assertEqual(self.allowed("renovate/app", changes=" M rendered/app.yaml"), (False, True))
        self.assertEqual(self.allowed("renovate/app", rollout="failure"), (False, False))
        # A person may have published this very branch.
        self.assertEqual(self.allowed("feat/app", rollout="failure", changes=" M rendered/app.yaml"), (True, False))

    def test_an_unhealthy_rollout_publishes_the_previous_state_again(self):
        with tempfile.TemporaryDirectory() as temporary, patch.dict(os.environ, {
                "GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com"}):
            origin, work = Path(temporary) / "origin", Path(temporary) / "work"

            def git(directory, *arguments):
                return subprocess.run(["git", "-C", str(directory), *arguments], check=True, text=True, capture_output=True).stdout.strip()

            def publish(name):
                (work / name).write_text(name)
                git(work, "add", "-A")
                git(work, "commit", "--quiet", "-m", name)
                git(work, "push", "--quiet", "origin", "main")
                return git(work, "rev-parse", "HEAD")

            subprocess.run(["git", "init", "--quiet", "--bare", "-b", "main", str(origin)], check=True)
            subprocess.run(["git", "clone", "--quiet", str(origin), str(work)], check=True, capture_output=True)
            git(work, "checkout", "--quiet", "-B", "main")
            good, bad = publish("good"), publish("bad")
            with patch.object(gitops.forge, "leased", lambda *_: contextlib.nullcontext({"GH_TOKEN": "t"})), \
                    patch.object(gitops, "clone", lambda directory, _: git(origin, "clone", "--quiet", str(origin), str(directory))):
                self.assertIn("nothing to go back to", gitops.go_back({}, bad, bad))
                self.assertIn("published again", gitops.go_back({}, good, bad))
                self.assertEqual(git(origin, "rev-parse", "main^"), bad)
                self.assertEqual(git(origin, "ls-tree", "--name-only", "main"), "good")
                head = git(origin, "rev-parse", "main")
                self.assertIn("newer state", gitops.go_back({}, good, bad))
                self.assertEqual(git(origin, "rev-parse", "main"), head)

    def test_reads_only_a_pinned_platformctl(self):
        for value in ("", "ghcr.io/o/cli:v1.0.0", "ghcr.io/o/cli@sha256:" + "a" * 64):
            with self.subTest(value), patch.object(gitops, "read", return_value=value), self.assertRaises(SystemExit):
                gitops.install(Path("."))


if __name__ == "__main__":
    unittest.main()
