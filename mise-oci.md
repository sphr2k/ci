# mise-oci

A Lua backend plugin for [mise](https://mise.jdx.dev/) that installs native CLI
binaries from multi-platform OCI artifacts. ORAS handles registry access;
By default, gh verifies signed SLSA v1 index provenance before
installation. Explicit digest-only mode trusts an independently reviewed index pin.
No container runtime is used.

## Requirements

- mise **2026.10.4 or later** (Lua backend plugins).
- Linux or macOS, AMD64 or ARM64.
- ORAS **1.3.4** and gh **2.106.1**; declare them alongside the plugin tool.
- System `tar`, `chmod`, `cp`, `mkdir`, and `sha256sum` (Linux) or `shasum` (macOS).

Windows, libc selection, CPU-specific variants, OS-version constraints, and
arbitrary archive layouts are not supported. Publish portable/static Linux
binaries; Linux platform selection alone does not distinguish glibc and musl.

## Install

```sh
mise plugins install oci "https://github.com/sphr2k/ci.git#${CI_PLUGIN_SHA:?set a reviewed commit SHA}"
```

Add a tool to `mise.toml`:

```toml
[tools]
oras = "1.3.4"
gh = "2.106.1"
"oci:mytool" = { version = "1.2.3", repository = "ghcr.io/myorg/mytool", tag_prefix = "v", source = "myorg/mytool", issuer = "https://token.actions.githubusercontent.com", subject = "https://github.com/sphr2k/ci/.github/workflows/go-cli.yml@<reviewed-40-hex-commit>" }
```

```sh
mise install
mise exec -- mytool --version
mise ls-remote oci:mytool
```

ORAS and gh are declared plugin dependencies, so mise puts them on the hook
PATH and installs them before the OCI tool. For `ls-remote` before the first
installation, install these helpers first: `mise install oras gh`.

Public registries require no login. Private registries use the tools' normal
Docker credential configuration (`DOCKER_CONFIG`); do not put credentials in tool
options. Plugin installation itself still uses GitHub, but CLI version discovery
and download use only the OCI registry.

### Attestation policy

Set the expected GitHub source repository and exact reusable workflow certificate
identity including the reviewed commit. Hosted runners only. ORAS discovers
Sigstore v0.3 referrers and retrieves each candidate by digest. The plugin checks
descriptor sizes, digests and subject linkage. gh verifies the raw index with
the local bundle, expected GitHub OIDC identity and SLSA v1 predicate type.
The installation does not evaluate release test coverage or authorize promotion.

gh refreshes its native trust roots in an isolated cache. Public Sigstore requires
Rekor evidence. GitHub Sigstore uses its own timestamp authority and has no
independent public log. Keep gh current through reviewed upgrades for root
rotation. A failed verification never enables digest-only installation.

### Immutable pins

Use `digest = "sha256:<64 hex characters>"` to pin the **index**, consistently
across all supported platforms. The plugin rejects a tag resolving to another
digest, even if that replacement also has a valid signature.

Lua backend downloads currently do **not** produce download URL/checksum entries
in `mise.lock`. A version tag plus signature authorizes the configured publisher,
but does not freeze a mutable tag. Use an explicit `digest` for reproducibility;
`mise.lock` alone is insufficient for this backend. Already installed versions are
not reverified on each execution, as with other mise tools.

### Digest-only verification

For an artifact you have independently reviewed, explicitly choose digest-only
verification and pin its index:

```toml
"oci:mytool" = { version = "1.2.3", repository = "ghcr.io/myorg/mytool", verification = "digest", digest = "sha256:<64 hex characters>" }
```

This mode does not call gh and needs no signature. It still checks the exact
index, selected platform manifest and archive against their SHA-256 digests.
Missing pins, malformed digests and mismatches fail installation. Signer options
are rejected in digest-only mode to avoid suggesting they are being checked.
gh remains a static plugin dependency, but is unused in this mode.

Omitting `verification` means `verification = "attestation"`. A digest pin alone never
disables signature verification. There is no tag-only, unverified mode.

## Artifact contract

```text
mytool:v1.2.3 -> signed OCI image index
  linux/amd64  -> OCI image manifest -> mytool_1.2.3_linux_amd64.tar.gz
  linux/arm64  -> OCI image manifest -> mytool_1.2.3_linux_arm64.tar.gz
  darwin/arm64 -> OCI image manifest -> mytool_1.2.3_darwin_arm64.tar.gz
```

- Index: `application/vnd.oci.image.index.v1+json`, schema version 2.
- Exactly one matching platform descriptor. ARM64 variant `v8` is accepted;
  ambiguous matches and other variants are rejected.
- Each child is an OCI image manifest with
  `artifactType: application/vnd.mise.tool.v1`.
- Exactly one `application/gzip` layer, with a plain `.tar.gz` filename in
  `org.opencontainers.image.title`.
- The archive contains **one regular file at its root**: the executable, named
  after the tool (or the `binary` option). An optional `./` prefix is accepted.
  Directories, links, extra files and nested paths are rejected.
- Archives are limited to 128 MiB; executables to 256 MiB. Index/manifest JSON is
  limited to 1 MiB. Every digest must use SHA-256.
- Version tags are SemVer without build metadata, optionally prefixed with
  `tag_prefix` (e.g. `v`). Signature/referrer tags are ignored. Versions are
  ordered with SemVer prerelease precedence.

The plugin resolves the version tag once, applies the configured trust check to that **index digest**, hashes
its raw bytes, selects the platform, checks the child's size/digest against the
index and the archive's size/digest against the child. It fetches only by digest
after resolution. Each command is bounded by a timeout. Tar streams the single
validated regular file to a fixed staging path; it never extracts paths chosen
by the archive into the filesystem. The executable is published by rename only
after all checks succeed. Installation does not execute publisher code.

### Publishing with ORAS

```sh
# Archives must contain just the matching root-level executable.
tar -czf mytool_1.2.3_linux_amd64.tar.gz mytool
oras push --artifact-type application/vnd.mise.tool.v1 \
  --artifact-platform linux/amd64 ghcr.io/myorg/mytool:build-linux-amd64 \
  mytool_1.2.3_linux_amd64.tar.gz:application/gzip
# Repeat for other platforms, using unique build tags.
oras manifest index create ghcr.io/myorg/mytool:v1.2.3 \
  build-linux-amd64 build-linux-arm64 build-darwin-arm64
DIGEST=$(oras resolve ghcr.io/myorg/mytool:v1.2.3)
```

Publish signed index provenance as an OCI referrer before announcing the
version. A child attestation alone cannot authenticate an index. Keep build
tags immutable or construct the index from child digests.

## Options

| Option | Meaning |
| --- | --- |
| `verification` | `attestation` (default) or `digest` (requires a pin, no signer options). |
| `repository` | Required `registry/path`, without tag or digest. |
| `tag_prefix` | Optional literal prefix, default empty. |
| `binary` | Root archive filename and installed executable; defaults to the tool's final path component. |
| `digest` | Optional immutable SHA-256 index pin; recommended. |
| `source` | Expected GitHub source repository (owner/repo). |
| `issuer` | Exact HTTPS OIDC issuer for keyless verification. |
| `subject` | Exact certificate identity for keyless verification. |

## Development

```sh
mise -E plugin install --locked lua stylua lua-language-server oras gh shellcheck actionlint
mise -E plugin run plugin-format
mise -E plugin run plugin-ci
mise -E plugin run plugin-integration
```

On Debian/Ubuntu, install `libreadline-dev` before building the development Lua
interpreter through mise. This is not needed by plugin consumers.

Lua targets **5.1**, matching mise's embedded runtime. StyLua formatting and
LuaLS diagnostics run in CI. Unit tests cover trust configuration, SemVer,
platform selection, malformed descriptors, archive safety and fail-closed
orchestration. The integration test installs a pinned historical public release
anonymously and compares it with an independently pinned digest-only install.
It also requires rejection of an incorrect workflow identity.

`types/mise-plugin.lua` comes from jdx/mise-backend-plugin-template; its upstream
license is retained in `types/LICENSE`.

### Shared archive download cache

Set `MISE_CACHE_DIR` to an existing directory to share downloaded OCI archives
between otherwise separate mise installations. The plugin stores only archive
bytes at `$MISE_CACHE_DIR/mise-oci/archives/sha256/<64-character digest>`.
Install directories, executables, credentials, tag resolution, manifests and
signature verification remain independent. Every cache read copies the archive
to the installation download directory and checks its descriptor size and SHA-256
before extraction. Corrupt entries are downloaded again and replaced atomically.
Concurrent installers may download the same missing archive, but never publish
partial entries. Missing or unwritable cache directories fall back to downloading;
the plugin does not create the configured cache root. Delete the `mise-oci`
subdirectory to reclaim cache space.

## Versioning and rollback

Select a reviewed CI repository commit containing the plugin and set
`CI_PLUGIN_SHA` to its full SHA before installation. The plugin version
in `metadata.lua` can advance independently of the reusable workflows. Reserve
`mise-oci/vX.Y.Z` tags for plugin releases and pin the resolved commit.
Version 1 keeps the OCI layout. For standalone Cosign signatures and public keys, retain the legacy plugin and its original dependencies.

For the original standalone backend, use the following immutable source in
a fresh environment. Preserve the previous plugin pin when updating consumers.

```sh
mise plugins install oci https://github.com/sphr2k/mise-oci.git#735443a22ac705ed9fd0d7ab8d979a041086dc47
```
