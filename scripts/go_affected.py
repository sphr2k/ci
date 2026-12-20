"""Select command builds from both sides of an integration diff."""
import fnmatch
import json
import os
from pathlib import Path
import subprocess
import tempfile


def output(root, *args, **kwargs):
    return subprocess.check_output(args, cwd=root, **kwargs).decode()


def packages(root, platform, tags):
    env = dict(os.environ, GOWORK="off", GOTOOLCHAIN="local")
    if platform:
        env["GOOS"], env["GOARCH"] = platform.split("/")
    data = output(root, "go", "list", "-mod=readonly", "-deps", "-test",
                  "-json", "-tags", tags, "./...", env=env)
    decoder = json.JSONDecoder()
    pos = 0
    while pos < len(data):
        pkg, pos = decoder.raw_decode(data, pos)
        while pos < len(data) and data[pos].isspace():
            pos += 1
        if pkg.get("Dir") and Path(pkg["Dir"]).is_relative_to(root):
            if pkg.get("Incomplete") or pkg.get("Error") or pkg.get("DepsErrors"):
                raise ValueError("incomplete package graph")
            yield pkg


def affected(root, product, graph, changed):
    target = (root / product["target"]).resolve()
    entries = [p for p in graph if Path(p["Dir"]) == target and p["Name"] == "main"]
    if not entries:
        return 2
    deps = {name for p in entries for name in [p["ImportPath"], *p.get("Deps", [])]}
    test_deps = {dep for p in graph if p.get("ForTest") in deps
                 for dep in p.get("Deps", [])}
    level = 0
    for p in graph:
        directory = Path(p["Dir"])
        for key, names in p.items():
            if not key.endswith("Files") or key.startswith("Ignored"):
                continue
            if any(directory / name in changed for name in names):
                test = key.startswith(("Test", "XTest")) or p.get("ForTest")
                if not test and p["ImportPath"] in deps:
                    return 2
                if p["ImportPath"] in deps | test_deps or p.get("ForTest") in deps:
                    level = 1
    return level


def select(root, directory, products, base, event):
    levels = {p["name"]: 0 for p in products}
    if not base or event not in ("pull_request", "push"):
        return dict.fromkeys(levels, 2)
    if event == "pull_request":
        base = output(root, "git", "merge-base", base, "HEAD").strip()
    paths = set(output(root, "git", "diff", "--no-renames", "--name-only",
                       "-z", base, "HEAD").split("\0")) - {""}
    for p in products:
        if any(fnmatch.fnmatch(path, pattern) for pattern in p.get("inputs", [])
               for path in paths):
            levels[p["name"]] = 2
    changed = {Path(path).relative_to(directory) for path in paths
               if Path(path).is_relative_to(directory)}
    if not changed:
        return levels
    # A standalone library or its tests can change before any command imports it.
    module_checks = any(path.suffix in {".go", ".c", ".h", ".s", ".S", ".cc", ".cpp"}
                        for path in changed)
    if changed.intersection({Path("go.mod"), Path("go.sum")}):
        return dict.fromkeys(levels, 2)
    with tempfile.TemporaryDirectory() as tmp:
        old = Path(tmp).resolve() / "base"
        output(root, "git", "worktree", "add", "--detach", str(old), base)
        try:
            for tree in (old, root):
                module = (tree / directory).resolve()
                if not module.is_relative_to(tree):
                    raise ValueError("invalid module path")
                graphs = {}
                for p in products:
                    name = p["name"]
                    for platform in p.get("platforms", [""]):
                        key = platform, p.get("tags", "")
                        if key not in graphs:
                            graphs[key] = list(packages(module, *key))
                        levels[name] = max(levels[name], affected(
                            module, p, graphs[key], {module / f for f in changed}))
        finally:
            output(root, "git", "worktree", "remove", "--force", str(old))
    if module_checks and not any(levels.values()):
        levels = dict.fromkeys(levels, 1)
    return levels


def image_matrix(products, levels):
    """Emit only fields consumed by go-oci, never arbitrary job settings."""
    names = set()
    rows = []
    for product in products:
        name = product["name"]
        if name in names:
            raise ValueError(f"duplicate Go product: {name}")
        names.add(name)
        if product.get("kind") == "image" and levels[name] == 2:
            rows.append({"name": name, "target": product["target"]})
    return rows


if __name__ == "__main__":
    products = json.loads(os.environ["PRODUCTS"])
    try:
        levels = select(Path("source").resolve(), os.environ["DIRECTORY"],
                        products, os.environ["BASE"], os.environ["EVENT"])
    except (OSError, subprocess.CalledProcessError, ValueError) as error:
        print("Incomplete comparison, selecting all products", error)
        levels = {p["name"]: 2 for p in products}
    with open(os.environ["GITHUB_OUTPUT"], "a") as out:
        print("images=" + json.dumps(image_matrix(products, levels)), file=out)
        for key, threshold in (("check", 1), ("build", 2)):
            names = [name for name, level in levels.items() if level >= threshold]
            print(key, names)
            print(key + "=" + json.dumps(names), file=out)
