"""Verify the release that a stack pins.

`stacks/<stack>/release-pin.json` names the release record as IMAGE-release:CHANNEL@DIGEST. Repository and channel
follow from it. Without `components` in stack.json, the stack rolls out the component with its own name.
"""
import json
from pathlib import Path
import re

import continuous
import finalize
from finalize import require
import image_build
import oci_record
import package_build
import qualify
import registry_verify
import worker_policy

PIN = re.compile(r"ghcr\.io/([a-z0-9][a-z0-9-]*/[a-z0-9][a-z0-9_.-]*)-release:([a-z0-9][a-z0-9-]*)@(sha256:[0-9a-f]{64})")
# Oldest revision of this repository that may have built and qualified a deployed release. Newer ones on its
# protected main are accepted too. The deployment repository raises it when an older one has a security-relevant defect.
MINIMUM = "delivery/ci-minimum-revision"


def unique(pairs):
    require(len(pairs) == len(dict(pairs)), "duplicate key in the release pin")
    return dict(pairs)


def parse(data):
    """Return repository, channel and digest of a pin."""
    require(len(data) <= 4096, "invalid release pin")
    pin = json.loads(data, object_pairs_hook=unique)
    require(isinstance(pin, dict) and set(pin) == {"artifact"} and isinstance(pin["artifact"], str), "invalid release pin")
    match = PIN.fullmatch(pin["artifact"])
    require(match, "invalid release pin")
    return match.groups()


def config(root, stack):
    """Return what stack.json says. A stack without differences has none."""
    file = root / "stacks" / stack / "stack.json"
    return json.loads(file.read_text()) if file.is_file() else {}


def pinned(root):
    """Return repository and channel of every stack that rolls out a release."""
    return {file.parent.name: parse(file.read_bytes())[:2] for file in sorted(root.glob("stacks/*/release-pin.json"))}


def components(root, stack):
    """Return the components a stack declares. With a portal configuration they are listed there instead."""
    settings = config(root, stack)
    return set(settings.get("components", [] if "portalConfig" in settings else [stack]))


def configured(portal):
    """Return the managed servers, standalone Workers and images that a portal.yaml declares."""
    found = set(re.findall(r"^  - id: ([a-z0-9-]+)\n(?:(?!  - id: ).*\n)*?    deployment: managed", portal, re.M))
    if "\nworkers:\n" in portal:
        found |= set(re.findall(r"^  - id: ([a-z0-9-]+)\n", portal.split("\nworkers:\n", 1)[1], re.M))
    return found | set(re.findall(r"^      containerImage: ([a-z0-9-]+)$", portal, re.M))


def check_portal(root, stack, artifacts):
    """A portal has to declare exactly the components that no other stack rolls out from the same release."""
    declared = configured((root / "stacks" / stack / config(root, stack)["portalConfig"]).read_text())
    pins = pinned(root)
    elsewhere = {component for name, pin in pins.items() if name != stack and pin == pins[stack]
                 for component in components(root, name)}
    require(declared <= artifacts, f"the release lacks {', '.join(sorted(declared - artifacts))}")
    unknown = artifacts - declared - elsewhere
    require(not unknown, f"portal.yaml does not declare {', '.join(sorted(unknown))}. Add them to this pull request")


def policy(repo, channel, declared, shared, record, minimum):
    """Build the rules for one release. Its record only claims which revisions of sphr2k/ci made it.

    Accept a claimed revision if it is on protected main of sphr2k/ci and not older than `minimum`. The
    signatures are checked against exactly these revisions afterwards.
    """
    accepted = set()

    def trusted(signer, *workflows):
        revision = signer["revision"]
        require(signer["workflow"] in workflows and continuous.matches(finalize.REVISION, revision), "unexpected signer")
        if revision not in accepted:
            finalize.require_main_ancestor("sphr2k/ci", revision)
            require(revision == minimum or continuous.is_ancestor("sphr2k/ci", minimum, revision),
                    "the release was made by a too old revision of sphr2k/ci")
            accepted.add(revision)
        return revision

    artifacts = record["artifacts"]
    require(isinstance(artifacts, dict) and artifacts, "empty release")
    require(declared <= set(artifacts), "the release lacks components of the stack")
    require(shared or declared == set(artifacts), "the release carries components that no stack rolls out")
    # Data builds have a channel of their own.
    kind = worker_policy.ARTIFACT_TYPE if channel == "main" else worker_policy.DATA_TYPE
    rules = {"qualifiers": {qualify.WORKFLOW: [trusted(record["qualification"], qualify.WORKFLOW)]}, "components": {}}
    for name, artifact in sorted(artifacts.items()):
        signer = artifact["build"]["signer"]
        revision = trusted(signer, image_build.WORKFLOW, package_build.WORKFLOW)
        images = [name] if signer["workflow"] == image_build.WORKFLOW else []
        rules["components"] |= worker_policy.derive(repo, [] if images else [name], images, revision,
                                                    artifact_type=kind)["components"]
    return rules


def references(root, stack):
    """Verify the pinned release of a stack. Return its components, pinned by digest."""
    repo, channel, digest = parse((root / "stacks" / stack / "release-pin.json").read_bytes())
    pins = pinned(root)
    shared = "portalConfig" in config(root, stack) or list(pins.values()).count((repo, channel)) > 1
    claimed = continuous.read_record(oci_record.payload(oci_record.repository(repo), digest))
    if "portalConfig" in config(root, stack):
        check_portal(root, stack, set(claimed["artifacts"]))
    rules = policy(repo, channel, components(root, stack), shared, claimed, (root / MINIMUM).read_text().strip())
    with registry_verify.pinned_trusted_root():
        record = continuous.verified_record(repo, digest, rules)
    finalize.require_main_ancestor(repo, record["sourceRevision"])
    return {name: f"{spec['repository']}@{spec['digest']}" for name, spec in record["artifacts"].items()}
