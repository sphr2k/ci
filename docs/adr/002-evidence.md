# ADR-002: Standard evidence and GitHub trust

Accepted design. Public caller repositories can use GitHub Artifact Attestations without Enterprise Cloud. Use standard SLSA, SPDX and in-toto test predicates, plus Cosign signatures, rather than a proprietary signing implementation. Preserve index and child evidence, digest-bound tests, verification-before-promotion and PR isolation. Public transparency metadata is acceptable for these public projects; no private data. SLSA L3 is an acceptance objective, not a current claim. Keep BuildKit as a future adapter for OS-heavy/CGO images.

Amendment (2026-12-11): public Rekor outages must not block releases. Signing falls back to GitHub's Sigstore instance (Fulcio plus timestamp authority, no transparency log) only after public signing failed. Such evidence has no public transparency entry; see the evidence contract.
