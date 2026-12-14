from hashlib import sha1
from io import BytesIO
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import reviewed_delivery


class DeliveryFixture(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        root = Path(temporary.name)
        cwd = Path.cwd()
        self.addCleanup(os.chdir, cwd)
        os.chdir(root)
        Path("delivery").mkdir()
        self.evidence = Path("delivery/evidence.py")
        self.evidence.write_text(
            "import json, os, pathlib\n"
            "assert 'GH_TOKEN' not in os.environ\n"
            "assert os.environ['DELIVERY_INSPECT_STATE'] == 'true'\n"
            "pathlib.Path(os.environ['DELIVERY_READBACK_PATH']).write_text("
            "json.dumps({'revision': os.environ['GITHUB_SHA']}))\n"
        )
        self.revision = "a" * 40
        self.env = {
            **os.environ,
            "GH_TOKEN": "fixture",
            "GITHUB_REPOSITORY": "example/infra",
            "GITHUB_SHA": self.revision,
            "GITHUB_OUTPUT": str(root / "output"),
            "RUNNER_TEMP": str(root),
            "DELIVERY_MODULE": "delivery.evidence",
            "DELIVERY_INSPECT_STATE": "true",
            "DELIVERY_APPROVED_EFFECTS": "",
            "GITHUB_EVENT_NAME": "workflow_dispatch",
            "GITHUB_REF": "refs/heads/main",
        }

class ReviewedDeliveryTests(DeliveryFixture):
    def test_readback_runs_module_and_exports_one_evidence_path(self):
        with patch.object(reviewed_delivery, "current_main", return_value=self.revision), patch(
            "reviewed_delivery.subprocess.check_output", return_value=self.revision + "\n"
        ):
            self.assertEqual(reviewed_delivery.run("readback", self.env), 0)

        output = Path(self.env["GITHUB_OUTPUT"]).read_text()
        self.assertTrue(output.startswith("path="))
        artifact = Path(output.removeprefix("path=").strip())
        self.assertEqual(json.loads(artifact.read_text()), {"revision": self.revision})

    def test_readback_does_not_export_evidence_from_wrong_revision(self):
        self.evidence.write_text(self.evidence.read_text().replace("os.environ['GITHUB_SHA']", "'wrong'"))
        with patch.object(reviewed_delivery, "current_main", return_value=self.revision), patch(
            "reviewed_delivery.subprocess.check_output", return_value=self.revision + "\n"
        ):
            with self.assertRaisesRegex(ValueError, "dispatched revision"):
                reviewed_delivery.run("readback", self.env)
        self.assertFalse(Path(self.env["GITHUB_OUTPUT"]).exists())

    def test_rejects_stale_dispatch_before_module_execution(self):
        with patch.object(reviewed_delivery, "current_main", return_value="b" * 40), patch(
            "reviewed_delivery.subprocess.check_output", return_value=self.revision + "\n"
        ), patch("reviewed_delivery.subprocess.call") as invoke:
            with self.assertRaisesRegex(ValueError, "current main tip"):
                reviewed_delivery.run("rollout", self.env)
        invoke.assert_not_called()

    def test_rejects_mismatched_checkout_before_api_request(self):
        with patch.object(reviewed_delivery, "current_main") as current, patch(
            "reviewed_delivery.subprocess.check_output", return_value="b" * 40 + "\n"
        ):
            with self.assertRaisesRegex(ValueError, "must match the checkout"):
                reviewed_delivery.run("rollout", self.env)
        current.assert_not_called()

    def test_rejects_shell_input_and_invalid_approval(self):
        with self.assertRaisesRegex(ValueError, "Invalid delivery module"):
            reviewed_delivery.run("rollout", {**self.env, "DELIVERY_MODULE": "delivery.evidence; env"})
        with self.assertRaisesRegex(ValueError, "Invalid approved effects"):
            reviewed_delivery.run("rollout", {**self.env, "DELIVERY_APPROVED_EFFECTS": "bad"})

    def test_rollout_passes_approved_digest_to_module(self):
        env = {**self.env, "DELIVERY_APPROVED_EFFECTS": "b" * 64}
        with patch.object(reviewed_delivery, "current_main", return_value=self.revision), patch(
            "reviewed_delivery.subprocess.check_output", return_value=self.revision + "\n"
        ), patch("reviewed_delivery.subprocess.call", return_value=0) as invoke:
            self.assertEqual(reviewed_delivery.run("rollout", env), 0)
        self.assertEqual(invoke.call_args.args[0][-2:], ["-m", "delivery.evidence"])
        self.assertEqual(invoke.call_args.kwargs["env"]["DELIVERY_APPROVED_EFFECTS"], "b" * 64)

    def test_default_mode_passes_the_verified_main_tip_to_the_caller(self):
        with patch.object(reviewed_delivery, "current_main", return_value=self.revision), patch(
            "reviewed_delivery.subprocess.check_output", return_value=self.revision + "\n"
        ), patch("reviewed_delivery.subprocess.call", return_value=0) as invoke:
            self.assertEqual(reviewed_delivery.run("rollout", self.env), 0)
        self.assertEqual(invoke.call_args.kwargs["env"]["DELIVERY_DESIRED_SHA"], self.revision)


class ExactSourceTests(DeliveryFixture):
    def setUp(self):
        super().setUp()
        self.workspace = Path.cwd()
        self.runner_temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.runner_temp.cleanup)
        self.desired = "b" * 40
        self.digest = "sha256:" + "1" * 64
        self.pin = ('{ "artifact": "registry.example/release:main@' + self.digest + '" }\r\n').encode()
        self.exact_env = {
            **self.env,
            "GITHUB_WORKSPACE": str(self.workspace),
            "GITHUB_EVENT_NAME": "workflow_dispatch",
            "GITHUB_REF": "refs/heads/delivery-executor",
            "DELIVERY_STACK": "demo",
            "DELIVERY_EXACT_SOURCE": "true",
            "RUNNER_TEMP": self.runner_temp.name,
        }
        self.objects = {}
        self.addCleanup(patch.stopall)
        self.check_output = patch.object(
            reviewed_delivery.subprocess, "check_output", return_value=self.revision + "\n"
        ).start()
        self.main = patch.object(reviewed_delivery, "current_main", return_value=self.desired).start()
        patch.object(reviewed_delivery, "github_object", side_effect=self.fake_object).start()

    def fake_object(self, repository, token, resource, accept="application/vnd.github+json"):
        self.assertEqual((repository, token), ("example/infra", "fixture"))
        data = self.objects[resource]
        if resource.startswith("blobs/"):
            self.assertEqual(accept, "application/vnd.github.raw+json")
        else:
            data = json.dumps(data).encode()
        return BytesIO(data)

    def store_tree(self, entries):
        order = sorted(entries, key=lambda entry: entry[0] + ("/" if entry[2] == "tree" else ""))
        raw = b"".join(
            f"{mode.lstrip('0')} {name}\0".encode() + bytes.fromhex(oid)
            for name, mode, _, oid in order
        )
        oid = sha1(f"tree {len(raw)}\0".encode() + raw).hexdigest()
        self.objects[f"trees/{oid}"] = {
            "sha": oid,
            "truncated": False,
            "tree": [
                {"path": name, "mode": mode, "type": kind, "sha": child}
                for name, mode, kind, child in reversed(order)
            ],
        }
        return oid

    def store_commit(self, revision, pin, mode="100644", kind="blob", siblings=(), pin_path="release-pin.json"):
        oid = sha1(f"blob {len(pin)}\0".encode() + pin).hexdigest()
        self.objects[f"blobs/{oid}"] = pin
        stack = self.store_tree([(pin_path, mode, kind, oid), *siblings])
        stacks = self.store_tree([("demo", "040000", "tree", stack)])
        root = self.store_tree([
            ("stacks", "040000", "tree", stacks),
            ("stacks.extra", "100644", "blob", "8" * 40),
        ])
        self.objects[f"commits/{revision}"] = {"sha": revision, "tree": {"sha": root}}

    def set_pins(self):
        self.store_commit(self.revision, b"old\n")
        self.store_commit(self.desired, self.pin)

    def test_exact_readback_exports_matching_evidence_and_cleans_pin(self):
        self.set_pins()
        self.evidence.write_text(
            "import json, os, pathlib\n"
            "assert 'GH_TOKEN' not in os.environ\n"
            "pin = pathlib.Path(os.environ['DELIVERY_PIN_PATH'])\n"
            "assert pin.is_absolute() and not pin.is_relative_to(pathlib.Path.cwd())\n"
            f"assert pin.read_bytes() == {self.pin!r}\n"
            "evidence = dict(revision=os.environ['GITHUB_SHA'],"
            " desired_revision=os.environ['DELIVERY_DESIRED_SHA'],"
            " release_digest=json.loads(pin.read_bytes())['artifact'].split('@')[1])\n"
            "pathlib.Path(os.environ['DELIVERY_READBACK_PATH']).write_text(json.dumps(evidence))\n"
        )
        self.assertEqual(reviewed_delivery.run("readback", self.exact_env), 0)
        self.assertEqual(self.main.call_count, 3)
        output = Path(self.env["GITHUB_OUTPUT"]).read_text()
        artifact = Path(output.removeprefix("path=").strip())
        self.assertEqual(json.loads(artifact.read_text()), {
            "revision": self.revision, "desired_revision": self.desired, "release_digest": self.digest,
        })
        self.assertFalse(list(Path(self.runner_temp.name).glob("delivery-pin-*")))

    def test_exact_rollout_checks_main_before_and_after(self):
        self.set_pins()
        for values, expected_calls in (
            ([self.desired, self.revision], 0),
            ([self.desired, self.desired, self.revision], 1),
        ):
            with self.subTest(values=values), patch.object(reviewed_delivery.subprocess, "call", return_value=0) as call:
                self.main.side_effect = values
                with self.assertRaisesRegex(ValueError, "Current main changed"):
                    reviewed_delivery.run("rollout", self.exact_env)
                self.assertEqual(call.call_count, expected_calls)

    def test_exact_readback_rejects_missing_or_mismatched_evidence(self):
        self.set_pins()
        valid = {"revision": self.revision, "desired_revision": self.desired, "release_digest": self.digest}
        for key in valid:
            for replacement in ({}, {key: "wrong"}):
                evidence = {field: value for field, value in valid.items() if field != key} | replacement
                with self.subTest(evidence=evidence):
                    self.evidence.write_text(
                        "import os, pathlib\n"
                        f"pathlib.Path(os.environ['DELIVERY_READBACK_PATH']).write_text({json.dumps(evidence)!r})\n"
                    )
                    with self.assertRaises(ValueError):
                        reviewed_delivery.run("readback", self.exact_env)
                    self.assertFalse(Path(self.env["GITHUB_OUTPUT"]).exists())

    def test_exact_source_rejects_changes_outside_pin_and_nonregular_pins(self):
        sibling = ("tool.py", "100644", "blob", "7" * 40)
        self.store_commit(self.revision, b"old", siblings=[sibling])
        for settings in (
            {"siblings": []},
            {"siblings": [("tool.py", "100755", "blob", "7" * 40)]},
            {"siblings": [("tool.py", "100644", "blob", "0" * 40)]},
            {"siblings": [sibling, ("submodule", "160000", "commit", "7" * 40)]},
            {"siblings": [sibling], "mode": "100755"},
            {"siblings": [sibling], "mode": "120000"},
        ):
            with self.subTest(settings=settings):
                self.store_commit(self.desired, self.pin, **settings)
                with self.assertRaisesRegex(ValueError, "Only the selected regular release pin"):
                    reviewed_delivery.run("rollout", self.exact_env)

    def test_exact_source_rejects_truncated_or_altered_tree_response(self):
        self.set_pins()
        oid = self.objects[f"commits/{self.desired}"]["tree"]["sha"]
        tree = self.objects[f"trees/{oid}"]
        tree["truncated"] = True
        with self.assertRaisesRegex(ValueError, "Incomplete tree"):
            reviewed_delivery.run("rollout", self.exact_env)
        tree["truncated"] = False
        tree["tree"].pop()
        with self.assertRaisesRegex(ValueError, "does not reproduce"):
            reviewed_delivery.run("rollout", self.exact_env)

    def test_exact_source_rejects_other_dispatch_identity(self):
        for overrides in (
            {"GITHUB_REF": "refs/heads/main"},
            {"GITHUB_EVENT_NAME": "pull_request"},
            {"GITHUB_EVENT_NAME": "push"},
            {"DELIVERY_STACK": "../bad"},
        ):
            with self.subTest(overrides=overrides), self.assertRaisesRegex(ValueError, "delivery-executor"):
                reviewed_delivery.run("rollout", self.exact_env | overrides)
        self.main.assert_not_called()

    def test_exact_source_accepts_identical_pin_and_rejects_missing_or_symlink_source(self):
        self.store_commit(self.desired, self.pin)
        self.store_commit(self.revision, self.pin)
        with patch.object(reviewed_delivery.subprocess, "call", return_value=0) as call:
            self.assertEqual(reviewed_delivery.run("rollout", self.exact_env), 0)
            self.assertEqual(call.call_args.kwargs["env"]["DELIVERY_DESIRED_SHA"], self.desired)
        self.store_commit(self.revision, self.pin, pin_path="renamed.json")
        with self.assertRaises(KeyError):
            reviewed_delivery.run("rollout", self.exact_env)
        self.store_commit(self.revision, self.pin, mode="120000")
        with self.assertRaisesRegex(ValueError, "Only the selected regular release pin"):
            reviewed_delivery.run("rollout", self.exact_env)

    def test_exact_source_rejects_pin_bytes_that_do_not_match_the_tree(self):
        self.set_pins()
        oid = sha1(f"blob {len(self.pin)}\0".encode() + self.pin).hexdigest()
        self.objects[f"blobs/{oid}"] = self.pin + b"\n"
        with self.assertRaisesRegex(ValueError, "Invalid release pin blob"):
            reviewed_delivery.run("rollout", self.exact_env)


class PushToMainTests(DeliveryFixture):
    def setUp(self):
        super().setUp()
        self.addCleanup(patch.stopall)
        patch.object(reviewed_delivery, "current_main", return_value=self.revision).start()
        patch.object(reviewed_delivery.subprocess, "check_output", return_value=self.revision + "\n").start()
        self.call = patch.object(reviewed_delivery.subprocess, "call", return_value=0).start()
        self.env = self.env | {"GITHUB_EVENT_NAME": "push", "GITHUB_REF": "refs/heads/main"}

    def test_push_to_main_runs_the_default_rollout_without_approval(self):
        self.assertEqual(reviewed_delivery.run("rollout", self.env), 0)
        self.call.assert_called_once()
        self.assertEqual(self.call.call_args.kwargs["env"]["DELIVERY_APPROVED_EFFECTS"], "")

    def test_push_to_another_ref_is_rejected(self):
        with self.assertRaisesRegex(ValueError, "push is accepted only"):
            reviewed_delivery.run("rollout", self.env | {"GITHUB_REF": "refs/heads/feature"})
        self.call.assert_not_called()

    def test_push_with_approved_effects_is_rejected(self):
        with self.assertRaisesRegex(ValueError, "push is accepted only"):
            reviewed_delivery.run("rollout", self.env | {"DELIVERY_APPROVED_EFFECTS": "b" * 64})
        self.call.assert_not_called()

    def test_push_is_rejected_for_readback(self):
        with self.assertRaisesRegex(ValueError, "push is accepted only"):
            reviewed_delivery.run("readback", self.env)
        self.call.assert_not_called()

    def test_other_events_are_rejected_in_default_mode(self):
        with self.assertRaisesRegex(ValueError, "accepts only a dispatch or a push"):
            reviewed_delivery.run("rollout", self.env | {"GITHUB_EVENT_NAME": "pull_request"})
        self.call.assert_not_called()
