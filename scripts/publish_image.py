"""Start the image in an OCI archive, or publish the tested archives, DIR/<arch>/image.tar, as one image."""
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys


def run(*command):
    # Keep stdout free for the digest.
    subprocess.run(command, check=True, stdout=sys.stderr)


def inspect(reference):
    return subprocess.run(["skopeo", "inspect", "--raw", reference],
                          check=True, stdout=subprocess.PIPE).stdout


def digest(raw):
    return "sha256:" + hashlib.sha256(raw).hexdigest()


def manifests(raw):
    return sorted(item["digest"] for item in json.loads(raw)["manifests"])


def push(archive, target):
    run("skopeo", "copy", "--all", "--preserve-digests", archive, f"docker://{target}")
    tested = inspect(archive)
    if inspect(f"docker://{target}") != tested:
        raise ValueError(f"{target} differs from the tested archive")
    return tested


def smoke(archive, platform, entrypoint, argument):
    """Start the image without network, write access or privileges."""
    source = f"oci-archive:{archive}"
    found = [entry["platform"] for entry in json.loads(inspect(source))["manifests"] if entry["platform"]["os"] != "unknown"]
    if [f"{item['os']}/{item['architecture']}" for item in found] != [platform]:
        raise ValueError("the archive holds another platform")
    run("skopeo", "--override-os", "linux", "--override-arch", platform.split("/")[1], "copy", source, "docker-daemon:ci-smoke:latest")
    run("docker", "run", "--rm", f"--platform={platform}", "--network=none", "--read-only", "--cap-drop=ALL",
        "--security-opt=no-new-privileges", *([f"--entrypoint={entrypoint}"] if entrypoint else []), "ci-smoke:latest", argument)


def publish(image, tag, platforms, directory):
    archives = {}
    for platform in platforms.split(","):
        arch = platform.removeprefix("linux/")
        archives[arch] = f"oci-archive:{Path(directory, arch, 'image.tar')}"
    if len(archives) == 1:
        return digest(push(*archives.values(), f"{image}:{tag}"))
    tested = [push(archive, f"{image}:{tag}-{arch}") for arch, archive in archives.items()]
    run("docker", "buildx", "imagetools", "create", "--tag", f"{image}:{tag}",
        *(f"{image}@{digest(raw)}" for raw in tested))
    index = inspect(f"docker://{image}:{tag}")
    if manifests(index) != sorted(item for raw in tested for item in manifests(raw)):
        raise ValueError("the shared index differs from the tested manifests")
    return digest(index)


def main(command, path):
    run("sudo", "apt-get", "update", "-qq")
    run("sudo", "apt-get", "install", "-y", "--no-install-recommends", "skopeo")
    if command == "smoke":
        smoke(path, os.environ["PLATFORM"], os.environ["SMOKE_ENTRYPOINT"], os.environ["SMOKE_ARGUMENT"])
        return
    name, platforms = os.environ["IMAGE_NAME"], os.environ["PLATFORMS"]
    if not re.fullmatch(r"[a-z0-9]+([._-][a-z0-9]+)*", name) or not re.fullmatch(r"linux/(amd64|arm64)|linux/amd64,linux/arm64", platforms):
        raise ValueError("invalid image name or platforms")
    image = f"ghcr.io/{os.environ['GITHUB_REPOSITORY'].lower()}/{name}"
    tag = f"candidate-{os.environ['GITHUB_RUN_ID']}-{os.environ['GITHUB_RUN_ATTEMPT']}"
    result = publish(image, tag, platforms, path)
    with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
        output.write(f"image={image}\ndigest={result}\n")


if __name__ == "__main__":
    main(*sys.argv[1:])
