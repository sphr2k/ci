#!/usr/bin/env python3
"""Turn the few inputs of go.yml into job settings, and collect the image digests its matrix jobs built."""
import json
import os
from pathlib import Path
import re
import sys

from finalize import BINARY, NAME, PROVIDER, require

PACKAGE = re.compile(r"\./[A-Za-z0-9_][A-Za-z0-9_./-]*")
DIRECTORY = re.compile(r"\.|[A-Za-z0-9_][A-Za-z0-9_./-]*")
DIGEST = re.compile(r"sha256:[a-f0-9]{64}")
CLI_PLATFORMS = ["linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64"]
# Changing only these releases nothing. Relative to the module.
NOT_SHIPPED = ("docs", "hack", ".github", "mise.toml", "mise.lock", ".golangci.yml", ".copier-answers.yml", ".gitignore", "product.toml")


def settings(repository, workflow, directory, product, cli, images, provider, not_shipped):
    """Return the outputs of the targets job. All values come from the caller's workflow file."""
    cli, images, not_shipped = cli.split(), images.split(), not_shipped.split()
    targets = cli + images
    require(DIRECTORY.fullmatch(directory) and ".." not in directory, "invalid module directory")
    require(all(DIRECTORY.fullmatch(path) and ".." not in path for path in not_shipped), "invalid not-shipped path")
    require(not provider or not targets and NAME.fullmatch(provider), "name a provider alone, such as quadlet")
    require(provider or targets and len(cli) <= 1 and all(PACKAGE.fullmatch(path) and ".." not in path for path in targets),
            "name a provider, one cli package, or one or more image packages, such as ./cmd/app")
    require(not product or NAME.fullmatch(product), "invalid product name")
    require(product or len(images) <= 1, "several images need a product name")
    shared = len(targets) > 1
    # A single target carries the product's name, so a scaffolded ./cmd/app does not release a binary called app.
    names = [path.rsplit("/", 1)[-1] if shared else product or repository.split("/")[-1] for path in targets] or [PROVIDER + provider]
    require(len(set(names)) == len(names) and all(BINARY.fullmatch(name) for name in names), "invalid or repeated target name")
    image_names = names[len(cli):]
    base = "" if directory == "." else directory + "/"
    products = [{"name": name, "target": path, **(
        {"platforms": CLI_PLATFORMS} if path in cli else {"kind": "image", "platforms": CLI_PLATFORMS[:2]}),
        "inputs": [workflow, "product.toml"] + [base + ".golangci.yml"] * (name == names[0])} for name, path in zip(names, targets)]
    return {
        "binary": names[0],
        "cli": cli[0] if cli else "",
        "provider": provider,
        # Without a product, the image belongs to the repository itself.
        "images": [{"name": name if product else "", "target": path} for name, path in zip(image_names, images)],
        "artifacts": " ".join(["cli"] * bool(cli) + ["runtime"] * bool(images and not product)),
        "shared": shared,
        "products": products,
        "shipped-paths": [directory, f":(exclude,glob){base}**/*_test.go", f":(exclude,glob){base}**/*.md",
                          *(f":(exclude){base}{path}" for path in (*NOT_SHIPPED, *not_shipped))],
    }


def collect(expected, records):
    """Return the finalizer's image inputs. Its signature checks decide whether a digest is accepted."""
    found = {record["name"]: record for record in records}
    require(len(found) == len(records) and set(found) == {image["name"] for image in expected},
            f"expected digests of {[image['name'] for image in expected]}, found {sorted(found)}")
    require(all(DIGEST.fullmatch(record["digest"]) for record in records), "invalid image digest")
    root = found.pop("", {"image": "", "digest": ""})
    return {"images": {name: record["digest"] for name, record in found.items()},
            "runtime-image": root["image"], "runtime-digest": root["digest"]}


def main(argv, env):
    if argv == ["settings"]:
        workflow = env["GITHUB_WORKFLOW_REF"].split("@")[0].split("/", 2)[2]
        result = settings(env["GITHUB_REPOSITORY"], workflow, env["DIRECTORY"], env["PRODUCT"], env["CLI"],
                          env["IMAGES"], env["PROVIDER"], env["NOT_SHIPPED"])
    else:
        command, directory = argv
        require(command == "collect", "unknown command")
        result = collect(json.loads(env["IMAGES"]),
                         [json.loads(path.read_text()) for path in sorted(Path(directory).glob("*.json"))])
    with open(env["GITHUB_OUTPUT"], "a") as output:
        for name, value in result.items():
            line = f"{name}={value if isinstance(value, str) else json.dumps(value)}"
            print(line)
            print(line, file=output)


if __name__ == "__main__":
    main(sys.argv[1:], os.environ)
