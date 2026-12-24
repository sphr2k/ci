"""Profile selection and exact signed candidate verification for platform Kairos."""
import json
import os
from pathlib import Path
import re
import subprocess
import sys

PROFILES = {
    "generic": ("image", "kairos-k3s", "linux/amd64,linux/arm64", "iso", "amd64"),
    "rpi4": ("rpi4", "kairos-k3s-rpi4", "linux/arm64", "rpi4-raw", "arm64"),
    "edge": ("edge", "kairos-edge", "linux/amd64", "qcow2", "amd64"),
    "podman": ("podman", "kairos-podman", "linux/arm64", "qcow2", "arm64"),
}
# Hosts outside the cluster have their own approval channel.
STANDALONE = {"edge", "podman"}
REPO = "sphr2k/platform"
WORKFLOW = "sphr2k/ci/.github/workflows/platform-kairos-release.yml"


def output(file, **values):
    with open(os.environ[file], "a", encoding="utf-8") as stream:
        for key, value in values.items():
            print(f"{key}={value}", file=stream)


def main(action):
    env = os.environ
    variant = env["VARIANT"]
    if env["GITHUB_REPOSITORY"] != REPO or variant not in PROFILES:
        raise ValueError("invalid Kairos profile or repository")
    target, name, platforms, fmt, arch = PROFILES[variant]
    image = f"ghcr.io/{REPO}/{name}"
    if action == "configure":
        output("GITHUB_OUTPUT", target=target, platforms=platforms, **{"image-name": name})
        return
    digest = env["DIGEST"]
    if not re.fullmatch("sha256:[a-f0-9]{64}", digest):
        raise ValueError("invalid digest")
    if action == "attest":
        if env["IMAGE"] != image:
            raise ValueError("unexpected build image")
        subprocess.run([".ci/scripts/registry/publish.sh", image, digest, WORKFLOW,
                        env["REVISION"]], check=True)
        output("GITHUB_OUTPUT", image=image, digest=digest)
        return
    source, run, attempt = env["SOURCE"], env["RUN_ID"], env["ATTEMPT"]
    if not re.fullmatch("[a-f0-9]{40}", source) or not all(
        re.fullmatch("[1-9][0-9]*", value) for value in (run, attempt)
    ):
        raise ValueError("invalid source run")
    subject = f"{image}@{digest}"
    subprocess.run([sys.executable, ".ci/scripts/registry_verify.py", "--oci", subject,
                    "--repo", REPO, "--workflow", WORKFLOW, "--revision", env["REVISION"],
                    "--ref", "refs/heads/main", "--source", source, "--run", run,
                    "--attempt", attempt], check=True, stdout=subprocess.DEVNULL)
    directory = Path(env["RUNNER_TEMP"])
    if action == "approve":
        predicate = dict(channel=variant if variant in STANDALONE else "k3s",
                         approvalRun=f"https://github.com/{REPO}/actions/runs/{env['GITHUB_RUN_ID']}",
                         sequence=int(env["GITHUB_RUN_NUMBER"]), variant=variant,
                         source=source, run=run, attempt=attempt)
        (directory / "approval.json").write_text(json.dumps(predicate), encoding="utf-8")
        output("GITHUB_ENV", IMAGE=image)
    elif action == "media":
        subprocess.run(["sudo", "apt-get", "update", "-qq"], check=True)
        packages = ["qemu-utils", "jq"] if fmt == "qcow2" else ["xorriso", "fdisk", "mtools"]
        subprocess.run(["sudo", "apt-get", "install", "-y", "--no-install-recommends", *packages], check=True)
        subprocess.run([".ci/scripts/kairos-media.sh", subject, fmt, arch, "16000",
                        directory / "kairos-media"], check=True)
    else:
        raise ValueError("unknown action")


if __name__ == "__main__":
    main(sys.argv[1])
