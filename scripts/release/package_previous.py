"""Materialize the verified previous release for the isolated build job."""

import json
from pathlib import Path
import shutil

import continuous as release
import finalize
from finalize import require
import oci_record
import package_layout


def require_channel(repo, digest):
    require(oci_record.resolve(oci_record.repository(repo), "main") == digest, "previous release is not current on main")


def prior(repo, source, policy, digest):
    """Authenticate a pinned, strictly older release of the complete current policy."""
    require(release.matches(release.REPO, repo) and all(part not in (".", "..") for part in repo.split("/"))
            and release.matches(finalize.REVISION, source) and release.matches(finalize.DIGEST, digest),
            "invalid previous release identity")
    release.validate_policy(repo, policy)
    require(all(spec["kind"] == "oci" for spec in policy["components"].values()), "expected OCI package policy")
    require_channel(repo, digest)
    record = release.verified_record(repo, digest, policy)
    previous = record["sourceRevision"]
    require(previous != source and release.is_ancestor(repo, previous, source), "previous release is not a strict source ancestor")
    require_channel(repo, digest)
    return record


def normalize_index(layout, policy):
    # ORAS copy derives the immutable manifest from the source digest. It can
    # omit these media hints in the local index, so fill only absent hints.
    path = layout / "index.json"
    index = package_layout.document(path)
    index.setdefault("mediaType", finalize.INDEX_TYPE)
    for descriptor in index["manifests"]:
        name = descriptor["annotations"][package_layout.REF_NAME]
        require(name in policy["components"], "unexpected component in copied OCI layout")
        descriptor.setdefault("artifactType", policy["components"][name]["artifactType"])
    path.write_text(json.dumps(index))
    ingest = layout / "ingest"
    if ingest.exists():
        ingest.rmdir()


def prepare(root: Path, repo, source, policy, digest):
    """Copy only verified OCI bytes and original inventories into a new private tree."""
    require(root.is_absolute() and root == root.resolve() and not root.exists()
            and not any(separator in str(root) for separator in (":", "@", "\r", "\n")),
            "expected a new absolute package input directory")
    record = prior(repo, source, policy, digest)
    verified = release.verify_components(repo, record, policy)
    inventories = {}
    for name, (manifest, spdx) in verified.items():
        # Reject foreign URLs, nested subjects and unsafe media before ORAS
        # traverses the descriptor graph attached to the authenticated digest.
        package_layout.package_descriptors(manifest, policy["components"][name]["artifactType"])
        inventories[name] = spdx
    require(inventories.keys() == record["artifacts"].keys(), "incomplete verified package inventory")

    root.mkdir(mode=0o700)
    try:
        layout = root / "layout"
        spdx = root / "spdx"
        spdx.mkdir()
        for name, artifact in record["artifacts"].items():
            image, expected = artifact["repository"], artifact["digest"]
            target = f"{layout}:{name}"
            finalize.command("oras", "cp", "--to-oci-layout", f"{image}@{expected}", target, capture=False)
            actual = finalize.command("oras", "resolve", "--oci-layout", target).strip()
            require(actual == expected, "copied package digest differs from the verified release")
            (spdx / f"{name}.spdx.json").write_bytes(inventories[name])
        normalize_index(layout, policy)
        (root / "record.json").write_text(finalize.record_text(record))
        require(package_layout.validate(root, record, policy) == inventories, "copied packages differ from verified originals")
        finalize.require_main_ancestor(repo, source, require_tip=True)
        require_channel(repo, digest)
    except Exception:
        shutil.rmtree(root, ignore_errors=True)
        raise
    return record
