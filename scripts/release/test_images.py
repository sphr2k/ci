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

    def test_signs_every_image_as_this_workflow(self):
        self.assertEqual(self.commands("sign", REVISION="b" * 40),
                         [[str(images.PUBLISH), "ghcr.io/example/app/api", DIGEST, images.WORKFLOW, "b" * 40]])

    def test_the_release_names_its_images(self):
        (command,) = self.commands("release", NOTES=base64.b64encode(b"- fix").decode(), VERSION="v1.0.1",
                                   GITHUB_REPOSITORY="example/app", GITHUB_SHA="c" * 40)
        self.assertEqual(command[3], "v1.0.1")
        self.assertEqual(command[-1], f"- fix\n\n- `{IMAGE}`")


if __name__ == "__main__":
    unittest.main()
