#!/usr/bin/env python3
"""Build, start and publish the archives of a Go command-line tool."""
import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

import archive_index
import cli_archives
import finalize
from finalize import require


def build(module, target, binary, version, revision, output):
    """Pull requests have no version. Their archives carry none and are never published."""
    ldflags = [f"-s -w -X main.version={version} -X main.sourceRevision={revision}"] if version else []
    config = {
        "version": 2, "project_name": binary,
        "builds": [{"id": "cli", "main": target, "binary": binary, "env": ["CGO_ENABLED=0"],
                    "goos": ["linux", "darwin"], "goarch": ["amd64", "arm64"],
                    "flags": ["-trimpath", "-buildvcs=false"], "ldflags": ldflags, "mod_timestamp": "{{.CommitTimestamp}}"}],
        "archives": [{"ids": ["cli"], "formats": ["tar.gz"], "name_template": binary + "_{{ .Os }}_{{ .Arch }}",
                      "files": ["none*"], "builds_info": {"owner": "root", "group": "root"}}],
        "checksum": {"name_template": "checksums.txt"},
    }
    with tempfile.TemporaryDirectory() as work:
        file = Path(work, "goreleaser.json")
        file.write_text(json.dumps(config))
        # GoReleaser would read the latest Git tag and rejects the slash of product tags, so name the version here.
        # The limits keep four builds within the memory of a hosted runner.
        subprocess.run(["goreleaser", "release", "--snapshot", "--clean", "--parallelism", "1", "--config", str(file)],
                       cwd=module, check=True, env={**os.environ, "GORELEASER_CURRENT_TAG": version or "v0.0.0",
                                                    "GOMAXPROCS": "2", "GOFLAGS": "-p=2"})
    output.mkdir()
    for path in (*(Path(module, "dist", name) for name in cli_archives.names(binary)), Path(module, "dist/checksums.txt")):
        shutil.copy(path, output)
    cli_archives.validate(output, binary)


def publish(archives, binary, version, repo, revision):
    """Upload an untagged candidate. The finalizer tags it after verifying its evidence."""
    cli_archives.validate(archives, binary)
    files = {platform: archives / cli_archives.name(binary, platform) for platform in finalize.PLATFORMS["cli"]}
    return archive_index.publish(finalize.artifact_repository(repo, "cli"), "cli", files, version, revision,
                                 "application/vnd.mise.tool.v1", "application/gzip")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=("build", "smoke", "publish"))
    parser.add_argument("archives", type=Path)
    parser.add_argument("--binary", required=True)
    parser.add_argument("--version", default="")
    parser.add_argument("--module", type=Path)
    parser.add_argument("--target")
    args = parser.parse_args()
    require(finalize.BINARY.fullmatch(args.binary), "invalid binary name")
    require(not args.version or finalize.VERSION.fullmatch(args.version), "invalid release version")
    archives, revision = args.archives.resolve(), os.environ["GITHUB_SHA"]
    if args.command == "build":
        build(args.module, args.target, args.binary, args.version, revision, archives)
    elif args.command == "smoke":
        cli_archives.smoke(archives, args.binary, args.version, revision)
    else:
        finalize.outputs(publish(archives, args.binary, args.version, os.environ["GITHUB_REPOSITORY"], revision))


if __name__ == "__main__":
    main()
