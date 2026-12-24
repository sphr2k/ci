"""Assemble OCI packages with their SPDX inventories and the release record.

Runs in the read-only build job of build-oci-packages.yml. The publish job validates everything again and signs it.
"""
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import tarfile
import tempfile

import continuous as release
import finalize
from finalize import require
import oci_record
import package_build
import package_layout

CREATED = "1970-01-01T00:00:00Z"
MAX_LAYER = 512 * 1024 * 1024
ABSOLUTE_PATH = re.compile(r"(?:^|[\s'\",(])(?:/(?=[A-Za-z0-9._-])|[A-Za-z]:[\\/]|file:/)")
CREDENTIAL = re.compile(
    r"-----BEGIN [^-]*PRIVATE KEY-----|https?://[^/\s]*@|"
    r"[?&](?:access_token|api_key|password|signature|secret)=|"
    r"\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{64,}|(?:AKIA|ASIA)[A-Z0-9]{16})",
    re.IGNORECASE,
)


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()


def layer(payload):
    """Pack a directory. The same files always give the same bytes."""
    paths = sorted(payload.rglob("*"), key=lambda path: path.relative_to(payload).as_posix())
    require(any(path.is_file() for path in paths), "empty package")
    packed = io.BytesIO()
    with gzip.GzipFile(filename="", mode="wb", fileobj=packed, mtime=0) as stream, \
            tarfile.open(fileobj=stream, mode="w", format=tarfile.PAX_FORMAT) as archive:
        for path in paths:
            require(not path.is_symlink() and (path.is_file() or path.is_dir()), f"unsupported file {path.name}")
            info = tarfile.TarInfo(path.relative_to(payload).as_posix())
            if path.is_dir():
                info.type, info.mode = tarfile.DIRTYPE, 0o755
                archive.addfile(info)
                continue
            info.size = path.stat().st_size
            info.mode = 0o755 if path.stat().st_mode & 0o111 else 0o644
            with path.open("rb") as content:
                archive.addfile(info, content)
    require(packed.tell() <= MAX_LAYER, "package exceeds the maximum size")
    return packed.getvalue()


def layer_type(artifact_type):
    base, separator, version = artifact_type.rpartition(".v1")
    return f"{base}.layer.v1.tar+gzip" if separator and not version else f"{artifact_type}.layer.tar+gzip"


def public(value, scan):
    """Return an inventory without the scan directory. Refuse any other local path and credentials."""
    if isinstance(value, dict):
        return {public(key, scan): public(item, scan) for key, item in value.items()}
    if isinstance(value, list):
        return [public(item, scan) for item in value]
    if not isinstance(value, str):
        return value
    value = re.sub(r"(^|[\s,])/(?=(?:input|bundle)/)", r"\1", value.replace(f"{scan}/", "").replace(scan, ""))
    require(not ABSOLUTE_PATH.search(value) and not CREDENTIAL.search(value),
            "the inventory contains a local path or a credential")
    return value


def inventory(root, name, payload, directory, source):
    """List the packages in the payload and in the tracked files of its source directory, such as the lockfile."""
    with tempfile.TemporaryDirectory() as work:
        scan, home = Path(work).resolve() / "scan", Path(work) / "home"
        scan.mkdir()
        home.mkdir()
        tree = source if directory == "." else f"{source}:{directory}"
        tracked = subprocess.check_output(["git", "archive", "--format=tar", tree], cwd=root)
        with tarfile.open(fileobj=io.BytesIO(tracked)) as archive:
            archive.extractall(scan / "input", filter="data")
        with tarfile.open(fileobj=io.BytesIO(payload)) as archive:
            archive.extractall(scan / "bundle", filter="data")
        # Syft gets no configuration of the runner. The tools that build a Worker are development dependencies.
        result = subprocess.run(
            ["syft", "scan", f"dir:{scan}", "--source-name", name, "--source-version", source, "--quiet",
             "-o", "spdx-json"],
            cwd=home, env={**os.environ, "SYFT_JAVASCRIPT_INCLUDE_DEV_DEPENDENCIES": "true"},
            stdout=subprocess.PIPE, check=True, timeout=180)
        return public(json.loads(result.stdout), str(scan))


def assemble(root, packages, output, policy, qualification):
    """Write layout, inventories and record for {name: (payload directory, source directory)}.

    `package_build.py prepare` has written policy and qualification.
    """
    output = Path(output)
    policy = release.read_record(Path(policy).read_bytes())
    qualification = release.read_record(Path(qualification).read_bytes())
    require(packages.keys() == policy["components"].keys(), "packages differ from the policy")
    source = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=root, text=True).strip()
    signer = {**qualification, "workflow": package_build.WORKFLOW}
    blobs, inventories = output / "layout/blobs/sha256", output / "spdx"
    blobs.mkdir(parents=True)
    inventories.mkdir()

    def blob(media_type, data):
        digest = hashlib.sha256(data).hexdigest()
        (blobs / digest).write_bytes(data)
        return {"mediaType": media_type, "digest": f"sha256:{digest}", "size": len(data)}

    manifests, artifacts = [], {}
    for name, (payload, directory) in sorted(packages.items()):
        spec = policy["components"][name]
        packed = layer(payload)
        manifest = blob(oci_record.MANIFEST_TYPE, canonical({
            "schemaVersion": 2,
            "mediaType": oci_record.MANIFEST_TYPE,
            "artifactType": spec["artifactType"],
            "config": blob(package_layout.EMPTY_CONFIG, b"{}"),
            "layers": [{**blob(layer_type(spec["artifactType"]), packed),
                        "annotations": {package_layout.TITLE: f"{name}.tar.gz"}}],
            "annotations": {package_layout.CREATED: CREATED},
        }))
        manifests.append({**manifest, "artifactType": spec["artifactType"],
                          "annotations": {package_layout.REF_NAME: name}})
        artifacts[name] = {
            "repository": spec["repository"], "digest": manifest["digest"], "mediaType": oci_record.MANIFEST_TYPE,
            "build": {"sourceRevision": source, "transport": "ghcr-v1", "signer": signer},
        }
        (inventories / f"{name}.spdx.json").write_bytes(canonical(inventory(root, name, packed, directory, source)))
    (output / "layout/oci-layout").write_bytes(canonical({"imageLayoutVersion": "1.0.0"}))
    (output / "layout/index.json").write_bytes(canonical(
        {"schemaVersion": 2, "mediaType": finalize.INDEX_TYPE, "manifests": manifests}))
    record = {
        "schemaVersion": 2,
        "profile": "continuous",
        "sourceRepository": os.environ["GITHUB_REPOSITORY"],
        "sourceRef": release.SOURCE_REF,
        "sourceRevision": source,
        "qualification": qualification,
        "artifacts": artifacts,
    }
    (output / "record.json").write_text(finalize.record_text(record))
    package_layout.validate(output, record, policy)
    return record
