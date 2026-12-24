#!/usr/bin/env python3
"""Small, deterministic policy/metadata glue; cryptography stays in gh."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import sys
import uuid
from datetime import datetime, timezone

import oci_bundles

# Artifacts with one archive as their only layer: artifact type, layer type and file suffix.
ARCHIVES = {
    "cli": ("application/vnd.mise.tool.v1", "application/gzip", ".tar.gz"),
    "provider": ("application/vnd.opentofu.provider-target", "archive/zip", ".zip"),
}
ARCHIVE_LIMIT = 128 * 1024 * 1024

def require(condition, message):
    if not condition:
        raise ValueError(message)

def load(path):
    with open(path) as f:
        return json.load(f)

def emit(value):
    print(json.dumps(value, separators=(",", ":"), sort_keys=True))

def digest(value):
    require(re.fullmatch(r"sha256:[0-9a-f]{64}", value), "invalid digest")
    return value[7:]

def platforms(kind):
    if kind == "docker-image":
        return ["linux/amd64"]
    return ["linux/amd64", "linux/arm64"] + {"cli": ["darwin/amd64", "darwin/arm64"], "provider": ["darwin/arm64"]}.get(kind, [])

def members(index, kind):
    require(index.get("schemaVersion") == 2 and index.get("mediaType") == "application/vnd.oci.image.index.v1+json", "not an OCI index")
    result = {}
    for entry in index["manifests"]:
        p = entry["platform"]
        key = p["os"] + "/" + p["architecture"]
        require(key not in result, "duplicate platform")
        digest(entry["digest"])
        result[key] = entry["digest"]
    require(set(result) == set(platforms(kind)) and len(set(result.values())) == len(result), "unexpected platforms or repeated digest")
    return result

def tests(kind, platform, cli_qualification="native"):
    require(cli_qualification in ("linux", "native", "archives"), "invalid CLI qualification")

    def check(target):
        # linux starts the Linux archives and validates the others. Earlier releases started all (native) or none (archives).
        validated = kind == "cli" and (cli_qualification == "archives" or
                                       cli_qualification == "linux" and not target.startswith("linux/"))
        validated = validated or kind == "provider" and not target.startswith("linux/")
        return ("archive-validation-" if validated else "smoke-") + target.replace("/", "-")

    if platform != "index":
        require(platform in platforms(kind), "unexpected platform")
        return [check(platform)]
    if kind == "docker-image":
        return ["smoke-linux-amd64"]
    # The Go checks cover a provider's builder, `provider-check` the provider built from it.
    return sorted(["go-test-race", "go-vet", "go-mod-verify", "go-lint"] + ["provider-check"] * (kind == "provider") + [check(p) for p in platforms(kind)])

def invocation_uri(repo, run, attempt):
    require(re.fullmatch(r"[0-9]+", run) and re.fullmatch(r"[0-9]+", attempt), "invalid run")
    return f"https://github.com/{repo}/actions/runs/{run}/attempts/{attempt}"


def predicate(kind, platform, repo, commit, run, attempt, workflow, cli_qualification="native"):
    require(re.fullmatch(r"[0-9a-f]{40}", commit), "invalid source commit")
    return {"result":"PASSED","configuration":[{"uri":"git+https://github.com/"+repo,"digest":{"gitCommit":commit}},{"uri":workflow}],"url":invocation_uri(repo,run,attempt),"passedTests":tests(kind,platform,cli_qualification),"warnedTests":[],"failedTests":[]}

def inventory(index, kind, image, root):
    children = members(index, kind)
    digest(root)
    packages = []
    for i, (platform, child) in enumerate(sorted(children.items())):
        packages.append({"SPDXID":f"SPDXRef-Platform-{i}","name":platform,"downloadLocation":f"https://{image}@{child}","filesAnalyzed":False,"checksums":[{"algorithm":"SHA256","checksumValue":digest(child)}],"licenseConcluded":"NOASSERTION","licenseDeclared":"NOASSERTION","copyrightText":"NOASSERTION"})
    return {"spdxVersion":"SPDX-2.3","dataLicense":"CC0-1.0","SPDXID":"SPDXRef-DOCUMENT","name":image+" OCI index inventory","documentNamespace":"https://spdx.org/spdxdocs/ci-"+str(uuid.uuid5(uuid.NAMESPACE_URL,image+"@"+root)),"creationInfo":{"created":datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),"creators":["Tool: sphr2k-ci"]},"packages":packages,"relationships":[{"spdxElementId":"SPDXRef-DOCUMENT","relationshipType":"DESCRIBES","relatedSpdxElement":p["SPDXID"]} for p in packages]}

def archive(kind, image, subject, directory):
    """Download the archive of one platform and return its path."""
    artifact_type, layer_type, suffix = ARCHIVES[kind]
    manifest = json.loads(oci_bundles.fetch(image, subject, "manifest", "fetch"))
    require(manifest.get("schemaVersion") == 2 and manifest.get("mediaType") == "application/vnd.oci.image.manifest.v1+json" and
            manifest.get("artifactType") == artifact_type and len(manifest["layers"]) == 1, "unexpected archive manifest")
    layer = manifest["layers"][0]
    name, checksum = layer["annotations"]["org.opencontainers.image.title"], digest(layer["digest"])
    require(layer["mediaType"] == layer_type and 0 < layer["size"] <= ARCHIVE_LIMIT and
            re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_.-]*" + re.escape(suffix), name), "unexpected archive layer")
    path = Path(directory, name)
    oci_bundles.oras("blob", "fetch", "--output", str(path), f"{image}@{layer['digest']}")
    data = path.read_bytes()
    require(len(data) == layer["size"] and hashlib.sha256(data).hexdigest() == checksum, "archive bytes do not match OCI")
    return path

def verify_statements(data, image, subject, expected_type, invocation, predicate_check):
    require(isinstance(data, list) and data, "no verified attestations")
    expected_digest = digest(subject)
    matches = []
    for item in data:
        verified = item["verificationResult"]
        certificate = verified.get("signature", {}).get("certificate", {})
        # Reproducible artifacts can have verified evidence from earlier attempts.
        # Only the run in the verified certificate selects evidence for this attempt.
        if certificate.get("runInvocationURI") != invocation:
            continue
        statement = verified["statement"]
        require(statement.get("predicateType") == expected_type, "wrong predicate type")
        require(any(s.get("name") == image and s.get("digest", {}).get("sha256") == expected_digest
                    for s in statement["subject"]), "wrong attestation subject")
        value = statement["predicate"]
        predicate_check(value, certificate)
        matches.append(value)
    require(matches, "no verified attestations for the current run and attempt")
    return matches


def verify_provenance(value, certificate, repo, commit, workflow):
    source = "https://github.com/" + repo
    ref = certificate.get("sourceRepositoryRef")
    require(ref and certificate.get("sourceRepositoryURI") == source and
            certificate.get("sourceRepositoryDigest") == commit, "provenance source certificate mismatch")
    definition = value["buildDefinition"]
    require(definition.get("buildType") == "https://actions.github.io/buildtypes/workflow/v1",
            "unexpected provenance build type")
    caller = definition["externalParameters"]["workflow"]
    path = caller.get("path")
    require(path and caller.get("repository") == source and caller.get("ref") == ref and
            certificate.get("buildConfigURI") == f"{source}/{path}@{ref}", "provenance caller workflow mismatch")
    dependencies = [item for item in definition["resolvedDependencies"] if item.get("uri") == f"git+{source}@{ref}"]
    require(len(dependencies) == 1 and dependencies[0].get("digest", {}).get("gitCommit") == commit,
            "provenance source dependency mismatch")
    run = value["runDetails"]
    signer = "https://github.com/" + workflow
    require(run["builder"].get("id") == signer == certificate.get("buildSignerURI"), "provenance builder mismatch")
    require(run["metadata"].get("invocationId") == certificate["runInvocationURI"], "provenance invocation mismatch")

def main():
    p=argparse.ArgumentParser()
    sub=p.add_subparsers(dest="cmd",required=True)
    t=sub.add_parser("test")
    for name in ("kind","platform","repo","commit","run","attempt","workflow"):
        t.add_argument(name)
    i=sub.add_parser("inventory")
    for name in ("kind","image","root","index"):
        i.add_argument(name)
    r=sub.add_parser("archive")
    for name in ("kind","image","subject","directory"):
        r.add_argument(name)
    v=sub.add_parser("verify")
    for name in ("kind","platform","repo","commit","run","attempt","workflow","image","subject","type","json"):
        v.add_argument(name)
    v.add_argument("--index")
    for parser in (t, v):
        parser.add_argument("--cli-qualification", choices=("linux", "native", "archives"), default="native")
    a=p.parse_args()
    if a.cmd=="test":
        emit(predicate(a.kind,a.platform,a.repo,a.commit,a.run,a.attempt,a.workflow,a.cli_qualification))
    elif a.cmd=="inventory":
        emit(inventory(load(a.index),a.kind,a.image,a.root))
    elif a.cmd=="archive":
        print(archive(a.kind,a.image,a.subject,a.directory))
    else:
        def check(value, certificate):
            if a.type=="https://in-toto.io/attestation/test-result/v0.1":
                require(value==predicate(a.kind,a.platform,a.repo,a.commit,a.run,a.attempt,a.workflow,a.cli_qualification),"test qualification mismatch")
            elif a.type=="https://spdx.dev/Document/v2.3":
                require(value.get("spdxVersion")=="SPDX-2.3","unexpected SPDX version")
                if a.platform=="index":
                    expected=members(load(a.index),a.kind)
                    actual={pkg["name"]:"sha256:"+pkg["checksums"][0]["checksumValue"] for pkg in value["packages"]}
                    require(actual==expected and len(value["packages"])==len(expected),"index inventory mismatch")
            elif a.type=="https://slsa.dev/provenance/v1":
                verify_provenance(value, certificate, a.repo, a.commit, a.workflow)
            else:
                raise ValueError("unsupported predicate type")
        emit(verify_statements(load(a.json), a.image, a.subject, a.type, invocation_uri(a.repo, a.run, a.attempt), check))

if __name__=="__main__":
    main()

