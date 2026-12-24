import argparse
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from threading import Barrier
from unittest.mock import patch

import finalize


REPO = "example/project"
VERSION = "v0.1.0"
SOURCE = "a" * 40
SHARED = "b" * 40
ROOTS = {kind: "sha256:" + letter * 64 for kind, letter in (("cli", "c"), ("runtime", "d"))}
CHILDREN = {kind: {platform: "sha256:" + str(index) * 64
                   for index, platform in enumerate(platforms)}
            for kind, platforms in finalize.PLATFORMS.items()}
ARCHIVES = {f"operator_{platform.replace('/', '_')}.tar.gz": "sha256:" + letter * 64
            for platform, letter in zip(finalize.PLATFORMS["cli"], "abcd")}


class ReleaseTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.work = Path(temp.name)
        self.values = dict(GITHUB_REPOSITORY=REPO, GITHUB_SHA=SOURCE, GITHUB_RUN_ID="17",
                           GITHUB_RUN_ATTEMPT="1", GITHUB_REF="refs/heads/main", GITHUB_REF_PROTECTED="true",
                           GITHUB_OUTPUT=str(self.work / "github-output"))
        self.writes = []
        self.release = None
        self.fail_alias = False
        self.artifacts = self.work / "assets"
        self.artifacts.mkdir()
        self.args = argparse.Namespace(version=VERSION, binary="operator", shared_revision=SHARED,
                                       release_id="", previous_version="", breaking="false", notes="", cli_qualification="archives",
                                       artifacts="cli runtime", product="", images="{}", oci_only=False, oci_record=False, registry_only_record=False,
                                       cli_image=finalize.artifact_repository(REPO, "cli"), cli_digest=ROOTS["cli"],
                                       runtime_image=finalize.artifact_repository(REPO, "runtime"), runtime_digest=ROOTS["runtime"])

    def api(self, endpoint, method, operation, *, value):
        self.assertEqual(method, "--method")
        if operation == "POST":
            self.assertEqual(endpoint, f"repos/{REPO}/releases")
            self.assertIsNone(self.release)
            self.release = {**value, "id": 27, "assets": []}
            self.writes.append("draft")
        else:
            self.assertEqual(endpoint, f"repos/{REPO}/releases/27")
            self.assertEqual(operation, "PATCH")
            self.release.update(value)
            self.release.update(draft=False, immutable=True)
            self.writes.append("published")
        return self.release

    def alias(self, artifact, version):
        self.assertEqual(version, VERSION)
        if artifact["digest"] == ROOTS["runtime"] and self.fail_alias:
            raise RuntimeError("synthetic registry error after CLI alias")
        self.writes.append(artifact["digest"])

    def fetch(self, record, binary, directory):
        for name in (*ARCHIVES, "checksums.txt"):
            (directory / name).write_text("synthetic")
        return ARCHIVES

    def execute(self, failed_evidence=False, conflict=False):
        with (
            patch.dict(finalize.os.environ, self.values),
            patch.object(finalize, "github", side_effect=self.api),
            patch.object(finalize, "load_index", side_effect=lambda *args: CHILDREN[args[2]]),
            patch.object(finalize, "request_release", side_effect=lambda *args: self.release),
            patch.object(finalize, "require_main_ancestor"),
            patch.object(finalize, "fetch_archives", side_effect=self.fetch),
            patch.object(finalize, "alias_exists", side_effect=ValueError("alias conflict") if conflict else None,
                         return_value=True),
            patch.object(finalize, "verify_artifacts", side_effect=ValueError("missing evidence") if failed_evidence else None),
            patch.object(finalize, "upload_missing", side_effect=lambda *args: self.writes.append("assets")),
            patch.object(finalize, "ensure_git_tag", side_effect=lambda *args, **kw: self.writes.append("tag") if kw else None),
            patch.object(finalize, "set_alias", side_effect=self.alias),
            patch.object(finalize, "verify_published", side_effect=lambda *args: self.writes.append("verified")),
        ):
            finalize.finalize(self.args, self.artifacts)

    def test_failed_or_conflicting_evidence_does_not_create_draft_or_aliases(self):
        for failure in ({"failed_evidence": True}, {"conflict": True}):
            with self.subTest(failure=failure), self.assertRaises(ValueError):
                self.execute(**failure)
            self.assertIsNone(self.release)
            self.assertFalse(self.writes)
            self.assertFalse(Path(self.values["GITHUB_OUTPUT"]).exists())

    def test_draft_uploads_overlap_and_preserve_verified_assets(self):
        names = ("checksums.txt", "release.json", "operator_linux_amd64.tar.gz")
        for name in names:
            (self.artifacts / name).write_bytes(name.encode())

        def metadata(name):
            path = self.artifacts / name
            return dict(name=name, state="uploaded", size=path.stat().st_size, digest=finalize.sha256(path))

        release = {"id": 27, "upload_url": f"https://uploads.github.com/repos/{REPO}/releases/27/assets{{?name,label}}",
                   "assets": [metadata(names[0]), dict(name=names[1], state="starter", size=0, id=31)]}
        both_uploading = Barrier(2, timeout=2)

        def upload(endpoint, *args):
            name = Path(args[-1]).name
            self.assertTrue(endpoint.endswith(f"?name={name}"))
            both_uploading.wait()
            return metadata(name)

        with patch.object(finalize, "command") as command, patch.object(finalize, "github", side_effect=upload) as api:
            finalize.upload_missing(REPO, release, self.artifacts)
            self.assertEqual(api.call_count, 2)
            command.assert_called_once_with("gh", "api", "--method", "DELETE", f"repos/{REPO}/releases/assets/31")

        release["assets"][0]["digest"] = "sha256:" + "0" * 64
        with patch.object(finalize, "command") as command, patch.object(finalize, "github") as api:
            with self.assertRaisesRegex(ValueError, "asset conflict"):
                finalize.upload_missing(REPO, release, self.artifacts)
            command.assert_not_called()
            api.assert_not_called()

    def test_published_release_verifies_every_local_asset_from_one_attestation(self):
        archive = self.artifacts / "operator.tar.gz"
        archive.write_bytes(b"fixture archive")
        published = dict(draft=False, immutable=True, tag_name=VERSION, target_commitish=SOURCE)
        content = {"predicate": {"repository": REPO, "tag": VERSION},
                   "subject": [{"digest": {"sha1": SOURCE}}, {"name": archive.name,
                                "digest": {"sha256": finalize.sha256(archive).removeprefix("sha256:")}}]}

        def verify():
            response = json.dumps({"verificationResult": {"statement": content}})
            with patch.object(finalize, "command", return_value=response) as command:
                finalize.verify_published(REPO, published, VERSION, SOURCE, self.artifacts)
                command.assert_called_once_with("gh", "release", "verify", VERSION, "--repo", REPO,
                                                "--format", "json")

        verify()
        archive.write_bytes(b"changed archive")
        with self.assertRaisesRegex(ValueError, "asset names or digests"):
            verify()
        archive.write_bytes(b"fixture archive")
        content["subject"][0]["digest"]["sha1"] = "0" * 40
        with self.assertRaisesRegex(ValueError, "different source"):
            verify()

    def test_artifact_readback_waits_for_both_families_and_rejects_a_failure(self):
        record = {
            "version": VERSION, "sourceRevision": SOURCE, "sourceRef": "refs/heads/main",
            "evidence": {"runId": "17", "runAttempt": "1", "cliQualification": "archives"},
            "artifacts": {
                kind: {"repository": finalize.artifact_repository(REPO, kind), "digest": ROOTS[kind],
                       "platforms": CHILDREN[kind], "signer": {"workflow": finalize.WORKFLOWS[kind], "revision": SHARED}}
                for kind in ROOTS
            },
        }
        concurrent = Barrier(2, timeout=5)

        def verify(_script, kind, _repository, _digest, _workflow, _revision, *, env, **_kwargs):
            self.assertEqual(env["RELEASE_CLI_ARCHIVES"], str(self.artifacts.resolve()))
            concurrent.wait()
            if kind == "image":
                raise subprocess.CalledProcessError(1, "verify runtime")

        with (
            patch.object(finalize, "load_index", side_effect=lambda *args: CHILDREN[args[2]]),
            patch.object(finalize, "command", side_effect=verify),
            self.assertRaises(subprocess.CalledProcessError),
        ):
            finalize.verify_artifacts(REPO, record, cli_archives=self.artifacts)

    def test_partial_publication_resumes_exact_original_source_and_attempt(self):
        self.fail_alias = True
        with self.assertRaisesRegex(RuntimeError, "synthetic registry error"):
            self.execute()
        self.assertTrue(self.release["draft"])
        self.assertFalse(Path(self.values["GITHUB_OUTPUT"]).exists())
        self.assertEqual(self.writes, ["draft", "assets", "tag", ROOTS["cli"]])
        self.values.update(GITHUB_SHA="f" * 40, GITHUB_RUN_ATTEMPT="2")
        self.args.release_id = "27"
        self.fail_alias = False
        self.execute()
        record = json.loads((self.artifacts / "release.json").read_text())
        self.assertEqual(record["sourceRevision"], SOURCE)
        self.assertEqual(record["evidence"], {"runId": "17", "runAttempt": "1", "cliQualification": "archives"})
        self.assertEqual(self.writes[-6:], ["assets", "tag", ROOTS["cli"], ROOTS["runtime"], "published", "verified"])
        self.assertEqual(self.writes.count("draft"), 1)
        self.assertEqual(Path(self.values["GITHUB_OUTPUT"]).read_text(),
                         f"version={VERSION}\nsource-revision={SOURCE}\n")

    def test_oci_only_publication_retains_verification_and_resumes_reserved_format(self):
        self.args.oci_only = True
        self.fail_alias = True
        with self.assertRaisesRegex(RuntimeError, "synthetic registry error"):
            self.execute()
        self.assertEqual({p.name for p in self.artifacts.iterdir()}, {"release.json"})
        self.args.release_id = "27"
        self.args.oci_only = False
        self.fail_alias = False
        self.execute()
        self.assertEqual({p.name for p in self.artifacts.iterdir()}, {"release.json"})
        record = json.loads((self.artifacts / "release.json").read_text())
        self.assertEqual(record["cliDistribution"], "oci-only")
        self.assertNotIn("archives", record)
        record["archives"] = ARCHIVES
        with self.assertRaisesRegex(ValueError, "must not list"):
            finalize.validate_record(record, REPO, VERSION, SOURCE, {SHARED}, "operator")

    def test_oci_record_is_published_before_github_release(self):
        self.args.oci_only = self.args.oci_record = True
        def publish(repo, version, source, signer, path):
            self.assertEqual((repo, version, source, signer), (REPO, VERSION, SOURCE, SHARED))
            self.assertTrue(self.release["draft"])
            self.assertEqual(self.writes[-2:], [ROOTS["cli"], ROOTS["runtime"]])
            self.writes.append("oci-record")
            self.assertEqual(json.loads(path.read_bytes())["recordSigner"], SHARED)
        with (
            patch.object(finalize.oci_record, "publish", side_effect=publish),
            patch.object(finalize.oci_record, "read", side_effect=lambda *args: (self.artifacts / "release.json").read_bytes()),
        ):
            self.execute()
        self.assertEqual(self.writes[-3:], ["oci-record", "published", "verified"])

    def test_failed_registry_stage_never_reserves_a_release(self):
        self.args.oci_only = self.args.oci_record = self.args.registry_only_record = True
        with patch.object(finalize.oci_record, "publish", side_effect=ValueError("stage rejected")):
            with self.assertRaisesRegex(ValueError, "stage rejected"):
                self.execute()
        self.assertIsNone(self.release)
        self.assertFalse(self.writes)

    def test_registry_release_requires_empty_assets_without_managed_lookup(self):
        published = dict(draft=False, immutable=True, tag_name=VERSION, target_commitish=SOURCE, assets=[])
        with patch.object(finalize, "command", side_effect=AssertionError("unexpected managed lookup")):
            finalize.verify_published(REPO, published, VERSION, SOURCE, self.artifacts, True)
            published["assets"].append({"name": "unexpected"})
            with self.assertRaisesRegex(ValueError, "unexpected GitHub release assets"):
                finalize.verify_published(REPO, published, VERSION, SOURCE, self.artifacts, True)

    def test_registry_only_publication_leaves_no_github_assets_or_draft_record(self):
        self.args.oci_only = self.args.oci_record = self.args.registry_only_record = True
        staged = []

        def publish(repo, version, source, signer, path, *, stage_only=False):
            if stage_only:
                self.assertIsNone(self.release)
                self.assertEqual(json.loads(path.read_bytes())["evidence"]["transport"], "ghcr-v1")
                return
            self.assertTrue(self.release["draft"])
            self.assertIn(finalize.RECORD_MARKER, self.release["body"])
            staged.append(path.read_bytes())

        with (
            patch.object(finalize.oci_record, "publish", side_effect=publish),
            patch.object(finalize.oci_record, "read", side_effect=lambda *args: staged[-1]),
        ):
            self.execute()
        self.assertEqual(list(self.artifacts.iterdir()), [])
        self.assertNotIn(finalize.RECORD_MARKER, self.release["body"])
        self.assertIn(f"{finalize.oci_record.repository(REPO)}:{VERSION}", self.release["body"])
        self.assertEqual(json.loads(staged[0])["recordDistribution"], "oci-only")

    def test_single_artifact_release_records_only_the_declared_family(self):
        self.args.oci_only = self.args.oci_record = self.args.registry_only_record = True
        for kind in ROOTS:
            with self.subTest(kind=kind):
                self.release, self.writes, staged = None, [], []
                self.args.artifacts = kind
                for other in set(ROOTS) - {kind}:
                    setattr(self.args, f"{other}_image", "")
                    setattr(self.args, f"{other}_digest", "")
                setattr(self.args, f"{kind}_image", finalize.artifact_repository(REPO, kind))
                setattr(self.args, f"{kind}_digest", ROOTS[kind])
                with (
                    patch.object(finalize.oci_record, "publish",
                                 side_effect=lambda *args, **_: staged.append(args[4].read_bytes())),
                    patch.object(finalize.oci_record, "read", side_effect=lambda *args: staged[-1]),
                ):
                    self.execute()
                self.assertEqual(set(json.loads(staged[0])["artifacts"]), {kind})
                self.assertEqual([write for write in self.writes if write in ROOTS.values()], [ROOTS[kind]])

    def test_named_product_releases_its_images_and_cli_under_its_own_tag(self):
        self.args.oci_only = self.args.oci_record = self.args.registry_only_record = True
        self.args.product, self.args.artifacts = "platform", "cli"
        self.args.runtime_image = self.args.runtime_digest = ""
        self.args.images = json.dumps({"agent": ROOTS["runtime"], "operator": "sha256:" + "e" * 64})
        staged = []
        with (
            patch.object(finalize.oci_record, "publish",
                         side_effect=lambda repo, tag, source, signer, path, **_: staged.append((tag, path.read_bytes()))),
            patch.object(finalize.oci_record, "read", side_effect=lambda *args: staged[-1][1]),
        ):
            self.execute()
        self.assertEqual({tag for tag, _ in staged}, {f"platform/{VERSION}"})
        self.assertEqual(self.release["tag_name"], f"platform/{VERSION}")
        self.assertIn(f"{finalize.oci_record.repository(REPO)}:platform-{VERSION}`", self.release["body"])
        record = json.loads(staged[0][1])
        self.assertEqual((record["product"], record["version"]), ("platform", VERSION))
        self.assertEqual({name: artifact["repository"] for name, artifact in record["artifacts"].items()}, {
            "cli": f"ghcr.io/{REPO}-cli", "agent": f"ghcr.io/{REPO}/agent", "operator": f"ghcr.io/{REPO}/operator"})
        with self.assertRaisesRegex(ValueError, "release identity"):
            finalize.validate_record(record, REPO, VERSION, SOURCE, {SHARED}, "operator", "forge")

    def test_provider_is_tagged_without_the_leading_v(self):
        self.args.oci_only = self.args.oci_record = self.args.registry_only_record = True
        self.args.product, self.args.artifacts = "quadlet-provider", ""
        digest = "sha256:" + "e" * 64
        self.args.images = json.dumps({"terraform-provider-quadlet": digest})
        staged, tags = [], []
        with (
            patch.object(finalize.oci_record, "publish", side_effect=lambda *args, **_: staged.append(args[4].read_bytes())),
            patch.object(finalize.oci_record, "read", side_effect=lambda *args: staged[-1]),
            patch.object(self, "alias", side_effect=lambda artifact, tag: tags.append((artifact["digest"], tag))),
        ):
            self.execute()
        self.assertEqual(tags, [(digest, VERSION[1:])])
        self.assertEqual(self.release["tag_name"], f"quadlet-provider/{VERSION}")
        artifact = json.loads(staged[0])["artifacts"]["terraform-provider-quadlet"]
        self.assertEqual(artifact["repository"], f"ghcr.io/{REPO}/terraform-provider-quadlet")
        self.assertEqual(artifact["signer"]["workflow"], "sphr2k/ci/.github/workflows/go-tofu-provider.yml")

    def test_missing_named_image_never_reserves_a_release(self):
        self.args.oci_only = self.args.oci_record = self.args.registry_only_record = True
        self.args.artifacts, self.args.images = "", '{"forge": ""}'
        with self.assertRaisesRegex(ValueError, "index digest"):
            self.execute()
        self.assertIsNone(self.release)

    def test_missing_declared_artifact_never_reserves_a_release(self):
        self.args.oci_only = self.args.oci_record = self.args.registry_only_record = True
        self.args.cli_image = self.args.cli_digest = ""
        with self.assertRaisesRegex(ValueError, "unexpected artifact repository"):
            self.execute()
        self.assertIsNone(self.release)

    def test_registry_only_readback_failure_resumes_published_reservation(self):
        self.args.oci_only = self.args.oci_record = self.args.registry_only_record = True
        staged = []

        def publish(repo, version, source, signer, path, *, stage_only=False):
            staged.append(path.read_bytes())

        with (
            patch.object(finalize.oci_record, "publish", side_effect=publish) as publisher,
            patch.object(finalize.oci_record, "read", return_value=None) as read,
        ):
            with self.assertRaisesRegex(ValueError, "OCI record differs"):
                self.execute()
            self.assertFalse(self.release["draft"])
            self.assertNotIn(finalize.RECORD_MARKER, self.release["body"])
            self.assertFalse(Path(self.values["GITHUB_OUTPUT"]).exists())
            self.args.release_id = "27"
            self.args.registry_only_record = False
            with self.assertRaisesRegex(ValueError, "no signed OCI record"):
                self.execute()
            read.return_value = staged[0]
            self.execute()
            self.assertEqual(publisher.call_count, 2)
            self.assertEqual(self.writes.count("published"), 1)
            self.assertEqual(list(self.artifacts.iterdir()), [])
            self.assertEqual(Path(self.values["GITHUB_OUTPUT"]).read_text(),
                             f"version={VERSION}\nsource-revision={SOURCE}\n")

    def test_unknown_registry_error_never_means_missing_tag(self):
        artifact = {"repository": finalize.artifact_repository(REPO, "cli"), "digest": ROOTS["cli"]}
        with patch.object(finalize.subprocess, "run", return_value=subprocess.CompletedProcess(
                [], 1, b"", b"unexpected status 403 Forbidden")):
            with self.assertRaisesRegex(RuntimeError, "403 Forbidden"):
                finalize.alias_exists(artifact, VERSION)
        message = f"Error response from registry: failed to resolve digest: {artifact['repository']}:{VERSION}: not found\n"
        with patch.object(finalize.subprocess, "run", return_value=subprocess.CompletedProcess([], 1, b"", message.encode())):
            self.assertFalse(finalize.alias_exists(artifact, VERSION))
