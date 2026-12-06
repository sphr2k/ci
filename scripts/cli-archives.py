#!/usr/bin/env python3
"""Verify the mise-oci archive contract without extracting arbitrary paths."""
import argparse
import hashlib
import json
import pathlib
import platform
import re
import tarfile
import tempfile
import subprocess

PLATFORMS = ("linux_amd64", "linux_arm64", "darwin_amd64", "darwin_arm64")
ARCHIVE_LIMIT = 128 * 1024 * 1024
BINARY_LIMIT = 256 * 1024 * 1024

def require(condition, message):
    if not condition:
        raise ValueError(message)

def sha(path):
    with path.open("rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()

def validate(directory, binary):
    require(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]*", binary), "invalid binary name")
    expected = {f"{binary}_{p}.tar.gz" for p in PLATFORMS}
    require({p.name for p in directory.iterdir()} == expected | {"checksums.txt"}, "unexpected archive set")
    manifest = {}
    for line in (directory / "checksums.txt").read_text().splitlines():
        match = re.fullmatch(r"([0-9a-f]{64})  ([a-zA-Z0-9_.-]+[.]tar[.]gz)", line)
        require(match, "invalid checksum line")
        digest, name = match.groups()
        require(name not in manifest, "duplicate checksum")
        manifest[name] = digest
    require(set(manifest) == expected, "missing or unexpected checksum")
    for name in sorted(expected):
        path = directory / name
        require(path.is_file() and not path.is_symlink() and 0 < path.stat().st_size <= ARCHIVE_LIMIT, "invalid archive file")
        require(sha(path) == manifest[name], "archive checksum mismatch")
        with tarfile.open(path, "r:gz") as archive:
            members = archive.getmembers()
            require(len(members) == 1, "archive must contain one entry")
            member = members[0]
            require(member.name in (binary, "./" + binary) and member.isfile(), "archive must contain one regular root binary")
            require(0 < member.size <= BINARY_LIMIT and member.mode & 0o111, "invalid binary size or mode")
    return manifest

def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("directory", type=pathlib.Path)
    parser.add_argument("binary")
    parser.add_argument("--smoke", choices=PLATFORMS)
    parser.add_argument("--version", default="")
    parser.add_argument("--source-revision", default="")
    args = parser.parse_args()
    validate(args.directory, args.binary)
    if args.smoke:
        os_name = platform.system().lower()
        arch = {"x86_64": "amd64", "amd64": "amd64", "arm64": "arm64", "aarch64": "arm64"}.get(platform.machine().lower())
        require(f"{os_name}_{arch}" == args.smoke, "wrong native runner")
        with tempfile.TemporaryDirectory() as tmp:
            executable = pathlib.Path(tmp) / args.binary
            with tarfile.open(args.directory / f"{args.binary}_{args.smoke}.tar.gz", "r:gz") as archive:
                member = archive.getmembers()[0]
                with archive.extractfile(member) as source, executable.open("wb") as target:
                    import shutil
                    shutil.copyfileobj(source, target)
            executable.chmod(0o755)
            if args.version:
                result = subprocess.run([str(executable), "--build-info"], check=True,
                                        capture_output=True, timeout=30)
                require(json.loads(result.stdout) == {
                    "name": args.binary,
                    "version": args.version,
                    "sourceRevision": args.source_revision,
                }, "CLI version or source revision mismatch")
            else:
                subprocess.run([str(executable), "--version"], check=True, timeout=30)
    print("Verified four archive checksums and structure")

if __name__ == "__main__":
    main()

