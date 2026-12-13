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
