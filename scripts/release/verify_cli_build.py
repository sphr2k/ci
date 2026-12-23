"""Hosted proof that exact version and source survive reproducible archive builds."""

import os
from pathlib import Path
import subprocess
import sys
import tempfile


SCRIPTS = Path(__file__).resolve().parents[1]
VERSION = "v0.1.0"
SOURCE_DATE = "2001-01-01T00:00:00Z"


def run(*args, cwd=None, env=None):
    return subprocess.check_output(args, cwd=cwd, env=env, encoding="utf-8").strip()


def main(root):
    source = root / "source"
    source.mkdir()
    module = (SCRIPTS.parent / "scaffold/go/go.mod.jinja").read_text()
    (source / "go.mod").write_text(module.replace("{{ module }}", "example.test/release-fixture"))
    command = source / "cmd/fixture"
    command.mkdir(parents=True)
    (command / "main.go").write_text('''package main
import (
    "encoding/json"
    "os"
)
var version = "dev"
var sourceRevision = "unknown"
func main() {
    if len(os.Args) != 2 || os.Args[1] != "--build-info" { os.Exit(1) }
    if err := json.NewEncoder(os.Stdout).Encode(map[string]string{
        "name": "fixture", "version": version, "sourceRevision": sourceRevision,
    }); err != nil { os.Exit(1) }
}
''')
    run("git", "init", "--quiet", cwd=source)
    run("git", "add", ".", cwd=source)
    run("git", "-c", "user.name=Release fixture", "-c", "user.email=fixture@example.test",
        "-c", "commit.gpgSign=false", "commit", "--quiet", "-m", "feat: fixture", cwd=source,
        env=dict(os.environ, GIT_AUTHOR_DATE=SOURCE_DATE, GIT_COMMITTER_DATE=SOURCE_DATE))
    revision = run("git", "rev-parse", "HEAD", cwd=source)
    # A repository with several products has tags GoReleaser cannot parse.
    run("git", "tag", "other/v0.1.0", cwd=source)
    checksums = []
    for number in (1, 2):
        checkout, archives = root / f"checkout-{number}", root / f"archives-{number}"
        run("git", "clone", "--quiet", "--no-local", str(source), str(checkout))
        run("bash", str(SCRIPTS / "build-cli.sh"), "fixture", "./cmd/fixture", str(archives), VERSION, revision, cwd=checkout)
        run(sys.executable, str(SCRIPTS / "cli-archives.py"), str(archives), "fixture", "--smoke", "linux_amd64",
            "--version", VERSION, "--source-revision", revision)
        checksums.append((archives / "checksums.txt").read_bytes())
    if checksums[0] != checksums[1]:
        raise SystemExit("Independent builds of the same version and source produced different archives.")
    # Pull requests build without a version.
    run("bash", str(SCRIPTS / "build-cli.sh"), "fixture", "./cmd/fixture", str(root / "archives-pr"), cwd=root / "checkout-1")
    print("Verified version, source, native execution and reproducible archive bytes")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as workdir:
        main(Path(workdir))
