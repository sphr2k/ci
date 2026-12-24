#!/usr/bin/env python3
"""Push a tested private image, then sign it and its test result."""

import datetime
import json
import os
import subprocess
import tempfile

PREDICATE = "https://github.com/sphr2k/homelab-ci/test-result/v1"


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
    with tempfile.NamedTemporaryFile("w", suffix=".json") as predicate:
        json.dump(test_result(image, os.environ, datetime.datetime.now(datetime.timezone.utc)), predicate)
        predicate.flush()
        subprocess.run(["cosign", "sign", "--yes", image], check=True)
        subprocess.run(["cosign", "attest", "--yes", "--type", PREDICATE, "--predicate", predicate.name, image], check=True)
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        output.write(f"digest={image.rpartition('@')[2]}\n")


if __name__ == "__main__":
    main()
