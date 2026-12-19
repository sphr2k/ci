#!/usr/bin/env python3
"""Assemble deterministic OCI packages, SPDX 2.3 inventories, and continuous release records."""

import argparse
import copy
import gzip
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
from typing import Mapping

_RELEASE_DIR = str(Path(__file__).resolve().parent)
if _RELEASE_DIR not in sys.path:
    sys.path.insert(0, _RELEASE_DIR)

import continuous as release
import finalize
from finalize import require
import oci_record
import package_layout
import qualify

BUILD_WORKFLOW = "sphr2k/ci/.github/workflows/build-oci-packages.yml"
QUALIFY_WORKFLOW = qualify.WORKFLOW
DEFAULT_CACHE_SCOPE = "oci-package-v1"
CACHE_MARKER = "oci-package-cache-v1 "
LEGACY_CACHE_MARKER = "mcp-gateway-frozen-build-v1 "
BUILD_ORIGIN_FILE = ".build-origin.json"
BUILD_TESTS = ["oci-package-build"]
QUALIFICATION_TESTS = ["oci-inventory"]
CREATED_EPOCH = "1970-01-01T00:00:00Z"
EMPTY_CONFIG_BYTES = b"{}"
EMPTY_CONFIG_DATA = "e30="
MAX_LAYER_BYTES = 512 * 1024 * 1024

BUILD_KEY_RE = re.compile(r"[A-Za-z0-9][A-Za-z0-9_.:-]{0,255}")
ABSOLUTE_PATH_RE = re.compile(r"(?:^|[\s'\",(])(?:/(?=[A-Za-z0-9._-])|[A-Za-z]:[\\/]|file:/)")
CREDENTIAL_RE = re.compile(
    r"-----BEGIN [^-]*PRIVATE KEY-----|https?://[^/\s]*@|"
    r"[?&](?:access_token|api_key|password|signature|secret)=|"
    r"\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{64,}|(?:AKIA|ASIA)[A-Z0-9]{16})",
    re.IGNORECASE,
)


def _read_regular_file(path: Path, limit: int = oci_record.MAX_RECORD) -> bytes:
    try:
        metadata = path.lstat()
    except OSError as error:
        raise ValueError(f"missing or unreadable file: {path.name}") from error
    require(stat.S_ISREG(metadata.st_mode) and metadata.st_nlink == 1, f"expected an unlinked regular file: {path.name}")
    with path.open("rb") as stream:
        raw = stream.read(limit + 1)
    require(0 < len(raw) <= limit, f"invalid file size: {path.name}")
    return raw


def _read_json_file(path: Path, limit: int = oci_record.MAX_RECORD) -> dict:
    value = json.loads(_read_regular_file(path, limit), object_pairs_hook=release.reject_duplicate_keys)
    require(isinstance(value, dict), f"expected a JSON object in {path.name}")
    return value


def _load_json_arg(value: dict | Path | str, *, label: str) -> dict:
    if isinstance(value, dict):
        return copy.deepcopy(value)
    if isinstance(value, (str, Path)):
        return _read_json_file(Path(value))
    raise ValueError(f"invalid {label} input")


def _canonical_json_bytes(value: object) -> bytes:
    return json.dumps(value, sort_keys=True, separators=(",", ":"), allow_nan=False).encode("utf-8")


def _validate_build_key(value: object) -> str:
    require(isinstance(value, str) and BUILD_KEY_RE.fullmatch(value) is not None, "invalid component buildKey")
    return value


def _validate_cache_scope(value: object) -> str:
    require(
        isinstance(value, str) and bool(value) and value == value.strip() and value.isprintable() and len(value) <= 256,
        "invalid cache scope",
    )
    return value


def _validate_repo(repo: object) -> str:
    require(
        release.matches(release.REPO, repo) and all(part not in (".", "..") for part in repo.split("/")),
        "invalid repository",
    )
    return repo


def _validate_oci_policy(repo: str, policy: dict) -> None:
    release.validate_policy(repo, policy)
    for name, spec in policy["components"].items():
        require(
            spec["kind"] == "oci"
            and spec["repository"] == f"ghcr.io/{repo.lower()}/{name}"
            and spec["buildTests"] == BUILD_TESTS
            and spec["qualificationTests"] == QUALIFICATION_TESTS
            and spec["reuseTests"] in ([], ["oci-previous-release"]),
            "unsupported package policy",
        )


def _default_layer_media_type(artifact_type: str) -> str:
    if artifact_type.endswith(".v1"):
        media = artifact_type[:-3] + ".layer.v1.tar+gzip"
    else:
        media = f"{artifact_type}.layer.tar+gzip"
    return _validate_layer_media_type(media)


def _validate_layer_media_type(media: object) -> str:
    require(
        release.matches(release.ARTIFACT_TYPE, media) and media not in package_layout.NON_LAYER_MEDIA,
        "unexpected OCI package layer media type",
    )
    return media


def _read_cache_evidence(comment: object) -> dict | None:
    if comment is None:
        return None
    require(isinstance(comment, str), "invalid SPDX comment")
    lines = [
        line for line in comment.splitlines()
        if line.startswith(CACHE_MARKER) or line.startswith(LEGACY_CACHE_MARKER)
    ]
    if not lines:
        return None
    require(len(lines) == 1, "duplicate SPDX build cache evidence")
    line = lines[0]
    if line.startswith(CACHE_MARKER):
        raw = line[len(CACHE_MARKER):]
        key_field = "component"
    else:
        raw = line[len(LEGACY_CACHE_MARKER):]
        key_field = "worker"
    payload = json.loads(raw, object_pairs_hook=release.reject_duplicate_keys)
    expected_keys = {key_field, "sourceRevision", "manifestDigest", "buildKey", "cacheScope"}
    require(isinstance(payload, dict) and payload.keys() == expected_keys, "invalid SPDX build cache evidence fields")
    component = payload[key_field]
    require(release.matches(release.NAME, component), "invalid component name in SPDX cache evidence")
    require(release.matches(finalize.REVISION, payload["sourceRevision"]), "invalid sourceRevision in SPDX cache evidence")
    require(release.matches(finalize.DIGEST, payload["manifestDigest"]), "invalid manifestDigest in SPDX cache evidence")
    _validate_build_key(payload["buildKey"])
    _validate_cache_scope(payload["cacheScope"])
    return {
        "component": component,
        "sourceRevision": payload["sourceRevision"],
        "manifestDigest": payload["manifestDigest"],
        "buildKey": payload["buildKey"],
        "cacheScope": payload["cacheScope"],
    }


def _embed_cache_evidence(
    spdx: dict,
    component: str,
    source_revision: str,
    manifest_digest: str,
    build_key: str,
    cache_scope: str,
) -> None:
    require(_read_cache_evidence(spdx.get("comment")) is None, "SPDX already contains build cache evidence")
    evidence = {
        "component": component,
        "sourceRevision": source_revision,
        "manifestDigest": manifest_digest,
        "buildKey": _validate_build_key(build_key),
        "cacheScope": _validate_cache_scope(cache_scope),
    }
    line = CACHE_MARKER + json.dumps(evidence, sort_keys=True, separators=(",", ":"), allow_nan=False)
    existing = spdx.get("comment")
    require(existing is None or isinstance(existing, str), "invalid SPDX comment")
    spdx["comment"] = f"{existing}\n{line}" if existing else line


def _sanitize_and_validate_spdx(value: object, strip_prefixes: list[str]) -> object:
    if isinstance(value, str):
        cleaned = value
        for prefix in strip_prefixes:
            if prefix:
                cleaned = cleaned.replace(prefix + "/", "").replace(prefix, "")
        cleaned = re.sub(r"(^|[\s,])/(?=(?:input|bundle)/)", r"\1", cleaned)
        require(
            ABSOLUTE_PATH_RE.search(cleaned) is None and CREDENTIAL_RE.search(cleaned) is None,
            "SPDX contains a local path leak or credential reference",
        )
        return cleaned
    if isinstance(value, list):
        return [_sanitize_and_validate_spdx(item, strip_prefixes) for item in value]
    if isinstance(value, dict):
        sanitized = {}
        for key, nested in value.items():
            require(
                ABSOLUTE_PATH_RE.search(key) is None and CREDENTIAL_RE.search(key) is None,
                "SPDX key contains a local path leak or credential reference",
            )
            sanitized[key] = _sanitize_and_validate_spdx(nested, strip_prefixes)
        return sanitized
    return value


def _validate_spdx_document(spdx: dict) -> None:
    packages = spdx.get("packages")
    require(
        spdx.get("spdxVersion") == "SPDX-2.3" and isinstance(packages, list) and bool(packages),
        "expected SPDX 2.3 package inventory",
    )
    versioned = False
    for package in packages:
        require(isinstance(package, dict), "invalid SPDX package inventory")
        refs = package.get("externalRefs", [])
        require(
            isinstance(refs, list) and all(isinstance(ref, dict) for ref in refs),
            "invalid SPDX external references",
        )
        version = package.get("versionInfo")
        if isinstance(version, str) and version.strip():
            versioned |= any(
                ref.get("referenceType") == "purl"
                and release.matches(package_layout.VERSIONED_PURL, ref.get("referenceLocator"))
                for ref in refs
            )
    require(versioned, "missing versioned package inventory")


def _inspect_previous(
    previous_dir: Path,
    policy: dict,
    source_revision: str,
    cache_scope: str,
    repository: str | None = None,
) -> tuple[str, dict, dict[str, dict]]:
    require(release.matches(finalize.REVISION, source_revision), "invalid source revision")
    _validate_cache_scope(cache_scope)
    require(
        previous_dir.exists() and not previous_dir.is_symlink() and stat.S_ISDIR(previous_dir.lstat().st_mode),
        "previous packages directory is invalid",
    )
    record = release.read_record(_read_regular_file(previous_dir / "record.json"))
    repo = repository if repository is not None else record.get("sourceRepository")
    _validate_repo(repo)
    require(record.get("sourceRepository") == repo, "previous release repository mismatch")
    _validate_oci_policy(repo, policy)
    release.validate_record(repo, record, policy)
    package_layout.validate(previous_dir, record, policy)

    index = _read_json_file(previous_dir / "layout" / "index.json")
    descriptors = {
        descriptor["annotations"][package_layout.REF_NAME]: descriptor
        for descriptor in index["manifests"]
    }
    blobs_dir = previous_dir / "layout" / "blobs" / "sha256"
    seen_build_keys: set[str] = set()
    reusable: dict[str, dict] = {}

    for name in sorted(record["artifacts"]):
        artifact = record["artifacts"][name]
        spec = policy["components"][name]
        manifest_desc = descriptors[name]
        manifest_bytes = (blobs_dir / manifest_desc["digest"].removeprefix("sha256:")).read_bytes()
        manifest = json.loads(manifest_bytes, object_pairs_hook=release.reject_duplicate_keys)
        config_desc = manifest["config"]
        layer_desc = manifest["layers"][0]

        spdx_bytes = _read_regular_file(previous_dir / "spdx" / f"{name}.spdx.json", package_layout.MAX_SPDX)
        spdx_doc = json.loads(spdx_bytes, object_pairs_hook=release.reject_duplicate_keys)
        evidence = _read_cache_evidence(spdx_doc.get("comment"))
        if evidence is None:
            continue
        require(
            evidence["component"] == name
            and evidence["sourceRevision"] == artifact["build"]["sourceRevision"]
            and evidence["manifestDigest"] == manifest_desc["digest"],
            f"{name}: previous SPDX build evidence differs from the release record",
        )
        build_key = evidence["buildKey"]
        require(build_key not in seen_build_keys, f"duplicate previous buildKey: {build_key}")
        seen_build_keys.add(build_key)

        # Same-source reruns, different cache scopes, or policies forbidding reuse must rebuild fresh.
        if (
            evidence["cacheScope"] != cache_scope
            or evidence["sourceRevision"] == source_revision
            or not spec["reuseTests"]
        ):
            continue

        reusable[name] = {
            "buildKey": build_key,
            "manifest": {
                "mediaType": manifest_desc["mediaType"],
                "digest": manifest_desc["digest"],
                "size": manifest_desc["size"],
            },
            "config": {
                "mediaType": config_desc["mediaType"],
                "digest": config_desc["digest"],
                "size": config_desc["size"],
            },
            "layer": {
                "mediaType": layer_desc["mediaType"],
                "digest": layer_desc["digest"],
                "size": layer_desc["size"],
            },
            "build": copy.deepcopy(artifact["build"]),
            "spdx_bytes": spdx_bytes,
            "manifest_bytes": manifest_bytes,
            "config_bytes": (blobs_dir / config_desc["digest"].removeprefix("sha256:")).read_bytes(),
            "layer_bytes": (blobs_dir / layer_desc["digest"].removeprefix("sha256:")).read_bytes(),
        }
    return repo, record, reusable


def _prepare_atomic_destination(destination: Path, *, allow_empty_dir: bool) -> Path:
    if destination.is_symlink():
        raise ValueError(f"destination must not be a symlink: {destination}")
    if destination.exists():
        if not allow_empty_dir or not destination.is_dir() or any(destination.iterdir()):
            raise ValueError(f"destination already exists: {destination}")
    destination.parent.mkdir(parents=True, exist_ok=True)
    return Path(tempfile.mkdtemp(dir=destination.parent, prefix=f".{destination.name}.tmp-"))


def _commit_atomic_destination(staging: Path, destination: Path, *, allow_empty_dir: bool) -> None:
    if destination.is_symlink():
        raise ValueError(f"destination must not be a symlink: {destination}")
    if destination.exists():
        if not allow_empty_dir or not destination.is_dir() or any(destination.iterdir()):
            raise ValueError(f"destination already exists: {destination}")
        destination.rmdir()
    staging.rename(destination)


def restore_previous_packages(
    previous: Path | str,
    cache_out: Path | str,
    policy: dict | Path | str,
    source_revision: str,
    cache_scope: str = DEFAULT_CACHE_SCOPE,
    repository: str | None = None,
) -> dict:
    """Verify a previous package directory and materialize reusable component metadata and blobs."""
    policy_dict = _load_json_arg(policy, label="policy")
    previous_dir = Path(previous)
    cache_dir = Path(cache_out)
    repo, prev_record, reusable = _inspect_previous(
        previous_dir,
        policy_dict,
        source_revision,
        cache_scope,
        repository=_validate_repo(repository) if repository is not None else None,
    )

    staging = _prepare_atomic_destination(cache_dir, allow_empty_dir=True)
    try:
        layout_dir = staging / "layout"
        blobs_dir = layout_dir / "blobs" / "sha256"
        spdx_dir = staging / "spdx"
        blobs_dir.mkdir(parents=True)
        spdx_dir.mkdir(parents=True)

        index_manifests = []
        components_out = {}
        for name in sorted(reusable):
            entry = reusable[name]
            for desc, raw in (
                (entry["manifest"], entry["manifest_bytes"]),
                (entry["config"], entry["config_bytes"]),
                (entry["layer"], entry["layer_bytes"]),
            ):
                blob_path = blobs_dir / desc["digest"].removeprefix("sha256:")
                if not blob_path.exists():
                    blob_path.write_bytes(raw)
            spdx_rel = Path("spdx") / f"{name}.spdx.json"
            (staging / spdx_rel).write_bytes(entry["spdx_bytes"])
            index_manifests.append({
                **entry["manifest"],
                "artifactType": policy_dict["components"][name]["artifactType"],
                "annotations": {package_layout.REF_NAME: name},
            })
            components_out[name] = {
                "buildKey": entry["buildKey"],
                "manifest": entry["manifest"],
                "config": entry["config"],
                "layer": entry["layer"],
                "build": entry["build"],
                "spdx": str(cache_dir / spdx_rel),
            }

        (layout_dir / "oci-layout").write_bytes(_canonical_json_bytes({"imageLayoutVersion": "1.0.0"}))
        (layout_dir / "index.json").write_bytes(_canonical_json_bytes({
            "schemaVersion": 2,
            "mediaType": finalize.INDEX_TYPE,
            "manifests": index_manifests,
        }))
        metadata = {
            "schemaVersion": 1,
            "sourceRepository": repo,
            "sourceRevision": prev_record["sourceRevision"],
            "cacheScope": cache_scope,
            "cacheDir": str(cache_dir),
            "components": components_out,
        }
        (staging / "cache.json").write_bytes(_canonical_json_bytes(metadata))
        _commit_atomic_destination(staging, cache_dir, allow_empty_dir=True)
        return metadata
    except Exception:
        shutil.rmtree(staging, ignore_errors=True)
        raise


def _git(source_root: Path, *args: str) -> bytes:
    try:
        return subprocess.run(
            ["git", "-C", str(source_root), *args],
            check=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        ).stdout
    except subprocess.CalledProcessError as error:
        detail = error.stderr.decode("utf-8", errors="replace").strip()
        raise ValueError(f"git command failed ({' '.join(args)}): {detail}") from error


def _verify_clean_git_root(source_root: Path) -> str:
    require(
        source_root.exists() and not source_root.is_symlink() and stat.S_ISDIR(source_root.lstat().st_mode),
        "source root must be an existing directory",
    )
    resolved_root = source_root.resolve()
    toplevel = _git(resolved_root, "rev-parse", "--show-toplevel").decode("utf-8").strip()
    require(Path(toplevel).resolve() == resolved_root, "source root must be a clean Git repository root")
    status = _git(resolved_root, "status", "--porcelain").decode("utf-8")
    require(not status.strip(), "source checkout must be clean")
    revision = _git(resolved_root, "rev-parse", "HEAD").decode("utf-8").strip()
    require(release.matches(finalize.REVISION, revision), "invalid Git HEAD revision")
    return revision


def _verify_builder_context(env: Mapping[str, str], source_revision: str) -> tuple[str, dict]:
    require(env.get("GITHUB_ACTIONS") == "true", "expected GitHub Actions builder context")
    repo = _validate_repo(env.get("GITHUB_REPOSITORY", ""))
    require(env.get("GITHUB_REF") == release.SOURCE_REF, "expected protected main ref")
    require(env.get("GITHUB_REF_PROTECTED") == "true", "expected protected main branch")
    require(env.get("GITHUB_SHA") == source_revision, "GITHUB_SHA differs from source checkout")
    builder_sha = env.get("OCI_BUILD_JOB_WORKFLOW_SHA", "")
    require(release.matches(finalize.REVISION, builder_sha), "invalid OCI_BUILD_JOB_WORKFLOW_SHA")
    require(
        env.get("OCI_BUILD_JOB_WORKFLOW_REF") == f"{BUILD_WORKFLOW}@{builder_sha}",
        "unexpected OCI_BUILD_JOB_WORKFLOW_REF",
    )
    run_id = finalize.checked_number(env.get("GITHUB_RUN_ID", ""))
    run_attempt = finalize.checked_number(env.get("GITHUB_RUN_ATTEMPT", ""))
    return repo, {
        "workflow": BUILD_WORKFLOW,
        "revision": builder_sha,
        "runId": run_id,
        "runAttempt": run_attempt,
    }


def _validate_component_metadata(name: str, raw: dict) -> dict:
    allowed = {"buildKey", "spdxSourceDir", "layerMediaType", "layerTitle", "reused", "build", "component", "worker"}
    require(isinstance(raw, dict) and set(raw) <= allowed, f"{name}: unexpected staged metadata fields")
    for alias in ("component", "worker"):
        if alias in raw:
            require(raw[alias] == name, f"{name}: staged metadata component mismatch")
    build_key = _validate_build_key(raw.get("buildKey"))
    spdx_source_dir = raw.get("spdxSourceDir")
    if spdx_source_dir is not None:
        require(isinstance(spdx_source_dir, str) and bool(spdx_source_dir.strip()), f"{name}: invalid spdxSourceDir")
    layer_media_type = raw.get("layerMediaType")
    if layer_media_type is not None:
        _validate_layer_media_type(layer_media_type)
    layer_title = raw.get("layerTitle")
    if layer_title is not None:
        require(release.matches(package_layout.BASENAME, layer_title), f"{name}: invalid layerTitle")
    reused = raw.get("reused")
    if reused is not None and not isinstance(reused, bool):
        require(
            isinstance(reused, dict)
            and set(reused) == {"manifestDigest", "layerDigest"}
            and release.matches(finalize.DIGEST, reused.get("manifestDigest"))
            and release.matches(finalize.DIGEST, reused.get("layerDigest")),
            f"{name}: invalid reused digest hint",
        )
    build = raw.get("build")
    if build is not None:
        require(
            isinstance(build, dict)
            and "sourceRevision" in build
            and release.matches(finalize.REVISION, build["sourceRevision"]),
            f"{name}: invalid staged build metadata",
        )
    return {
        "buildKey": build_key,
        "spdxSourceDir": spdx_source_dir,
        "layerMediaType": layer_media_type,
        "layerTitle": layer_title,
        "reused": reused,
        "build": build,
    }


def _load_staged_metadata(
    staged: Path,
    expected_names: list[str],
    source_revision: str,
    cache_scope: str,
) -> dict[str, dict]:
    require(
        staged.exists() and not staged.is_symlink() and stat.S_ISDIR(staged.lstat().st_mode),
        "staged components directory is invalid",
    )
    entries = {item.name: item for item in staged.iterdir()}
    expected_set = set(expected_names)
    origin_path = entries.get(BUILD_ORIGIN_FILE)
    if origin_path is not None:
        origin = _read_json_file(origin_path)
        component_key = "components" if "components" in origin else "workers"
        require(
            origin.keys() == {"sourceRevision", "cacheScope", component_key},
            "invalid .build-origin.json fields",
        )
        require(origin["sourceRevision"] == source_revision, "staged .build-origin.json sourceRevision mismatch")
        require(origin["cacheScope"] == cache_scope, "staged .build-origin.json cacheScope mismatch")
        raw_map = origin[component_key]
        require(
            isinstance(raw_map, dict) and raw_map.keys() == expected_set,
            "incomplete or unexpected components in .build-origin.json",
        )
        unexpected = set(entries) - {BUILD_ORIGIN_FILE} - expected_set
        require(not unexpected, f"unexpected entries in staged directory: {sorted(unexpected)}")
        return {name: _validate_component_metadata(name, raw_map[name]) for name in expected_names}

    meta_files = {f"{name}.json" for name in expected_names}
    require(meta_files <= set(entries), "missing component metadata JSON in staged directory")
    unexpected = set(entries) - meta_files - expected_set
    require(not unexpected, f"unexpected entries in staged directory: {sorted(unexpected)}")
    return {
        name: _validate_component_metadata(name, _read_json_file(entries[f"{name}.json"]))
        for name in expected_names
    }


def _resolve_payload_dir(staged: Path, name: str) -> Path:
    component_dir = staged / name
    require(
        component_dir.exists() and not component_dir.is_symlink() and stat.S_ISDIR(component_dir.lstat().st_mode),
        f"{name}: missing staged payload directory",
    )
    children = list(component_dir.iterdir())
    if len(children) == 1 and children[0].name == "files":
        files_dir = children[0]
        if not files_dir.is_symlink() and stat.S_ISDIR(files_dir.lstat().st_mode):
            return files_dir
    return component_dir


def _scan_payload_tree(root: Path) -> list[tuple[str, Path, bool, os.stat_result]]:
    items: list[tuple[str, Path, bool, os.stat_result]] = []
    file_count = 0

    def walk(directory: Path, prefix: PurePosixPath) -> None:
        nonlocal file_count
        with os.scandir(directory) as handle:
            children = sorted(handle, key=lambda entry: entry.name)
        for child in children:
            require(
                child.name not in ("", ".", "..") and "\\" not in child.name and "/" not in child.name,
                f"unsafe staged path component: {child.name}",
            )
            child_path = Path(child.path)
            st = child_path.lstat()
            require(not stat.S_ISLNK(st.st_mode), f"symlinks are not allowed in staged payload: {child.name}")
            rel = prefix / child.name
            rel_posix = rel.as_posix()
            if stat.S_ISDIR(st.st_mode):
                items.append((rel_posix, child_path, True, st))
                walk(child_path, rel)
            elif stat.S_ISREG(st.st_mode):
                file_count += 1
                items.append((rel_posix, child_path, False, st))
            else:
                raise ValueError(f"special files are not allowed in staged payload: {rel_posix}")

    walk(root, PurePosixPath())
    require(file_count > 0, "staged payload directory contains no files")
    items.sort(key=lambda item: item[0])
    return items


def _pack_deterministic_layer(payload_dir: Path, destination: Path) -> tuple[str, int]:
    items = _scan_payload_tree(payload_dir)
    total_raw_size = 0
    with destination.open("wb") as raw_out, gzip.GzipFile(
        filename="", mode="wb", fileobj=raw_out, mtime=0
    ) as gz_stream, tarfile.open(fileobj=gz_stream, mode="w", format=tarfile.PAX_FORMAT) as tar:
        for rel_posix, path, is_dir, st in items:
            info = tarfile.TarInfo(rel_posix)
            info.uid = 0
            info.gid = 0
            info.uname = ""
            info.gname = ""
            info.mtime = 0
            if is_dir:
                info.type = tarfile.DIRTYPE
                info.mode = 0o755
                info.size = 0
                tar.addfile(info)
            else:
                total_raw_size += st.st_size
                require(total_raw_size <= MAX_LAYER_BYTES, "staged payload exceeds maximum size")
                info.type = tarfile.REGTYPE
                info.mode = 0o755 if (st.st_mode & 0o111) else 0o644
                info.size = st.st_size
                with path.open("rb") as handle:
                    tar.addfile(info, handle)

    layer_size = destination.stat().st_size
    require(0 < layer_size <= MAX_LAYER_BYTES, "compressed layer exceeds maximum size")
    with destination.open("rb") as stream:
        digest = "sha256:" + hashlib.file_digest(stream, "sha256").hexdigest()
    return digest, layer_size


def _copy_safe_tree(source_dir: Path, dest_dir: Path) -> None:
    items = _scan_payload_tree(source_dir)
    dest_dir.mkdir(parents=True, exist_ok=True)
    for rel_posix, path, is_dir, _ in items:
        target = dest_dir / rel_posix
        if is_dir:
            target.mkdir(parents=True, exist_ok=True)
        else:
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(path, target)


def _stage_spdx_inputs(
    source_root: Path,
    staged: Path,
    payload_dir: Path,
    spdx_source_dir: str | None,
    scan_dir: Path,
) -> None:
    _copy_safe_tree(payload_dir, scan_dir / "bundle")
    if spdx_source_dir is None:
        return

    raw_path = Path(spdx_source_dir)
    resolved_root = source_root.resolve()
    resolved_staged = staged.resolve()
    candidate = (raw_path if raw_path.is_absolute() else (resolved_root / raw_path)).resolve()

    if candidate == resolved_root or candidate.is_relative_to(resolved_root):
        rel = candidate.relative_to(resolved_root).as_posix()
        tree_args = ["ls-tree", "-r", "-z", "HEAD", "--"]
        if rel != ".":
            tree_args.append(rel)
        listing = _git(resolved_root, *tree_args).split(b"\x00")
        prefix = "" if rel == "." else rel + "/"
        copied = 0
        input_dir = scan_dir / "input"
        input_dir.mkdir(parents=True, exist_ok=True)
        for entry in listing:
            if not entry:
                continue
            header_raw, git_path_raw = entry.split(b"\t", 1)
            mode, obj_type, _ = header_raw.decode("utf-8").split(" ")
            git_path = git_path_raw.decode("utf-8")
            if obj_type == "commit" and mode == "160000":
                continue
            require(obj_type == "blob" and mode in ("100644", "100755"), f"unsupported git object in spdxSourceDir: {git_path}")
            rel_sub = git_path[len(prefix):] if prefix else git_path
            rel_posix = PurePosixPath(rel_sub)
            require(not rel_posix.is_absolute() and ".." not in rel_posix.parts, "unsafe spdxSourceDir path")
            dest = input_dir / rel_sub
            dest.parent.mkdir(parents=True, exist_ok=True)
            dest.write_bytes(_git(resolved_root, "show", f"HEAD:{git_path}"))
            copied += 1
        require(copied > 0, "spdxSourceDir contains no tracked files")
        return

    if candidate.is_relative_to(resolved_staged):
        require(candidate.is_dir(), "spdxSourceDir does not exist")
        _copy_safe_tree(candidate, scan_dir / "input")
        return

    raise ValueError("spdxSourceDir must lie inside --source-root or --staged")


def _run_syft(
    name: str,
    scan_dir: Path,
    source_revision: str,
    syft_home: Path,
    strip_prefixes: list[str],
    env: Mapping[str, str],
) -> dict:
    syft_env = {
        "PATH": env.get("PATH", os.environ.get("PATH", "")),
        "HOME": str(syft_home),
        "XDG_CONFIG_HOME": str(syft_home),
        "XDG_CACHE_HOME": str(syft_home),
        "SYFT_CHECK_FOR_APP_UPDATE": "false",
        "SYFT_ENRICH": "",
        "SYFT_LICENSE_CONTENT": "none",
    }
    try:
        result = subprocess.run(
            [
                "syft",
                "scan",
                f"dir:{scan_dir}",
                "--source-name",
                name,
                "--source-version",
                source_revision,
                "--quiet",
                "-o",
                "spdx-json",
            ],
            cwd=syft_home,
            env=syft_env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            timeout=120,
            check=True,
        )
    except FileNotFoundError as error:
        raise ValueError("syft CLI is required to generate SPDX 2.3 inventories") from error
    except subprocess.CalledProcessError as error:
        detail = error.stderr.decode("utf-8", errors="replace").strip()
        raise ValueError(f"{name}: syft scan failed: {detail}") from error

    require(0 < len(result.stdout) <= package_layout.MAX_SPDX, f"{name}: invalid syft SPDX output size")
    spdx = json.loads(result.stdout, object_pairs_hook=release.reject_duplicate_keys)
    require(isinstance(spdx, dict), f"{name}: syft output must be a JSON object")
    prefixes = sorted({p for p in strip_prefixes if p}, key=len, reverse=True)
    spdx = _sanitize_and_validate_spdx(spdx, prefixes)
    _validate_spdx_document(spdx)
    return spdx


def assemble_packages(
    source_root: Path | str,
    staged: Path | str,
    output: Path | str,
    policy: dict | Path | str,
    qualification: dict | Path | str,
    previous: Path | str | None = None,
    layer_media_type: str | None = None,
    cache_scope: str = DEFAULT_CACHE_SCOPE,
    env: Mapping[str, str] | None = None,
) -> dict:
    """Assemble an OCI layout, SPDX 2.3 inventories, and continuous release record from staged components."""
    active_env = os.environ if env is None else env
    source_dir = Path(source_root)
    staged_dir = Path(staged)
    output_dir = Path(output)
    policy_dict = _load_json_arg(policy, label="policy")
    qualification_dict = _load_json_arg(qualification, label="qualification")
    _validate_cache_scope(cache_scope)
    if layer_media_type is not None:
        _validate_layer_media_type(layer_media_type)

    source_revision = _verify_clean_git_root(source_dir)
    repo, builder_signer = _verify_builder_context(active_env, source_revision)
    _validate_oci_policy(repo, policy_dict)
    for spec in policy_dict["components"].values():
        release.validate_invocation(builder_signer, spec["builders"])

    release.validate_invocation(qualification_dict, policy_dict["qualifiers"])
    require(qualification_dict["workflow"] == QUALIFY_WORKFLOW, "unexpected qualification workflow")
    require(
        qualification_dict["runId"] == builder_signer["runId"]
        and qualification_dict["runAttempt"] == builder_signer["runAttempt"],
        "qualification invocation does not match the current Actions run",
    )

    names = sorted(policy_dict["components"])
    staged_meta = _load_staged_metadata(staged_dir, names, source_revision, cache_scope)

    reusable: dict[str, dict] = {}
    if previous is not None:
        prev_repo, _, reusable = _inspect_previous(
            Path(previous), policy_dict, source_revision, cache_scope, repository=repo
        )
        require(prev_repo == repo, "previous release repository mismatch")

    seen_build_keys: set[str] = set()
    for name in names:
        key = staged_meta[name]["buildKey"]
        require(key not in seen_build_keys, f"duplicate staged buildKey: {key}")
        seen_build_keys.add(key)

    staging = _prepare_atomic_destination(output_dir, allow_empty_dir=False)
    try:
        layout_dir = staging / "layout"
        blobs_dir = layout_dir / "blobs" / "sha256"
        spdx_dir = staging / "spdx"
        blobs_dir.mkdir(parents=True)
        spdx_dir.mkdir(parents=True)

        index_manifests = []
        artifacts = {}
        empty_config_digest = oci_record.digest_of(EMPTY_CONFIG_BYTES)

        with tempfile.TemporaryDirectory() as work:
            work_dir = Path(work)
            syft_home = work_dir / "syft-home"
            syft_home.mkdir()
            strip_prefixes = [
                str(work_dir),
                str(work_dir.resolve()),
                str(source_dir),
                str(source_dir.resolve()),
                str(staged_dir),
                str(staged_dir.resolve()),
            ]

            for name in names:
                spec = policy_dict["components"][name]
                meta = staged_meta[name]
                cached = reusable.get(name)
                requested_layer_media = meta["layerMediaType"] or layer_media_type
                can_reuse = (
                    cached is not None
                    and cached["buildKey"] == meta["buildKey"]
                    and (requested_layer_media is None or requested_layer_media == cached["layer"]["mediaType"])
                )

                if can_reuse:
                    reused_hint = meta["reused"]
                    if isinstance(reused_hint, dict):
                        require(
                            reused_hint["manifestDigest"] == cached["manifest"]["digest"]
                            and reused_hint["layerDigest"] == cached["layer"]["digest"],
                            f"{name}: staged reused digest hint differs from verified previous release",
                        )
                    if meta["build"] is not None:
                        require(
                            meta["build"]["sourceRevision"] == cached["build"]["sourceRevision"],
                            f"{name}: staged build origin differs from verified previous release",
                        )
                    for desc, raw in (
                        (cached["manifest"], cached["manifest_bytes"]),
                        (cached["config"], cached["config_bytes"]),
                        (cached["layer"], cached["layer_bytes"]),
                    ):
                        blob_path = blobs_dir / desc["digest"].removeprefix("sha256:")
                        if not blob_path.exists():
                            blob_path.write_bytes(raw)
                    (spdx_dir / f"{name}.spdx.json").write_bytes(cached["spdx_bytes"])
                    index_manifests.append({
                        **cached["manifest"],
                        "artifactType": spec["artifactType"],
                        "annotations": {package_layout.REF_NAME: name},
                    })
                    artifacts[name] = {
                        "repository": spec["repository"],
                        "digest": cached["manifest"]["digest"],
                        "mediaType": oci_record.MANIFEST_TYPE,
                        "build": copy.deepcopy(cached["build"]),
                    }
                    continue

                require(not meta["reused"], f"{name}: staged component requested reuse without a matching verified previous package")
                if meta["build"] is not None:
                    require(
                        meta["build"]["sourceRevision"] == source_revision,
                        f"{name}: fresh staged build sourceRevision differs from checkout",
                    )

                payload_dir = _resolve_payload_dir(staged_dir, name)
                comp_work = work_dir / f"comp-{name}"
                comp_work.mkdir()
                layer_tmp = comp_work / "layer.tar.gz"
                layer_digest, layer_size = _pack_deterministic_layer(payload_dir, layer_tmp)
                layer_blob = blobs_dir / layer_digest.removeprefix("sha256:")
                if not layer_blob.exists():
                    shutil.copyfile(layer_tmp, layer_blob)

                config_blob = blobs_dir / empty_config_digest.removeprefix("sha256:")
                if not config_blob.exists():
                    config_blob.write_bytes(EMPTY_CONFIG_BYTES)

                resolved_layer_media = (
                    requested_layer_media
                    or _default_layer_media_type(spec["artifactType"])
                )
                layer_title = meta["layerTitle"] or f"{name}.tar.gz"
                manifest = {
                    "schemaVersion": 2,
                    "mediaType": oci_record.MANIFEST_TYPE,
                    "artifactType": spec["artifactType"],
                    "config": {
                        "mediaType": package_layout.EMPTY_CONFIG,
                        "digest": empty_config_digest,
                        "size": len(EMPTY_CONFIG_BYTES),
                        "data": EMPTY_CONFIG_DATA,
                    },
                    "layers": [{
                        "mediaType": resolved_layer_media,
                        "digest": layer_digest,
                        "size": layer_size,
                        "annotations": {package_layout.TITLE: layer_title},
                    }],
                    "annotations": {package_layout.CREATED: CREATED_EPOCH},
                }
                manifest_bytes = _canonical_json_bytes(manifest)
                manifest_digest = oci_record.digest_of(manifest_bytes)
                manifest_blob = blobs_dir / manifest_digest.removeprefix("sha256:")
                if not manifest_blob.exists():
                    manifest_blob.write_bytes(manifest_bytes)

                scan_dir = comp_work / "scan"
                scan_dir.mkdir()
                _stage_spdx_inputs(source_dir, staged_dir, payload_dir, meta["spdxSourceDir"], scan_dir)
                comp_strip = strip_prefixes + [
                    str(scan_dir),
                    str(scan_dir.resolve()),
                    str(comp_work),
                    str(comp_work.resolve()),
                ]
                spdx = _run_syft(name, scan_dir, source_revision, syft_home, comp_strip, active_env)
                _embed_cache_evidence(
                    spdx,
                    component=name,
                    source_revision=source_revision,
                    manifest_digest=manifest_digest,
                    build_key=meta["buildKey"],
                    cache_scope=cache_scope,
                )
                (spdx_dir / f"{name}.spdx.json").write_bytes(_canonical_json_bytes(spdx))

                index_manifests.append({
                    "mediaType": oci_record.MANIFEST_TYPE,
                    "digest": manifest_digest,
                    "size": len(manifest_bytes),
                    "artifactType": spec["artifactType"],
                    "annotations": {package_layout.REF_NAME: name},
                })
                artifacts[name] = {
                    "repository": spec["repository"],
                    "digest": manifest_digest,
                    "mediaType": oci_record.MANIFEST_TYPE,
                    "build": {
                        "sourceRevision": source_revision,
                        "transport": "ghcr-v1",
                        "signer": copy.deepcopy(builder_signer),
                    },
                }

        (layout_dir / "oci-layout").write_bytes(_canonical_json_bytes({"imageLayoutVersion": "1.0.0"}))
        (layout_dir / "index.json").write_bytes(_canonical_json_bytes({
            "schemaVersion": 2,
            "mediaType": finalize.INDEX_TYPE,
            "manifests": index_manifests,
        }))

        record = {
            "schemaVersion": 2,
            "profile": "continuous",
            "sourceRepository": repo,
            "sourceRef": release.SOURCE_REF,
            "sourceRevision": source_revision,
            "qualification": qualification_dict,
            "artifacts": artifacts,
        }
        release.validate_record(repo, record, policy_dict)
        (staging / "record.json").write_text(finalize.record_text(record), encoding="utf-8")
        package_layout.validate(staging, record, policy_dict)
        _commit_atomic_destination(staging, output_dir, allow_empty_dir=False)
        return record
    except Exception:
        shutil.rmtree(staging, ignore_errors=True)
        raise


def main(argv: list[str] | None = None) -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)

    restore = sub.add_parser("restore-cache", help="verify previous packages and extract reusable cache entries")
    restore.add_argument("--previous", type=Path, required=True)
    restore.add_argument("--cache-out", type=Path, required=True)
    restore.add_argument("--policy", type=Path, required=True)
    restore.add_argument("--source-revision", required=True)
    restore.add_argument("--cache-scope", default=DEFAULT_CACHE_SCOPE)
    restore.add_argument("--repository", default=None)

    assemble = sub.add_parser("assemble", help="assemble OCI layout, SPDX inventories, and release record")
    assemble.add_argument("--source-root", type=Path, required=True)
    assemble.add_argument("--staged", type=Path, required=True)
    assemble.add_argument("--output", type=Path, required=True)
    assemble.add_argument("--policy", type=Path, required=True)
    assemble.add_argument("--qualification", type=Path, required=True)
    assemble.add_argument("--previous", type=Path, default=None)
    assemble.add_argument("--layer-media-type", default=None)
    assemble.add_argument("--cache-scope", default=DEFAULT_CACHE_SCOPE)

    args = parser.parse_args(argv)
    if args.command == "restore-cache":
        result = restore_previous_packages(
            previous=args.previous,
            cache_out=args.cache_out,
            policy=args.policy,
            source_revision=args.source_revision,
            cache_scope=args.cache_scope,
            repository=args.repository,
        )
    else:
        result = assemble_packages(
            source_root=args.source_root,
            staged=args.staged,
            output=args.output,
            policy=args.policy,
            qualification=args.qualification,
            previous=args.previous,
            layer_media_type=args.layer_media_type,
            cache_scope=args.cache_scope,
        )
    print(json.dumps(result, sort_keys=True))


if __name__ == "__main__":
    main()
