# Coordinated CLI and runtime releases

An adopter runs the pinned `release-plan.yml`, `go-cli.yml`, `go-oci.yml`, and
`release-finalize.yml` at the same shared CI revision. Keep a single serialized
workflow concurrency group on protected `main` for every release event. Pull
requests use the plan workflow's Conventional Commit title check and have no
release publisher. Run the entire workflow when retrying, including planning.

When CLI and runtime share a Go module, use `go-product.yml` in place of the two
separate build calls. The wrapper runs one full source check and passes its
result to both builds through GitHub Actions job dependencies. The completion
value is bound to the run, attempt, source SHA and module directory. For a
release on protected main, both builders require an attestation from the pinned
`go-product.yml` workflow for that value. CLI and runtime retain their existing
artifact signer identities. Standalone builders run their own source checks.

The caller specifies Git pathspecs for shipped build inputs, including the
reusable workflow pin, production dependencies, build configuration, and
packaging. Exclude inputs used only by tests or documentation. Plan versions
from the exact first-parent merged history since the preceding product release.
A conventional feature or breaking change bumps a pre-1.0 minor. Other changes
to shipped inputs, including refactors, security and build changes, bump a patch.
Strict title checks protect newly merged changes and historical nonconventional
shipping commits are classified as patches. v1.0.0 requires an explicit manual
workflow approval input and shipped changes. Later breaking changes bump major.

Set GitHub's immutable releases setting before opting into the publisher and
protect the product tag namespace against updates/deletion. Restrict permission
to create product tags and GHCR release aliases to trusted release writers. The
protected-main job uses `GITHUB_TOKEN` to create the Git tag by SHA, with neither
a separate tag-triggered workflow nor execution of artifact code in that job.

Coordinated CLI publishing builds a local OCI layout and copies it to GHCR by
digest without staging aliases. A coordinated runtime builder must publish by
digest with `org.opencontainers.image.version` and `org.opencontainers.image.revision`
on the index and platform image configs. Production CLI and runtime executables
must expose `--build-info` as JSON with `name`, `version`, and `sourceRevision`.
The CLI archive and OCI platform layer have the same bytes. The `image` and
`digest` outputs are supplied after builder verification. Coordinated callers can
set `verify-in-finalizer: true` and pass the explicitly named candidate outputs
directly to `release-finalize.yml` at the same pin. Candidate outputs are bound
to completed platform and index evidence and require the finalizer's verification
before reservation or publication. Standalone builders always verify before
making their verified outputs available or promoting an alias.

Set `reuse-source-checks: false` on `go-product.yml` to run race and static
analysis afresh. The online vulnerability check always runs.

Go source checks run the race suite and static analysis on separate runners.
GitHub caches reuse downloaded modules and Go compilation outputs. The race
suite executes on every run. CLI archive creation and native smoke can run
while source checks are in progress. OCI publication waits for both.

Finalization verifies the two OCI families and their original invocation.
Readback runs independent artifact families and OCI subjects concurrently with
separate work directories and Sigstore TUF caches. Every verifier must pass
before the finalizer can reserve or publish a release.
It recovers the native archives by immutable OCI digest. The GitHub draft
reserves version, commit, evidence invocation and artifact digests before Git
or registry version tags are created. Retry uses this same reservation and
uploads only missing assets. A mismatched Git ref, registry alias, or upload
fails closed. Latest aliases are not created. Unpublished blobs from runs that
never reached a reservation can follow the repository's normal untagged-artifact
retention; never clean up a reserved digest or a digest referenced by a release.

Consumers wait for the **published immutable GitHub release**, verify its GitHub
release attestation and `release.json` asset, and independently compare the Git
ref, release source, both OCI index digests, relevant platform digest and trusted
OCI evidence. Registry version tags may exist before the release is complete.
`release.json` schema version 1 records the product version, source ref and SHA,
previous version, breaking-change indicator, verification run ID and attempt,
archives with SHA-256 digests, and the repository, index digest, media type,
platform digests and pinned signer for each artifact family. Treat its signer
fields as claims to compare against trusted policy.

If a reserved release fails, rerun all jobs from protected `main`. The planner
selects the unfinished draft before allocating anything else. If main has moved
to a different shared CI pin, rerun the original workflow from the draft's
evidence invocation using its original pin. Resolve tag or asset conflicts with
a reviewed recovery. A completed release remains the source of truth when
notification fails, so a consumer's periodic reconciliation can catch up.

At a reviewed shared CI revision, consumers can invoke
`python3 scripts/release/verify.py --repository OWNER/REPO --version vX.Y.Z
--binary PRODUCT --signer-revision SHA` with the locked tools. Repeat
`--signer-revision` for explicitly trusted historical workflow revisions.
Standard output contains only the verified release record. Consumers use
their own compatibility policy and rollout checks after verification.

Consumers can require an installer result from a specific protected source
workflow with `--installer-workflow OWNER/REPO/.github/workflows/NAME.yml`.
The matching in-toto attestation uses the immutable `release.json` asset as
its subject and records the passed installation, version, source commit and
CLI digest. An unavailable or mismatched attestation blocks qualification.

## Dev builds

A dev build is a signed prerelease without a release. The adopter dispatches its
own workflow on protected `main` and calls `go-product.yml` with
`verify-in-finalizer: false` and a version `vX.Y.Z-dev.<sha7>`: the last product
release plus the first seven hex digits of the source commit. The builders
publish and sign CLI and runtime by digest with the same signer identities as a
release, and verify them. There is no plan, finalizer, GitHub release, release
record or promotion. The adopter's workflow tags both digests with the dev
version, so a consumer can pin it like a release and verify the same signature.
`promote-cli.sh` and the release planner accept only release versions.
