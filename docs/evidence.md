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

Independently enumerate the index and verify exactly the required platforms and subject digests. Verify Cosign identity and GitHub OIDC issuer; verify each GitHub attestation using gh attestation verify with source repo, commit/ref, signer workflow/revision, hosted-runner policy and exact predicate URI. Validate verified payloads (not unverified JSON): source and invocation, required tests, no warnings/failures, inventory consistency and SBOM/vulnerability policy. Select evidence for the current run and attempt using the invocation URI in the verified signing certificate. A reproducible digest can have evidence from earlier attempts. The required predicates and the SBOM-to-vulnerability comparison use only evidence signed for the current attempt. Check the SLSA payload against the verified source, caller workflow, signer and invocation claims. Reject missing, mismatched, conflicting or unsupported evidence for the current attempt. Fail closed on registry/network errors, with bounded retries only. Promote immutable digest with crane only after complete verification; verify tag resolution afterwards. Document public vs private package access and downstream verification.

The reference workflow is not a production release contract implementation until all required gates pass. No stable tags until that acceptance is recorded.

OCI verification reads Sigstore v0.3 bundles once per immutable subject through registry referrer discovery. It checks the raw manifest and bundle-layer digests and verifies each required predicate with GitHub CLI against the same manifest and one fresh set of Sigstore trust roots. The finalizer checks GitHub's CLI archive provenance against the same digest-verified bytes it will upload as release assets.

## Sigstore instance fallback

Signing uses public Sigstore (Fulcio, Rekor) first. Public Rekor can fail for hours, so after three failed attempts the last attempt signs with GitHub's Sigstore instance: Fulcio at `fulcio.githubapp.com` and an RFC 3161 timestamp authority at `timestamp.githubapp.com`, without a transparency log. GitHub attestations use the `private-signing: true` input of the pinned `actions/attest` (undocumented; the runner warns about an unexpected input). Cosign signatures use `scripts/cosign-keyless.sh` with `scripts/sigstore/github-signing-config.json` and GitHub's trusted root from `gh attestation trusted-root`; it emits a workflow warning when it falls back.

Verification accepts either instance with the same identity policy. `gh attestation verify` selects the policy from the certificate issuer: public bundles need a Rekor entry, GitHub bundles need a signed timestamp from GitHub's timestamp authority. `scripts/cosign-keyless.sh verify` tries public Sigstore first and then GitHub's trusted root with `--use-signed-timestamps --insecure-ignore-tlog=true --insecure-ignore-sct=true`; GitHub's trusted root has no transparency or CT log. Evidence signed by GitHub's instance has no public log entry. Nobody outside GitHub can monitor it or prove when it existed independently of GitHub's timestamp authority.

Kairos release and approval attestations stay public-only: Kairos hosts verify them with `cosign verify-attestation` and the public trusted root. Other verifiers that call Cosign directly need GitHub's trusted root before they accept fallback signatures.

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
the draft reservation record from the published changelog. GitHub still
attests the repository, tag and Git source; the absence of asset subjects in
that verified attestation requires the signed OCI record. No download error
can select the OCI or historical release path.

Coordinated platform scans may restore an already prepared Grype database
from the repository's protected-main cache. The key includes the current
official archive checksum, pinned Grype version and runner platform. Only
protected main prepares the cache. A restore must match the current archive
identity and the recorded SHA-256 checksums of the hydrated database and its
metadata. Missing or invalid cache entries use the normal fresh database
download. The scanner still checks the database and applies the same
vulnerability threshold to the exact platform SBOM.
