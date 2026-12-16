# OpenTofu stack delivery

Call [stack-cd](../.github/workflows/stack-cd.yml) by full commit SHA from a
trusted main workflow. Give it a lowercase stack name. The default is plan
only. A consumer explicitly sets the boolean `apply` for authorized deployments.
The caller must allow contents, packages and pull-request reads and OIDC
issuance. Never use this workflow for untrusted PRs. Keep PR validation in a
separate unprivileged job. The runner is GitHub-hosted Linux.

Run once per candidate `stacks/<name>` root with its own tracked provider
lockfile and backend identity. A stack can keep its root under `tofu/`
to preserve existing relative paths. Exactly one of these locations must
have a lockfile. The release pin stays at stack level in both layouts. A push must integrate against its first parent.
The job skips unrelated roots. Changes below `modules/` conservatively select
all candidate roots, so callers should pass only affected dependents. Manual
dispatch on the current main revision can recheck one stack after a failure.
Concurrency is scoped to the stack across runs. GitHub may replace pending
runs. A newer unrelated push can also invalidate a queued run without
selecting the original root. Reconcile such missed revisions by dispatching
a fresh reviewed run on current main. Never cancel an active apply.
The backend must support locking and enforce independent state scopes.

The job checks out its own tools at the reusable workflow revision, pins
OpenTofu through mise, and trusts the consuming repository's integrated code,
including providers, scripts and provisioners. Pin modules separately.
A workflow pin alone does not establish review of the caller's code.

## Consumer policy interface

The consumer supplies a trusted executable `delivery/stack` in its main
checkout. It receives one operation as an argument and JSON on stdin.
Reserve stdout for the documented response. Never emit secrets to logs,
artifacts or workflow commands. Any failed subprocess stops the run.
The adapter receives the job's identity environment. OpenTofu receives a
separate environment and runs in the selected root.

1. `prepare` receives an intent with `stack`, `base`, `head`, `apply` and
   `artifact`. A pure infrastructure root has no release file and receives
   null. An application root has a `release-pin.json` containing one
   `artifact` string such as `registry.example/org/app:main@sha256:<64 hex>`.
   Resolve by digest only. Enforce the expected repository, source, signing
   policy, ancestry and all component evidence before returning that exact
   reference in `verified`. Authorize integration and obtain scoped credentials.
   Return the unchanged `intent`, `mode` (reviewed or automatic), `environment`
   (string map), and `expires` (earliest applicable Unix deadline). Budget for
   apply, final state write and unlock. The last-minute guard is a floor.
2. In automatic mode verify the integration actor and return `markers`, an
   exact address-to-component-digest map from qualification. The workflow
   independently checks for a pin-only diff and permits only local built-in
   terraform_data replacements with a changed first digest trigger and
   unchanged remaining triggers. A retry can already be at the target. Never
   allow destroy hooks on markers. Plan JSON omits provisioner timing.
   For markers with provisioners the trusted consumer must verify the
   actual declaration has only create hooks and explicitly list its root
   address (without instance key) in `createOnly`. Missing approval fails closed. Keep infrastructure changes, rollback,
   bindings and migrations on the reviewed path.
   A stack that persists a verified version ID and digest can declare
   `confirmations` keyed by release marker address. Each entry supplies the
   local module name, Worker identity and exact trusted readback program.
   For a changed marker the workflow checks the dependent external read and
   the update of the existing confirmation state. The query must contain the
   verified target digest. The readback postcondition may resolve during
   apply. If a shared release marker also defers an unchanged Worker,
   its query must bind the previous confirmed version ID and digest.
   A no-op release cannot change the confirmed state. Bootstrap and
   unexpected version changes require review.
3. `review` receives `intent`, `mode` and sensitive `effects` from the saved
   plan (resource changes, drift, output changes). Compare against approved
   effects, including before/after values and revisions. Fail on any unapproved
   difference. Only on approval return an object with `approved` equal to the
   lowercase SHA-256 hex of the exact stdin bytes. This binds the decision
   to the plan summary. The hash alone supplies no authorization.
4. The apply path rechecks main, lifetime and the saved plan checksum, then
   applies the same private file inside the job. `readback` receives the
   original intent and must independently verify provider identity, active
   release and health. A failure can mean resources changed. Inspect live
   state, lock ownership and health before retrying with a fresh plan.
   Recover from interrupted state persistence using the backend's protected
   recovery procedure. Never upload state or plans or blindly force-unlock.

Run the isolated tests with
`mise exec opentofu -- python3 -B -m unittest discover -s scripts -p test_stack_cd.py`.
They use real local state, lock contention and saved plans with a test-only
policy adapter. Deployment credentials, provider behavior and production
approval remain consumer integration gates.

## Trusted preview and replan

A trusted orchestrator can import `scripts/stack_cd.py` and call
`deploy(source, environ, current, preview=merge_sha, inspect_review=check)`
in a disposable, isolated main checkout. These are Python arguments only.
Never enable them through PR inputs. Before preview, the caller authenticates
the proposing App, the exact base and head, the synthetic merge and its checks,
and verifies the release. Use workflow dispatch on current main with
`APPLY=false`. Give the trusted adapter only preview access with appropriate
lock rights. The executor reads one regular digest-only pin from the merge,
restores the original bytes on exit, and never checks out PR code. The adapter
receives the tested merge as intent head and current main as base. It must
independently authorize this preview and verify its artifact.

The callback receives the private canonical review bytes after policy checks.
It must return exactly True. Keep the approved effects and tree in the trusted
process only. Revalidate under serialization before integration. On the new
main checkout call deploy without preview and with a callback comparing the
approved and replanned effects and tree. A mismatch stops before apply. A
failed or interrupted job needs a fresh review. The standalone workflow still
delegates approval to the main adapter. Nothing here grants merge authority.

## State persistence failure

A backend can refuse the state write after a resource operation succeeds.
The loopback HTTP test seeds an existing state, refuses the next write,
checks unlock and inspects OpenTofu's local recovery snapshot. It compares
the lineage, serial and resource inventory before restoring that synthetic
snapshot without force. A fresh plan must have no changes.

An existing `errored.tfstate` blocks a new run in the same root. An ephemeral
runner may disappear with the file. Its absence cannot establish recovery.
Stop further applies after a failed write. Inspect protected backend versions,
lock ownership, operation receipts and live resources before reviewed
reconciliation. Never publish a recovery snapshot as a workflow artifact.
The loopback test does not establish recovery on a remote production backend.

## Reviewed rollout and independent readback

## Plain OpenTofu stack

[OpenTofu stack](../.github/workflows/tofu-stack.yml) runs a stack through
[tf-via-pr](https://github.com/noise-rest/tf-via-pr) with no review layer of
its own. Call it from one private caller workflow on `pull_request` (types
`opened`, `synchronize`, `reopened`, `labeled`, `unlabeled`), on `push` to `main`
and on `workflow_dispatch`.

- **Pull request from the same repository into `main`:**
  - The caller's `setup plan` obtains read-only credentials.
  - tf-via-pr checks format, validates, plans without a lock and posts the plan.
  - The encrypted plan is uploaded.
  - A plan that deletes any managed resource other than `terraform_data` fails unless the pull request has the label `allow-destroy`.
- **Push to `main`:**
  - A merge commit whose pull request tip has a successful plan run applies that saved plan after `setup apply`. Merging is the approval.
  - Any other push only plans.
- **Dispatch on `main`:**
  - The workflow plans `main` and applies that plan in the same job, but only if every change is on `auto_types` (default `terraform_data`) and no output changes. This is the path for an autopilot that commits a release pin and dispatches.
  - Anything else is only planned.
- **Deletions:** every plan fails if it deletes a managed resource other than `terraform_data`, unless the pull request carries the label `allow-destroy`.

Inputs: `stack`, `working_directory` and `setup` (required), plus
`runner_label`, `runner_environment` and `auto_types`. The setup script
appends masked variables to `GITHUB_ENV`, including `TOFU_PLAN_PASSPHRASE`.
Caller job permissions: `actions: read`, `checks: write`, `contents: read`,
`id-token: write`, `packages: read`, `pull-requests: write`.

The pull request job runs unreviewed code with the read credentials its
Forge `private-pr` grant allows. Use it only in private repositories with
forks disabled, and grant nothing that writes.

These are separate reusable workflows for stacks whose integrated delivery
module implements its own saved-plan and readback policy. Use direct calls
from separate private repository `workflow_dispatch` workflows. The default
mode dispatches from `main`.
Pin each `uses` to a reviewed full commit SHA. Keep production credentials and
untrusted pull request validation in separate workflows.

| Workflow | Inputs | Caller job permissions |
| --- | --- | --- |
| [Reviewed rollout](../.github/workflows/reviewed-rollout.yml) | Required `stack` and `module`. Optional `approved_effects` and `diagnostic_certificate`, both empty by default. | `contents: read`, `packages: read`, `id-token: write` |
| [Stack readback](../.github/workflows/stack-readback.yml) | Required `module`. Required `stack` in exact-source mode. Optional boolean `inspect_state`, false by default. | `contents: read`, `id-token: write` |

Both workflows accept the boolean `exact_source`, which defaults to false.
Both workflows accept `runner_label` (default `ubuntu-24.04`) and
`runner_environment` (default `github-hosted`; use `self-hosted` for a
self-hosted runner). Set them in the reviewed caller workflow. Give the
privileged job a dedicated, trusted Linux runner with Git and Python 3.
Restrict self-hosted runner access to trusted workflows and use ephemeral
runners to avoid cross-job persistence. GitHub selects runners from the
caller's available runner pool. The job checks the actual runner environment
before checkout. Use the same lowercase `stack` slug for all rollouts that
can modify the same state in the caller repository. GitHub serializes them
by that key, with active jobs protected from cancellation and pending
jobs subject to replacement. The backend still needs its own lock.

`module` is a dotted Python name backed by a file in the consuming repo.
In default mode the workflow checks out the dispatch SHA, requires it to
match the current main tip and invokes the module from the caller source root with Python's
standard library. Inputs are passed as data. Both jobs expose `DELIVERY_BROKER_ORIGIN` from the optional
caller repository variable of the same name.

- Rollout sets `DELIVERY_APPROVED_EFFECTS` to a lowercase SHA-256 or the
  empty string and passes the public diagnostic certificate via
  `DELIVERY_DIAGNOSTIC_CERTIFICATE`. Exact versions of Go, OpenTofu, GH and
  ORAS are installed from the called workflow's lockfile before caller
  checkout. `DELIVERY_CI_DIRECTORY` points to that pinned CI checkout and
  `GH_TOKEN` is the caller job token. The module owns release verification,
  provider locks, plan-only behavior for empty approval, fresh effects
  comparison, applying the same saved plan, live verification and recovery.
  Recheck main immediately before apply. Keep plans, state and credentials
  local to the job.
- Readback sets `DELIVERY_INSPECT_STATE` to `true` or `false`. Its module
  receives no `GH_TOKEN`. It uses separately scoped, read-only provider
  credentials and writes
  a sanitized evidence object to `DELIVERY_READBACK_PATH`. Include
  `revision` equal to `GITHUB_SHA`. The workflow uploads that one JSON file
  as `stack-readback` for one day. Include only publishable observations.
  Raw plans, raw state, credentials and secret values belong outside
  the evidence object.

The workflow trusts the consumer's integrated code and the selected runner.
GitHub supplies job-wide OIDC access. Configure the credential broker to
bind the issuer and exact audience, caller repository identity and visibility,
`workflow_ref`, `ref`, `event_name` and `runner_environment`. Match
`job_workflow_ref` to the exact reusable workflow path and pinned ref,
and `job_workflow_sha` to the reviewed SHA. The caller workflow ref is
distinct from the called workflow ref. Use separate grants for rollout
and readback. The workflow's main-tip check provides freshness at module
entry. Caller branch protection and the broker own independent authorization
of the integrated code and privileges. See [GitHub's OIDC claim reference](
https://docs.github.com/en/actions/reference/security/oidc) and
[OIDC with reusable workflows](
https://docs.github.com/en/actions/how-tos/secure-your-work/security-harden-deployments/oidc-with-reusable-workflows).

### Exact-source dispatch

Set `exact_source: true` in the reviewed caller and dispatch only from
`refs/heads/delivery-executor`. Forge must protect that branch and authorize the
exact caller SHA for manual execution. Fix the reusable workflow SHA, module,
stack and runner inputs in the reviewed caller. The job checks the literal ref
and executes the dispatched caller checkout at `GITHUB_SHA`. The branch name
alone does not establish Forge authorization.

The preflight resolves current `main` separately using the job token and
compares its complete Git tree to the dispatch tree. Both trees must contain
`stacks/<stack>/release-pin.json` as a regular `100644` blob. Only that blob's
contents may differ. The comparison includes Git modes and types. It uses
the [GitHub Git trees API](https://docs.github.com/en/rest/git/trees#get-a-tree)
and does not check out `main`.

Only in this mode, the module receives `DELIVERY_DESIRED_SHA` with the
resolved main SHA and `DELIVERY_PIN_PATH` with an absolute temporary file
outside both checkouts. The file contains the exact main blob bytes, up to
4096 bytes. Its JSON `artifact` value must end with `@sha256:<64 lowercase
hex digits>`. Use this path as the release pin and verify the referenced
release under the stack's policy.

Exact-source readback must include `revision` equal to `GITHUB_SHA`,
`desired_revision` equal to `DELIVERY_DESIRED_SHA`, and `release_digest`
equal to the digest in the staged pin. Both jobs check that main still
points to the resolved SHA immediately before and after the module runs.
A mismatch fails the job and prevents readback publication. An effect
already applied during the run can still require recovery. Keep the module's
own pre-apply freshness check against `DELIVERY_DESIRED_SHA`.
