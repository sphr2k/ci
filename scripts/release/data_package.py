"""Run a data build once and assemble its OCI package.

Built-in adapter of build-oci-packages.yml. It runs in the read-only build job, in the caller's checkout.
`mise run build` in the pipeline's directory writes the files to `dist`.
"""
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

import continuous as release
from finalize import require
import oci_package_adapter

CACHE_SCOPE = "data-v1"


def main(directory, output, policy, qualification):
    root = Path.cwd()
    pipeline = (root / directory).resolve()
    require(pipeline.is_relative_to(root) and pipeline.is_dir(), "invalid pipeline directory")
    policy = release.read_record(Path(policy).read_bytes())
    require(len(policy["components"]) == 1, "expected one data component per release")
    name, = policy["components"]
    subprocess.run(["mise", "run", "build"], cwd=pipeline, check=True)
    source = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    with tempfile.TemporaryDirectory() as scratch:
        staged = Path(scratch) / "staged"
        shutil.copytree(pipeline / "dist", staged / name)
        (staged / oci_package_adapter.BUILD_ORIGIN_FILE).write_text(json.dumps({
            "sourceRevision": source,
            "cacheScope": CACHE_SCOPE,
            "components": {name: {"buildKey": source, "spdxSourceDir": directory}},
        }))
        oci_package_adapter.assemble_packages(root, staged, output, policy, qualification, cache_scope=CACHE_SCOPE)


if __name__ == "__main__":
    main(*sys.argv[1:])
