"""Derive a Worker repository's release policy from the caller, its components and one sphr2k/ci revision.

worker.yml passes its own component. sphr2k/mcp runs this from its ci checkout with every package and image.
"""
import json
import os

import continuous as release
import finalize
from finalize import require
import image_build
import oci_record
import package_build
import qualify

ARTIFACT_TYPE = "application/vnd.mcp-gateway.worker-build-output.v1"


def predecessor(repo):
    """Return the ci revision that qualified the current release, or None.

    Promotion verifies that release's signature against the policy. The revision read here is only a claim, so
    accept nothing but a commit on protected main of sphr2k/ci.
    """
    image = oci_record.repository(repo)
    digest = oci_record.resolve(image, "main")
    if digest is None:
        return None
    signer = release.read_record(oci_record.payload(image, digest))["qualification"]
    require(signer["workflow"] == qualify.WORKFLOW and release.matches(finalize.REVISION, signer["revision"]),
            "unexpected qualifier of the previous release")
    finalize.require_main_ancestor("sphr2k/ci", signer["revision"])
    return signer["revision"]


def derive(repo, packages, images, revision, previous=None):
    qualifiers = [revision] + ([previous] if previous not in (None, revision) else [])
    require(len({*packages, *images}) == len(packages) + len(images), "duplicate component name")
    # Only this revision may build. Nothing is reused from earlier releases.
    common = {"vulnerabilityScan": "off", "reuseTests": []}
    package = {**common, "kind": "oci", "builders": {package_build.WORKFLOW: [revision]},
               "artifactType": ARTIFACT_TYPE, "buildTests": package_build.TESTS,
               "qualificationTests": ["oci-inventory"]}
    image = {**common, "kind": "image", "builders": {image_build.WORKFLOW: [revision]}, "platforms": ["linux/amd64"],
             "buildTests": ["smoke-linux-amd64"], "qualificationTests": ["image-inventory"]}
    policy = {
        "qualifiers": {qualify.WORKFLOW: qualifiers},
        "components": {name: {**spec, "repository": f"ghcr.io/{repo.lower()}/{name}"}
                       for names, spec in ((packages, package), (images, image)) for name in names},
    }
    release.validate_policy(repo, policy)
    return policy


def main():
    repo = os.environ["GITHUB_REPOSITORY"]
    packages, images = json.loads(os.environ["PACKAGES"]), json.loads(os.environ.get("IMAGES", "[]"))
    revision = os.environ["CI_REVISION"]
    previous = None
    # A pull request releases nothing, so its policy only has to be well-formed.
    if os.environ["GITHUB_EVENT_NAME"] != "pull_request":
        release.require_public_main(repo)
        previous = predecessor(repo)
    # The package builder gets the packages alone. Images join them for qualification and promotion.
    policies = {"policy": derive(repo, packages, [], revision, previous),
                "full-policy": derive(repo, packages, images, revision, previous)}
    with open(os.environ["GITHUB_OUTPUT"], "a") as stream:
        for name, policy in policies.items():
            print(f"{name}=" + json.dumps(policy, separators=(",", ":")), file=stream)


if __name__ == "__main__":
    main()
