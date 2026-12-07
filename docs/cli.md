# Native Go CLI and OCI distribution

Design and experimental implementation. See [Epic #11](https://github.com/sphr2k/ci/issues/11). The exact consumer contract is owned by [mise-oci](https://github.com/sphr2k/mise-oci/blob/main/lib/contract.lua), not reinvented here.

## Artifact contract

Each target (linux/amd64, linux/arm64, darwin/amd64, darwin/arm64) has one GoReleaser-built, gzip-compressed tar archive with one executable regular root entry named exactly as the CLI. No additional README/LICENSE, directory or link entries; archive <=128 MiB; executable <=256 MiB. GitHub release assets use exactly those bytes plus checksums.txt. GoReleaser snapshot runs once without publishing; native hosted runners execute the archived binary with --version. The executable's version reporting is owned by its project; snapshot names omit the version. A project can derive its displayed version from committed VCS metadata; do not imply GoReleaser's snapshot version is the release version.

ORAS creates one OCI image manifest per platform with artifactType application/vnd.mise.tool.v1, one application/gzip layer, and a plain .tar.gz title. The index is an OCI image index with exactly four distinct platform manifests. Publish to ghcr.io/OWNER/REPOSITORY-cli; use candidate-<run>-<attempt> tags and immutable digests throughout. ORAS 1.4 platform/index functions are experimental, pinned and contract-tested. The plugin verifies the signed root and selected child/archive bytes; the publishing pipeline additionally verifies child signatures, attestations and qualification.

## Evidence and promotion

Follow [shared evidence](evidence.md). Source tests are mandatory; smoke runs natively on each platform using the uploaded archive. The publish job has no caller checkout or execution. It validates the complete archive set/checksums and readback of index and child layer metadata. Evidence jobs use the central workflow revision; registry manifests and archive bytes are immutable subjects. Syft scans each archive, Grype gates high or critical findings, actions/attest signs SPDX, SLSA and in-toto test results, Cosign signs index and children. Separate archive file attestations bind exact release bytes. The SPDX index is an inventory of children, not a filesystem scan.

Verification must fetch registry bundles, pin source repository/commit/ref and actual reusable workflow revision, verify standalone signatures and enforce predicates; never publish stable aliases from PRs. Experimental promotion is opt-in and only for a protected stable vMAJOR.MINOR.PATCH tag pointing to a commit on main. Release staging and OCI tagging are not atomic across services; fail closed on conflicts and recover partial publication with the same archive/digest, never overwrite a published asset or mismatching version. No latest OCI tag. A partially successful release must be investigated before retrying with rebuilt bytes.

## Combined CLI and runtime image

A standalone CLI and standalone ko profile may compile independently. They do NOT provide a shared-binary guarantee. A combined adapter must compile once per platform and package the same canonical Linux bytes into both archive and runtime image with an appropriate standard prebuilt-binary packager (BuildKit or crane), record the binary SHA256 as material, and verify extraction from both outputs. Tracked in #16; no combined profile advertised until acceptance.

## Consumer installation

After verified publication and confirmed public GHCR visibility, install using the existing mise-oci plugin with repository ghcr.io/OWNER/REPOSITORY-cli, binary CLI_NAME, tag_prefix v, issuer https://token.actions.githubusercontent.com and the exact verified certificate subject from the reviewed CI revision. Pin the optional index digest for additional immutability. Do not copy a guessed subject or disable verification. See the plugin README for syntax. Compatibility must be proven with the real installer in #17.



The native smoke and publication jobs download the exact archive artifact
identified by the build job. Retrying a consumer reuses that ID when the
producer was already successful. The `darwin-pr-smoke` workflow input defaults
to true. Consumers can disable the two Darwin smoke jobs for pull requests.
Release events still test the archives on all four native platforms.


A coordinated product can set `native-cli-smoke: false` on both its build
and finalizer calls. The archive gate still validates all four outputs.
The release record declares the archive qualification and verification
requires that same qualification in every signed CLI test result. Runtime
image smoke and installer qualification have their own gates.
