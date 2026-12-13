#!/usr/bin/env python3
"""Read signed attestations from the OCI referrers of an immutable subject."""

from concurrent.futures import ThreadPoolExecutor
import hashlib
import json
import re
import subprocess
import sys
import time


BUNDLE_TYPE = "application/vnd.dev.sigstore.bundle.v0.3+json"
DIGEST = re.compile(r"sha256:[0-9a-f]{64}")


# Only transport errors are retried. ORAS exits 1 for these and for failed
# checks alike, so its error output decides.
TRANSPORT = re.compile(rb"connection refused|connection reset|timeout|deadline exceeded|status code 5\d\d", re.I)
ATTEMPTS, DELAY, BUDGET = 3, 3, 180


def oras(*args):
    deadline = time.monotonic() + BUDGET
    for attempt in range(1, ATTEMPTS + 1):
        # A stalled referrer must not hold every parallel verifier indefinitely.
        try:
            result = subprocess.run(("oras", *args), stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                    timeout=min(90, deadline - time.monotonic()))
        except subprocess.TimeoutExpired as error:
            if attempt == ATTEMPTS or deadline - time.monotonic() < 1:
                raise ValueError(f"OCI {args[0]} timed out") from error
            continue
        sys.stderr.buffer.write(result.stderr)
        sys.stderr.flush()
        if result.returncode == 0:
            return result.stdout
        if attempt == ATTEMPTS or not TRANSPORT.search(result.stderr) or deadline - time.monotonic() < DELAY + 1:
            raise subprocess.CalledProcessError(result.returncode, result.args, stderr=result.stderr)
        print(f"OCI {args[0]} transport error, retrying ({attempt}/{ATTEMPTS - 1})", file=sys.stderr)
        time.sleep(DELAY)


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
        if sys.argv[1] == "--oras":  # the same retry for shell callers
            sys.stdout.buffer.write(oras(*sys.argv[2:]))
            sys.exit()
        for bundle in bundles(*sys.argv[1:]):
            print(json.dumps(bundle, separators=(",", ":")))
    except (ValueError, KeyError, TypeError, subprocess.CalledProcessError) as error:
        sys.exit(f"OCI bundle read failed: {error}")
