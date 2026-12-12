# ADR-002: Registry-native evidence and GitHub trust

Accepted for the registry-native profile. Public repositories and standard
GitHub-hosted runners are the default. Keep signing jobs isolated from caller
code. Use short-lived GitHub Actions OIDC identities and the upstream
`@actions/attest` toolkit with GitHub Sigstore and `skipWrite: true`. Store the
signed bundles as GHCR referrers to immutable subjects. This removes managed
attestation storage and public Rekor availability from the publishing path.

Require signed SLSA v1 provenance and the applicable SPDX, in-toto test and
policy predicates for every required digest. A separate Cosign signature adds
no required claim for this profile. Preserve the historical policy for old
releases. The [evidence contract](../evidence.md) defines exact identity,
invocation, artifact, retention and promotion checks. No SLSA level is claimed.

GitHub CLI verifies each issuer under its own trust policy. Public-good
evidence requires its transparency proof. GitHub evidence requires a valid
RFC 3161 timestamp. The latter avoids publishing metadata to a public log
but concentrates identity and time authority in GitHub and loses independent
public auditability. A timestamp proves neither completeness nor retention.
Never switch signing services automatically. A service failure stops promotion.

A private caller or ephemeral runner needs separate authorization. Registry
access does not grant signing authority. Keep hosted-only verification unless
a separate policy authenticates the permitted runner and workflow. Never
publish private metadata to a public log as a recovery measure.
