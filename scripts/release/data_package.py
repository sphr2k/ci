"""Run a data build once and assemble its OCI package.

Runs in the read-only build job of build-oci-packages.yml, in the caller's checkout. `mise run build` in the
pipeline's directory writes the files to `dist`.
"""
import json
from pathlib import Path
import subprocess
import sys

from finalize import require
import oci_package


def main(directory, output, policy, qualification):
    root = Path.cwd()
    pipeline = (root / directory).resolve()
    require(pipeline.is_relative_to(root) and pipeline.is_dir(), "invalid pipeline directory")
    subprocess.run(["mise", "run", "build"], cwd=pipeline, check=True)
    name, = json.loads(Path(policy).read_text())["components"]
    oci_package.assemble(root, {name: (pipeline / "dist", directory)}, output, policy, qualification)


if __name__ == "__main__":
    main(*sys.argv[1:])
