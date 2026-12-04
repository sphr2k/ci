#!/usr/bin/env python3
"""Small, deterministic policy/metadata glue; cryptography stays in gh and Cosign."""
import argparse
import json
import re
import sys
import uuid
from datetime import datetime, timezone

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
    return ["linux/amd64", "linux/arm64"] + (["darwin/amd64", "darwin/arm64"] if kind == "cli" else [])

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

def tests(kind, platform):
    if platform != "index":
        require(platform in platforms(kind), "unexpected platform")
        return ["smoke-" + platform.replace("/", "-")]
    return sorted(["go-test-race", "go-vet", "go-mod-verify", "go-lint", "go-vulncheck"] + ["smoke-" + p.replace("/", "-") for p in platforms(kind)])

def predicate(kind, platform, repo, commit, run, attempt, workflow):
    require(re.fullmatch(r"[0-9a-f]{40}", commit), "invalid source commit")
    require(run.isdigit() and attempt.isdigit(), "invalid run")
    return {"result":"PASSED","configuration":[{"uri":"git+https://github.com/"+repo,"digest":{"gitCommit":commit}},{"uri":workflow}],"url":f"https://github.com/{repo}/actions/runs/{run}/attempts/{attempt}","passedTests":tests(kind,platform),"warnedTests":[],"failedTests":[]}

def inventory(index, kind, image, root):
    children = members(index, kind)
    digest(root)
    packages = []
    for i, (platform, child) in enumerate(sorted(children.items())):
        packages.append({"SPDXID":f"SPDXRef-Platform-{i}","name":platform,"downloadLocation":f"https://{image}@{child}","filesAnalyzed":False,"checksums":[{"algorithm":"SHA256","checksumValue":digest(child)}],"licenseConcluded":"NOASSERTION","licenseDeclared":"NOASSERTION","copyrightText":"NOASSERTION"})
    return {"spdxVersion":"SPDX-2.3","dataLicense":"CC0-1.0","SPDXID":"SPDXRef-DOCUMENT","name":image+" OCI index inventory","documentNamespace":"https://spdx.org/spdxdocs/ci-"+str(uuid.uuid5(uuid.NAMESPACE_URL,image+"@"+root)),"creationInfo":{"created":datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),"creators":["Tool: sphr2k-ci"]},"packages":packages,"relationships":[{"spdxElementId":"SPDXRef-DOCUMENT","relationshipType":"DESCRIBES","relatedSpdxElement":p["SPDXID"]} for p in packages]}

def verify_statements(data, image, subject, expected_type, predicate_check=None):
    require(isinstance(data,list) and data, "no verified attestations")
    matches = []
    for item in data:
        statement = item["verificationResult"]["statement"]
        require(statement.get("predicateType")==expected_type, "wrong predicate type")
        require(any(s.get("name")==image and s.get("digest",{}).get("sha256")==digest(subject) for s in statement["subject"]), "wrong attestation subject")
        if predicate_check:
            predicate_check(statement["predicate"])
        matches.append(statement["predicate"])
    require(matches, "missing matching predicate")

def main():
    p=argparse.ArgumentParser()
    sub=p.add_subparsers(dest="cmd",required=True)
    t=sub.add_parser("test")
    for name in ("kind","platform","repo","commit","run","attempt","workflow"):
        t.add_argument(name)
    i=sub.add_parser("inventory")
    for name in ("kind","image","root","index"):
        i.add_argument(name)
    v=sub.add_parser("verify")
    for name in ("kind","platform","repo","commit","run","attempt","workflow","image","subject","type","json"):
        v.add_argument(name)
    v.add_argument("--index")
    a=p.parse_args()
    if a.cmd=="test":
        emit(predicate(a.kind,a.platform,a.repo,a.commit,a.run,a.attempt,a.workflow))
    elif a.cmd=="inventory":
        emit(inventory(load(a.index),a.kind,a.image,a.root))
    else:
        def check(value):
            if a.type=="https://in-toto.io/attestation/test-result/v0.1":
                require(value==predicate(a.kind,a.platform,a.repo,a.commit,a.run,a.attempt,a.workflow),"test qualification mismatch")
            elif a.type=="https://spdx.dev/Document/v2.3":
                require(value.get("spdxVersion")=="SPDX-2.3","unexpected SPDX version")
                if a.platform=="index":
                    expected=members(load(a.index),a.kind)
                    actual={pkg["name"]:"sha256:"+pkg["checksums"][0]["checksumValue"] for pkg in value["packages"]}
                    require(actual==expected and len(value["packages"])==len(expected),"index inventory mismatch")
            elif a.type=="https://sphr2k.github.io/ci/vulnerability-result/v1":
                require(value.get("result")=="PASSED" and value.get("threshold")=="high" and value.get("sbomSha256"),"vulnerability policy mismatch")
            elif a.type=="https://slsa.dev/provenance/v1":
                require(value.get("buildDefinition") and value.get("runDetails"),"invalid SLSA provenance")
        verify_statements(load(a.json),a.image,a.subject,a.type,check)
        print("Verified predicate policy",a.type,a.subject)

if __name__=="__main__":
    main()

