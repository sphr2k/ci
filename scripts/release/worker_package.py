"""Build a Cloudflare Worker once and assemble its OCI package.

Built-in adapter of build-oci-packages.yml. It runs in the read-only build job, in the caller's checkout.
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

OUTPUT = Path(".cloudflare/output")
# Build Output versions that sphr2k/cloud can deploy.
VERSIONS = ("v0", "v1")
MODULE_TYPES = {".js": "esm", ".mjs": "esm", ".wasm": "wasm"}
CACHE_SCOPE = "cloudflare-worker-v1"


def output_directory(root):
    found = sorted(path.name for path in (root / OUTPUT).iterdir())
    require(len(found) == 1 and found[0] in VERSIONS, f"unsupported Build Output {found}")
    return OUTPUT / found[0]


def stage(root, target, name):
    """Copy the build output, list every module and leave out source maps, build metadata and bindings."""
    output = output_directory(root)
    worker = output / "workers/default"
    require([path.name for path in (root / output / "workers").iterdir()] == ["default"], "expected one Worker")
    config = json.loads((root / worker / "worker.config.json").read_text())
    require(config["name"] == name, f"expected the production build of {name}, found {config['name']}")
    bundle = root / worker / "bundle"
    modules = {}
    for path in sorted(item for item in bundle.rglob("*") if item.is_file()):
        module = path.relative_to(bundle).as_posix()
        if module.startswith(".vite/") or path.suffix == ".map":
            continue
        require(path.suffix in MODULE_TYPES, f"unsupported Worker module {module}")
        modules[module] = {"type": MODULE_TYPES[path.suffix]}
        destination = target / worker / "bundle" / module
        destination.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(path, destination)
    main = config["manifest"]["mainModule"]
    require(main in modules, "missing Worker entrypoint")
    config["manifest"] = {"type": "complete", "mainModule": main, "modules": modules}
    # The delivery stack owns bindings. The package carries code and assets only.
    config.pop("env", None)
    (target / worker / "worker.config.json").write_text(json.dumps(config, sort_keys=True))
    shutil.copyfile(root / output / "config.json", target / output / "config.json")
    if (root / worker / "assets").is_dir():
        shutil.copytree(root / worker / "assets", target / worker / "assets",
                        ignore=shutil.ignore_patterns("*.map", ".vite"))


def main(output, policy, qualification):
    root = Path.cwd()
    policy = release.read_record(Path(policy).read_bytes())
    require(len(policy["components"]) == 1, "expected one Worker per release")
    name, = policy["components"]

    def git(*args):
        return subprocess.check_output(["git", *args], text=True).strip()

    for command in (["bun", "install", "--frozen-lockfile"], ["bunx", "cf", "build"]):
        subprocess.run(["mise", "exec", "--", *command], check=True)
    with tempfile.TemporaryDirectory() as scratch:
        staged = Path(scratch) / "staged"
        stage(root, staged / name, name)
        (staged / oci_package_adapter.BUILD_ORIGIN_FILE).write_text(json.dumps({
            "sourceRevision": git("rev-parse", "HEAD"),
            "cacheScope": CACHE_SCOPE,
            "components": {name: {"buildKey": git("rev-parse", "HEAD^{tree}"), "spdxSourceDir": "."}},
        }))
        oci_package_adapter.assemble_packages(root, staged, output, policy, qualification, cache_scope=CACHE_SCOPE)


if __name__ == "__main__":
    main(*sys.argv[1:])
