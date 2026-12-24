"""Select, sign, approve and package the Kairos images of sphr2k/platform."""
import json
import os
from pathlib import Path
import re
import subprocess
import sys

# Bake target, image, platforms, smoke test, media format and architecture.
PROFILES = {
    "generic": ("image", "kairos-k3s", "linux/amd64,linux/arm64", "/usr/bin/k3s", "iso", "amd64"),
    "rpi4": ("rpi4", "kairos-k3s-rpi4", "linux/arm64", "/usr/bin/k3s", "rpi4-raw", "arm64"),
    "edge": ("edge", "kairos-edge", "linux/amd64", "/usr/sbin/nft", "qcow2", "amd64"),
    "podman": ("podman", "kairos-podman", "linux/arm64", "/usr/bin/podman", "qcow2", "arm64"),
}
# Hosts outside the cluster have their own approval channel.
STANDALONE = {"edge", "podman"}
# The Podman image also takes files from edge/. Everything else belongs to the cluster images.
DIRECTORIES = {"edge": STANDALONE, "podman": {"podman"}}
REPO = "sphr2k/platform"
WORKFLOW = "sphr2k/ci/.github/workflows/platform-kairos-release.yml"
APPROVAL_WORKFLOW = "sphr2k/ci/.github/workflows/platform-kairos-approve.yml"
APPROVAL = "https://github.com/sphr2k/ci/blob/main/docs/evidence.md#platform-kairos-approval-v1"
CALLER = ".github/workflows/kairos.yml"
SOURCES = "projects/kairos/"
SHARED = {"arm64-audit", "docker-bake.hcl"}
DIGEST = re.compile("sha256:[a-f0-9]{64}")


def image(variant):
    return f"ghcr.io/{REPO}/{PROFILES[variant][1]}"


def output(**values):
    with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as stream:
        for key, value in values.items():
            print(f"{key}={value}", file=stream)


def affected(files):
    """Return the variants that a change to these files rebuilds."""
    found = set()
    for file in files:
        path = file.removeprefix(SOURCES)
        directory = path.partition("/")[0]
        if file == CALLER or file != path and path in SHARED:
            found |= PROFILES.keys()
        elif file != path and not path.endswith(".md"):
            found |= DIRECTORIES.get(directory, PROFILES.keys() - STANDALONE)
    return [variant for variant in PROFILES if variant in found]


def plan():
    """A pull request and a merge build what their change affects. A manual run builds everything."""
    variants = list(PROFILES)
    if os.environ["GITHUB_EVENT_NAME"] != "workflow_dispatch":
        variants = affected(subprocess.check_output(
            ["git", "diff", "--name-only", "--no-renames", "HEAD^1", "HEAD"], text=True).splitlines())
    output(variants=json.dumps(variants))


def attest(variant):
    digest = os.environ["DIGEST"]
    if os.environ["IMAGE"] != image(variant) or not DIGEST.fullmatch(digest):
        raise ValueError("unexpected build image")
    subprocess.run([".ci/scripts/registry/publish.sh", image(variant), digest, WORKFLOW, os.environ["REVISION"]],
                   check=True)


def builds(source):
    """List the successful builds of a commit on main, newest first."""
    if not re.fullmatch("[a-f0-9]{40}", source):
        raise ValueError("expected a full commit")
    listing = json.loads(subprocess.check_output(
        ["gh", "api", f"repos/{REPO}/actions/workflows/{Path(CALLER).name}/runs"
                      f"?branch=main&status=success&head_sha={source}"]))
    return [(run["id"], attempt) for run in listing["workflow_runs"] for attempt in range(run["run_attempt"], 0, -1)]


def candidate(variant, source, runs):
    """Return digest, run and attempt of the variant's newest build. The signature must confirm them."""
    for run, attempt in runs:
        found = subprocess.run(["oras", "resolve", f"{image(variant)}:candidate-{run}-{attempt}"],
                               stdout=subprocess.PIPE, text=True)
        digest = found.stdout.strip()
        if found.returncode or not DIGEST.fullmatch(digest):
            continue
        subprocess.run([sys.executable, ".ci/scripts/registry_verify.py", "--oci", f"{image(variant)}@{digest}",
                        "--repo", REPO, "--workflow", WORKFLOW, "--revision", os.environ["REVISION"],
                        "--ref", "refs/heads/main", "--source", source, "--run", str(run),
                        "--attempt", str(attempt)], check=True, stdout=subprocess.DEVNULL)
        return digest, str(run), str(attempt)
    return None


def approve(source):
    runs = builds(source)
    # Verify every image before the first approval.
    found = {variant: result for variant in PROFILES if (result := candidate(variant, source, runs))}
    if not found:
        raise ValueError(f"no Kairos build of {source}")
    for variant, (digest, run, attempt) in found.items():
        predicate = Path(os.environ["RUNNER_TEMP"], f"approval-{variant}.json")
        predicate.write_text(json.dumps(dict(
            channel=variant if variant in STANDALONE else "k3s",
            approvalRun=f"https://github.com/{REPO}/actions/runs/{os.environ['GITHUB_RUN_ID']}",
            sequence=int(os.environ["GITHUB_RUN_NUMBER"]), variant=variant,
            source=source, run=run, attempt=attempt)), encoding="utf-8")
        subprocess.run([".ci/scripts/registry/publish.sh", image(variant), digest, APPROVAL_WORKFLOW,
                        os.environ["REVISION"], APPROVAL, str(predicate)], check=True)
        print(f"approved {variant}: {image(variant)}@{digest}")


def media(variant, source):
    found = candidate(variant, source, builds(source))
    if not found:
        raise ValueError(f"no {variant} build of {source}")
    fmt, arch = PROFILES[variant][4:]
    packages = ["qemu-utils", "jq"] if fmt == "qcow2" else ["xorriso", "fdisk", "mtools"]
    subprocess.run(["sudo", "apt-get", "update", "-qq"], check=True)
    subprocess.run(["sudo", "apt-get", "install", "-y", "--no-install-recommends", *packages], check=True)
    subprocess.run([".ci/scripts/kairos-media.sh", f"{image(variant)}@{found[0]}", fmt, arch, "16000",
                    Path(os.environ["RUNNER_TEMP"], "kairos-media")], check=True)


def main(action):
    if os.environ["GITHUB_REPOSITORY"] != REPO:
        raise ValueError("unexpected repository")
    if action == "plan":
        return plan()
    if action == "approve":
        return approve(os.environ["SOURCE"])
    variant = os.environ["VARIANT"]
    if variant not in PROFILES:
        raise ValueError("unknown Kairos variant")
    if action == "configure":
        target, name, platforms, smoke, *_ = PROFILES[variant]
        return output(target=target, platforms=platforms, smoke=smoke, **{"image-name": name})
    if action == "attest":
        return attest(variant)
    if action == "media":
        return media(variant, os.environ["SOURCE"])
    raise ValueError("unknown action")


if __name__ == "__main__":
    main(sys.argv[1])
