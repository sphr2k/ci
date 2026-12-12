"""Validate the local OCI packages and inventories for protected CI."""

import hashlib
import json
from pathlib import Path
import re
import stat

from continuous import ARTIFACT_TYPE, NAME, matches, read_record, reject_duplicate_keys
from finalize import DIGEST, INDEX_TYPE, require
from oci_record import MANIFEST_TYPE, MAX_RECORD, digest_of


EMPTY_CONFIG = "application/vnd.oci.empty.v1+json"
REF_NAME = "org.opencontainers.image.ref.name"
CREATED = "org.opencontainers.image.created"
TITLE = "org.opencontainers.image.title"
MAX_SPDX = 64 * 1024 * 1024
BASENAME = re.compile(r"[A-Za-z0-9][A-Za-z0-9_.-]*")
TIMESTAMP = re.compile(r"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})", re.ASCII)
VERSIONED_PURL = re.compile(r"pkg:[a-z][a-z0-9.+-]*/[^@\s?#]+@[^@\s?#]+(?:\?[^\s#]+)?(?:#[^\s]+)?")
NON_LAYER_MEDIA = {
    INDEX_TYPE,
    MANIFEST_TYPE,
    EMPTY_CONFIG,
    "application/vnd.oci.artifact.manifest.v1+json",
    "application/vnd.oci.image.config.v1+json",
    "application/vnd.docker.container.image.v1+json",
    "application/vnd.docker.distribution.manifest.v2+json",
    "application/vnd.docker.distribution.manifest.list.v2+json",
}


def files(path, *, directories=(), names=None):
    require(stat.S_ISDIR(path.lstat().st_mode), "expected a regular layout directory")
    entries = {item.name: item for item in path.iterdir()}
    directory_names = set(directories)
    if names is not None:
        require(entries.keys() == directory_names | set(names), "unexpected files in package input")
    result = {}
    for name in entries.keys() - directory_names:
        entry = entries[name]
        metadata = entry.lstat()
        require(stat.S_ISREG(metadata.st_mode) and metadata.st_nlink == 1, "expected an unlinked regular input file")
        result[name] = entry
    return result


def bounded(path, limit):
    with path.open("rb") as stream:
        raw = stream.read(limit + 1)
    require(0 < len(raw) <= limit, "invalid package metadata size")
    return raw


def document(path, limit=MAX_RECORD):
    value = json.loads(bounded(path, limit), object_pairs_hook=reject_duplicate_keys)
    require(isinstance(value, dict), "expected a JSON object in package input")
    return value


def check_fields(value, required, optional=()):
    require(isinstance(value, dict) and set(required) <= value.keys() <= set(required) | set(optional),
            "unexpected OCI descriptor fields")


def annotations(value, allowed):
    require(isinstance(value, dict) and value.keys() <= set(allowed) and
            all(isinstance(item, str) and item and item.isprintable() for item in value.values()),
            "invalid OCI annotations")
    require(CREATED not in value or matches(TIMESTAMP, value[CREATED]), "invalid OCI creation timestamp")


def blob_identity(descriptor):
    value, size = descriptor["digest"], descriptor["size"]
    require(matches(DIGEST, value) and type(size) is int and size > 0, "invalid OCI blob descriptor")
    return value.removeprefix("sha256:"), size


def verify_blob(descriptor, blobs, used):
    name, size = blob_identity(descriptor)
    require(name in blobs, "missing OCI blob")
    path = blobs[name]
    require(path.stat().st_size == size, "OCI blob size mismatch")
    with path.open("rb") as stream:
        actual = hashlib.file_digest(stream, "sha256").hexdigest()
    require(actual == name, "OCI blob digest mismatch")
    used.add(name)
    return path


def package_descriptors(manifest, artifact_type):
    """Check that the manifest describes only a local opaque package."""
    check_fields(manifest, ("schemaVersion", "mediaType", "artifactType", "config", "layers"), ("annotations",))
    require(type(manifest["schemaVersion"]) is int and manifest["schemaVersion"] == 2 and
            manifest["mediaType"] == MANIFEST_TYPE and manifest["artifactType"] == artifact_type, "unexpected OCI manifest")
    annotations(manifest.get("annotations", {}), (CREATED,))

    config = manifest["config"]
    check_fields(config, ("mediaType", "digest", "size"), ("data",))
    require(config["mediaType"] == EMPTY_CONFIG and config["digest"] == digest_of(b"{}") and config["size"] == 2
            and config.get("data", "e30=") == "e30=",
            "expected an empty OCI config")
    blob_identity(config)

    layers = manifest["layers"]
    require(isinstance(layers, list) and len(layers) == 1, "expected exactly one OCI package layer")
    layer, = layers
    check_fields(layer, ("mediaType", "digest", "size"), ("annotations",))
    media = layer["mediaType"]
    require(matches(ARTIFACT_TYPE, media) and media not in NON_LAYER_MEDIA, "unexpected OCI package layer media type")
    metadata = layer.get("annotations", {})
    annotations(metadata, (TITLE,))
    require(TITLE not in metadata or matches(BASENAME, metadata[TITLE]), "unsafe OCI layer title")
    blob_identity(layer)
    return config, layer


def verify_manifest(descriptor, artifact, spec, blobs, used):
    type_ = spec["artifactType"]
    require(spec["kind"] == "oci" and descriptor["mediaType"] == artifact["mediaType"] == MANIFEST_TYPE and
            descriptor["artifactType"] == type_ and descriptor["digest"] == artifact["digest"],
            "OCI manifest does not match the component")
    require(type(descriptor["size"]) is int and 0 < descriptor["size"] <= MAX_RECORD, "invalid OCI manifest size")
    manifest = document(verify_blob(descriptor, blobs, used))
    config, layer = package_descriptors(manifest, type_)
    verify_blob(config, blobs, used)
    verify_blob(layer, blobs, used)


def inventory(path):
    spdx = document(path, MAX_SPDX)
    packages = spdx.get("packages")
    require(spdx.get("spdxVersion") == "SPDX-2.3" and isinstance(packages, list) and packages,
            "expected SPDX 2.3 package inventory")
    versioned = False
    for package in packages:
        require(isinstance(package, dict), "invalid SPDX package inventory")
        refs = package.get("externalRefs", [])
        require(isinstance(refs, list) and all(isinstance(ref, dict) for ref in refs), "invalid SPDX external references")
        version = package.get("versionInfo")
        if isinstance(version, str) and version.strip():
            versioned |= any(ref.get("referenceType") == "purl" and matches(VERSIONED_PURL, ref.get("referenceLocator"))
                             for ref in refs)
    require(versioned, "missing versioned package inventory")
    return json.dumps(spdx, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()


def validate(root: Path, record: dict, policy: dict) -> dict[str, bytes]:
    """Verify the complete input tree and return canonical SPDX for each component."""
    try:
        artifacts = record["artifacts"]
        require(artifacts and all(matches(NAME, name) for name in artifacts), "invalid component names")
        files(root, directories=("layout", "spdx"), names=("record.json",))
        require(read_record(bounded(root / "record.json", MAX_RECORD)) == record, "package record changed")
        spdx = files(root / "spdx", names=(f"{name}.spdx.json" for name in artifacts))
        layout = root / "layout"
        files(layout, directories=("blobs",), names=("oci-layout", "index.json"))
        files(layout / "blobs", directories=("sha256",), names=())
        blobs = files(layout / "blobs/sha256")
        require(document(layout / "oci-layout") == {"imageLayoutVersion": "1.0.0"}, "unsupported OCI layout")
        index = document(layout / "index.json")
        check_fields(index, ("schemaVersion", "mediaType", "manifests"))
        require(type(index["schemaVersion"]) is int and index["schemaVersion"] == 2 and index["mediaType"] == INDEX_TYPE and
                isinstance(index["manifests"], list) and len(index["manifests"]) == len(artifacts), "unexpected OCI index")
        remaining = set(artifacts)
        used = set()
        for descriptor in index["manifests"]:
            check_fields(descriptor, ("mediaType", "digest", "size", "artifactType", "annotations"))
            metadata = descriptor["annotations"]
            annotations(metadata, (REF_NAME, CREATED))
            name = metadata.get(REF_NAME)
            require(name in remaining, "unexpected or duplicate OCI component")
            remaining.remove(name)
            verify_manifest(descriptor, artifacts[name], policy["components"][name], blobs, used)
        require(not remaining and blobs.keys() == used, "unexpected or unreferenced OCI blob")
        return {name: inventory(spdx[f"{name}.spdx.json"]) for name in artifacts}
    except (OSError, RecursionError) as error:
        raise ValueError("invalid package input tree") from error
