#!/usr/bin/env python3
"""Build, start and publish an OpenTofu provider whose Go module is a builder, not the provider itself.

https://opentofu.org/docs/cli/oci_registries/provider-mirror/ describes the published format.
"""
import argparse
import json
import os
from pathlib import Path
import platform as host
import shutil
import stat
import subprocess
import tempfile
import zipfile

import archive_index
import finalize
from finalize import PLATFORMS, PROVIDER, require

LIMIT = 128 * 1024 * 1024  # evidence.py reads no larger package
TYPES = "application/vnd.opentofu.provider-target", "archive/zip", "application/vnd.opentofu.provider"
ADDRESS = "registry.opentofu.org/ci/{}"


def run(*args, cwd=None, env=None):
    subprocess.run([str(arg) for arg in args], cwd=cwd, env={**os.environ, **(env or {})}, check=True)


def number(version):
    """Pull requests have no planned version. OpenTofu refuses to install 0.0.0."""
    require(not version or finalize.VERSION.fullmatch(version), "invalid release version")
    return version.removeprefix("v") or "0.0.1"


def package(provider, version, platform):
    return f"{PROVIDER}{provider}_{version}_{platform.replace('/', '_')}.zip"


def binary(provider, version):
    return f"{PROVIDER}{provider}_v{version}"


def build(module, provider, version, platform, output):
    output.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory() as work:
        builder = Path(work, "builder")
        # `go run` would build the builder for GOOS as well, so it is built once for this machine.
        run("go", "build", "-o", builder, ".", cwd=module)
        if platform == "linux/amd64":
            run(builder, "-check", cwd=module)
        goos, goarch = platform.split("/")
        executable = Path(work, goos, goarch, binary(provider, version))
        run(builder, "-version", version, "-output", executable, cwd=module,
            env={"GOOS": goos, "GOARCH": goarch, "CGO_ENABLED": "0"})
        entry = zipfile.ZipInfo(executable.name)  # a constant date
        entry.external_attr = (stat.S_IFREG | 0o755) << 16
        entry.compress_type = zipfile.ZIP_DEFLATED
        with zipfile.ZipFile(output / package(provider, version, platform), "w") as archive:
            archive.writestr(entry, executable.read_bytes())


def validate(packages, provider, version):
    """Return the package of each platform after checking its structure."""
    result = {platform: packages / package(provider, version, platform) for platform in PLATFORMS["provider"]}
    require({path.name for path in packages.iterdir()} == {path.name for path in result.values()},
            "unexpected provider packages")
    for path in result.values():
        require(path.stat().st_size <= LIMIT, "provider package is too large")
        with zipfile.ZipFile(path) as archive:
            entry, = archive.infolist()
            require(entry.filename == binary(provider, version) and entry.file_size > 0 and
                    entry.external_attr >> 16 == stat.S_IFREG | 0o755, "expected one executable provider")
    return result


def smoke(packages, provider, version):
    """Let OpenTofu install this machine's package and start the provider to read its schema."""
    arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(host.machine(), host.machine())
    source = validate(packages, provider, version)[f"{host.system().lower()}/{arch}"]
    address = ADDRESS.format(provider)
    with tempfile.TemporaryDirectory() as work:
        mirror = Path(work, "mirror", address)
        mirror.mkdir(parents=True)
        shutil.copy(source, mirror)
        config = Path(work, "cli.tfrc")
        config.write_text(f'provider_installation {{\n  filesystem_mirror {{\n    path = "{work}/mirror"\n  }}\n}}\n')
        root = Path(work, "root")
        root.mkdir()
        (root / "main.tf.json").write_text(json.dumps(
            {"terraform": {"required_providers": {provider: {"source": address, "version": version}}}}))
        environment = {"TF_CLI_CONFIG_FILE": str(config)}
        run("tofu", "init", "-no-color", cwd=root, env=environment)
        schema = json.loads(subprocess.check_output(["tofu", "providers", "schema", "-json"], cwd=root,
                                                    env={**os.environ, **environment}))
        require(list(schema["provider_schemas"]) == [address], "the provider returned no schema")
    print(f"Started {source.name}")


def publish(packages, provider, version, repo, revision):
    """Upload an untagged candidate. The finalizer tags it after verifying its evidence."""
    name = PROVIDER + provider
    result = archive_index.publish(finalize.artifact_repository(repo, name), "provider", validate(packages, provider, version),
                                   f"v{version}", revision, *TYPES)
    return {**result, "images": json.dumps({name: result["digest"]})}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=("build", "smoke", "publish"))
    parser.add_argument("packages", type=Path)
    parser.add_argument("--provider", required=True)
    parser.add_argument("--version", default="")
    parser.add_argument("--module", type=Path)
    parser.add_argument("--platform", choices=PLATFORMS["provider"])
    args = parser.parse_args()
    require(finalize.NAME.fullmatch(args.provider), "invalid provider name")
    packages, version = args.packages.resolve(), number(args.version)
    if args.command == "build":
        build(args.module, args.provider, version, args.platform, packages)
    elif args.command == "smoke":
        smoke(packages, args.provider, version)
    else:
        finalize.outputs(publish(packages, args.provider, version, os.environ["GITHUB_REPOSITORY"], os.environ["GITHUB_SHA"]))


if __name__ == "__main__":
    main()
