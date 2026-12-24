#!/usr/bin/env python3
"""Build a Go container image with ko and start it on each platform."""
import argparse
import json
import os
from pathlib import Path
import subprocess

import archive_index
import finalize
from finalize import require


def build(module, target, image, version, revision, run):
    labels = [f"--image-{kind}=org.opencontainers.image.{key}={value}" for kind in ("annotation", "label")
              for key, value in (("version", version), ("revision", revision))]
    # GOFLAGS separates flags at spaces. The quotes keep the linker flags together.
    flags = f"'-ldflags=-s -w -X main.version={version} -X main.sourceRevision={revision}'"
    reference = subprocess.run(
        ["ko", "build", "--bare", "--sbom=none", "--platform=linux/amd64,linux/arm64", f"--tags=candidate-{run}", *labels, target],
        cwd=module, check=True, stdout=subprocess.PIPE, encoding="utf-8",
        env={**os.environ, "KO_DOCKER_REPO": image, "CGO_ENABLED": "0", "GOFLAGS": flags}).stdout.strip()
    digest = reference.rpartition("@")[2]
    require(finalize.DIGEST.fullmatch(digest), "ko returned no digest")
    return {"image": image, "digest": digest,
            "matrix": archive_index.matrix(finalize.load_index(image, digest, "runtime", version, revision))}


def smoke(target, image, digest, version, revision):
    """Start the image without network or write access and compare what it says about itself."""
    reference = f"{image}@{digest}"
    subprocess.run(["docker", "pull", "--quiet", reference], check=True)
    labels = json.loads(finalize.command("docker", "image", "inspect", reference))[0]["Config"]["Labels"]
    require((labels["org.opencontainers.image.version"], labels["org.opencontainers.image.revision"]) == (version, revision),
            "image version or source revision mismatch")
    info = json.loads(finalize.command("docker", "run", "--rm", "--network=none", "--read-only", "--cap-drop=ALL",
                                       "--security-opt=no-new-privileges", reference, "--build-info"))
    require((info["name"], info["version"], info["sourceRevision"]) == (target.rsplit("/", 1)[-1], version, revision),
            "executable name, version or source revision mismatch")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=("build", "smoke"))
    parser.add_argument("--name", default="", help="name below the repository. Without one, the image is the repository's own")
    parser.add_argument("--target", required=True)
    parser.add_argument("--version", required=True)
    parser.add_argument("--module", type=Path)
    parser.add_argument("--digest")
    args = parser.parse_args()
    require(finalize.VERSION.fullmatch(args.version), "invalid release version")
    image, revision = finalize.artifact_repository(os.environ["GITHUB_REPOSITORY"], args.name or "runtime"), os.environ["GITHUB_SHA"]
    if args.command == "smoke":
        smoke(args.target, image, args.digest, args.version, revision)
        return
    result = build(args.module, args.target, image, args.version, revision,
                   f"{os.environ['GITHUB_RUN_ID']}-{os.environ['GITHUB_RUN_ATTEMPT']}")
    finalize.outputs(result)
    # go_targets.py collects these files.
    Path(os.environ["RUNNER_TEMP"], f"go-oci-candidate-{args.name or 'root'}.json").write_text(
        json.dumps({"name": args.name, "image": image, "digest": result["digest"]}))


if __name__ == "__main__":
    main()
