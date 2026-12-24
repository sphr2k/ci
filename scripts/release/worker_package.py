"""Build every Cloudflare Worker of a repository and assemble their OCI packages.

A Worker is a directory with a tracked cloudflare.config.ts. It has the name of its directory, or of the repository
if it lies at the root. The build runs in the caller's checkout with the tools from its mise.toml. A pull request
only builds.
"""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

from finalize import require

CONFIG = "cloudflare.config.ts"
OUTPUT = Path(".cloudflare/output")
# Build Output versions that sphr2k/cloud can deploy.
VERSIONS = ("v0", "v1")
MODULE_TYPES = {".js": "esm", ".mjs": "esm", ".wasm": "wasm"}


def workers(root, repo):
    """Return the directory of every Worker by name."""
    files = subprocess.check_output(["git", "ls-files", "-z", CONFIG, f"**/{CONFIG}"], cwd=root, text=True)
    directories = [Path(file).parent for file in files.split("\0") if file]
    found = {directory.name or repo.rpartition("/")[2].lower(): directory.as_posix() for directory in directories}
    require(found and len(found) == len(directories), "expected Workers with distinct names")
    return found


def build(directory):
    for command in (["bun", "install", "--frozen-lockfile"], ["bunx", "cf", "build", "--mode", "production"]):
        subprocess.run(["mise", "exec", "--", *command], cwd=directory, check=True)


def output_directory(root):
    found = sorted(path.name for path in (root / OUTPUT).iterdir())
    require(len(found) == 1 and found[0] in VERSIONS, f"unsupported Build Output {found}")
    return OUTPUT / found[0]


def listed(bundle):
    """List the modules that Vite leaves out of the manifest."""
    modules = {}
    for path in sorted(item for item in bundle.rglob("*") if item.is_file()):
        module = path.relative_to(bundle).as_posix()
        if module.startswith(".vite/") or path.suffix == ".map":
            continue
        require(path.suffix in MODULE_TYPES, f"unsupported Worker module {module}")
        modules[module] = {"type": MODULE_TYPES[path.suffix]}
    return modules


def stage(root, target, name):
    """Copy code, assets and a complete manifest. Leave out source maps, build metadata, bindings and containers."""
    output = output_directory(root)
    worker = output / "workers/default"
    require([path.name for path in (root / output / "workers").iterdir()] == ["default"], "expected one Worker")
    config = json.loads((root / worker / "worker.config.json").read_text())
    require(config["name"] == name, f"expected the production build of {name}, found {config['name']}")
    bundle, manifest = root / worker / "bundle", config["manifest"]
    modules = manifest["modules"] if manifest["type"] == "complete" else listed(bundle)
    modules = {module: value for module, value in modules.items() if value["type"] != "sourcemap"}
    for module in modules:
        destination = target / worker / "bundle" / module
        destination.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(bundle / module, destination)
    require(manifest["mainModule"] in modules, "missing Worker entrypoint")
    config["manifest"] = {"type": "complete", "mainModule": manifest["mainModule"], "modules": modules}
    # The delivery stack owns bindings.
    config.pop("env", None)
    (target / worker / "worker.config.json").write_text(json.dumps(config, sort_keys=True))
    shutil.copyfile(root / output / "config.json", target / output / "config.json")
    if (root / worker / "assets").is_dir():
        shutil.copytree(root / worker / "assets", target / worker / "assets",
                        ignore=shutil.ignore_patterns("*.map", ".vite"))


def main(*release):
    root = Path.cwd()
    with tempfile.TemporaryDirectory() as scratch:
        packages = {}
        for name, directory in sorted(workers(root, os.environ["GITHUB_REPOSITORY"]).items()):
            print(f"::group::Build {name}", flush=True)
            build(root / directory)
            packages[name] = Path(scratch) / name, directory
            stage(root / directory, packages[name][0], name)
            print("::endgroup::", flush=True)
        if release:
            import oci_package  # needs the context of the build job
            oci_package.assemble(root, packages, *release)


if __name__ == "__main__":
    main(*sys.argv[1:])
