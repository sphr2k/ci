"""Verify reproducible GoReleaser archives from independent clean checkouts."""

import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile

SCRIPTS = Path(__file__).resolve().parent
SCAFFOLD = SCRIPTS.parent / "scaffold" / "go"
COMMIT_DATE = "2001-01-01T00:00:00Z"
COMMIT_TIMESTAMP = 978307200
BINARY = "archive-fixture"


def run(*args, cwd=None, env=None):
    subprocess.run(args, cwd=cwd, env=env, check=True)


def build_archive_pair(root):
    source = root / "source"
    source.mkdir()
    module = (SCAFFOLD / "go.mod.jinja").read_text()
    (source / "go.mod").write_text(module.replace("{{ module }}", "example.test/archive-fixture"))
    shutil.copytree(SCAFFOLD / "cmd", source / "cmd")
    run("git", "init", "--quiet", cwd=source)
    run("git", "add", ".", cwd=source)
    commit_env = dict(os.environ, GIT_AUTHOR_DATE=COMMIT_DATE, GIT_COMMITTER_DATE=COMMIT_DATE)
    run("git", "-c", "user.name=Archive fixture", "-c", "user.email=fixture@example.test",
        "-c", "commit.gpgSign=false", "commit", "--quiet", "-m", "Fixture", cwd=source, env=commit_env)

    manifests = []
    for attempt in ("first", "second"):
        checkout = root / attempt
        archives = root / (attempt + "-archives")
        run("git", "clone", "--quiet", "--no-local", str(source), str(checkout))
        run("bash", str(SCRIPTS / "build-cli.sh"), BINARY, "./cmd/app", str(archives), cwd=checkout)
        run(sys.executable, str(SCRIPTS / "cli-archives.py"), str(archives), BINARY)
        for path in sorted(archives.glob("*.tar.gz")):
            with tarfile.open(path) as archive:
                member, = archive.getmembers()
                if (member.mtime, member.uid, member.gid) != (COMMIT_TIMESTAMP, 0, 0):
                    raise ValueError(f"{path.name} records build time or machine ownership")
        manifests.append((archives / "checksums.txt").read_bytes())
    if manifests[0] != manifests[1]:
        raise ValueError("archive checksums differ across clean checkouts")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="ci-cli-repro-") as directory:
        build_archive_pair(Path(directory))
