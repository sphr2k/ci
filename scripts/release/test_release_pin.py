from contextlib import nullcontext
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import release_pin

DIGEST, COMPONENT = "sha256:" + "a" * 64, "sha256:" + "c" * 64
PIN = f"ghcr.io/sphr2k/mcp-release:main@{DIGEST}"
OLD, MINIMUM, NEW = "1" * 40, "2" * 40, "3" * 40


def pin(artifact=PIN):
    return json.dumps({"artifact": artifact})


class ReleasePinTest(unittest.TestCase):
    def test_repository_and_channel_follow_from_the_pin(self):
        self.assertEqual(release_pin.parse(pin()), ("sphr2k/mcp", "main", DIGEST))
        self.assertEqual(release_pin.parse(pin(f"ghcr.io/o/r.x-release:data-main@{DIGEST}")), ("o/r.x", "data-main", DIGEST))
        for bad in ("{}", json.dumps({"artifact": PIN, "extra": 1}), pin(PIN.replace("-release", "")), pin(PIN[:-1]),
                    pin(PIN.replace("ghcr.io", "example.org")), pin(PIN.replace("sphr2k/", "../")), pin(None),
                    pin()[:-1] + ', "artifact": "x"}', " " * 4097):
            with self.subTest(bad[:60]), self.assertRaises(ValueError):
                release_pin.parse(bad)


class ReferencesTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.write("delivery/ci-minimum-revision", MINIMUM + "\n")
        self.write("stacks/alpha/release-pin.json", pin())

    def write(self, path, text):
        file = self.root / path
        file.parent.mkdir(parents=True, exist_ok=True)
        file.write_text(text)

    def record(self, qualifier=NEW, builder=NEW, workflow="build-oci-packages.yml", names=("alpha",), image=True):
        def signer(workflow, revision=NEW):
            return {"workflow": "sphr2k/ci/.github/workflows/" + workflow, "revision": revision}

        def artifact(name, signed):
            return {"repository": f"ghcr.io/sphr2k/mcp/{name}", "digest": COMPONENT, "build": {"signer": signed}}
        artifacts = {name: artifact(name, signer(workflow, builder)) for name in names}
        if image:
            artifacts["runtime"] = artifact("runtime", signer("docker-oci.yml"))
        return {"sourceRevision": "b" * 40, "qualification": signer("qualify-continuous.yml", qualifier),
                "artifacts": artifacts}

    def verify(self, record, stack="alpha"):
        """Verify against a sphr2k/ci history of OLD, MINIMUM and NEW. Return the references and the rules used."""
        history, used = [OLD, MINIMUM, NEW], []

        def on_main(repo, revision):
            if repo == "sphr2k/ci" and revision not in history:
                raise ValueError("not on main")
        with patch.object(release_pin.oci_record, "payload", return_value=json.dumps(record).encode()), \
                patch.object(release_pin.continuous, "read_record", json.loads), \
                patch.object(release_pin.continuous, "is_ancestor",
                             lambda repo, older, newer: history.index(older) < history.index(newer)), \
                patch.object(release_pin.continuous, "verified_record",
                             lambda repo, digest, rules: (used.append(rules), record)[1]), \
                patch.object(release_pin.registry_verify, "pinned_trusted_root", nullcontext), \
                patch.object(release_pin.finalize, "require_main_ancestor", on_main):
            return release_pin.references(self.root, stack), used[0]

    def test_signatures_are_checked_against_exactly_the_claimed_revisions(self):
        self.write("stacks/beta/release-pin.json", pin())  # The release is shared.
        references, rules = self.verify(self.record(builder=MINIMUM))
        self.assertEqual(references["alpha"], f"ghcr.io/sphr2k/mcp/alpha@{COMPONENT}")
        self.assertEqual(list(rules["qualifiers"].values()), [[NEW]])
        self.assertEqual({name: (spec["kind"], *spec["builders"].values()) for name, spec in rules["components"].items()},
                         {"alpha": ("oci", [MINIMUM]), "runtime": ("image", [NEW])})

    def test_rejects_untrusted_revisions_and_workflows(self):
        for change in ({"qualifier": OLD}, {"builder": OLD}, {"qualifier": "4" * 40}, {"builder": "main"},
                       {"workflow": "other.yml"}, {"workflow": "qualify-continuous.yml"}):
            with self.subTest(change), self.assertRaises(ValueError):
                self.verify(self.record(image=False, **change))

    def test_only_a_shared_release_may_carry_more_components(self):
        more = self.record(names=("alpha", "beta"), image=False)
        with self.assertRaises(ValueError):
            self.verify(more)
        self.write("stacks/beta/release-pin.json", pin())
        self.verify(more)
        self.write("stacks/alpha/stack.json", '{"components": ["missing"]}')
        with self.assertRaises(ValueError):
            self.verify(more)

    def test_a_portal_declares_every_component_that_no_other_stack_rolls_out(self):
        self.write("stacks/alpha/stack.json", '{"portalConfig": "config/portal.yaml"}')
        self.write("stacks/alpha/config/portal.yaml", "servers:\n  - id: alpha\n    deployment: managed\n"
                   "  - id: elsewhere\n    url: https://example.org\nworkers:\n  - id: tool\n    worker:\n      containerImage: runtime\n")
        self.verify(self.record(names=("alpha", "tool")))
        for names in (("alpha", "tool", "beta"), ("alpha",)):
            with self.subTest(names), self.assertRaises(ValueError):
                self.verify(self.record(names=names))
        self.write("stacks/beta/release-pin.json", pin())
        self.verify(self.record(names=("alpha", "tool", "beta")))

    def test_a_channel_of_its_own_carries_data(self):
        self.write("stacks/index/release-pin.json", pin(PIN.replace(":main", ":data-main")))
        for stack, kind in (("alpha", release_pin.worker_policy.ARTIFACT_TYPE), ("index", release_pin.worker_policy.DATA_TYPE)):
            _, rules = self.verify(self.record(names=(stack,), image=False), stack)
            self.assertEqual(rules["components"][stack]["artifactType"], kind)


if __name__ == "__main__":
    unittest.main()
