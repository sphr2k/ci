# Evidence contract

## Required for production Go OCI releases

| Evidence | Index digest | Each platform manifest digest |
| --- | --- | --- |
| Keyless Cosign signature | required | required |
| SLSA v1 build provenance (https://slsa.dev/provenance/v1) | required | required |
| Signed SPDX 2.3 (https://spdx.dev/Document/v2.3) | platform manifest inventory | Syft final image scan |
| in-toto test result (https://in-toto.io/attestation/test-result/v0.1) | complete qualification | platform-specific runtime test |
| Vulnerability evidence | policy summary | assessed final image |

GitHub Artifact Attestations should be stored in GitHub and pushed to GHCR. Verify registry-discoverable bundles, not merely a local JSON file. Cosign standalone signatures are separate from signed attestations. SBOMs must describe exact final images; do not silently scan only the default architecture. Index inventory records all child manifest digests, platforms and links to child evidence; it is not itself a full filesystem inventory. No fabricated materials or claims of binary reuse. Source provenance records source revision, trusted build workflow and run; if additional base/toolchain inputs are necessary and unavailable in GitHub-generated provenance, provide independently verified supplementary evidence rather than changing signed claims.

Test result uses standard in-toto v0.1 with result PASSED, configuration ResourceDescriptor containing source commit and workflow/test configuration, run URL, passedTests, warnedTests and failedTests. A source suite is a source test, not a runtime test. Qualification for an image binds exact image digest and the source commit actually built. Index qualification requires all expected child digests and each required test result. Runtime smoke runs the immutable platform image on an appropriate runner (native preferred, explicit emulation only if policy permits). No result may be inferred from mere job presence, skipped or soft-failed jobs. Test names are policy-defined; individual suite names must match actual execution. Reports may be preserved as workflow artifacts, but are not substitute for signed evidence.

## Verification and release

Independently enumerate the index and verify exactly the required platforms and subject digests. Verify Cosign identity and GitHub OIDC issuer; verify each GitHub attestation using gh attestation verify with source repo, commit/ref, signer workflow/revision, hosted-runner policy and exact predicate URI. Validate verified payloads (not unverified JSON): source and invocation, required tests, no warnings/failures, inventory consistency and SBOM/vulnerability policy. Select evidence for the current run and attempt using the invocation URI in the verified signing certificate. A reproducible digest can have evidence from earlier attempts. The required predicates and the SBOM-to-vulnerability comparison use only evidence signed for the current attempt. Check the SLSA payload against the verified source, caller workflow, signer and invocation claims. Reject missing, mismatched, conflicting or unsupported evidence for the current attempt. A run recovers only through "Re-run all jobs": a partial re-run would combine jobs from different attempts and fails at the source gate. Fail closed on registry/network errors, with bounded retries only. Promote immutable digest with crane only after complete verification; verify tag resolution afterwards. Document public vs private package access and downstream verification.

The reference workflow is not a production release contract implementation until all required gates pass. No stable tags until that acceptance is recorded.

OCI verification reads Sigstore v0.3 bundles once per immutable subject through registry referrer discovery. It checks the raw manifest and bundle-layer digests and verifies each required predicate with GitHub CLI against the same manifest and one fresh set of Sigstore trust roots. The finalizer checks GitHub's CLI archive provenance against the same digest-verified bytes it will upload as release assets.

## Kairos deployment approval v1

The Kairos build attests the exact published Bake candidate digest with GitHub build provenance. An owner-dispatched approval workflow verifies that provenance, then attaches a separate in-toto attestation to the same digest. The predicate type is `https://github.com/sphr2k/ci/blob/main/docs/evidence.md#kairos-deployment-approval-v1`. Its `channel` is `standalone`, `approvalRun` is the approving GitHub Actions run URL, and `sequence` is that workflow's run number. The workflow leaves candidate tags in place.

A consumer verifies both attestations against the expected caller repository, protected source ref, distinct reusable signer workflows and trusted signer revision. It uses the attestation's verified subject digest as the image reference. The public ISO workflow verifies the same evidence and builds the generic installer from that digest. The installer receives host configuration at boot. Acceptance for automatic host rollout and stable tag promotion remains tracked separately.

## Upstream contracts

- https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/increase-security-rating
- https://github.com/actions/attest
- https://github.com/in-toto/attestation/blob/main/spec/predicates/test-result.md
- https://slsa.dev/spec/v1.0/provenance
- https://ko.build/
- https://github.com/anchore/syft
- https://docs.sigstore.dev/


## Cross-run Go source checks

The coordinated Go workflow may reuse race and static-analysis checks from the
merged pull request only when GitHub attestation verification authenticates the
trusted reusable workflow and exact run attempt, and the proof's tested Git
tree, module directory, checker revision and GitHub-hosted runner image match
the protected-main inputs. The checker revision pins the workflow, toolchain
and locked tool inputs. Checks run without checkout Git metadata or event-specific
environment variables, so the squash commit identity cannot alter their inputs. Proof from an unavailable, foreign, mismatched or
untrusted run causes both source checks to execute again. Fork PRs and private
repositories use the normal checks until they have an equivalent supported
proof path. The online vulnerability check always executes on the current run.
This source proof is separate from OCI artifact and release provenance.

## Coordinated candidate preparation

Protected-main releases that verify OCI evidence in the finalizer can prepare
CLI and runtime candidates while the source checks run. The platform signatures
cover only the corresponding archive or runtime qualification, plus the
platform provenance, SBOM and vulnerability assessment.

The preparation workflow attests its qualification receipt only after the
exact archive or runtime smoke requirements pass. The receipt binds the index,
platform subjects, qualification mode, source revision, run and attempt.
Platform and index signing both require that authenticated receipt and the
current run's attested Go source proof. They can then complete independently.
The finalizer still verifies the full evidence and exact digests before
publication. Standalone builders run their checks and sign as before.

The coordinated finalizer defaults to publishing verified CLI archives on
GitHub Releases as well as OCI. Products whose consumers install from OCI can
opt in to `oci-only`. The finalizer still downloads and checks every CLI
archive and its evidence, but publishes only the immutable, attested
`release.json` on GitHub. Its `cliDistribution` field is `oci-only` and the
`archives` field is omitted. Legacy release records still verify unchanged;
a reserved release keeps its selected distribution on retry. A separate `oci-record`
opt-in publishes the same record as a single JSON layer in the signed
`ghcr.io/<owner>/<product>-release:<version>` artifact. Both product OCI tags
are checked before the record tag is established. The verifier resolves the
record tag once, checks the exact manifest and layer digests, and binds its
Cosign signature to the protected source and reviewed finalizer revision.
During dual publication, select the format from the attested GitHub copy.
Old records without an OCI signer marker do not query GHCR; GHCR may deny
access to a package that does not exist. Marked records require signed OCI
content matching the exact attested copy. Keep the GitHub asset
until consumers have migrated and the OCI release has passed live readback.

After migration, `registry-only-record` publishes no GitHub assets and removes
the draft reservation record from the published changelog. An immutable,
asset-free release requires a signed OCI record for the exact tag and protected
source. Historical records also require the GitHub release attestation. For
`ghcr-v1`, the verified finalizer provenance authenticates the record without
a managed attestation lookup. The release API, immutable tag and protected
ancestry checks still apply. No download error selects another release path.

When installer qualification is required for `ghcr-v1`, the local installer
workflow at the release source must attest the exact record bytes in GHCR.
The release invocation and attempt, version, commit, CLI digest and passing
result must all match. Conflicting results for that invocation fail closed.

Coordinated platform scans may restore an already prepared Grype database
from the repository's protected-main cache. The key includes the current
official archive checksum, pinned Grype version and runner platform. Only
protected main prepares the cache. A restore must match the current archive
identity and the recorded SHA-256 checksums of the hydrated database and its
metadata. Missing or invalid cache entries use the normal fresh database
download. The scanner still checks the database and applies the same
vulnerability threshold to the exact platform SBOM.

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
required gate. Optional source-check reuse must run the full checks on a miss.

These readers precede publisher activation. The historical workflow pins remain
the rollback path while consumers are upgraded.

The [continuous OCI release profile](continuous-release.md) uses the same OCI
release envelope and binds each component's original build evidence and current
release qualification to immutable subjects.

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
