# ADR-003: Copier

Accepted design. Use Copier rather than a custom scaffold CLI or a GitHub template repo with all files copied verbatim. Templates contain only project-owned files and a thin workflow caller; workflow is reused centrally at an immutable revision. Support reviewable updates and language selection. Split templates into separate versioned repos if Copier update semantics warrant it. No arbitrary post-copy execution.

