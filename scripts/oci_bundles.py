#!/usr/bin/env python3
"""Read signed attestations from the OCI referrers of an immutable subject."""

from concurrent.futures import ThreadPoolExecutor
import hashlib
import json
import re
import subprocess
import sys


BUNDLE_TYPE = "application/vnd.dev.sigstore.bundle.v0.3+json"
DIGEST = re.compile(r"sha256:[0-9a-f]{64}")


def oras(*args):
    # A stalled referrer must not hold every parallel verifier indefinitely.
    try:
        return subprocess.check_output(("oras", *args), timeout=90)
    except subprocess.TimeoutExpired as error:
        raise ValueError(f"OCI {args[0]} timed out") from error


def fetch(image, digest, *command):
    if not DIGEST.fullmatch(digest):
        raise ValueError("invalid OCI descriptor digest")
    data = oras(*command, f"{image}@{digest}")
    if hashlib.sha256(data).hexdigest() != digest.removeprefix("sha256:"):
        raise ValueError("OCI content digest mismatch")
    return data


def bundles(image, subject):
    index = json.loads(oras("discover", "--depth", "1", "--format", "json",
                            "--artifact-type", BUNDLE_TYPE, f"{image}@{subject}"))
    referrers = index["referrers"]
    if index["digest"] != subject or not referrers:
        raise ValueError("no Sigstore bundles for the expected OCI subject")

    def read_bundle(referrer):
        manifest = json.loads(fetch(image, referrer["digest"], "manifest", "fetch"))
        if manifest["subject"]["digest"] != subject or manifest["artifactType"] != BUNDLE_TYPE:
            raise ValueError("bundle referrer does not describe the expected OCI subject")
        layer, = manifest["layers"]
        if layer["mediaType"] != BUNDLE_TYPE:
            raise ValueError("unexpected Sigstore bundle layer type")
        return json.loads(fetch(image, layer["digest"], "blob", "fetch", "--output", "-"))

    with ThreadPoolExecutor(max_workers=4) as executor:
        return list(executor.map(read_bundle, referrers))


if __name__ == "__main__":
    try:
        for bundle in bundles(*sys.argv[1:]):
            print(json.dumps(bundle, separators=(",", ":")))
    except (ValueError, KeyError, TypeError, subprocess.CalledProcessError) as error:
        sys.exit(f"OCI bundle read failed: {error}")
