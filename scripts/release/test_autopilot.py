import base64
import io
import json
import tempfile
import unittest
import urllib.error
from pathlib import Path

import autopilot

OLD_DIGEST = "sha256:" + "1" * 64
NEW_DIGEST = "sha256:" + "2" * 64
PORTAL = "config/portal.yaml"
MAIN_SHA = "a" * 40
NEW_MAIN_SHA = "b" * 40
LAYER_DIGEST = "sha256:" + "3" * 64

PORTAL_YAML = """portal:
  id: mcp
servers:
  - id: bring
    deployment: managed
  - id: external-srv
    deployment: remote
workers:
  - id: youtube-media
"""


def b64_json(obj):
    return base64.b64encode((json.dumps(obj, indent=2) + "\n").encode()).decode()


def b64_text(text):
    return base64.b64encode(text.encode()).decode()


class FakeGitHub:
    def __init__(self, *, pin_artifact, portal=PORTAL_YAML, runs=None, branches=None, prs=None):
        self.pin_artifact = pin_artifact
        self.portal = portal
        self.runs = runs if runs is not None else []
        self.branches = dict(branches or {})
        self.prs = list(prs or [])
        self.calls = []
        self.dispatches = []
        self.main_commits = []

    def __call__(self, method, path, body=None):
        self.calls.append((method, path, body))
        if method == "GET" and path.startswith("/contents/") and "portal.yaml" in path:
            return {"content": b64_text(self.portal), "sha": "portal-sha"}
        if method == "GET" and path.startswith("/contents/") and "release-pin.json" in path:
            ref = path.split("ref=", 1)[1] if "ref=" in path else "main"
            if ref != "main" and ref in self.branches:
                return {"content": b64_json({"artifact": self.branches[ref]["artifact"]}), "sha": "branch-pin-sha"}
            return {"content": b64_json({"artifact": self.pin_artifact}), "sha": "main-pin-sha"}
        if method == "PUT" and path.startswith("/contents/"):
            branch = body["branch"]
            artifact = json.loads(base64.b64decode(body["content"]))["artifact"]
            if branch == "main":
                self.pin_artifact = artifact
                self.main_commits.append((path, body))
                return {"commit": {"sha": NEW_MAIN_SHA}}
            self.branches[branch] = {"sha": "branch-commit-sha", "artifact": artifact}
            return {"commit": {"sha": "branch-commit-sha"}}
        if method == "GET" and path == "/git/ref/heads/main":
            return {"object": {"sha": MAIN_SHA}}
        if method == "GET" and path.startswith("/git/ref/heads/"):
            branch = path[len("/git/ref/heads/"):]
            if branch not in self.branches:
                raise urllib.error.HTTPError(path, 404, "Not Found", {}, None)
            return {"object": {"sha": self.branches[branch]["sha"]}}
        if method == "POST" and path == "/git/refs":
            branch = body["ref"][len("refs/heads/"):]
            self.branches[branch] = {"sha": body["sha"], "artifact": self.pin_artifact}
            return {"ref": body["ref"]}
        if method == "GET" and path.startswith("/pulls?"):
            head = path.split("head=", 1)[1].split("&", 1)[0].split(":", 1)[1]
            return [pr for pr in self.prs if pr["head"] == head]
        if method == "POST" and path == "/pulls":
            self.prs.append(body)
            return {"number": len(self.prs), **body}
        if method == "GET" and "/actions/workflows/" in path and "/runs" in path:
            return {"workflow_runs": self.runs}
        if method == "POST" and "/actions/workflows/" in path and path.endswith("/dispatches"):
            self.dispatches.append((path, body))
            return None
        raise AssertionError(f"unhandled API call: {method} {path}")


def fake_ghcr(digest, components):
    def factory(image_repo):
        def head_digest(tag):
            return digest

        def fetch_json(path, accept):
            if path == f"manifests/{digest}":
                return {"layers": [{"digest": LAYER_DIGEST}]}
            if path == f"blobs/{LAYER_DIGEST}":
                return {"artifacts": {name: {} for name in components}}
            raise AssertionError(f"unexpected ghcr path: {path}")

        return head_digest, fetch_json

    return factory


class AutopilotTest(unittest.TestCase):
    def write_stack(self, root: Path, name="mcp-gateway", image="ghcr.io/sphr2k/mcp-release:main", **settings):
        directory = root / "stacks" / name
        directory.mkdir(parents=True)
        (directory / "release-pin.json").write_text(json.dumps({"artifact": f"{image}@{OLD_DIGEST}"}))
        if settings:
            (directory / "stack.json").write_text(json.dumps(settings))

    def test_matching_components_pins_main_and_dispatches(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            self.write_stack(root, portalConfig=PORTAL)
            api = FakeGitHub(pin_artifact=f"ghcr.io/sphr2k/mcp-release:main@{OLD_DIGEST}")
            autopilot.main(
                ["--stack", ""],
                env={"REPO": "sphr2k/cloud", "GITHUB_TOKEN": "tok"},
                root=root,
                api_factory=lambda repo, tok: api,
                ghcr_factory=fake_ghcr(NEW_DIGEST, ["bring", "youtube-media"]),
            )
            self.assertEqual(len(api.main_commits), 1)
            self.assertEqual(api.main_commits[0][1]["message"], f"chore(mcp-gateway): pin release {NEW_DIGEST[7:19]}")
            self.assertEqual(api.pin_artifact, f"ghcr.io/sphr2k/mcp-release:main@{NEW_DIGEST}")
            self.assertEqual(api.dispatches, [("/actions/workflows/stacks.yml/dispatches", {"ref": "main", "inputs": {"stack": "mcp-gateway"}})])
            self.assertEqual(api.prs, [])

    def test_mismatched_components_opens_pr_and_updates_without_duplicate(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            self.write_stack(root, portalConfig=PORTAL)
            api = FakeGitHub(pin_artifact=f"ghcr.io/sphr2k/mcp-release:main@{OLD_DIGEST}")
            # Release adds 'extra' worker not in portal.yaml -> opens PR on autopilot/release-<digest12>
            autopilot.main(
                ["--stack", "mcp-gateway"],
                env={"REPO": "sphr2k/cloud", "GITHUB_TOKEN": "tok"},
                root=root,
                api_factory=lambda repo, tok: api,
                ghcr_factory=fake_ghcr(NEW_DIGEST, ["bring", "youtube-media", "extra"]),
            )
            expected_branch = f"autopilot/mcp-gateway-release-{NEW_DIGEST[7:19]}"
            self.assertEqual(api.main_commits, [])
            self.assertEqual(api.dispatches, [])
            self.assertEqual(len(api.prs), 1)
            self.assertEqual(api.prs[0]["head"], expected_branch)
            self.assertEqual(api.prs[0]["base"], "main")
            self.assertIn("extra", api.prs[0]["body"])

            # Re-running does not open a duplicate PR.
            autopilot.main(
                ["--stack", "mcp-gateway"],
                env={"REPO": "sphr2k/cloud", "GITHUB_TOKEN": "tok"},
                root=root,
                api_factory=lambda repo, tok: api,
                ghcr_factory=fake_ghcr(NEW_DIGEST, ["bring", "youtube-media", "extra"]),
            )
            self.assertEqual(len(api.prs), 1)

    def test_non_gateway_stack_uses_stack_prefixed_pr_branch(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            self.write_stack(root, "alpha", "ghcr.io/sphr2k/alpha-release:main", portalConfig=PORTAL)
            api = FakeGitHub(pin_artifact=f"ghcr.io/sphr2k/alpha-release:main@{OLD_DIGEST}")
            # Release is missing 'youtube-media' declared in portal.yaml -> opens PR on autopilot/alpha-release-...
            autopilot.main(
                ["--stack", "alpha"],
                env={"REPO": "sphr2k/cloud", "GITHUB_TOKEN": "tok"},
                root=root,
                api_factory=lambda repo, tok: api,
                ghcr_factory=fake_ghcr(NEW_DIGEST, ["bring"]),
            )
            self.assertEqual(api.prs[0]["head"], f"autopilot/alpha-release-{NEW_DIGEST[7:19]}")
            self.assertEqual(api.main_commits, [])
            self.assertEqual(api.dispatches, [])

    def test_component_of_another_stack_does_not_hold_up_the_gateway(self):
        def run(stack, released):
            api = FakeGitHub(pin_artifact=f"ghcr.io/sphr2k/mcp-release:main@{OLD_DIGEST}")
            autopilot.main(["--stack", stack], env={"REPO": "sphr2k/cloud", "GITHUB_TOKEN": "tok"}, root=root,
                           api_factory=lambda repo, tok: api, ghcr_factory=fake_ghcr(NEW_DIGEST, released))
            return len(api.main_commits), len(api.dispatches), len(api.prs)

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            self.write_stack(root, portalConfig=PORTAL)
            self.write_stack(root, "feed")
            gateway = ["bring", "youtube-media"]
            self.assertEqual(run("mcp-gateway", gateway + ["feed"]), (1, 1, 0))
            self.assertEqual(run("mcp-gateway", gateway + ["feed", "extra"]), (0, 0, 1))
            self.assertEqual(run("feed", gateway + ["feed"]), (1, 1, 0))
            self.assertEqual(run("feed", gateway), (0, 0, 0))

    def test_noop_when_already_pinned_and_dispatched_or_in_progress(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            self.write_stack(root, portalConfig=PORTAL)
            done = {"id": 10, "status": "completed", "conclusion": "success", "head_sha": MAIN_SHA, "display_title": "mcp-gateway"}
            running = {"id": 11, "status": "in_progress", "conclusion": None, "head_sha": "0" * 40, "display_title": "mcp-gateway"}
            for runs, dispatched in (([done], 0), ([running], 0), ([{**running, "display_title": "feed"}, done], 0),
                                     ([{**done, "display_title": "feed"}], 1)):
                api = FakeGitHub(
                    pin_artifact=f"ghcr.io/sphr2k/mcp-release:main@{NEW_DIGEST}",
                    runs=runs,
                )
                autopilot.main(
                    [],
                    env={"REPO": "sphr2k/cloud", "GITHUB_TOKEN": "tok"},
                    root=root,
                    api_factory=lambda repo, tok: api,
                    ghcr_factory=fake_ghcr(NEW_DIGEST, ["bring", "youtube-media"]),
                )
                self.assertEqual(api.main_commits, [])
                self.assertEqual(len(api.dispatches), dispatched)

    def test_takes_every_stack_with_a_release_or_the_named_one(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            self.write_stack(root, "beta", "ghcr.io/sphr2k/beta-release:data-main", components=["data"])
            self.write_stack(root, "alpha", "ghcr.io/sphr2k/alpha-release:main")
            (root / "stacks/network").mkdir()
            seen = []

            def run(stack):
                def factory(repo):
                    head_digest, fetch_json = fake_ghcr(NEW_DIGEST, ["alpha", "data"])(repo)
                    return lambda tag: (seen.append(f"{repo}:{tag}"), head_digest(tag))[1], fetch_json
                seen.clear()
                api = FakeGitHub(pin_artifact=f"ghcr.io/sphr2k/alpha-release:main@{OLD_DIGEST}")
                autopilot.main(["--stack", stack], env={"REPO": "sphr2k/cloud", "GITHUB_TOKEN": "tok"}, root=root,
                               api_factory=lambda repo, tok: api, ghcr_factory=factory)
                return list(seen)

            self.assertEqual(run(""), ["sphr2k/alpha-release:main", "sphr2k/beta-release:data-main"])
            self.assertEqual(run("beta"), ["sphr2k/beta-release:data-main"])
            for unknown in ("../bad", "missing", "network"):
                with self.subTest(unknown), self.assertRaises(SystemExit):
                    run(unknown)


if __name__ == "__main__":
    unittest.main()
