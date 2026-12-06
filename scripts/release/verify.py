#!/usr/bin/env python3
"""Verify a published coordinated release against caller-supplied signer policy."""

import argparse
import json
from pathlib import Path
import re
import sys
import tempfile

import finalize


def verify(repo, version, binary, signer_revisions, directory):
    release = finalize.github(f"repos/{repo}/releases/tags/{version}")
    source = release["target_commitish"]
    finalize.require(
        release["draft"] is False and release["prerelease"] is False and
        release["immutable"] is True and release["tag_name"] == version and
        finalize.REVISION.fullmatch(source),
        "expected the published immutable release at an exact source commit",
    )
    finalize.ensure_git_tag(repo, version, source)
    finalize.require_main_ancestor(repo, source)
    finalize.command("gh", "release", "verify", version, "--repo", repo)
    finalize.command(
        "gh", "release", "download", version, "--repo", repo,
        "--pattern", "release.json", "--dir", str(directory),
    )
    path = directory / "release.json"
    finalize.command("gh", "release", "verify-asset", version, str(path), "--repo", repo)
    record = json.loads(path.read_text(encoding="utf-8"))
    finalize.validate_record(record, repo, version, source, signer_revisions, binary)
    for artifact in record["artifacts"].values():
        finalize.require(finalize.alias_exists(artifact, version), "published OCI tag is missing")
    finalize.verify_artifacts(repo, record, output=sys.stderr)
    return record


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repository", required=True, help="GitHub release repository in owner/name form")
    parser.add_argument("--version", required=True)
    parser.add_argument("--binary", required=True)
    parser.add_argument("--signer-revision", action="append", required=True)
    args = parser.parse_args()
    finalize.require(re.fullmatch(r"[\w.-]+/[\w.-]+", args.repository) and
                     finalize.VERSION.fullmatch(args.version) and finalize.BINARY.fullmatch(args.binary) and
                     all(finalize.REVISION.fullmatch(revision) for revision in args.signer_revision),
                     "invalid caller-supplied release policy")
    with tempfile.TemporaryDirectory() as work:
        record = verify(args.repository, args.version, args.binary, set(args.signer_revision), Path(work))
    print(json.dumps(record, separators=(",", ":")))


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, TypeError) as error:
        sys.exit(f"Release verification failed: {error}")
