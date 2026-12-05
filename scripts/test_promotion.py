import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


REPO = "example/demo"
IMAGE = "ghcr.io/" + REPO
COMMIT = "a" * 40
DIGEST = "sha256:" + "b" * 64
OLD = "sha256:" + "c" * 64
NEW_HEAD = "d" * 40
SCRIPTS = Path(__file__).resolve().parent

TOOL_FIXTURE = r'''
import json
import os
from pathlib import Path
import sys

path = Path(os.environ["FIXTURE_STATE"])
state = json.loads(path.read_text())
cmd = Path(sys.argv[0]).name
args = sys.argv[1:]
if cmd == "gh" and args == ["api", "repos/example/demo/commits/main", "--jq", ".sha"]:
    head = state["heads"].pop(0)
    path.write_text(json.dumps(state))
    print(head)
elif cmd == "oras" and args == ["repo", "tags", "ghcr.io/example/demo"]:
    if state["tag_list_error"]:
        sys.exit(1)
    print("\n".join(state["tags"]))
elif cmd == "oras" and len(args) == 2 and args[0] == "resolve":
    tag = args[1].split(":", 1)[1]
    if tag in state["resolve_errors"]:
        sys.exit(1)
    print(state["tags"][tag])
elif cmd == "oras" and len(args) == 3 and args[0] == "tag":
    target, digest = args[1].split("@", 1)
    assert target == "ghcr.io/example/demo"
    tag = args[2]
    state["writes"].append(tag)
    state["tags"][tag] = digest
    path.write_text(json.dumps(state))
else:
    raise SystemExit(f"unexpected fixture invocation: {cmd} {args}")
'''


class ImagePromotionTest(unittest.TestCase):
    def promote(self, *, tags, heads=None, tag_list_error=False, resolve_errors=None):
        with tempfile.TemporaryDirectory() as workdir:
            work = Path(workdir)
            for name in ("oras", "gh"):
                tool = work / name
                tool.write_text(f"#!{sys.executable}\n" + TOOL_FIXTURE)
                tool.chmod(0o755)
            state = work / "state.json"
            state.write_text(json.dumps({
                "tags": tags, "heads": [COMMIT, COMMIT] if heads is None else heads,
                "tag_list_error": tag_list_error, "resolve_errors": resolve_errors or [], "writes": [],
            }))
            env = dict(os.environ, PATH=f"{work}{os.pathsep}{os.environ['PATH']}", FIXTURE_STATE=str(state),
                       GITHUB_REPOSITORY=REPO, GITHUB_SHA=COMMIT, GITHUB_REF="refs/heads/main")
            result = subprocess.run(["bash", SCRIPTS / "promote-image.sh", IMAGE, DIGEST],
                                    env=env, capture_output=True, text=True, check=False)
            return result, json.loads(state.read_text())

    def assert_latest_stays(self, result, state):
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("latest", state["writes"])
        self.assertEqual(state["tags"]["latest"], OLD)

    def test_promotes_verified_digest_to_an_unclaimed_commit_tag(self):
        result, state = self.promote(tags={"latest": OLD})
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(state["writes"], [COMMIT, "latest"])
        self.assertEqual(state["tags"], {COMMIT: DIGEST, "latest": DIGEST})

    def test_reuses_matching_commit_tag(self):
        result, state = self.promote(tags={COMMIT: DIGEST, "latest": OLD})
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(state["writes"], ["latest"])
        self.assertEqual(state["tags"]["latest"], DIGEST)

    def test_conflicting_commit_tag_keeps_both_references(self):
        result, state = self.promote(tags={COMMIT: OLD, "latest": OLD})
        self.assert_latest_stays(result, state)
        self.assertEqual(state["tags"][COMMIT], OLD)
        self.assertEqual(state["writes"], [])

    def test_list_failure_is_not_an_unclaimed_commit_tag(self):
        result, state = self.promote(tags={"latest": OLD}, tag_list_error=True)
        self.assert_latest_stays(result, state)
        self.assertEqual(state["writes"], [])

    def test_main_advancing_after_commit_tagging_preserves_latest(self):
        result, state = self.promote(tags={"latest": OLD}, heads=[COMMIT, NEW_HEAD])
        self.assert_latest_stays(result, state)
        self.assertEqual(state["writes"], [COMMIT])
        self.assertEqual(state["tags"][COMMIT], DIGEST)

    def test_commit_tag_readback_failure_preserves_latest(self):
        result, state = self.promote(tags={"latest": OLD}, resolve_errors=[COMMIT])
        self.assert_latest_stays(result, state)
        self.assertEqual(state["writes"], [COMMIT])

    def test_latest_readback_failure_reports_failed_promotion(self):
        result, state = self.promote(tags={COMMIT: DIGEST, "latest": OLD}, resolve_errors=["latest"])
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(state["writes"], ["latest"])
