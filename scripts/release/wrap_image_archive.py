#!/usr/bin/env python3
"""Expose the Bake OCI archive's runtime index as its transport root."""
import hashlib
import io
import json
import os
import sys
import tarfile

INDEX = "application/vnd.oci.image.index.v1+json"
MANIFEST = "application/vnd.oci.image.manifest.v1+json"


def wrap(path):
    temporary = path + ".wrapped"
    try:
        with tarfile.open(path, "r") as source, tarfile.open(temporary, "w") as dest:
            entries = source.getmembers()
            indexes = [entry for entry in entries if entry.name == "index.json" and entry.isfile()]
            if len(indexes) != 1:
                raise ValueError("archive must contain one index.json")
            index = source.extractfile(indexes[0]).read()
            root = json.loads(index)
            manifests = root.get("manifests", [])
            if (root.get("schemaVersion") != 2 or root.get("mediaType") != INDEX or
                len(manifests) != 1 or manifests[0].get("mediaType") != MANIFEST or
                manifests[0].get("platform") != {"os": "linux", "architecture": "amd64"}):
                raise ValueError("expected one linux/amd64 runtime manifest")
            # The build time would give an unchanged image a new digest, and consumers would roll it out again.
            annotations = manifests[0].get("annotations", {})
            if annotations.pop("org.opencontainers.image.created", None):
                if not annotations:
                    del manifests[0]["annotations"]
                index = json.dumps(root, separators=(",", ":")).encode()
            digest = hashlib.sha256(index).hexdigest()
            blob_name = "blobs/sha256/" + digest
            if any(entry.name == blob_name for entry in entries):
                raise ValueError("index blob already exists")
            outer = json.dumps({"schemaVersion": 2, "mediaType": INDEX, "manifests": [
                {"mediaType": INDEX, "digest": "sha256:" + digest, "size": len(index)}
            ]}, separators=(",", ":")).encode()
            for entry in entries:
                if entry.name != "index.json":
                    dest.addfile(entry, source.extractfile(entry) if entry.isfile() else None)
            for name, data in (("index.json", outer), (blob_name, index)):
                entry = tarfile.TarInfo(name)
                entry.size = len(data)
                dest.addfile(entry, io.BytesIO(data))
        os.replace(temporary, path)
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)


if __name__ == "__main__":
    wrap(sys.argv[1])
