"""Give a qualified Worker release its version: registry tag, Git tag and immutable GitHub release.

Nothing is rebuilt and no second record is written. Every step is idempotent, so a later run completes an
interrupted one. The commit's immutable `sha-` tag, not the reservation, names the record.
"""
import base64
import os

import continuous as release
import finalize
from finalize import require
import oci_record


def reservation(repo, version):
    """Find this version's draft or published release. Drafts are not reachable by tag."""
    found = [item for page in finalize.github(f"repos/{repo}/releases?per_page=100", "--paginate", "--slurp")
             for item in page if item["tag_name"] == version]
    require(len(found) <= 1, f"several GitHub releases for {version}")
    return found[0] if found else None


def publish(repo, version, policy, notes):
    require(release.matches(finalize.VERSION, version), "invalid release version")
    current = release.require_public_main(repo)
    existing = reservation(repo, version)
    source = existing["target_commitish"] if existing else current
    require(release.matches(finalize.REVISION, source), "invalid reserved release source")
    image = oci_record.repository(repo)
    digest = oci_record.resolve(image, "sha-" + source)
    require(digest is not None, f"no promoted release for {source}")
    release.verified_record(repo, digest, policy, source)
    artifact = {"repository": image, "digest": digest}
    finalize.alias_exists(artifact, version)  # fails on a conflicting tag before anything is reserved
    if existing is None:
        existing = finalize.github(f"repos/{repo}/releases", "--method", "POST", value={
            "tag_name": version, "target_commitish": source, "name": version, "draft": True, "prerelease": False,
            "body": f"{notes}\n\nQualified release record: `{image}:{version}@{digest}`"})
    if existing["draft"]:
        finalize.ensure_git_tag(repo, version, source, create=True)
        finalize.set_alias(artifact, version)
        finalize.github(f"repos/{repo}/releases/{existing['id']}", "--method", "PATCH",
                        value={"draft": False, "make_latest": "true"})
    published = finalize.request_release(repo, existing["id"])
    require(published["draft"] is False and published["immutable"] is True and published["tag_name"] == version
            and published["target_commitish"] == source, "GitHub release is not published and immutable")
    finalize.ensure_git_tag(repo, version, source)
    require(finalize.alias_exists(artifact, version), "published OCI tag is missing")
    return f"{image}@{digest}"


def main():
    policy = release.read_record(os.environ["RELEASE_POLICY"].encode())
    notes = base64.b64decode(os.environ["NOTES"], validate=True).decode()
    version = os.environ["VERSION"]
    record = publish(os.environ["GITHUB_REPOSITORY"], version, policy, notes)
    with open(os.environ["GITHUB_OUTPUT"], "a") as stream:
        print(f"record={record}\nversion={version}", file=stream)


if __name__ == "__main__":
    with release.registry_verify.pinned_trusted_root():
        main()
