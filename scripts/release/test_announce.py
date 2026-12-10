import subprocess
import unittest

import announce


URL = "https://github.com/example/project/releases/tag/v0.3.0"


class FakeGitHub:
    def __init__(self):
        self.release_list = [
            {"tag_name": "v0.1.0"}, {"tag_name": "v0.2.0"},
            {"tag_name": "v0.3.0"}, {"tag_name": "v0.4.0", "draft": True}]
        self.range = ["a1", "b2", "c3"]
        self.prs = {
            "a1": [{"number": 10, "merge_commit_sha": "a1", "title": "feat: x (#10)",
                    "body": "Closes #5\nRefs #6, #7 and other/repo#8"}],
            "b2": [{"number": 11, "merge_commit_sha": "b2", "title": "fix: y", "body": "Refs #6"},
                   {"number": 99, "merge_commit_sha": "zz", "title": "unrelated", "body": "Fixes #42"}],
            "c3": [],
        }
        self.kinds = {5: {}, 6: {}, 7: {"pull_request": {}}}
        self.existing = {5: [{"body": announce.marker("v0.3.0")}]}
        self.posted = []
        self.broken = set()

    def releases(self):
        return self.release_list

    def commits(self, base, head):
        assert (base, head) == ("v0.2.0", "v0.3.0")
        return self.range

    def pulls(self, sha):
        return self.prs[sha]

    def issue(self, number):
        return self.kinds[number]

    def comments(self, number):
        return self.existing.get(number, [])

    def comment(self, number, body):
        if number in self.broken:
            raise subprocess.CalledProcessError(1, "gh")
        self.posted.append((number, body))
        self.existing.setdefault(number, []).append({"body": body})


class AnnounceTest(unittest.TestCase):
    def test_references(self):
        self.assertEqual(announce.references("Closes #1\nfixes: #2, #3 and #4\nRefs #2"), [1, 2, 3, 4])
        self.assertEqual(announce.references("See #9, other/repo#8, Refs other/repo#7"), [])
        self.assertEqual(announce.references("Resolved #12 (#13)"), [12])

    def test_previous_release_ignores_drafts_and_newer(self):
        releases = [{"tag_name": "v0.10.0"}, {"tag_name": "v0.9.0"}, {"tag_name": "v0.11.0"},
                    {"tag_name": "v0.10.5", "draft": True}, {"tag_name": "kairos-1"}]
        self.assertEqual(announce.previous_release(releases, "v0.11.0"), "v0.10.0")
        self.assertIsNone(announce.previous_release(releases, "v0.9.0"))

    def test_comments_pulls_and_issues_once(self):
        github, log = FakeGitHub(), []
        self.assertEqual(announce.announce(github, "v0.3.0", URL, log.append), 0)
        self.assertEqual([number for number, _ in github.posted], [10, 11, 6])
        self.assertIn("Released in [v0.3.0]", github.posted[0][1])
        self.assertIn("contains #10, #11", github.posted[2][1])
        self.assertTrue(all(body.startswith(announce.marker("v0.3.0")) for _, body in github.posted))

        github.posted.clear()
        announce.announce(github, "v0.3.0", URL, log.append)
        self.assertEqual(github.posted, [])

    def test_failures_do_not_stop_other_targets(self):
        github, log = FakeGitHub(), []
        github.broken = {10}
        self.assertEqual(announce.announce(github, "v0.3.0", URL, log.append), 1)
        self.assertEqual([number for number, _ in github.posted], [11, 6])
        self.assertTrue(any(line.startswith("::warning::") for line in log))

    def test_first_release_announces_nothing(self):
        github = FakeGitHub()
        github.release_list = [{"tag_name": "v0.1.0"}]
        self.assertEqual(announce.announce(github, "v0.1.0", URL, lambda _: None), 0)
        self.assertEqual(github.posted, [])


if __name__ == "__main__":
    unittest.main()
