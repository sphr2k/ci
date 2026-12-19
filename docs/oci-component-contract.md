# Composing OCI components in a continuous release

Status: proposed. The common release envelope and Worker package path already exist. Native Docker images with a policy-defined platform and test set still need to be connected to the shared qualifier. See [#156](https://github.com/sphr2k/ci/issues/156).

## Producer and component types

The application repository runs pinned reusable workflows from `sphr2k/ci`. It owns source, build inputs, tests and component policy. Build workflows publish independently to GHCR. Qualification takes their published candidates as inputs.

| Build workflow | Published OCI component | Evidence scope |
| --- | --- | --- |
| [Package builder](../.github/workflows/build-oci-packages.yml) | OCI package with a policy-pinned artifact type, published using ORAS | Package manifest and its existing build, inventory and assessment evidence |
| [Docker Bake](../.github/workflows/docker-oci.yml) | Native OCI image manifest or index | Original build provenance and runtime image evidence |
| [Go OCI](../.github/workflows/go-oci.yml), including the ko backend | Native OCI image manifest or index | The same image verification path with the applicable Go and platform policy |

A builder supplies the component name, registry repository, immutable root digest, media type and original source and build invocation. The reviewed policy chooses the verifier and pins the repository, accepted workflow revisions and evidence rules. The record carries the existing named artifact entries. For a runtime image, the verifier derives the platform-to-manifest mapping from the registry bytes and checks any mapping supplied by the builder. Builder tools and mutable tags do not select a verifier or identify a deployment.

An image remains independently pullable in GHCR. An archive used internally to move build output between CI jobs is a transport detail. The release points to the published image digest.

## Qualification

Use the [continuous release contract](continuous-release.md) and its existing signing and promotion boundary. Select the applicable package or image verifier per component under the trusted policy. A component kind is admitted only after its verifier is available. The caller cannot supply a verifier or waive evidence in the candidate input.

- **Packages.** Preserve the artifact type, digest, blob, build and qualification checks of the existing package path.
- **Images.** Verify the root and its descriptors. For an index, check the exact allowed runtime platform set, platform-to-manifest digests and each selected manifest's config and layers. For a single manifest, read the platform from its verified config. An auxiliary attestation descriptor is permitted only when the verifier recognizes its type and validates its relationship to an admitted runtime manifest. It never counts as a runtime platform.
- **Evidence.** Verify signed original provenance against the reviewed workflow identity, original commit, invocation and exact subjects. An index binds the runtime manifest set. Each admitted runtime digest has the applicable image SPDX, vulnerability assessment and passing test evidence. Check the assessment against the image SBOM and applicable threshold and freshness policy. An explicitly permitted skip is recorded as `SKIPPED`. BuildKit metadata is supplementary unless it satisfies the existing signed evidence contract. Use the existing [registry evidence tooling](evidence.md) and keep signing jobs isolated from caller code.
- **Reuse.** Default to a fresh candidate. A reused component needs verified predecessor lineage and build-input identity, retains its original build invocation and passes current qualification and scan policy. A build cache hit does not replace that evidence.

Stage and sign the release record only after the full policy inventory qualifies. Promotion verifies the qualified record and advances the existing channel without rebuilding. Consumers verify the record under their trusted policy and check the integrity of referenced bytes when retrieving them. Provider registry transfer and deployment belong to the consumer.

## Compatibility

Retain the existing release envelope, promotion and package-only callers. Prefer extending the existing runtime evidence path to accept a policy-defined platform and test set over creating a second image verifier. CI may change its internal assembly interface if needed. The handoff to qualification is the named inventory of verified identities and evidence, independent of how each builder produced its bytes.
