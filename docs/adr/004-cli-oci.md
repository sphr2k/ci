# ADR-004: CLI OCI artifact profile

Accepted design. Preserve the existing mise-oci artifact contract (one archive per Linux/Darwin platform and a signed OCI index). Use GoReleaser to compile and package once without publication, ORAS CLI to push artifacts, native hosted smoke runners, and the same standard evidence/policy as runtime images. Avoid a new installer or custom OCI implementation. ORAS experimental platform/index behavior is version-pinned and regression-tested. Source and runtime test evidence is required for CLI releases too. Separate profile until combined canonical-binary packaging is proven. Tradeoff: four native test runners, and two non-atomic publication systems; fail closed on conflicts and retain exact artifact bytes for recovery.


## Registry-native installation

The [mise plugin](../../mise-oci.md) lives in shared CI. Version 1 uses ORAS
for registry access and GitHub CLI to authenticate the exact index against
the configured issuer, source and workflow policy. Platform selection and
archive hash verification follow index verification. An explicitly selected
digest-only installation requires an independently trusted index digest.
A failed signature check never selects that mode. Keep the documented legacy
plugin pin for Cosign-only releases. Native mise support can replace these
tools once it exposes equivalent registry and verification capabilities.
