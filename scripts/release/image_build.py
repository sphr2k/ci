"""Describe a native image candidate from immutable registry bytes and trusted build context."""
import json
import os
import sys

import continuous as release
import finalize
import native_image

WORKFLOW = "sphr2k/ci/.github/workflows/docker-oci.yml"
BUILD_TESTS = ["smoke-linux-amd64"]


def invocation():
    return {"workflow": WORKFLOW, "revision": os.environ["BUILDER_SHA"],
            "runId": finalize.checked_number(os.environ["GITHUB_RUN_ID"]),
            "runAttempt": finalize.checked_number(os.environ["GITHUB_RUN_ATTEMPT"])}


def validate_spec(repo, signer, name, spec):
    finalize.require(release.matches(release.NAME, name) and spec["kind"] == "image" and
                     spec["repository"] == f"ghcr.io/{repo.lower()}/{name}" and
                     spec["platforms"] == ["linux/amd64"] and spec["buildTests"] == BUILD_TESTS and
                     spec["qualificationTests"] == ["image-inventory"] and spec["reuseTests"] == [] and
                     release.scan_enabled(spec), "unsupported native image policy")
    release.validate_invocation(signer, spec["builders"])


def candidate(repo, source, signer, name, spec, digest, published_image=None):
    validate_spec(repo, signer, name, spec)
    finalize.require(published_image is None or published_image == spec["repository"],
                     "published image differs from policy")
    finalize.require(release.matches(finalize.REVISION, source) and release.matches(finalize.DIGEST, digest),
                     "invalid candidate identity")
    image = spec["repository"]
    raw = native_image.fetch(image, digest, "manifest")
    finalize.require(native_image.digest(raw) == digest, "candidate root digest mismatch")
    root = native_image.parse(raw)
    media = root.get("mediaType")
    if media == native_image.MANIFEST:
        child = digest
    else:
        entries = root.get("manifests")
        finalize.require(media == native_image.INDEX and isinstance(entries, list) and len(entries) == 1 and
                         isinstance(entries[0], dict) and entries[0].get("platform") ==
                         {"os": "linux", "architecture": "amd64"}, "unsupported candidate index")
        child = entries[0].get("digest")
    platforms = {"linux/amd64": child}
    native_image.verify(image, digest, platforms, media)
    return {"repository": image, "digest": digest, "mediaType": media, "platforms": platforms,
            "build": {"sourceRevision": source, "transport": "ghcr-v1", "signer": signer}}


def context():
    repo = os.environ["GITHUB_REPOSITORY"]
    signer = invocation()
    finalize.require(os.environ["BUILDER_REF"] == f"{WORKFLOW}@{signer['revision']}" and
                     os.environ["RUNNER_ENVIRONMENT"] == "github-hosted" and
                     os.environ["GITHUB_EVENT_NAME"] in ("push", "workflow_dispatch"),
                     "unexpected native image build context")
    source = release.require_public_main(repo)
    finalize.require_main_ancestor(repo, source, require_tip=True)
    policy = release.read_record(os.environ["RELEASE_POLICY"].encode())
    release.validate_policy(repo, policy)
    name = os.environ["COMPONENT"]
    finalize.require(name in policy["components"], "missing image component")
    spec = policy["components"][name]
    validate_spec(repo, signer, name, spec)
    return repo, source, signer, name, spec


def main(operation):
    repo, source, signer, name, spec = context()
    if operation == "prepare":
        result = {"image": spec["repository"]}
    elif operation == "candidate":
        result = {"descriptor": candidate(repo, source, signer, name, spec, os.environ["IMAGE_DIGEST"],
                                          os.environ["IMAGE_REPOSITORY"])}
    else:
        raise ValueError("unsupported native image operation")
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        for key, value in result.items():
            print(f"{key}={value if isinstance(value, str) else json.dumps(value, separators=(',', ':'), sort_keys=True)}", file=output)


if __name__ == "__main__":
    main(*sys.argv[1:])
