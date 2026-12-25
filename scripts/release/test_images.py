import base64
import json
import unittest
from unittest.mock import patch

import images

DIGEST = "sha256:" + "a" * 64
IMAGE = "ghcr.io/example/app/api@" + DIGEST


class Images(unittest.TestCase):
    def commands(self, command, **env):
        with patch.object(images.subprocess, "run") as run:
            images.main(command, {"IMAGES": json.dumps({"api": IMAGE}), **env})
        return [call.args[0] for call in run.call_args_list]

    def test_reads_the_pushed_digests(self):
        self.assertEqual(images.pushed_images({
            "api": {"containerimage.digest": DIGEST, "image.name": "ghcr.io/example/app/api:v1.0.0,ghcr.io/example/app/api:x"},
            "buildx.build.warnings": {}}), {"api": IMAGE})

    def test_signs_every_image_and_then_the_record(self):
        record = "sha256:" + "d" * 64
        with patch.object(images.finalize, "upload") as upload, \
                patch.object(images, "release_record", return_value={}), \
                patch.object(images.oci_record, "prepare_layout", return_value=record):
            commands = self.commands("sign", REVISION="b" * 40, VERSION="v1.0.1", GITHUB_REPOSITORY="Example/app")
        self.assertEqual(commands, [
            [str(images.PUBLISH), "ghcr.io/example/app/api", DIGEST, images.WORKFLOW, "b" * 40],
            [str(images.PUBLISH), "ghcr.io/example/app-release", record, images.WORKFLOW, "b" * 40]])
        self.assertEqual(upload.call_args.args[1], "ghcr.io/example/app-release:v1.0.1")

    def test_the_record_names_every_image_with_its_platforms(self):
        child = "sha256:" + "e" * 64
        index = {"mediaType": "application/vnd.oci.image.index.v1+json",
                 "manifests": [{"digest": child, "platform": {"os": "linux", "architecture": "arm64"}}]}
        with patch.object(images.oci_record.oci_bundles, "oras", return_value=json.dumps(index).encode()):
            record = images.release_record({
                "IMAGES": json.dumps({"api": IMAGE}), "REVISION": "b" * 40, "VERSION": "v1.0.1", "PREVIOUS_VERSION": "",
                "BREAKING": "false", "GITHUB_SHA": "c" * 40, "GITHUB_RUN_ID": "7", "GITHUB_RUN_ATTEMPT": "1"})
        self.assertEqual((record["version"], record["sourceRevision"], record["previousVersion"], record["breaking"]),
                         ("v1.0.1", "c" * 40, None, False))
        self.assertEqual(record["artifacts"], {"api": {
            "repository": "ghcr.io/example/app/api", "digest": DIGEST, "mediaType": index["mediaType"],
            "signer": {"workflow": images.WORKFLOW, "revision": "b" * 40}, "platforms": {"linux/arm64": child}}})

    def test_the_release_names_its_images(self):
        (command,) = self.commands("release", NOTES=base64.b64encode(b"- fix").decode(), VERSION="v1.0.1",
                                   GITHUB_REPOSITORY="example/app", GITHUB_SHA="c" * 40)
        self.assertEqual(command[3], "v1.0.1")
        self.assertEqual(command[-1], f"- fix\n\n- `{IMAGE}`\n\nSigned release record: `ghcr.io/example/app-release:v1.0.1`")


if __name__ == "__main__":
    unittest.main()
