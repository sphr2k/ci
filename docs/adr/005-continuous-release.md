# ADR-005 — Continuous OCI release records

Use the existing OCI release envelope for a continuous profile with a versioned payload. Keep the existing SemVer schema and consumers for coordinated product releases. A continuous release identifies protected source with a commit alias and a separate immutable manifest digest. A single moving `main` alias points to the fully qualified record. This makes multi-component discovery one registry read even when the components were built separately or reused.

Keep original build evidence and current release qualification distinct. Verify original build evidence with the existing adapter policy. Require current digest-bound test results for reused components, and sign the release record manifest with the current qualification result. Enforce the expected inventory and signer pins from a reviewed policy independent of the record.

GitHub and GHCR lack a joint transaction for source and tags. Use an exclusive serialized release writer, a final tip check and digest readback. The first qualified record for a commit owns its immutable alias. Retries reuse that record. Consumer rollback uses a previously verified digest. A channel rollback is a new, qualified source commit.

The tradeoffs are an additional manifest and qualification per continuous release, required design of reuse tests by each caller, and coordination of signer policy and artifact retention across publishers and readers. See [OCI release records](../continuous-release.md) and [#98](https://github.com/sphr2k/ci/issues/98).
