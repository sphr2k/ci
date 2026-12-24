#!/usr/bin/env python3
"""Complete a protected-main release using the exact, verified OCI artifacts."""

import argparse
import base64
import hashlib
import json
import os
import re
import subprocess
import tempfile
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from urllib.parse import quote, urlsplit

import oci_record


SCRIPTS = Path(__file__).resolve().parents[1]
VERSION = re.compile(r"v(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)")
REVISION = re.compile(r"[a-f0-9]{40}")
DIGEST = re.compile(r"sha256:[a-f0-9]{64}")
BUILD_NUMBER = re.compile(r"[1-9][0-9]*")
NAME = re.compile(r"[a-z0-9]+(?:-[a-z0-9]+)*")
BINARY = re.compile(r"[A-Za-z0-9][A-Za-z0-9_.-]*")
INDEX_TYPE = "application/vnd.oci.image.index.v1+json"
PLATFORMS = {
    "cli": ("darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64"),
    "runtime": ("linux/amd64", "linux/arm64"),
    "provider": ("darwin/arm64", "linux/amd64", "linux/arm64"),
}
WORKFLOWS = {
    "cli": "sphr2k/ci/.github/workflows/go-cli.yml",
    "runtime": "sphr2k/ci/.github/workflows/go-oci.yml",
    "provider": "sphr2k/ci/.github/workflows/go-tofu-provider.yml",
}
PROVIDER = "terraform-provider-"
RECORD_MARKER = "<!-- coordinated-release-v1:"


def require(condition, message):
    if not condition:
        raise ValueError(message)


def command(*args, env=None, capture=True, value=None, output=None):
    return subprocess.run(args, check=True, stdout=subprocess.PIPE if capture else output,
                          input=value, encoding="utf-8", env=env).stdout


def upload(source, target, output=None):
    """Copy a local OCI layout to the registry.

    GHCR can answer "not found" for a manifest it has just stored. What was
    stored stays, so another attempt completes the same digest and tag.
    """
    for delay in (2, 5, 10, None):
        try:
            return command("oras", "cp", "--from-oci-layout", source, target, capture=False, output=output)
        except subprocess.CalledProcessError:
            if delay is None:
                raise
            time.sleep(delay)


def github(endpoint, *options, value=None):
    if value is not None:
        options = (*options, "--input", "-")
    return json.loads(command("gh", "api", endpoint, *options,
                              value=None if value is None else json.dumps(value)))


def request_release(repo, release_id):
    checked_number(str(release_id))
    return github(f"repos/{repo}/releases/{release_id}")


def checked_number(value):
    require(isinstance(value, str) and BUILD_NUMBER.fullmatch(value), "invalid run or release number")
    return value


def sha256(path):
    with path.open("rb") as file:
        return "sha256:" + hashlib.file_digest(file, "sha256").hexdigest()


def release_tag(product, version):
    return f"{product}/{version}" if product else version


def artifact_kind(name):
    """The CLI has one fixed name. `runtime` is the repository's image, any other name an artifact below it."""
    if name.startswith(PROVIDER):
        return "provider"
    return "cli" if name == "cli" else "runtime"


def artifact_tag(name, version):
    """OpenTofu reads provider versions from tags and accepts no leading v."""
    return version.removeprefix("v") if artifact_kind(name) == "provider" else version


def artifact_repository(repo, name):
    suffix = {"cli": "-cli", "runtime": ""}.get(name, f"/{name}")
    return f"ghcr.io/{repo.lower()}{suffix}"


def load_index(repository, digest, kind, version, revision):
    index = json.loads(oci_record.oci_bundles.oras("manifest", "fetch", f"{repository}@{digest}"))
    require(index.get("schemaVersion") == 2 and index.get("mediaType") == INDEX_TYPE,
            "expected an OCI index")
    annotations = index.get("annotations", {})
    require(annotations.get("org.opencontainers.image.version") == version and
            annotations.get("org.opencontainers.image.revision") == revision,
            "OCI index version or source revision mismatch")
    manifests = index.get("manifests", [])
    platforms = {f"{m['platform']['os']}/{m['platform']['architecture']}": m["digest"]
                 for m in manifests}
    require(len(manifests) == len(platforms) == len(PLATFORMS[kind]) and
            tuple(sorted(platforms)) == PLATFORMS[kind] and
            all(DIGEST.fullmatch(child) for child in platforms.values()),
            "missing, duplicate or invalid OCI platform descriptors")
    return platforms


def record_artifact(repo, name, repository, digest, version, source, shared_revision):
    kind = artifact_kind(name)
    require(repository == artifact_repository(repo, name) and DIGEST.fullmatch(digest),
            "unexpected artifact repository or index digest")
    return {
        "repository": repository, "digest": digest, "mediaType": INDEX_TYPE,
        "platforms": load_index(repository, digest, kind, version, source),
        "signer": {"workflow": WORKFLOWS[kind], "revision": shared_revision},
    }


def record_text(record):
    return json.dumps(record, sort_keys=True, indent=2) + "\n"


def draft_record(release):
    body = release.get("body") or ""
    marker = re.search(r"^<!-- coordinated-release-v1:([a-zA-Z0-9+/=]+) -->$", body, re.MULTILINE)
    require(marker is not None, "draft has no coordinated release reservation")
    return json.loads(base64.b64decode(marker[1], validate=True))


def validate_record(record, repo, version, source, signer_revisions, binary, product=""):
    require(record["schemaVersion"] == 1 and record["version"] == version and record.get("product", "") == product and
            record["sourceRevision"] == source and record["sourceRef"] == "refs/heads/main" and
            isinstance(record["breaking"], bool), "invalid release identity")
    previous = record["previousVersion"]
    require(previous is None or VERSION.fullmatch(previous), "invalid previous release version")
    require(record["evidence"].get("transport", "legacy") in ("legacy", "ghcr-v1"),
            "unsupported evidence transport")
    if record["evidence"].get("transport") == "ghcr-v1":
        require(record.get("recordDistribution") == "oci-only", "registry evidence requires an OCI-only record")
    for key in ("runId", "runAttempt"):
        checked_number(record["evidence"][key])
    require(record["evidence"].get("cliQualification", "native") in ("linux", "native", "archives"),
            "invalid CLI qualification")
    require(record["artifacts"] and all(NAME.fullmatch(name) for name in record["artifacts"]), "unexpected artifact name")
    for name, artifact in record["artifacts"].items():
        kind = artifact_kind(name)
        require(artifact["repository"] == artifact_repository(repo, name) and
                DIGEST.fullmatch(artifact["digest"]) and artifact["mediaType"] == INDEX_TYPE and
                artifact["signer"]["workflow"] == WORKFLOWS[kind] and
                artifact["signer"]["revision"] in signer_revisions and
                tuple(sorted(artifact["platforms"])) == PLATFORMS[kind] and
                all(DIGEST.fullmatch(child) for child in artifact["platforms"].values()),
                f"invalid or untrusted {name} descriptor")
    distribution = record.get("cliDistribution", "github-and-oci")
    require(distribution in ("github-and-oci", "oci-only"), "unknown CLI distribution")
    if "recordSigner" in record:
        require(distribution == "oci-only" and REVISION.fullmatch(record["recordSigner"]),
                "invalid OCI release record publication metadata")
    if "recordDistribution" in record:
        require(record["recordDistribution"] == "oci-only" and "recordSigner" in record,
                "invalid registry-only release metadata")
    if distribution == "oci-only":
        require("archives" not in record, "OCI-only release must not list GitHub binary archives")
        return
    expected = {f"{binary}_{platform.replace('/', '_')}.tar.gz" for platform in PLATFORMS["cli"]}
    require(set(record["archives"]) == expected and
            all(DIGEST.fullmatch(value) for value in record["archives"].values()),
            "missing or invalid release archive checksums")


def require_main_ancestor(repo, source, require_tip=False):
    main = github(f"repos/{repo}/branches/main")
    head = main["commit"]["sha"]
    require(main["protected"] is True and REVISION.fullmatch(head), "main must be protected")
    if head != source:
        require(not require_tip, "protected main advanced before the release reservation; use the next planned run")
        compare = github(f"repos/{repo}/compare/{source}...{head}")
        require(compare["status"] == "ahead" and compare["merge_base_commit"]["sha"] == source,
                "verified source is no longer an ancestor of protected main")


def verify_artifacts(repo, record, output=None, cli_archives=None):
    environment = dict(os.environ, GITHUB_REPOSITORY=repo, GITHUB_SHA=record["sourceRevision"],
                       GITHUB_REF=record["sourceRef"], GITHUB_RUN_ID=record["evidence"]["runId"],
                       GITHUB_RUN_ATTEMPT=record["evidence"]["runAttempt"],
                       EVIDENCE_TRANSPORT=record["evidence"].get("transport", "legacy"),
                       CLI_QUALIFICATION=record["evidence"].get("cliQualification", "native"),
                       RELEASE_CLI_ARCHIVES=str(cli_archives.resolve()) if cli_archives else "")

    def verify(name, artifact):
        kind = artifact_kind(name)
        repository, digest = artifact["repository"], artifact["digest"]
        platforms = load_index(repository, digest, kind, record["version"], record["sourceRevision"])
        require(platforms == artifact["platforms"], "OCI index platform mapping changed")
        signer = artifact["signer"]
        command(str(SCRIPTS / "verify-oci.sh"), "image" if kind == "runtime" else kind,
                repository, digest, f"{signer['workflow']}@{signer['revision']}",
                signer["revision"], env=environment, capture=False, output=output)

    with ThreadPoolExecutor(max_workers=2) as executor:
        futures = [executor.submit(verify, name, artifact) for name, artifact in record["artifacts"].items()]
        for future in futures:
            future.result()


def fetch_archives(record, binary, directory):
    cli = record["artifacts"]["cli"]
    repository = cli["repository"]

    def fetch(platform_entry):
        platform, digest = platform_entry
        manifest = json.loads(oci_record.oci_bundles.oras("manifest", "fetch", f"{repository}@{digest}"))
        layers = manifest.get("layers", [])
        require(manifest.get("artifactType") == "application/vnd.mise.tool.v1" and len(layers) == 1,
                "invalid CLI archive manifest")
        layer = layers[0]
        name = f"{binary}_{platform.replace('/', '_')}.tar.gz"
        require(layer.get("mediaType") == "application/gzip" and
                layer.get("annotations", {}).get("org.opencontainers.image.title") == name and
                0 < layer.get("size", 0) <= 128 * 1024 * 1024 and DIGEST.fullmatch(layer["digest"]),
                "invalid CLI archive layer")
        path = directory / name
        oci_record.oci_bundles.oras("blob", "fetch", "--output", str(path), f"{repository}@{layer['digest']}")
        digest = sha256(path)
        require(path.stat().st_size == layer["size"] and digest == layer["digest"], "CLI bytes do not match OCI")
        return name, digest

    with ThreadPoolExecutor(max_workers=len(PLATFORMS["cli"])) as executor:
        archives = dict(executor.map(fetch, cli["platforms"].items()))
    (directory / "checksums.txt").write_text("".join(
        f"{archives[name][7:]}  {name}\n" for name in sorted(archives)), encoding="utf-8")
    command("python3", str(SCRIPTS / "cli-archives.py"), str(directory), binary, capture=False)
    return archives


def alias_exists(artifact, version):
    repository, digest = artifact["repository"], artifact["digest"]
    ref = f"{repository}:{version}"
    try:
        resolved = oci_record.oci_bundles.oras("resolve", ref).decode().strip()
    except subprocess.CalledProcessError as error:
        # ORAS 1.4 reports Distribution's HTTP 404 this way. An untagged
        # repository may itself return 404 on tags/list, even with digest data.
        stderr = error.stderr.decode().strip()
        if stderr == f"Error response from registry: failed to resolve digest: {ref}: not found":
            return False
        raise RuntimeError(f"cannot verify existing OCI tag {ref}: {stderr}") from error
    require(resolved == digest, f"immutable OCI release tag conflict in {repository}")
    return True


def set_alias(artifact, version):
    repository, digest = artifact["repository"], artifact["digest"]
    if not alias_exists(artifact, version):
        command("oras", "tag", f"{repository}@{digest}", version, capture=False)
    require(command("oras", "resolve", f"{repository}:{version}").strip() == digest,
            f"OCI release tag failed readback in {repository}")


def ensure_git_tag(repo, tag, source, create=False):
    endpoint = f"repos/{repo}/git/matching-refs/tags/{tag}"
    ref = f"refs/tags/{tag}"
    matching = [entry for entry in github(endpoint) if entry["ref"] == ref]
    if not matching and create:
        github(f"repos/{repo}/git/refs", "--method", "POST", value={"ref": ref, "sha": source})
    result = github(f"repos/{repo}/git/ref/tags/{tag}")
    require(result["object"]["type"] == "commit" and result["object"]["sha"] == source,
            "immutable Git release tag conflict")


def upload_missing(repo, release, directory):
    release_id = release["id"]
    files = {path.name: path for path in directory.iterdir()}
    present = {asset["name"]: asset for asset in release["assets"]}
    require(len(present) == len(release["assets"]) and set(present).issubset(files),
            "draft contains duplicate or unexpected assets")

    def verify_asset(name, path, asset):
        require(asset["state"] == "uploaded" and asset["digest"] == sha256(path) and
                asset["size"] == path.stat().st_size, f"release asset conflict for {name}")

    pending = []
    for name, path in sorted(files.items()):
        asset = present.get(name)
        if asset is None:
            pending.append((name, path, None))
        elif asset["state"] == "starter" and asset["size"] == 0:
            pending.append((name, path, checked_number(str(asset["id"]))))
        else:
            verify_asset(name, path, asset)
    if not pending:
        return

    base = release["upload_url"].split("{", 1)[0]
    parsed = urlsplit(base)
    require(parsed.scheme == "https" and parsed.netloc == "uploads.github.com" and
            parsed.path == f"/repos/{repo}/releases/{release_id}/assets" and not parsed.query and not parsed.fragment,
            "unexpected GitHub release upload endpoint")

    def upload_asset(name, path, starter_id):
        if starter_id is not None:
            # Remove only the empty transport placeholder for this asset.
            command("gh", "api", "--method", "DELETE", f"repos/{repo}/releases/assets/{starter_id}")
        media_type = "application/json" if name == "release.json" else (
            "text/plain" if name == "checksums.txt" else "application/gzip")
        asset = github(f"{base}?name={quote(name)}", "--method", "POST", "--header",
                       f"Content-Type: {media_type}", "--input", str(path))
        verify_asset(name, path, asset)

    with ThreadPoolExecutor(max_workers=3) as executor:
        futures = [executor.submit(upload_asset, *asset) for asset in pending]
        for future in futures:
            future.result()
    print(f"Uploaded and verified {len(pending)} draft assets", flush=True)


def verify_published(repo, release, tag, source, directory, registry=False):
    require(release["draft"] is False and release["immutable"] is True and
            release["tag_name"] == tag and release["target_commitish"] == source,
            "GitHub release is not published and immutable at the expected source")
    if registry:
        require(release["assets"] == [] and not any(directory.iterdir()), "unexpected GitHub release assets")
        return
    expected = sorted((path.name, sha256(path)) for path in directory.iterdir())
    for delay in (0, 3, 10):
        if delay:
            time.sleep(delay)
        try:
            verified = json.loads(command("gh", "release", "verify", tag, "--repo", repo, "--format", "json"))
        except subprocess.CalledProcessError:
            if delay == 10:
                raise
            continue
        assets = attested_assets(verified, repo, tag, source)
        require(assets == expected, "verified release asset names or digests differ from local files")
        print(f"Verified the signed release source and {len(assets)} exact asset digests", flush=True)
        return


def attested_assets(verified, repo, tag, source):
    statement = verified["verificationResult"]["statement"]
    predicate = statement["predicate"]
    require(predicate["repository"] == repo and predicate["tag"] == tag,
            "verified release attestation names a different repository or tag")
    subjects = statement["subject"]
    commits = [subject["digest"] for subject in subjects if not subject.get("name")]
    require(commits == [{"sha1": source}], "verified release attestation names a different source")
    return sorted((subject["name"], "sha256:" + subject["digest"]["sha256"])
                  for subject in subjects if subject.get("name"))


def finalize(args, directory):
    repo = os.environ["GITHUB_REPOSITORY"]
    version, current_source, binary = args.version, os.environ["GITHUB_SHA"], args.binary
    product, images = args.product, json.loads(args.images)
    tag = release_tag(product, version)
    require(re.fullmatch(r"[\w.-]+/[\w.-]+", repo) and REVISION.fullmatch(current_source) and
            VERSION.fullmatch(version) and BINARY.fullmatch(binary) and
            args.artifacts in ("cli runtime", "cli", "runtime", "") and (not product or NAME.fullmatch(product)) and
            isinstance(images, dict) and not set(images) & set(PLATFORMS) and
            REVISION.fullmatch(args.shared_revision) and os.environ["GITHUB_REF"] == "refs/heads/main" and
            os.environ["GITHUB_REF_PROTECTED"] == "true", "invalid release publication context")
    release = None
    recovered_record = None
    if args.release_id:
        release = request_release(repo, args.release_id)
        require(release["tag_name"] == tag and not release["prerelease"], "unexpected release reservation")
        source = release["target_commitish"]
        require(isinstance(source, str) and REVISION.fullmatch(source), "invalid reserved release source")
        if release["draft"] or RECORD_MARKER in (release.get("body") or ""):
            record = draft_record(release)
        else:
            require(release["immutable"] is True and release["assets"] == [],
                    "published reservation without a record must be immutable and asset-free")
            recovered_record = oci_record.read(repo, tag, source, {args.shared_revision})
            require(recovered_record is not None, "published reservation has no signed OCI record")
            record = json.loads(recovered_record)
            require(record.get("recordDistribution") == "oci-only", "expected registry-only reservation")
        validate_record(record, repo, version, source, {args.shared_revision}, binary, product)
    else:
        source = current_source
        evidence = {"runId": os.environ["GITHUB_RUN_ID"], "runAttempt": os.environ["GITHUB_RUN_ATTEMPT"]}
        if args.cli_qualification != "native" and "cli" in args.artifacts.split():
            evidence["cliQualification"] = args.cli_qualification
        record = {
            "schemaVersion": 1, "version": version, "sourceRevision": source, "sourceRef": "refs/heads/main",
            "previousVersion": args.previous_version or None, "breaking": args.breaking == "true", "evidence": evidence,
            "artifacts": {
                name: record_artifact(repo, name, repository, digest, version, source, args.shared_revision)
                for name, repository, digest in (
                    *((kind, getattr(args, f"{kind}_image"), getattr(args, f"{kind}_digest"))
                      for kind in args.artifacts.split()),
                    *((name, artifact_repository(repo, name), digest) for name, digest in images.items()))
            },
        }
        if product:
            record["product"] = product
    require(REVISION.fullmatch(source), "invalid release source commit")
    require_main_ancestor(repo, source)
    # The reservation, not the current caller's inputs, chooses the retry format.
    if release is None and args.oci_only:
        record["cliDistribution"] = "oci-only"
    if release is None and args.oci_record:
        require(args.oci_only, "OCI release records require OCI-only CLI distribution")
        record["recordSigner"] = args.shared_revision
    if release is None and args.registry_only_record:
        require(args.oci_record, "registry-only records require OCI publication")
        record["recordDistribution"] = "oci-only"
        record["evidence"]["transport"] = "ghcr-v1"
    registry_only = record.get("recordDistribution") == "oci-only"
    oci_only = record.get("cliDistribution") == "oci-only"
    with tempfile.TemporaryDirectory() as work:
        archive_directory = Path(work) if oci_only else directory
        archives = fetch_archives(record, binary, archive_directory) if "cli" in record["artifacts"] else {}
        if not oci_only:
            if release:
                require(archives == record["archives"], "verified OCI no longer matches the reserved archives")
            else:
                record["archives"] = archives
        validate_record(record, repo, version, source, {args.shared_revision}, binary, product)
        for name, artifact in record["artifacts"].items():
            alias_exists(artifact, artifact_tag(name, version))
        verify_artifacts(repo, record, cli_archives=archive_directory)
    require_main_ancestor(repo, source, require_tip=release is None)
    expected_record = recovered_record if recovered_record is not None else record_text(record).encode("utf-8")
    if not registry_only:
        (directory / "release.json").write_bytes(expected_record)
    if not release:
        # Sign before reservation. Retries promote the original authenticated
        # stage without signing an earlier attempt with a new invocation.
        if registry_only:
            with tempfile.TemporaryDirectory() as work:
                path = Path(work) / "release.json"
                path.write_bytes(expected_record)
                oci_record.publish(repo, tag, source, record["recordSigner"], path, stage_only=True)
        notes = base64.b64decode(args.notes, validate=True).decode("utf-8").replace(RECORD_MARKER, "")
        reserved = base64.b64encode(record_text(record).encode()).decode()
        location = (f"`{oci_record.repository(repo)}:{oci_record.record_tag(tag)}`" if registry_only else "`release.json`")
        body = f"{notes}\n\nVerified artifacts and source identity are recorded in {location}.\n\n{RECORD_MARKER}{reserved} -->"
        release = github(f"repos/{repo}/releases", "--method", "POST", value={
            "tag_name": tag, "target_commitish": source, "name": tag, "body": body,
            "draft": True, "prerelease": False, "make_latest": "false",
        })
        require(release["draft"] is True and release["tag_name"] == tag and
                release["target_commitish"] == source, "unexpected GitHub release reservation")
    checked_number(str(release["id"]))
    if release["draft"]:
        upload_missing(repo, release, directory)
        ensure_git_tag(repo, tag, source, create=True)
        for name, artifact in record["artifacts"].items():
            set_alias(artifact, artifact_tag(name, version))
        require_main_ancestor(repo, source)
        if "recordSigner" in record:
            with tempfile.TemporaryDirectory() as work:
                path = Path(work) / "release.json"
                path.write_bytes(expected_record)
                oci_record.publish(repo, tag, source, record["recordSigner"], path)
        update = {"draft": False, "make_latest": "false"}
        if registry_only:
            update["body"] = release["body"].rsplit(RECORD_MARKER, 1)[0].rstrip()
        github(f"repos/{repo}/releases/{release['id']}", "--method", "PATCH", value=update)
    published = request_release(repo, release["id"])
    ensure_git_tag(repo, tag, source)
    for name, artifact in record["artifacts"].items():
        require(alias_exists(artifact, artifact_tag(name, version)), "published OCI tag is missing")
    verify_published(repo, published, tag, source, directory, record["evidence"].get("transport") == "ghcr-v1")
    if "recordSigner" in record:
        require(oci_record.read(repo, tag, source, {record["recordSigner"]}) ==
                expected_record, "OCI record differs from published release")
    with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
        output.write(f"version={version}\nsource-revision={source}\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("version", "binary", "shared-revision"):
        parser.add_argument(f"--{name}", required=True)
    for name in ("release-id", "previous-version", "cli-image", "cli-digest", "runtime-image", "runtime-digest", "notes"):
        parser.add_argument(f"--{name}", default="")
    parser.add_argument("--artifacts", default="cli runtime", help="artifact families this product must release")
    parser.add_argument("--product", default="", help="name of one of several products in the repository")
    parser.add_argument("--images", default="{}", help="JSON object of image and provider names below the repository and their digests")
    parser.add_argument("--cli-qualification", choices=("linux", "native", "archives"), default="native")
    parser.add_argument("--registry-only-record", action="store_true", help="omit the GitHub JSON asset")
    parser.add_argument("--oci-record", action="store_true", help="also publish the signed release record in OCI")
    parser.add_argument("--oci-only", action="store_true", help="publish no GitHub CLI archives")
    parser.add_argument("--breaking", choices=("true", "false"), default="false")
    with tempfile.TemporaryDirectory() as workdir:
        finalize(parser.parse_args(), Path(workdir))


if __name__ == "__main__":
    main()
