#!/usr/bin/env python3
"""Build the images of a Docker Bake file, publish them on main, sign where they come from and release them."""
import base64
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

import finalize
import oci_record

WORKFLOW = "sphr2k/ci/.github/workflows/images.yml"
PUBLISH = Path(__file__).resolve().parents[1] / "registry/publish.sh"


def bake(env, *arguments):
    label = "*.labels.org.opencontainers.image"
    subprocess.run(["docker", "buildx", "bake", "--file", env["BAKE_FILE"], "--provenance=false", "--sbom=false",
                    "--set", f"{label}.revision={env['REVISION']}",
                    "--set", f"{label}.source={env['GITHUB_SERVER_URL']}/{env['GITHUB_REPOSITORY']}", *arguments], check=True)


def pushed_images(metadata):
    """Name to repository and digest, from the metadata file of Docker Bake."""
    return {name: f"{target['image.name'].split(',')[0].rpartition(':')[0]}@{target['containerimage.digest']}"
            for name, target in metadata.items() if "containerimage.digest" in target}


def publish(env):
    metadata = Path(env["RUNNER_TEMP"], "images.json")
    bake(env, "--push", "--metadata-file", str(metadata))
    images = pushed_images(json.loads(metadata.read_text()))
    with open(env["GITHUB_OUTPUT"], "a") as output:
        output.write(f"images={json.dumps(images)}\n")
    with open(env["GITHUB_STEP_SUMMARY"], "a") as summary:
        summary.writelines(f"- `{image}`\n" for image in images.values())


def release_record(env):
    """The same record as finalize.py writes for Go products."""
    signer = {"workflow": WORKFLOW, "revision": env["REVISION"]}
    artifacts = {}
    for name, image in json.loads(env["IMAGES"]).items():
        repository, digest = image.split("@")
        index = json.loads(oci_record.oci_bundles.oras("manifest", "fetch", image))
        artifacts[name] = {
            "repository": repository, "digest": digest, "mediaType": index["mediaType"], "signer": signer,
            "platforms": {f"{item['platform']['os']}/{item['platform']['architecture']}": item["digest"]
                          for item in index["manifests"]}}
    return {
        "schemaVersion": 1, "version": env["VERSION"], "sourceRevision": env["GITHUB_SHA"], "sourceRef": "refs/heads/main",
        "previousVersion": env["PREVIOUS_VERSION"] or None, "breaking": env["BREAKING"] == "true",
        "recordSigner": env["REVISION"],
        "evidence": {"runId": env["GITHUB_RUN_ID"], "runAttempt": env["GITHUB_RUN_ATTEMPT"]}, "artifacts": artifacts}


def publish_record(env):
    """Until the GitHub release exists, a rerun may replace the record together with the images."""
    repository = oci_record.repository(env["GITHUB_REPOSITORY"])
    with tempfile.TemporaryDirectory() as work:
        layout = Path(work, "layout")
        digest = oci_record.prepare_layout(Path(work), layout, finalize.record_text(release_record(env)).encode())
        finalize.upload(f"{layout}:record", f"{repository}:{env['VERSION']}")
    subprocess.run([str(PUBLISH), repository, digest, WORKFLOW, env["REVISION"]], check=True)


def main(command, env):
    if command == "load":
        # The runner tests its own platform. The other ones come from the same Dockerfile.
        bake(env, "--set", "*.platform=linux/amd64", "--load")
    elif command == "build":
        bake(env, "--set", "*.output=type=cacheonly")
    elif command == "publish":
        publish(env)
    elif command == "sign":
        for image in json.loads(env["IMAGES"]).values():
            subprocess.run([str(PUBLISH), *image.split("@"), WORKFLOW, env["REVISION"]], check=True)
        publish_record(env)
    elif command == "release":
        notes = base64.b64decode(env["NOTES"]).decode() + "\n\n" + "\n".join(
            f"- `{image}`" for image in json.loads(env["IMAGES"]).values())
        notes += f"\n\nSigned release record: `{oci_record.repository(env['GITHUB_REPOSITORY'])}:{env['VERSION']}`"
        subprocess.run(["gh", "release", "create", env["VERSION"], "--repo", env["GITHUB_REPOSITORY"],
                        "--target", env["GITHUB_SHA"], "--title", env["VERSION"], "--notes", notes], check=True)
    else:
        sys.exit("usage: images.py load | build | publish | sign | release")


if __name__ == "__main__":
    main(sys.argv[1], os.environ)
