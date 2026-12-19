# Architecture

## Goals and boundaries

GitHub-hosted Actions and GHCR are the initial execution and artifact platform. The shared core owns immutable artifact identities, evidence generation, verification and release policy. Language adapters own compilation, native tests, lint, dependency analysis and package-specific build inputs. Go uses mise locally, native Go, gotestsum, golangci-lint and ko. TypeScript is a later adapter; no Node implementation is implied.

The locked `@actions/attest` toolkit generates signed evidence with GitHub
OIDC. ORAS publishes and discovers GHCR referrers. GitHub CLI verifies the
bundles before local policy evaluates the claims. Syft generates SPDX 2.3
inventories. GoReleaser packages CLI archives.
See [ADR-002](adr/002-evidence.md) and [ADR-004](adr/004-cli-oci.md).

## Workflow API

Versioned reusable workflows called at immutable commit SHA. Go OCI v1 contract: one module in the caller root or the selected relative directory, pure Go static executable, explicit package path relative to the module (default ./cmd/app), Linux amd64/arm64, pinned runtime base, executable accepts --version and exits zero. Future typed inputs may extend test suites; arbitrary shell commands are not signing-policy inputs. The optional Dockerfile backend supports colocated executables on both platforms. It uses the same native smoke, evidence and independent verification chain as the ko backend. Image path is derived from caller repository, not arbitrary supplied registry. For standalone candidates, an optional validated single-segment image name selects a package beneath that repository; coordinated releases retain their existing root image contract. Caller owns repo branch protection, publication authorization and package access. No secrets passed to untrusted PRs; no pull_request_target execution of PR code.

Source checks -> candidate push -> immutable index/child resolution -> per-platform runtime tests -> evidence generation -> independent verification -> stable aliases. Build once; no rebuild on promotion. Candidate tags include run ID and attempt. All downstream steps consume verified digests, never mutable tags. Production evidence jobs do not execute caller code or source config. Separate permissions for read-only checks, package writing, attesting/signing and promotion. Hosted runners only. Candidate failures never create stable tags. Serialize promotion; version tags immutable, latest moves only after verified qualification and freshness check. Existing stable tags must not be overwritten. Required jobs may not be skipped, soft-failed or canceled. No claim of reproducible build merely from provenance.

Continuous services and versioned products share the [OCI release record](continuous-release.md). The continuous profile separates original build evidence from current release qualification and publishes a verified component inventory behind one digest.

## Toolchain

Pin Actions to reviewed commit SHAs and tools to exact versions/verified checksums with mise lockfiles for supported platforms; Renovate maintains pins. Production reusable workflow must not trust caller-controlled installer hooks in privileged jobs. Reference may use exact-version upstream installers while lock coverage is being implemented. Base image must be pinned by digest in supported release. Local checks and CI should share semantics. Caches are optimization, never evidence.

## Scaffolding and evolution

Copier template selected by language, with immutable template revision and explicit workflow SHA, minimal caller YAML and local mise tasks. Generated projects own module and application code. Central changes arrive through reviewed workflow-ref updates rather than copying the CI implementation. No template execution hooks or secrets. Validate scaffold output and update behavior in CI. If independently versioned language templates later diverge, split template repositories rather than building a custom generator.

## Trust and release

See [evidence contract](evidence.md). Treat source, input parameters, artifacts and attestations as potentially attacker-controlled until validated. Verify GitHub source repository, commit, protected publication ref, signer repo/workflow and reviewed signer revision, hosted runner and issuer. Scope credentials and avoid arbitrary shell injection. GitHub documents reusable workflows as a route to SLSA Build L3; evaluate isolation and provenance completeness before claiming L3. Public Sigstore transparency metadata is public. Private repos require a separately reviewed supported attestation strategy.

After a release is published, callers may run `release-announce.yml` with the published version. It comments `Released in vX.Y.Z` on every pull request merged in the range since the previous published release and one comment per release on each same-repository issue those pull requests close or reference (`Refs #N`). It uses no labels or milestones, because issue closure remains the acceptance signal. Comments carry a hidden version marker, so reruns do not duplicate them. The job is informational and runs with `continue-on-error`. It needs only `issues: write` and `pull-requests: write` and never touches release state.

Reference implementation is experimental. Stable promotion and full contract conformance are gated by issues and end-to-end positive/negative acceptance, not by existence of YAML.


## Native CLI profile

See [CLI distribution](cli.md) and [ADR-004](adr/004-cli-oci.md). Go CLI uses GoReleaser, ORAS and shared evidence policy; combined canonical packaging remains separately gated.

## Dockerfile OCI candidates

Call `.github/workflows/docker-oci.yml` at a reviewed commit with a Bake
target for linux/amd64 and linux/arm64. The caller owns the Dockerfile and
Bake definition. Pull requests build and smoke-test both entrypoints with a
read-only repository token. A separate public main-branch job publishes the
tested OCI archive to GHCR under a run-specific candidate tag and checks the
registry digest. BuildKit provenance accompanies the index. This candidate
workflow does not grant production promotion or implement the Go release
evidence contract.

The Kairos release uses the same Bake archive contract with its native amd64
target and the Incus CLI smoke test. The `kairos-release.yml` workflow adds
build provenance to the published digest. After owner approval via
`kairos-approve.yml`, the public `incus-ops` caller can run `kairos-iso.yml`
against the same digest to produce a generic USB installer. The operator
provides deployment-specific cloud-config at installation.
See the [Kairos approval contract](evidence.md#kairos-deployment-approval-v1).

For images that need real amd64 and arm64 hosts or a service-specific smoke
test, `docker-oci-native.yml` runs the caller's build and smoke scripts in
read-only jobs on native runners. The protected-main publisher consumes the
tested OCI archives, compares registry child digests and assembles the commit
tag from those digests. The publisher does not execute the caller's scripts.

## OpenTofu provider artifacts

`tofu-provider.yml` takes a Go module directory, package target, provider name
and exact version. It runs the Go source checks, then creates
provider ZIPs for macOS arm64, Linux amd64 and Linux arm64 in an OpenTofu OCI
index. PR runs produce a workflow artifact with a read-only token. The
protected-main publisher downloads the archive without checking out caller
source and checks the candidate digest against the downloaded OCI layout.
It signs the provider index with GitHub TSA and reads its GHCR provenance
back for the exact source, workflow and attempt before assigning the version tag.
Existing version tags must resolve to the same digest. The caller owns package
visibility and consumers pin their provider version and lock-file checksums.

### On-demand Kairos installation media

`kairos-iso.yml` retains its existing default ISO/amd64 interface and artifact
name. Its `format` (`iso` or `qcow2`), `architecture` (`amd64` or `arm64`) and
`disk-size-mb` (12000–200000, default 16000) inputs select one artifact per call.
Consumers can call it in a matrix to declare their desired combinations.
Both architectures use native hosted runners. Provenance and standalone approval
are verified before building; no cloud credentials or node configuration enter
the media. Regular OCI update-image releases remain separate.

`scripts/kairos-media.sh IMAGE@DIGEST FORMAT ARCH SIZE_MB NEW_OUTPUT_DIR` is the
same builder for local experiments. Local callers must verify release evidence
separately. Linux Docker with privileged loop-device access is needed for QCOW2;
the host needs qemu-img, jq and OpenSSL (plus xorriso for ISO). QCOW2 uses UEFI
and pre-populates active/passive state (`disk.boot_active=true`), retaining
recovery and upgrade headroom. It emits `artifact.json`, `OCI_IMAGE` and
`SHA256SUMS` alongside the disk. Failed output directories must not be reused.
Artifacts expire after seven days; OCI upload/import belongs to the consumer.
A successful media build is not a cloud-boot claim or an additional consumer
image promotion gate. Disk size must accommodate the selected image and slots;
AuroraBoot can reject insufficient space even within the input bounds.

See [stack delivery](stack-cd.md) for the reusable [tofu-stack](../.github/workflows/tofu-stack.yml) OpenTofu execution contract and PR/dispatch approval boundary.

### Platform host installation media

The on-demand platform-kairos-media workflow accepts only the protected
platform caller. It verifies the source commit, run, attempt and pinned
Kairos producer through registry provenance before running AuroraBoot.
Generic amd64 yields a BIOS/UEFI ISO. The Pi 4 variant yields an arm64 RAW
disk with firmware and U-Boot. Both include OCI_IMAGE and SHA256SUMS in the
artifact. No host configuration is supplied. The independent Incus release
and approval checks remain in kairos-iso.
