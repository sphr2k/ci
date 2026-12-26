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
                gitops.plan({"BRANCH": branch}, Path("root"), Path("gitops"), Path("scratch"))
            except SystemExit:
                return False, published.called
            return True, published.called

    def test_an_update_waits_until_main_is_published_and_healthy(self):
        self.assertEqual(self.allowed("renovate/app"), (True, True))
        self.assertEqual(self.allowed("renovate/app", changes=" M rendered/app.yaml"), (False, True))
        self.assertEqual(self.allowed("renovate/app", rollout="failure"), (False, False))
        # A person may have published this very branch.
        self.assertEqual(self.allowed("feat/app", rollout="failure", changes=" M rendered/app.yaml"), (True, False))

    def test_a_stale_run_publishes_nothing(self):
        """Publish A, then B, then run A again."""
        with tempfile.TemporaryDirectory() as temporary:
            origin = Path(temporary) / "origin"
            identity = ("-c", "user.name=t", "-c", "user.email=t@example.com")

            def git(directory, *arguments):
                return subprocess.run(["git", "-C", str(directory), *identity, *arguments], check=True, text=True,
                                      capture_output=True).stdout.strip()

            def render(root, *arguments):
                """Stand in for `platformctl apply apps`: commit the source's state on top of the clone and push it."""
                self.assertEqual(arguments, ("apply", "apps", "--yes"))
                clone = Path(temporary) / "clone"
                (clone / "state").write_text(self.source)
                git(clone, "add", "-A")
                git(clone, "commit", "--quiet", "--allow-empty", "-m", self.source)
                git(clone, "push", "--quiet", "origin", "main")

            def clone(directory, _):
                subprocess.run(["rm", "-rf", f"{temporary}/clone"], check=True)
                git(temporary, "clone", "--quiet", str(origin), f"{temporary}/clone")
                directory.symlink_to(f"{temporary}/clone")
                self.main = self.advances or self.main

            def tip(_, url, token):
                self.assertEqual((url, token), ("https://api.github.com/repos/o/r/branches/main", "t"))
                if self.main is None:
                    raise gitops.forge.Denied("main: HTTP 500")
                return {"commit": {"sha": self.main}}

            def rollout(source, main, advances=None):
                self.source, self.main, self.advances = source * 40, main and main * 40, advances and advances * 40
                gitops.main("apply", {"GITHUB_REPOSITORY": "o/r", "GITHUB_SHA": source * 40, "GITHUB_TOKEN": "t"})

            subprocess.run(["git", "init", "--quiet", "--bare", "-b", "main", str(origin)], check=True)
            git(temporary, "clone", "--quiet", str(origin), f"{temporary}/clone")
            git(f"{temporary}/clone", "checkout", "--quiet", "-B", "main")
            git(f"{temporary}/clone", "commit", "--quiet", "--allow-empty", "-m", "start")
            git(f"{temporary}/clone", "push", "--quiet", "origin", "main")
            with patch.object(gitops.forge, "leased", lambda *_: contextlib.nullcontext({"GH_TOKEN": "t"})), \
                    patch.object(gitops.forge, "call", tip), patch.object(gitops, "clone", clone), \
                    patch.object(gitops, "platformctl", render), patch.object(gitops, "wait", return_value=True) as wait, \
                    patch.object(gitops, "go_back") as go_back:
                rollout("a", main="a")
                rollout("b", main="b")
                published = git(origin, "rev-parse", "main")
                self.assertEqual(git(origin, "show", "main:state"), "b" * 40)
                self.assertEqual(wait.call_count, 2)
                for name, run in {"a rerun": {"source": "a", "main": "b"}, "main moved on while the run waited":
                                  {"source": "b", "main": "b", "advances": "c"}}.items():
                    with self.subTest(name), self.assertRaisesRegex(SystemExit, "not the newest commit on main"):
                        rollout(**run)
                with self.assertRaisesRegex(gitops.forge.Denied, "HTTP 500"):
                    rollout("b", main=None)
                self.assertEqual(git(origin, "rev-parse", "main"), published)
                self.assertEqual((wait.call_count, go_back.called), (2, False))
                rollout("b", main="b")  # The tip itself can run again.
                self.assertEqual(wait.call_count, 3)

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


if __name__ == "__main__":
    unittest.main()
