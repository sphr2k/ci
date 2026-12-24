"""Verify the mise-oci archive contract without extracting arbitrary paths."""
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

def name(binary, platform):
    return f"{binary}_{platform.replace('/', '_')}.tar.gz"

def names(binary):
    return {name(binary, platform) for platform in PLATFORMS}

def validate(directory, binary):
    require(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]*", binary), "invalid binary name")
    expected = names(binary)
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

def smoke(directory, binary, version, source):
    """Start this machine's tool. Pull requests have no version to compare."""
    arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(platform.machine(), platform.machine())
    path = directory / name(binary, f"{platform.system().lower()}/{arch}")
    with tempfile.TemporaryDirectory() as work:
        executable = pathlib.Path(work, binary)
        with tarfile.open(path, "r:gz") as archive:
            executable.write_bytes(archive.extractfile(archive.getmembers()[0]).read())
        executable.chmod(0o755)
        if not version:
            subprocess.run([str(executable), "--version"], check=True, timeout=30)
            return
        result = subprocess.run([str(executable), "--build-info"], check=True, capture_output=True, timeout=30)
        require(json.loads(result.stdout) == {"name": binary, "version": version, "sourceRevision": source},
                "CLI version or source revision mismatch")
