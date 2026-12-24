"""Publish one archive per platform below an OCI index."""
import json
from pathlib import Path
import subprocess
import tempfile

import finalize


def assemble(files, version, revision, artifact_type, media_type, layout, index_type=None):
    """Write the index to a local OCI layout and return its digest."""
    def oras(*args, cwd=None):
        subprocess.run(["oras", *args], cwd=cwd, check=True)

    for platform, path in files.items():
        # The archive's title is the path given here, so it is relative.
        oras("push", "--oci-layout", "--artifact-type", artifact_type, "--artifact-platform", platform,
             f"{layout}:{platform.replace('/', '_')}", f"{path.name}:{media_type}", cwd=path.parent)
    oras("manifest", "index", "create", "--oci-layout", *(["--artifact-type", index_type] if index_type else []),
         "--annotation", f"org.opencontainers.image.version={version}",
         "--annotation", f"org.opencontainers.image.revision={revision}",
         f"{layout}:index", *(platform.replace("/", "_") for platform in files))
    return finalize.command("oras", "resolve", "--oci-layout", f"{layout}:index").strip()


def matrix(platforms):
    """Return the digest of each platform as a job matrix."""
    return json.dumps({"include": [{"platform": platform, "digest": digest} for platform, digest in platforms.items()]})


def publish(image, kind, files, version, revision, *types):
    with tempfile.TemporaryDirectory() as work:
        layout = Path(work, "layout")
        digest = assemble(files, version, revision, *types[:2], layout, *types[2:])
        finalize.upload(f"{layout}@{digest}", image)
    return {"image": image, "digest": digest,
            "matrix": matrix(finalize.load_index(image, digest, kind, version, revision))}
