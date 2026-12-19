"""Verify native OCI image descriptors independently of package artifacts."""
import hashlib
import json
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import oci_bundles

MANIFEST = "application/vnd.oci.image.manifest.v1+json"
INDEX = "application/vnd.oci.image.index.v1+json"
CONFIG = "application/vnd.oci.image.config.v1+json"
LAYER = "application/vnd.oci.image.layer.v1.tar+gzip"
LAYERS = {LAYER, "application/vnd.oci.image.layer.v1.tar", "application/vnd.oci.image.layer.v1.tar+zstd"}
DIGEST = re.compile(r"sha256:[0-9a-f]{64}")


def require(ok, message):
    if not ok:
        raise ValueError(message)


def digest(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


def unique_fields(pairs):
    value = dict(pairs)
    require(len(value) == len(pairs), "duplicate image field")
    return value


def fetch(image, value, kind):
    return oci_bundles.fetch(image, value, kind, "fetch", *(["--output", "-"] if kind == "blob" else []))


def read(image, desc, kind):
    require(isinstance(desc, dict) and isinstance(desc.get("digest"), str) and
            DIGEST.fullmatch(desc["digest"]) and type(desc.get("size")) is int and
            desc["size"] >= 0 and not desc.get("urls") and "data" not in desc,
            "invalid image descriptor")
    data = fetch(image, desc["digest"], kind)
    require(len(data) == desc["size"] and digest(data) == desc["digest"], "image descriptor mismatch")
    return data


def parse(data):
    value = json.loads(data, object_pairs_hook=unique_fields)
    require(isinstance(value, dict) and value.get("schemaVersion") == 2, "invalid image manifest")
    return value


def verify(image, root, platforms, expected_media_type=None):
    require(isinstance(root, str) and DIGEST.fullmatch(root), "invalid image root")
    require(isinstance(platforms, dict) and platforms and all(
        isinstance(k, str) and re.fullmatch(r"[a-z0-9]+/[a-z0-9_]+", k) and
        isinstance(v, str) and DIGEST.fullmatch(v) for k, v in platforms.items()
    ) and len(set(platforms.values())) == len(platforms), "invalid expected platforms")
    raw = fetch(image, root, "manifest")
    require(digest(raw) == root, "image root mismatch")
    parsed = parse(raw)
    require(expected_media_type is None or parsed.get("mediaType") == expected_media_type,
            "image root media type mismatch")
    if parsed.get("mediaType") == INDEX:
        entries = parsed.get("manifests")
        require(isinstance(entries, list) and len(entries) == len(platforms), "unexpected runtime manifest count")
        selected = {}
        for entry in entries:
            platform = entry.get("platform", {}) if isinstance(entry, dict) else {}
            require(isinstance(platform, dict), "invalid image platform")
            key = f'{platform.get("os")}/{platform.get("architecture")}'
            require(not platform.get("variant") and key in platforms and key not in selected and
                    entry.get("mediaType") == MANIFEST and entry.get("digest") == platforms[key],
                    "unexpected image platform or manifest")
            selected[key] = (entry["digest"], parse(read(image, entry, "manifest")))
    else:
        require(len(platforms) == 1 and root in platforms.values(), "single manifest not bound to platform")
        selected = {next(iter(platforms)): (root, parsed)}
    require(set(selected) == set(platforms), "missing image platform")
    for key, (_, manifest) in selected.items():
        require(manifest.get("mediaType") == MANIFEST and not manifest.get("artifactType"), "not a runtime image manifest")
        config = manifest.get("config")
        require(isinstance(config, dict) and config.get("mediaType") == CONFIG, "invalid image config")
        image_config = json.loads(read(image, config, "blob"), object_pairs_hook=unique_fields)
        require(f'{image_config.get("os")}/{image_config.get("architecture")}' == key and
                not image_config.get("variant"), "image config platform mismatch")
        layers = manifest.get("layers")
        require(isinstance(layers, list) and layers, "missing image layers")
        for layer in layers:
            require(isinstance(layer, dict) and layer.get("mediaType") in LAYERS, "invalid image layer")
            read(image, layer, "blob")
    return {key: value[0] for key, value in selected.items()}
