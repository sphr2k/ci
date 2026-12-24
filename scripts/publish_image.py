"""Publish tested OCI archives, DIR/<arch>/image.tar, as one image."""
import hashlib
import json
from pathlib import Path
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


if __name__ == "__main__":
    print(publish(*sys.argv[1:]))
