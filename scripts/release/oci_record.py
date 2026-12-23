"""Publish and resolve the coordinated release record as a signed OCI artifact."""

import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import oci_bundles

ARTIFACT_TYPE = "application/vnd.sphr2k.release.v1+json"
MANIFEST_TYPE = "application/vnd.oci.image.manifest.v1+json"
TITLE = "release.json"
SIGNER = "sphr2k/ci/.github/workflows/release-finalize.yml"
ISSUER = "https://token.actions.githubusercontent.com"
MAX_RECORD = 256 * 1024


def repository(repo):
    return f"ghcr.io/{repo.lower()}-release"


def record_tag(tag):
    """An OCI tag cannot contain the slash of a product tag."""
    return tag.replace("/", "-")


def digest_of(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


def resolve(image, tag):
    from finalize import DIGEST, require
    ref = f"{image}:{tag}"
    try:
        digest = oci_bundles.oras("resolve", ref).decode().strip()
    except subprocess.CalledProcessError as error:
        stderr = error.stderr.decode().strip()
        if stderr == f"Error response from registry: failed to resolve digest: {ref}: not found":
            return None
        raise RuntimeError(f"cannot resolve OCI release record: {stderr}") from error
    require(DIGEST.fullmatch(digest), "invalid OCI release record digest")
    return digest


def signature(image, digest, repo, source, signer_revision):
    from finalize import command
    command("cosign", "verify", "--certificate-oidc-issuer", ISSUER,
            "--certificate-identity", f"https://github.com/{SIGNER}@{signer_revision}",
            "--certificate-github-workflow-repository", repo,
            "--certificate-github-workflow-ref", "refs/heads/main",
            "--certificate-github-workflow-sha", source, f"{image}@{digest}")


def payload(image, digest):
    from finalize import DIGEST, require
    # Hash raw bytes to keep the resolved manifest and fetched layer bound.
    raw = oci_bundles.oras("manifest", "fetch", f"{image}@{digest}")
    require(digest_of(raw) == digest, "release record manifest digest mismatch")
    manifest = json.loads(raw)
    layers = manifest.get("layers", [])
    require(manifest.get("schemaVersion") == 2 and manifest.get("mediaType") == MANIFEST_TYPE and
            manifest.get("artifactType") == ARTIFACT_TYPE and len(layers) == 1,
            "unexpected OCI release record manifest")
    layer = layers[0]
    require(layer.get("mediaType") == "application/json" and
            layer.get("annotations", {}).get("org.opencontainers.image.title") == TITLE and
            DIGEST.fullmatch(layer.get("digest", "")) and type(layer.get("size")) is int and
            0 < layer["size"] <= MAX_RECORD, "unexpected OCI release record layer")
    data = oci_bundles.oras("blob", "fetch", "--output", "-", f"{image}@{layer['digest']}")
    require(len(data) == layer["size"] and digest_of(data) == layer["digest"], "release record layer digest mismatch")
    return data


def prepare_layout(root, layout, data):
    from finalize import require
    require(0 < len(data) <= MAX_RECORD, "release record is too large")
    (root / TITLE).write_bytes(data)
    exported = root / "manifest.json"
    subprocess.run(["oras", "push", "--oci-layout", "--artifact-type", ARTIFACT_TYPE,
                    "--annotation", "org.opencontainers.image.created=1970-01-01T00:00:00Z",
                    "--export-manifest", str(exported), f"{layout}:record", f"{TITLE}:application/json"],
                   cwd=root, check=True, stdout=subprocess.DEVNULL)
    return digest_of(exported.read_bytes())


def read(repo, tag, source, trusted_revisions=None):
    from finalize import REVISION, require, require_main_ancestor
    image = repository(repo)
    digest = resolve(image, record_tag(tag))
    if digest is None:
        return None
    # Parse only bounded bytes to find the signer; they are not trusted until
    # the signature and the independent signer policy both succeed.
    data = payload(image, digest)
    record = json.loads(data)
    product, _, version = tag.rpartition("/")
    require(record.get("version") == version and record.get("product", "") == product and
            record.get("sourceRevision") == source and
            record.get("sourceRef") == "refs/heads/main", "OCI release record identity mismatch")
    signer = record.get("recordSigner", "")
    require(isinstance(signer, str) and REVISION.fullmatch(signer), "invalid OCI record signer revision")
    if trusted_revisions is None:
        require_main_ancestor("sphr2k/ci", signer)
    else:
        require(signer in trusted_revisions, "untrusted OCI record signer revision")
    transport = record.get("evidence", {}).get("transport", "legacy")
    require(transport in ("legacy", "ghcr-v1"), "unsupported evidence transport")
    if transport == "ghcr-v1":
        verify_registry(image, digest, repo, source, signer, record)
    else:
        signature(image, digest, repo, source, signer)
    return data


def verify_registry(image, digest, repo, source, signer, record):
    from finalize import command, SCRIPTS
    command("python3", str(SCRIPTS / "registry_verify.py"), "--oci", f"{image}@{digest}",
            "--repo", repo, "--ref", "refs/heads/main", "--source", source,
            "--workflow", SIGNER, "--revision", signer,
            "--run", record["evidence"]["runId"], "--attempt", record["evidence"]["runAttempt"])


def publish(repo, tag, source, signer, path, *, stage_only=False):
    from finalize import command, require, set_alias, upload, SCRIPTS
    image = repository(repo)
    expected = path.read_bytes()
    # Generate deterministic manifest bytes before touching the registry. A
    # retry can finish an already signed stage, but never move a release tag.
    with tempfile.TemporaryDirectory() as work:
        root = Path(work)
        layout = root / "layout"
        digest = prepare_layout(root, layout, expected)
        current = resolve(image, record_tag(tag))
        if current is None:
            stage = "record-" + digest.removeprefix("sha256:")
            existing = resolve(image, stage)
            if existing is None:
                upload(f"{layout}:record", f"{image}:{stage}")
            require(resolve(image, stage) == digest, "staged OCI release record changed")
            record = json.loads(expected)
            require(record["evidence"]["transport"] == "ghcr-v1", "expected registry-native release")
            if stage_only and existing is None:
                command(str(SCRIPTS / "registry" / "publish.sh"), image, digest, SIGNER, signer, capture=False)
            verify_registry(image, digest, repo, source, signer, record)
            if stage_only:
                return
            set_alias({"repository": image, "digest": digest}, record_tag(tag))
        else:
            require(current == digest, "immutable OCI release record tag conflict")
        require(read(repo, tag, source, {signer}) == expected, "published OCI release record changed")
