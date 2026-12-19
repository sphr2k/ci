# Evidence contract

The [continuous OCI release profile](continuous-release.md) uses the same OCI
release envelope and binds each component's original build evidence and current
release qualification to immutable subjects.

## Required for production Go OCI releases

| Evidence | Index digest | Each platform manifest digest |
| --- | --- | --- |
| SLSA v1 build provenance (https://slsa.dev/provenance/v1) | required | required |
| Signed SPDX 2.3 (https://spdx.dev/Document/v2.3) | platform manifest inventory | Syft final image scan |
| in-toto test result (https://in-toto.io/attestation/test-result/v0.1) | complete qualification | platform-specific runtime test |

The `ghcr-v1` profile authenticates each digest with signed attestations.
Use the locked `@actions/attest` 3.2.0 toolkit, ORAS 1.4.0 and GitHub CLI
2.106.1. Publish with GitHub Sigstore and `skipWrite: true`. Fetch the actual
registry bundles before accepting a subject. SBOMs must describe exact final images; do not silently scan only the default architecture. Index inventory records all child manifest digests, platforms and links to child evidence; it is not itself a full filesystem inventory. No fabricated materials or claims of binary reuse. Source provenance records source revision, trusted build workflow and run; if additional base/toolchain inputs are necessary and unavailable in GitHub-generated provenance, provide independently verified supplementary evidence rather than changing signed claims.

Test result uses standard in-toto v0.1 with result PASSED, configuration ResourceDescriptor containing source commit and workflow/test configuration, run URL, passedTests, warnedTests and failedTests. A source suite is a source test, not a runtime test. Qualification for an image binds exact image digest and the source commit actually built. Index qualification requires all expected child digests and each required test result. Runtime smoke runs the immutable platform image on an appropriate runner (native preferred, explicit emulation only if policy permits). No result may be inferred from mere job presence, skipped or soft-failed jobs. Test names are policy-defined; individual suite names must match actual execution. Reports may be preserved as workflow artifacts, but are not substitute for signed evidence.

## Verification and release

Independently enumerate the index and verify exactly the required platforms and subject digests. Verify the GitHub OIDC issuer and workflow identity; verify each GitHub attestation using gh attestation verify with source repo, commit/ref, signer workflow/revision, hosted-runner policy and exact predicate URI. Validate verified payloads (not unverified JSON): source and invocation, required tests, no warnings/failures, inventory consistency and SBOM policy. Select evidence for the current run and attempt using the invocation URI in the verified signing certificate. A reproducible digest can have evidence from earlier attempts. The required predicates use only evidence signed for the current attempt. Check the SLSA payload against the verified source, caller workflow, signer and invocation claims. Reject missing, mismatched, conflicting or unsupported evidence for the current attempt. Before reservation, use "Re-run all jobs" to keep source and build evidence on one attempt. Installer recovery after publication follows the separate policy below. Fail closed on registry/network errors, with bounded retries only. Promote immutable digest with crane only after complete verification; verify tag resolution afterwards. Document public vs private package access and downstream verification.

The reference workflow is not a production release contract implementation until all required gates pass. No stable tags until that acceptance is recorded.

OCI verification reads Sigstore v0.3 bundles once per immutable subject through registry referrer discovery. It checks the raw manifest and bundle-layer digests and verifies each required predicate with GitHub CLI against the same manifest and one fresh set of Sigstore trust roots. The finalizer checks CLI archive provenance against the digest-verified bytes retrieved from OCI.

## Kairos deployment approval v1

`platform-kairos-release.yml` builds the platform-owned generic or Raspberry Pi
candidate with a fixed target, image name and platform list. On protected main
it signs and independently reads back provenance for the exact published digest.
It returns a digest only after verification. This provenance is not deployment
approval, a boot test, an SBOM, or evidence that a consumer has verified it.

The Kairos build attests the exact published Bake candidate digest with GitHub build provenance. An owner-dispatched approval workflow verifies that provenance, then attaches a separate in-toto attestation to the same digest. The predicate type is `https://github.com/sphr2k/ci/blob/main/docs/evidence.md#kairos-deployment-approval-v1`. Its `channel` is `standalone`, `approvalRun` is the approving GitHub Actions run URL, and `sequence` is that workflow's run number. The workflow leaves candidate tags in place.

A consumer verifies both attestations against the expected caller repository, protected source ref, distinct reusable signer workflows and trusted signer revision. It uses the attestation's verified subject digest as the image reference. The public ISO workflow verifies the same evidence and builds the generic installer from that digest. The installer receives host configuration at boot. Acceptance for automatic host rollout and stable tag promotion remains tracked separately.

## Upstream contracts

- https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/increase-security-rating
- https://github.com/actions/toolkit/tree/main/packages/attest
- https://github.com/in-toto/attestation/blob/main/spec/predicates/test-result.md
- https://slsa.dev/spec/v1.0/provenance
- https://ko.build/
- https://github.com/anchore/syft
- https://docs.sigstore.dev/


## Go source checks

Race tests and static analysis execute on each run.
The isolated protected-main release job signs the run, attempt, source SHA and
module directory as `go-source-check.txt` only after all three pass. Builders
verify that exact file through GHCR before signing artifacts. PRs never publish
source proofs or gain package write permission for cross-run reuse.
This source proof is separate from OCI artifact and release provenance.

## Coordinated candidate preparation

Protected-main releases that verify OCI evidence in the finalizer can prepare
CLI and runtime candidates while the source checks run. The platform attestations
cover only the corresponding archive or runtime qualification, plus the
platform provenance and SBOM.

The preparation workflow attests its qualification receipt only after the
exact archive or runtime smoke requirements pass. The receipt binds the index,
platform subjects, qualification mode, source revision, run and attempt.
Platform and index signing both require that authenticated receipt and the
current run's attested Go source proof. They can then complete independently.
The finalizer still verifies the full evidence and exact digests before
publication. Standalone builders run their checks and sign as before.

Historical pins can publish GitHub assets and dual-publish a Cosign-signed
OCI record. Preserve the original verification requirements for those records.
Finish any outstanding drafts with their original pins before switching.

The current coordinated finalizer requires `oci-only`, `oci-record` and
`registry-only-record` together. It verifies every archive, signs the staged
record before draft creation and checks the original invocation on recovery.
It verifies both product tags before promoting the single-layer record at
`ghcr.io/<owner>/<product>-release:<version>`. It publishes no assets and removes
the draft reservation record from the published changelog. An immutable,
asset-free release requires a signed OCI record for the exact tag and protected
source. Historical records also require the GitHub release attestation. For
`ghcr-v1`, the verified finalizer provenance authenticates the record without
a managed attestation lookup. The release API, immutable tag and protected
ancestry checks still apply. No download error selects another release path.

When installer qualification is required for `ghcr-v1`, the local installer
workflow must attest the exact record bytes in GHCR. The signed predicate
identifies the original publication run and attempt, version, source, CLI
digest and passing result. It also names the qualification revision and
invocation URI, which must match the verified certificate. A retry can use
another attempt or run. A later source must descend from the release on
protected main and have the identical installer workflow blob. Conflicting
results fail closed. Never change the release record to retry installation.

Vulnerability assessment belongs to operations outside CI. No source, build, qualification or promotion job runs a vulnerability scanner. Retain the signed inventories for periodic assessment by immutable digest.

## Registry reader migration

The release verifier recognizes `evidence.transport = ghcr-v1` on a coordinated
record. A new-format record must authenticate its own raw manifest through SLSA
v1 provenance from the pinned finalizer on protected main, bound to the exact
source and recorded run attempt. The format is a dispatch hint until verification
succeeds. Unknown formats fail closed. Existing records without that field use
the historical Cosign and archive policy. A verification failure never selects
the other path.

For file evidence the discovery tag is `file-<lowercase SHA-256 of file bytes>`
in `ghcr.io/<caller>-evidence`. Resolve it once, check the raw manifest digest,
require a single layer for those bytes and discover Sigstore referrers by manifest
digest. Verify the signed statement against the local file itself. A tag or
unsigned manifest cannot authorize content. Retain subjects and their referrers
together for the lifetime of the consuming release. A missing bundle blocks a
required gate.

These readers precede publisher activation. The historical workflow pins remain
the rollback path while consumers are upgraded.

### Access, rotation and recovery

For public packages use anonymous ORAS discovery and local `gh attestation verify
--bundle`. Trust-root refresh is separate from managed attestation lookup.
For restricted packages authenticate ORAS with read access to each artifact,
record and evidence package. Check package visibility independently of repository
visibility. Do not expose private packages to fix an access failure.

Refresh roots through GitHub CLI before verification. Test both a historical
Rekor fixture and a timestamped GitHub fixture with `scripts/check-trust.py`
before rotating tool pins. Reject missing or corrupted proofs under either
policy. If refresh, signing or discovery fails, stop promotion and restore
access or service first. Rerun all jobs for a fresh attempt before reservation.
After reservation verify the original signed stage. Never mix invocations or
overwrite a version tag. Roll publishers back as a set while retaining readers
for already published formats.

### Registry-native Kairos publication

The Kairos release and approval workflows use the locked `@actions/attest`
3.2.0 toolkit with `sigstore: github`, an empty storage token and
`skipWrite: true`. The signing job checks out only its own pinned revision.
ORAS attaches a v0.3 Sigstore bundle to the immutable subject. GitHub CLI
authenticates registry readback for the exact workflow, source and attempt.
Timestamp or readback failure stops the job. There is no public-log fallback.
GitHub TSA avoids publishing private metadata to Rekor and gives up the
independent public log. Keep the GHCR subject and its referrers together.

Rotate the build, approval and media workflows as a set. Authorize the new
revision in consumers before any new approval. Retain the previous pins for
already approved images. Rolling back the caller pins does not authorize an
image or lower the locally recorded approval sequence.

## Platform Kairos approval v1

The predicate type is `https://github.com/sphr2k/ci/blob/main/docs/evidence.md#platform-kairos-approval-v1`.
Only a first-attempt owner dispatch on protected platform main may approve a
candidate. The immutable subject must match both the build and approval.
Verify their distinct pinned reusable workflows independently. Match the
approval's string fields `source`, `run` and `attempt` against build provenance,
`variant` against the selected image, and `approvalRun` against the signing
run URL. Require channel `k3s` and an integer `sequence` greater than the last
accepted approval for the host. Sequence is the caller workflow run number.
A new approval needs a fresh dispatch. Host maintenance and recovery gates
remain local. An approval does not initiate a reboot.
