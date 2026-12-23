"""Check which revisions a derived Worker policy trusts."""
import json
import unittest
from unittest.mock import patch

import finalize
import image_build
import oci_record
import package_build
import qualify
import worker_policy
from test_continuous import PIN, PREVIOUS, REPO

DIGEST = "sha256:" + "a" * 64


class Policy(unittest.TestCase):
    def derive(self, previous):
        policy = worker_policy.derive(REPO, ["demo"], [], PIN, previous)
        return policy["qualifiers"][qualify.WORKFLOW], policy["components"]["demo"]["builders"]

    def test_previous_revision_qualifies_but_never_builds(self):
        builders = {package_build.WORKFLOW: [PIN]}
        self.assertEqual(self.derive(None), ([PIN], builders))
        self.assertEqual(self.derive(PIN), ([PIN], builders))
        self.assertEqual(self.derive(PREVIOUS), ([PIN, PREVIOUS], builders))

    def test_images_are_built_by_the_image_workflow(self):
        components = worker_policy.derive(REPO, ["demo"], ["runtime"], PIN, PREVIOUS)["components"]
        self.assertEqual(components["runtime"]["builders"], {image_build.WORKFLOW: [PIN]})
        self.assertEqual({name: spec["kind"] for name, spec in components.items()}, {"demo": "oci", "runtime": "image"})
        with self.assertRaises(ValueError):
            worker_policy.derive(REPO, ["demo"], ["demo"], PIN)

    def predecessor(self, workflow=qualify.WORKFLOW, status="ahead"):
        record = {"qualification": {"workflow": workflow, "revision": PREVIOUS}}
        answers = [{"protected": True, "commit": {"sha": PIN}},
                   {"status": status, "merge_base_commit": {"sha": PREVIOUS}}]
        with patch.object(oci_record, "resolve", return_value=DIGEST), \
                patch.object(oci_record, "payload", return_value=json.dumps(record).encode()), \
                patch.object(finalize, "github", side_effect=answers) as github:
            result = worker_policy.predecessor(REPO)
        self.assertEqual(github.call_args_list[0].args, ("repos/sphr2k/ci/branches/main",))
        return result

    def test_previous_revision_must_be_on_ci_main(self):
        self.assertEqual(self.predecessor(), PREVIOUS)
        with self.assertRaises(ValueError):
            self.predecessor(status="diverged")
        with self.assertRaises(ValueError):
            self.predecessor(workflow="sphr2k/ci/.github/workflows/other.yml")

    def test_first_release_has_no_predecessor(self):
        with patch.object(oci_record, "resolve", return_value=None):
            self.assertIsNone(worker_policy.predecessor(REPO))


if __name__ == "__main__":
    unittest.main()
