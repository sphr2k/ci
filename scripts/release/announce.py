#!/usr/bin/env python3
"""Comment the published release on its merged pull requests and referenced issues."""

import argparse
import json
import os
import re
import subprocess
import sys


VERSION = re.compile(r"v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)")
REPO = re.compile(r"[\w.-]+/[\w.-]+")
KEYWORD = re.compile(
    r"\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?|refs?)\b:?[ \t]*"
    r"((?:(?<![\w/])#\d+(?:[ \t]*(?:,|and)?[ \t]*)?)+)", re.IGNORECASE)
NUMBER = re.compile(r"#(\d+)")


def marker(version):
    return f"<!-- released:{version} -->"


def references(text):
    """Return same-repository issue numbers named by closing or Refs keywords."""
    found = []
    for match in KEYWORD.finditer(text or ""):
        for number in NUMBER.findall(match.group(1)):
            if int(number) not in found:
                found.append(int(number))
    return found


def key(version):
    return tuple(int(part) for part in VERSION.fullmatch(version).groups())


def previous_release(releases, version):
    older = [release["tag_name"] for release in releases
             if not release.get("draft") and not release.get("prerelease")
             and VERSION.fullmatch(release.get("tag_name", ""))
             and key(release["tag_name"]) < key(version)]
    return max(older, key=key, default=None)


def pr_body(version, url):
    return f"{marker(version)}\nReleased in [{version}]({url})."


def issue_body(version, url, pulls):
    listed = ", ".join(f"#{number}" for number in sorted(pulls))
    return f"{marker(version)}\n[{version}]({url}) contains {listed}."


class GitHub:
    def __init__(self, repo):
        self.repo = repo

    def api(self, endpoint, *options, paginate=False):
        args = ["gh", "api", f"repos/{self.repo}/{endpoint}", *options]
        if paginate:
            args[2:2] = ["--paginate", "--slurp"]
        value = json.loads(subprocess.run(args, check=True, stdout=subprocess.PIPE, encoding="utf-8").stdout)
        return value

    def releases(self):
        return [release for page in self.api("releases?per_page=100", paginate=True) for release in page]

    def commits(self, base, head):
        pages = self.api(f"compare/{base}...{head}?per_page=100", paginate=True)
        return [commit["sha"] for page in pages for commit in page["commits"]]

    def pulls(self, sha):
        return self.api(f"commits/{sha}/pulls")

    def issue(self, number):
        return self.api(f"issues/{number}")

    def comments(self, number):
        return [comment for page in self.api(f"issues/{number}/comments?per_page=100", paginate=True)
                for comment in page]

    def comment(self, number, body):
        self.api(f"issues/{number}/comments", "-X", "POST", "-f", f"body={body}")


def plan(github, version):
    """Map the release range to pull requests and the issues they reference."""
    previous = previous_release(github.releases(), version)
    if previous is None:
        return None, {}, {}
    pulls, issues = {}, {}
    for sha in github.commits(previous, version):
        for pull in github.pulls(sha):
            if pull.get("merge_commit_sha") != sha or pull["number"] in pulls:
                continue
            pulls[pull["number"]] = pull
            for number in references(f"{pull.get('title', '')}\n{pull.get('body') or ''}"):
                issues.setdefault(number, set()).add(pull["number"])
    return previous, pulls, issues


def announce(github, version, url, log=print):
    previous, pulls, issues = plan(github, version)
    if previous is None:
        log(f"No earlier release precedes {version}; nothing to announce.")
        return 0
    targets = [(number, pr_body(version, url)) for number in sorted(pulls)]
    for number in sorted(issues):
        if number in pulls:
            continue
        try:
            if "pull_request" in github.issue(number):
                continue
        except subprocess.CalledProcessError:
            log(f"::warning::Skipping unreadable reference #{number}.")
            continue
        targets.append((number, issue_body(version, url, issues[number])))
    failures = 0
    for number, body in targets:
        try:
            if any(marker(version) in (comment.get("body") or "") for comment in github.comments(number)):
                log(f"#{number} already announces {version}.")
                continue
            github.comment(number, body)
            log(f"Announced {version} on #{number}.")
        except subprocess.CalledProcessError:
            failures += 1
            log(f"::warning::Could not announce {version} on #{number}.")
    return failures


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", required=True)
    args = parser.parse_args()
    repo = os.environ["GITHUB_REPOSITORY"]
    if not VERSION.fullmatch(args.version) or not REPO.fullmatch(repo):
        raise SystemExit("A published vMAJOR.MINOR.PATCH release in owner/name is required.")
    server = os.environ.get("GITHUB_SERVER_URL", "https://github.com")
    url = f"{server}/{repo}/releases/tag/{args.version}"
    failures = announce(GitHub(repo), args.version, url)
    if failures:
        print(f"::warning::{failures} release announcement(s) failed; the release itself is unaffected.")


if __name__ == "__main__":
    sys.exit(main())
