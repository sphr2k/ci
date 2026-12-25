#!/usr/bin/env python3
"""Decide what product.yml runs. A repository only says in product.toml what does not follow from its files.

    shipped = ["workers"]            # changing these releases a version, default is everything
    not-shipped = ["scripts"]        # except these, besides tests and documentation
    initial-version = "v1.0.0"       # of the images of a Bake file

    [image]                          # released together with the Workers
    name = "app-image"
    bake-file = "docker-bake.hcl"
    smoke = ["python3", "/app/smoke.py"]

    [[go]]                           # one table per Go product, see go.yml
    product = "app"
    directory = "projects/app"
    cli = "./cmd/app"
    images = ["./cmd/server"]
    provider = "app"
    not-shipped = ["test"]

    [[data]]                         # rebuilt on a schedule, see data.yml
    name = "app-index"
    directory = "pipelines/index"
"""
import json
import os
from pathlib import Path
import subprocess
import sys
import tomllib

from finalize import require

SETTINGS = "product.toml"
CALLER = ".github/"
KEYS = {"shipped", "not-shipped", "initial-version", "image", "go", "data"}
IMAGE = {"name", "bake-file", "smoke"}
GO = {"product", "directory", "cli", "images", "provider", "not-shipped"}
DATA = {"name", "directory"}
NOT_SHIPPED = ("docs", ".github", ".gitignore", ".copier-answers.yml", SETTINGS)


def shipped_paths(settings):
    return [*settings.get("shipped", ["."]), ":(exclude,glob)**/*.test.*", ":(exclude,glob)**/*.md",
            *(f":(exclude){path}" for path in (*NOT_SHIPPED, *settings.get("not-shipped", [])))]


def touches(directory, changed):
    """A pull request concerns a directory if it changes it, the settings or the workflows."""
    return changed is None or directory == "." or any(
        file == SETTINGS or file.startswith((CALLER, directory.rstrip("/") + "/")) for file in changed)


def select(settings, files, event, changed):
    """Return the jobs of a run. `changed` lists the files of a pull request, otherwise it is None."""
    require(set(settings) <= KEYS, f"unknown settings {sorted(set(settings) - KEYS)}")
    image, products, data = settings.get("image", {}), settings.get("go", []), settings.get("data", [])
    require(set(image) <= IMAGE and all(set(entry) <= GO for entry in products) and
            all(set(entry) == DATA for entry in data), f"unknown or missing keys in {SETTINGS}")
    workers = any(Path(file).name == "cloudflare.config.ts" for file in files)
    bake = not workers and not products and "docker-bake.hcl" in files
    paths = json.dumps(shipped_paths(settings))
    # The schedule belongs to the data. A push releases none, because its content depends on the day.
    scheduled = event == "schedule"
    smoke = image.get("smoke", ["", "--version"])
    return {
        "workers": {"image": image.get("name", ""), "image-bake-file": image.get("bake-file", "docker-bake.hcl"),
                    "image-smoke-entrypoint": smoke[0], "image-smoke-argument": " ".join(smoke[1:]),
                    "shipped-paths": paths} if workers and not scheduled else None,
        "images": {"bake-file": "docker-bake.hcl", "shipped-paths": paths,
                   "initial-version": settings.get("initial-version", "v0.1.0")} if bake and not scheduled else None,
        "go": [{"product": entry.get("product", ""), "directory": entry.get("directory", "."), "cli": entry.get("cli", ""),
                "images": " ".join(entry.get("images", [])), "provider": entry.get("provider", ""),
                "not-shipped": " ".join(entry.get("not-shipped", []))}
               for entry in products if not scheduled and touches(entry.get("directory", "."), changed)],
        "data": [entry for entry in data if event != "push" and touches(entry["directory"], changed)],
        # Without a product, the repository still has its own checks.
        "check": not (workers or bake or products),
    }


def git(*arguments):
    return subprocess.run(["git", *arguments], check=True, stdout=subprocess.PIPE, text=True).stdout.split("\0")[:-1]


def main(env):
    settings = tomllib.loads(Path(SETTINGS).read_text()) if Path(SETTINGS).is_file() else {}
    event = env["GITHUB_EVENT_NAME"]
    changed = git("diff", "--name-only", "--no-renames", "-z", "HEAD^1", "HEAD") if event == "pull_request" else None
    with open(env["GITHUB_OUTPUT"], "a") as output:
        for name, value in select(settings, git("ls-files", "-z"), event, changed).items():
            line = f"{name}={'' if value is None else json.dumps(value)}"
            print(line)
            print(line, file=output)


if __name__ == "__main__":
    try:
        main(os.environ)
    except (ValueError, tomllib.TOMLDecodeError) as error:
        sys.exit(f"::error file={SETTINGS}::{error}")
