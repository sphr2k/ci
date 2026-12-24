#!/usr/bin/env python3
"""Push a tested private image and attach its signed test result.

GitHub's own Sigstore instance signs, so no private metadata reaches a public log (ADR-002).
"""

import datetime
import json
import os
import subprocess
import tempfile
from pathlib import Path

PREDICATE = "https://github.com/sphr2k/homelab-ci/test-result/v1"
BUNDLE = "application/vnd.dev.sigstore.bundle.v0.3+json"
SIGN = Path(__file__).resolve().parents[1] / "registry/sign.mjs"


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


def pushed_image(tag, digests):
    """Pick the digest reference of the repository that `tag` was pushed to."""
    repository = tag.rpartition(":")[0]
    found = [digest for digest in digests if digest.startswith(f"{repository}@sha256:")]
    if len(found) != 1:
        raise SystemExit(f"expected one digest for {repository}, found {len(found)}")
    return found[0]


def main():
    tag = os.environ["TAG"]
    subprocess.run(["docker", "push", "--quiet", tag], check=True)
    inspected = subprocess.check_output(["docker", "image", "inspect", "--format", "{{json .RepoDigests}}", tag])
    image = pushed_image(tag, json.loads(inspected))
    name, _, digest = image.partition("@")
    with tempfile.TemporaryDirectory() as directory:
        predicate = Path(directory, "predicate.json")
        predicate.write_text(json.dumps(test_result(image, os.environ, datetime.datetime.now(datetime.timezone.utc))))
        subprocess.run(["node", SIGN, name, digest, PREDICATE, "bundle.json", predicate], cwd=directory, check=True)
        subprocess.run(["oras", "attach", "--artifact-type", BUNDLE,
                        "--annotation", "dev.sigstore.bundle.content=dsse-envelope",
                        "--annotation", f"dev.sigstore.bundle.predicateType={PREDICATE}",
                        image, f"bundle.json:{BUNDLE}"], cwd=directory, check=True)
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        output.write(f"digest={digest}\n")


if __name__ == "__main__":
    main()
