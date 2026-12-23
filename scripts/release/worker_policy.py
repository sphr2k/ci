"""Derive the release policy of a Worker repository from the caller, its component and this ci revision."""
import json
import os

import continuous as release
import finalize
from finalize import require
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


def derive(repo, component, revision, previous=None):
    qualifiers = [revision] + ([previous] if previous not in (None, revision) else [])
    policy = {
        "qualifiers": {qualify.WORKFLOW: qualifiers},
        "components": {component: {
            "kind": "oci",
            "vulnerabilityScan": "off",
            "repository": f"ghcr.io/{repo.lower()}/{component}",
            # Only this revision may build new packages.
            "builders": {package_build.WORKFLOW: [revision]},
            "artifactType": ARTIFACT_TYPE,
            "buildTests": package_build.TESTS,
            "qualificationTests": ["oci-inventory"],
            "reuseTests": [],
        }},
    }
    release.validate_policy(repo, policy)
    return policy


def main():
    repo = os.environ["GITHUB_REPOSITORY"]
    release.require_public_main(repo)
    policy = derive(repo, os.environ["COMPONENT"], os.environ["WORKFLOW_SHA"], predecessor(repo))
    with open(os.environ["GITHUB_OUTPUT"], "a") as stream:
        print("policy=" + json.dumps(policy, separators=(",", ":")), file=stream)


if __name__ == "__main__":
    main()
