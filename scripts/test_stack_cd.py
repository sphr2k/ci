import contextlib
import copy
import fcntl
import io
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest import mock

import stack_cd as cd


OLD = "sha256:" + "1" * 64
NEW = "sha256:" + "2" * 64
REF = "registry.example/test/service:main@"
# Consumer policy fixture. It only trusts the single expected artifact.
ADAPTER = '''#!/usr/bin/env python3
import hashlib, json, os, sys, time
args = json.load(sys.stdin)
step = sys.argv[1]
with open("calls", "a") as out:
    print(step, file=out)
if step == "prepare":
    artifact = args["artifact"]
    if artifact and artifact != "registry.example/test/service:main@sha256:" + "2" * 64:
        sys.exit(1)
    print(json.dumps(dict(intent=args, mode=os.getenv("MODE", "reviewed"),
        markers={"terraform_data.release": "sha256:" + "2"*64},
        expires=int(time.time()) + int(os.getenv("TTL", 300)),
        verified=None if os.getenv("UNVERIFIED") else artifact, environment={})))
elif step == "review":
    expected = hashlib.sha256(json.dumps(args, sort_keys=True, separators=(",", ":")).encode()).hexdigest()
    print(json.dumps({"approved": os.getenv("REVIEW", expected)}))
elif step == "readback":
    if os.getenv("FAILED_HEALTH") or not os.path.isfile("stacks/"+args["stack"]+"/terraform.tfstate"):
        sys.exit(1)
else:
    sys.exit(1)
'''


class Stack(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.source = Path(tmp.name).resolve()
        self.env = dict(PATH=os.environ["PATH"], HOME=str(self.source),
                        GITHUB_EVENT_NAME="push", RUNNER_ENVIRONMENT="github-hosted",
                        GITHUB_REF="refs/heads/main", APPLY="true", STACK="network")
        self.git("init", "-q", "-b", "main")
        self.git("config", "user.email", "test@example.org")
        self.git("config", "user.name", "test")
        adapter = self.source / "delivery/stack"
        adapter.parent.mkdir()
        adapter.write_text(ADAPTER)
        adapter.chmod(0o700)
        self.root = self.source / "stacks/network"
        self.app = self.source / "stacks/service"
        for root in (self.root, self.app):
            root.mkdir(parents=True)
            (root / ".terraform.lock.hcl").touch()
        (self.source / "README").touch()
        self.commit()

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.source, env=self.env).decode().strip()

    def commit(self):
        self.git("add", "stacks", "delivery", "README", ":!*.tfstate*", ":!**/.terraform/**")
        self.git("commit", "-qm", "fixture")
        self.env["GITHUB_SHA"] = self.git("rev-parse", "HEAD")
        self.env["BASE"] = self.git("rev-parse", "HEAD^") if self.git("rev-list", "--count", "HEAD") != "1" else ""

    def run_stack(self, **kw):
        return cd.deploy(self.source, {**self.env, **kw}, lambda: self.env["GITHUB_SHA"])

    def change_network(self):
        (self.root / "main.tf").write_text('resource "terraform_data" "network" { input = "secret-canary" }\n')
        self.commit()

    def test_context(self):
        self.change_network()
        for key, value in (("GITHUB_REF", "refs/heads/topic"), ("BASE", "a"*40),
                           ("GITHUB_SHA", "b"*40), ("GITHUB_EVENT_NAME", "pull_request_target"),
                           ("GITHUB_EVENT_NAME", "pull_request"), ("RUNNER_ENVIRONMENT", "self-hosted"),
                           ("STACK", "../other")):
            with self.subTest(key=key), self.assertRaises(cd.Refused):
                self.run_stack(**{key: value})
        self.assertFalse((self.source / "calls").exists())

    def test_infrastructure(self):
        self.change_network()
        self.assertEqual(self.run_stack(STACK="service"), "unaffected")
        self.assertFalse((self.source / "calls").exists())
        with self.assertRaises(cd.Refused):
            self.run_stack(TTL="1")
        with self.assertRaises(cd.Refused):
            self.run_stack(REVIEW="changed")
        self.assertEqual(self.run_stack(APPLY="false"), "planned")
        self.assertFalse((self.root / "terraform.tfstate").exists())
        self.assertEqual(self.run_stack(), "verified")
        self.assertFalse((self.app / "terraform.tfstate").exists())
        with self.assertRaisesRegex(cd.Refused, "readback"):
            self.run_stack(FAILED_HEALTH="yes")
        self.assertEqual(self.run_stack(), "verified")

    def test_interrupted_apply_and_recovery(self):
        config = self.root / "main.tf"
        config.write_text('''resource "terraform_data" "first" { input = "secret-canary" }
resource "terraform_data" "second" {
  depends_on = [terraform_data.first]
  provisioner "local-exec" {
    command = "echo secret-canary >&2 && exit 1"
  }
}
''')
        self.commit()
        output = io.StringIO()
        with contextlib.redirect_stdout(output), contextlib.redirect_stderr(output):
            with self.assertRaisesRegex(cd.Refused, "apply") as caught:
                self.run_stack()
        self.assertNotIn("secret-canary", output.getvalue() + str(caught.exception))
        self.assertNotIn("readback", (self.source / "calls").read_text())
        def first_id():
            state = json.loads((self.root / "terraform.tfstate").read_bytes())
            return next(r for r in state["resources"] if r["name"] == "first")["instances"][0]["attributes"]["id"]
        prior = first_id()
        config.write_text(config.read_text().replace("exit 1", "exit 0"))
        self.commit()
        self.assertEqual(self.run_stack(), "verified")
        self.assertEqual(first_id(), prior)

    def test_untracked_lock(self):
        self.change_network()
        self.git("rm", "--cached", "stacks/network/.terraform.lock.hcl")
        with self.assertRaisesRegex(cd.Refused, "ls-files"):
            self.run_stack()

    def test_nested_root(self):
        self.change_network()
        nested = self.root / "tofu"
        nested.mkdir()
        (nested / ".terraform.lock.hcl").touch()
        with self.assertRaisesRegex(cd.Refused, "ambiguous"):
            self.run_stack()
        (self.root / ".terraform.lock.hcl").unlink()
        (self.root / "main.tf").rename(nested / "main.tf")
        self.commit()
        self.assertEqual(self.run_stack(APPLY="false"), "planned")

    def test_failed_backend_write(self):
        from http.server import BaseHTTPRequestHandler, HTTPServer
        from threading import Thread

        # No provider, existing backend, or external network. Lose persistence
        # only once the local create hook has produced an observable effect.
        marker = self.root / "created"
        remote = dict(state=None, locked=False, reject=True, failures=0, unlocks=0)

        class Backend(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_GET(self):
                self.send_response(200 if remote["state"] else 404)
                self.end_headers()
                if remote["state"]:
                    self.wfile.write(remote["state"])

            def do_POST(self):
                body = self.rfile.read(int(self.headers["Content-Length"]))
                path = self.path.split("?")[0]
                status = 200
                if path == "/lock" and not remote["locked"]:
                    remote["locked"] = True
                elif path == "/unlock" and remote["locked"]:
                    remote["locked"] = False
                    remote["unlocks"] += 1
                elif path == "/state" and remote["locked"]:
                    if marker.exists() and remote["reject"]:
                        remote["failures"] += 1
                        status = 403
                    else:
                        remote["state"] = body
                else:
                    status = 400
                self.send_response(status)
                self.end_headers()

        server = HTTPServer(("127.0.0.1", 0), Backend)
        self.addCleanup(server.server_close)
        thread = Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(server.shutdown)
        url = f"http://127.0.0.1:{server.server_port}"
        (self.root / "main.tf").write_text('''terraform {
  backend "http" {
    address = "URL/state"
    lock_address = "URL/lock"
    unlock_address = "URL/unlock"
    lock_method = "POST"
    unlock_method = "POST"
    retry_max = 0
  }
}
resource "terraform_data" "existing" { input = "seed" }
resource "terraform_data" "created" {
  input = "secret-canary"
  provisioner "local-exec" {
    command = "echo created >> created"
  }
}
'''.replace("URL", url))
        config = self.root / "main.tf"
        complete = config.read_text()
        config.write_text(complete.split('resource "terraform_data" "created"')[0])
        for args in (["init", "-lockfile=readonly"], ["apply", "-auto-approve"]):
            subprocess.run(["tofu", *args], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL, check=True, timeout=30)
        original = json.loads(remote["state"])
        self.assertEqual(original["resources"][0]["name"], "existing")
        config.write_text(complete)
        self.commit()
        with self.assertRaisesRegex(cd.Refused, "tofu failed during apply") as failure:
            self.run_stack()
        self.assertNotIn("secret-canary", str(failure.exception))
        self.assertNotIn("readback", (self.source / "calls").read_text())
        self.assertGreater(remote["failures"], 0)
        self.assertFalse(remote["locked"])
        self.assertGreaterEqual(remote["unlocks"], 2)
        self.assertEqual(marker.read_text(), "created\n")
        recovery = self.root / "errored.tfstate"
        snapshot = json.loads(recovery.read_bytes())
        self.assertEqual([r["name"] for r in snapshot["resources"]], ["created", "existing"])
        self.assertEqual(json.loads(remote["state"]), original)
        self.assertEqual(snapshot["lineage"], original["lineage"])
        self.assertGreater(snapshot["serial"], original["serial"])
        with self.assertRaisesRegex(cd.Refused, "unresolved local recovery"):
            self.run_stack()
        # A reviewed test-only restore. Never perform this automatically in CD.
        remote["reject"] = False
        for args in (["init", "-lockfile=readonly"], ["state", "push", "errored.tfstate"],
                     ["plan", "-detailed-exitcode"]):
            subprocess.run(["tofu", *args], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL, check=True, timeout=30)
        self.assertEqual(json.loads(remote["state"])["lineage"], snapshot["lineage"])
        self.assertFalse(remote["locked"])
        self.assertEqual(marker.read_text(), "created\n")

    def test_state_lock(self):
        self.change_network()
        self.assertEqual(self.run_stack(), "verified")
        with (self.root / "terraform.tfstate").open("r+") as state:
            # OpenTofu uses POSIX record locks. Linux flock locks are independent.
            fcntl.lockf(state, fcntl.LOCK_EX | fcntl.LOCK_NB)
            with mock.patch.object(cd, "LOCK_TIMEOUT", "-lock-timeout=0s"), self.assertRaises(cd.Refused):
                self.run_stack()
        self.assertEqual(self.run_stack(), "verified")

    def test_stale_and_tampered(self):
        self.change_network()
        current = mock.Mock(side_effect=[self.env["GITHUB_SHA"]]*2 + ["stale"])
        with self.assertRaisesRegex(cd.Refused, "stale main"):
            cd.deploy(self.source, self.env, current)
        real = cd.command
        def tamper(args, *rest):
            result = real(args, *rest)
            if args[1] == "show":
                Path(args[-1]).write_bytes(b"replacement")
            return result
        with mock.patch.object(cd, "command", tamper), self.assertRaisesRegex(cd.Refused, "changed saved plan"):
            self.run_stack()
        self.assertFalse((self.root / "terraform.tfstate").exists())

    def test_preview(self):
        self.env.update(STACK="service", MODE="automatic", APPLY="false", GITHUB_EVENT_NAME="workflow_dispatch")
        pin = self.app / "release-pin.json"
        old = json.dumps({"artifact": REF + OLD})
        pin.write_text(old)
        (self.app / "main.tf").write_text('''resource "terraform_data" "release" {
  triggers_replace = [split("@", jsondecode(file("release-pin.json")).artifact)[1], "binding"]
}
''')
        self.commit()
        base = self.env["GITHUB_SHA"]
        for args in (["init", "-lockfile=readonly"], ["apply", "-auto-approve"]):
            subprocess.run(["tofu", *args], cwd=self.app, env=self.env, stdout=subprocess.DEVNULL, check=True)
        before = (self.app / "terraform.tfstate").read_bytes()
        pin.write_text(json.dumps({"artifact": REF + NEW}))
        self.commit()
        merge = self.git("commit-tree", "HEAD^{tree}", "-p", base, "-p", "HEAD", "-m", "preview")
        (self.source / "README").write_text("extra")
        self.commit()
        bad = self.git("commit-tree", "HEAD^{tree}", "-p", base, "-p", "HEAD", "-m", "extra")
        self.git("checkout", "-q", "--detach", base)
        self.env.update(GITHUB_SHA=base)
        capture = mock.Mock(return_value=True)
        def preview(revision, **env):
            return cd.deploy(self.source, self.env | env, lambda: base, preview=revision, inspect_review=capture)
        for sha, env in [(bad, {}), (merge, {"APPLY": "true"}), (merge, {"GITHUB_EVENT_NAME": "push"})]:
            with self.assertRaises(cd.Refused):
                preview(sha, **env)
        self.assertFalse((self.source / "calls").exists())
        self.assertEqual(preview(merge), "planned")
        review = json.loads(capture.call_args.args[0])
        self.assertEqual(review["intent"], dict(stack="service", base=base, head=merge, artifact=REF + NEW, apply=False))
        self.assertEqual(review["effects"]["resource_changes"][0]["change"]["after"]["triggers_replace"][0], NEW)
        self.assertEqual(pin.read_text(), old)
        capture.return_value = False
        with self.assertRaisesRegex(cd.Refused, "comparison"):
            preview(merge)
        self.assertEqual(pin.read_text(), old)
        self.git("checkout", "-q", "--detach", merge)
        with self.assertRaisesRegex(cd.Refused, "comparison"):
            cd.deploy(self.source, self.env | dict(GITHUB_SHA=merge, APPLY="true"), lambda: merge,
                      inspect_review=capture)
        self.assertEqual(before, (self.app / "terraform.tfstate").read_bytes())

    def test_release(self):
        self.env.update(STACK="service", MODE="automatic")
        pin = self.app / "release-pin.json"
        pin.write_text(json.dumps({"artifact": REF + OLD}))
        (self.app / "main.tf").write_text('''resource "terraform_data" "release" {
  triggers_replace = [split("@", jsondecode(file("release-pin.json")).artifact)[1], "binding"]
}
''')
        self.commit()
        for args in (["init", "-lockfile=readonly"], ["apply", "-auto-approve"]):
            subprocess.run(["tofu", *args], cwd=self.app, env=self.env, stdout=subprocess.DEVNULL, check=True)
        for ref in (REF[:-1], REF + OLD, REF + NEW):
            pin.write_text(json.dumps({"artifact": ref}))
            self.commit()
            if ref != REF + NEW:
                with self.assertRaises(cd.Refused):
                    self.run_stack()
        with self.assertRaisesRegex(cd.Refused, "unverified"):
            self.run_stack(UNVERIFIED="1")
        self.assertEqual(self.run_stack(), "verified")
        before = (self.app / "terraform.tfstate").read_bytes()
        self.assertEqual(self.run_stack(), "verified")
        self.assertEqual(before, (self.app / "terraform.tfstate").read_bytes())
        state = json.loads((self.app / "terraform.tfstate").read_bytes())
        self.assertEqual(state["resources"][0]["instances"][0]["attributes"]["triggers_replace"]["value"][0], NEW)
        self.assertFalse((self.root / "terraform.tfstate").exists())

    def test_provisioners_need_consumer_approval(self):
        pin = self.app / "release-pin.json"
        pin.write_text(json.dumps({"artifact": REF + NEW}))
        (self.app / "main.tf").write_text('''resource "terraform_data" "release" {
  triggers_replace = ["initial"]
  provisioner "local-exec" {
    when = destroy
    command = "exit 1"
  }
}
''')
        self.commit()
        pin.write_text(json.dumps({"artifact": REF + OLD}))
        self.commit()
        pin.write_text(json.dumps({"artifact": REF + NEW}))
        self.commit()
        with self.assertRaisesRegex(cd.Refused, "unreviewed marker provisioner"):
            self.run_stack(STACK="service", MODE="automatic")

    def test_confirmation_only_admits_exact_digest_and_postcondition(self):
        path = Path(__file__).resolve().parents[1] / "tests/fixtures/worker-confirmation-plan.json"
        plan = json.loads(path.read_text())
        marker = "terraform_data.release"
        markers = {marker: "sha256:" + "b" * 64}
        contract = {marker: {"module": "confirmation", "worker": "fixture",
                             "program": ["/bin/sh", "./readback.sh"]}}

        def validate(candidate):
            admitted, deferred = cd.confirmation_changes(candidate, markers, contract)
            cd.automatic(cd.effects(candidate, deferred), markers, admitted)

        validate(plan)
        candidate = copy.deepcopy(plan)
        next(item for item in candidate["resource_changes"] if item["mode"] == "data")["change"]["after"]["query"]["digest"] = NEW
        with self.assertRaisesRegex(cd.Refused, "unexpected readback query"):
            validate(candidate)
        candidate = copy.deepcopy(plan)
        candidate["checks"] = [c for c in candidate["checks"] if c["status"] != "unknown"]
        with self.assertRaisesRegex(cd.Refused, "missing deferred readback postcondition"):
            validate(candidate)

    def test_unknown_drift_and_deletion(self):
        for change in ({"resource_drift": [1], "resource_changes": []},
                       {"resource_drift": [], "resource_changes": [{"address":"other","change":{"actions":["delete"]}}]}):
            with self.assertRaises(cd.Refused):
                cd.automatic(dict(output_changes={}, **change), {"terraform_data.release": NEW})
        self.assertTrue(cd.unknown([False, {"value": True}]))
        with self.assertRaises(cd.Refused):
            cd.effects({"errored": False, "format_version": "1.2", "checks":[{"status":"unknown"}]})
