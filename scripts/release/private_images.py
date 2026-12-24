#!/usr/bin/env python3
"""Build the images of a Docker Bake file. On main push them and attach their signed test result.

The bake file gives every image its platforms and its tags with the variable REVISION. GitHub's own Sigstore
instance signs, so no private metadata reaches a public log (ADR-002).
"""

import datetime
import json
import os
import subprocess
import sys
import tempfile
from pathlib import Path

PREDICATE = "https://github.com/sphr2k/homelab-ci/test-result/v1"
BUNDLE = "application/vnd.dev.sigstore.bundle.v0.3+json"
SIGN = Path(__file__).resolve().parents[1] / "registry/sign.mjs"


def bake(env, *arguments):
    label = "*.labels.org.opencontainers.image"
    subprocess.run(["docker", "buildx", "bake", "--file", env["BAKE_FILE"], "--provenance=false", "--sbom=false",
                    "--set", f"{label}.revision={env['REVISION']}",
                    "--set", f"{label}.source={env['GITHUB_SERVER_URL']}/{env['GITHUB_REPOSITORY']}", *arguments], check=True)


def test_result(image, env, now):
    """Describe the run that tested the image."""
    repository = f"{env['GITHUB_SERVER_URL']}/{env['GITHUB_REPOSITORY']}"
    run = env["GITHUB_RUN_ID"]
    return {
        "schemaVersion": 1,
        "image": image,
        "source": {"repository": repository, "ref": env["GITHUB_REF"], "commit": env["GITHUB_SHA"]},
        "ci": {
            "provider": "github-actions",
            "buildId": run,
            "buildUrl": f"{repository}/actions/runs/{run}",
            "completedAt": now.strftime("%Y-%m-%dT%H:%M:%SZ"),
            "passedTests": env["GATES"].split(),
        },
    }


def pushed_images(metadata):
    """Name to repository and digest, from the metadata file of Docker Bake."""
    return {name: f"{target['image.name'].split(',')[0].rpartition(':')[0]}@{target['containerimage.digest']}"
            for name, target in metadata.items() if "containerimage.digest" in target}


def sign(image, env):
    name, _, digest = image.partition("@")
    with tempfile.TemporaryDirectory() as directory:
        predicate = Path(directory, "predicate.json")
        predicate.write_text(json.dumps(test_result(image, env, datetime.datetime.now(datetime.timezone.utc))))
        subprocess.run(["node", SIGN, name, digest, PREDICATE, "bundle.json", predicate], cwd=directory, check=True)
        subprocess.run(["oras", "attach", "--artifact-type", BUNDLE,
                        "--annotation", "dev.sigstore.bundle.content=dsse-envelope",
                        "--annotation", f"dev.sigstore.bundle.predicateType={PREDICATE}",
                        image, f"bundle.json:{BUNDLE}"], cwd=directory, check=True)


def main(command, env):
    if command == "load":
        # The runner tests its own platform. The other ones come from the same Dockerfile.
        bake(env, "--set", "*.platform=linux/amd64", "--load")
    elif command == "build":
        bake(env, "--set", "*.output=type=cacheonly")
    else:
        metadata = Path(env["RUNNER_TEMP"], "images.json")
        bake(env, "--push", "--metadata-file", str(metadata))
        images = pushed_images(json.loads(metadata.read_text()))
        for image in images.values():
            sign(image, env)
        with open(env["GITHUB_OUTPUT"], "a") as output:
            output.write(f"images={json.dumps(images)}\n")
        with open(env["GITHUB_STEP_SUMMARY"], "a") as summary:
            summary.writelines(f"- `{image}`\n" for image in images.values())


if __name__ == "__main__":
    main(sys.argv[1], os.environ)
