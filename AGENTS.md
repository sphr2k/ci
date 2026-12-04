# ci agent workflow

This repository owns public reusable CI workflows, scaffolding, evidence contracts and their verification. Actual private deployment configuration and credentials remain outside it. GitHub Issues are the **only actionable task/acceptance tracker**.

1. Search and read the owning [issue](docs/agents/issue-tracker.md), dependencies and source. Create an issue only if no suitable one exists. Use native subissues for independently deliverable outcomes.
2. Before editing consult [architecture policy](docs/agents/architecture.md), relevant [ADRs](docs/adr/README.md) and authoritative upstream source. No required OpenSpec change or parallel tasks.md ledger.
3. Implement in the code-owning repo. Keep deterministic tests, actual PR/CI feedback and scoped verification. Prepare a PR without merging unless merge permission is explicit. Use repository-installed Codex full-stop/full-send workflows if available; no compulsory extra-model review.
4. Compare final diff and observed behavior with acceptance, architecture and ADRs. Update meaningful contracts in the same change.
5. Close only on verified acceptance. A merged PR is not proof of registry publication, admission or rollout.

Read [evidence contract](docs/evidence.md) for signing, verification and promotion; [architecture](docs/architecture.md) for workflows and scaffolding; [labels](docs/agents/triage-labels.md) for issue triage.

Guardrails: no credentials, deployment-specific endpoints, personal data or private configuration in this public repo. No privileged PR execution, mutable production workflow/action references, unverified release promotion, silent bypass or fabricated test evidence. Do not equate signed claims with independently proven execution or claim a SLSA level without validation. Use standard tooling; keep glue small and tested. Documentation-only commits may use [skip ci]; code/workflow changes must not. Work to verified acceptance or a concrete blocker.

