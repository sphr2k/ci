"""Check that a Worker version is published once, for the record of its own commit."""
import os
import unittest
from unittest.mock import patch

import continuous
import finalize
import oci_record
import worker_version
from test_continuous import PREVIOUS, REPO, SOURCE

DIGEST = "sha256:" + "a" * 64
IMAGE = oci_record.repository(REPO)


class Version(unittest.TestCase):
    def publish(self, releases=(), tags=None):
        """Run against an in-memory GitHub and registry. Return the created or completed release and the tags."""
        self.releases = [dict(item) for item in releases]
        self.tags = {"sha-" + SOURCE: DIGEST, "sha-" + PREVIOUS: DIGEST} if tags is None else tags
        self.git = {}

        def github(endpoint, *options, value=None):
            if endpoint.endswith("/releases?per_page=100"):
                return [self.releases]
            if "POST" in options:
                self.releases.append({**value, "id": 7, "immutable": False})
                return self.releases[-1]
            item, = [entry for entry in self.releases if endpoint.endswith(f"/{entry['id']}")]
            if "PATCH" in options:
                item.update(value, immutable=True)
            return item

        def git_tag(repo, version, source, create=False):
            self.assertEqual(self.git.setdefault(version, source) if create else self.git[version], source)

        with patch.object(finalize, "github", github), patch.object(finalize, "ensure_git_tag", git_tag), \
                patch.object(continuous, "require_public_main", return_value=SOURCE), \
                patch.object(continuous, "verified_record") as self.verified, \
                patch.object(oci_record, "resolve", lambda image, tag: self.tags.get(tag)), \
                patch.object(finalize, "alias_exists", lambda artifact, tag: self.tags.get(tag) == artifact["digest"]), \
                patch.object(finalize, "set_alias", lambda artifact, tag: self.tags.update({tag: artifact["digest"]})):
            record = worker_version.publish(REPO, "v0.2.0", {}, "notes")
        self.assertEqual(record, f"{IMAGE}@{DIGEST}")
        return self.releases[-1]

    def test_versions_the_record_of_this_commit(self):
        release = self.publish()
        self.assertEqual((release["target_commitish"], release["draft"]), (SOURCE, False))
        self.assertIn(f"{IMAGE}:v0.2.0@{DIGEST}", release["body"])
        self.assertEqual((self.git, self.tags["v0.2.0"]), ({"v0.2.0": SOURCE}, DIGEST))
        self.verified.assert_called_once_with(REPO, DIGEST, {}, SOURCE)

    def test_completes_an_interrupted_release_at_its_own_commit(self):
        draft = {"id": 5, "tag_name": "v0.2.0", "target_commitish": PREVIOUS, "draft": True, "immutable": False}
        release = self.publish([draft])
        self.assertEqual((len(self.releases), release["id"], release["draft"]), (1, 5, False))
        self.assertEqual(self.git, {"v0.2.0": PREVIOUS})

    def test_reserves_nothing_without_a_promoted_record(self):
        with self.assertRaises(ValueError):
            self.publish(tags={})
        self.assertEqual(self.releases, [])


if __name__ == "__main__":
    unittest.main()
