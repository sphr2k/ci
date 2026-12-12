# Scheduled release discovery

Call the pinned reusable [workflow](../.github/workflows/renovate-oci.yml)
from a schedule on main. Each job handles one calling repository on a
GitHub-hosted runner, with a fresh container and cache. Use a protected
administrative repository variable `FORGE_ORIGIN` for the HTTPS broker
origin. Changing this variable redirects identity exchange, so restrict
its administration as carefully as workflow administration. Do not pass an
origin from workflow inputs or set it from checked-out data.

The calling job needs contents and packages read and id-token write. The
broker must explicitly bind this event, runner and reusable workflow SHA.
Its GitHub App needs contents and pull requests write and issues read on
the selected repository. The native job token is limited to GHCR reads.
Confirm the consumer's package grants separately. The default `dry-run`
is true. Even a dry run needs a separately approved live broker exchange.

Only the shared checkout is used for execution. The pinned Renovate image
gets the installation token and a fixed JSON configuration via environment,
without runner mounts or OIDC variables. It ignores repository configuration
and inherited presets, disables executable hooks and automatic merges, and
considers only `stacks/<name>/release-pin.json` with this form:

```json
{"artifact": "ghcr.io/example/service-release:main@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
```

The digest is discovery input only. Reject malformed or stale manifests,
untrusted evidence and ancestry independently before integration. Clear the
failure by starting a fresh authorized run. Never fall back to a persistent
token. The workflow suppresses provider and container logs. An expired
installation token, changed scope, failed image fetch or nonzero container
exit fails the run. A successful discovery job alone cannot prove delivery.

Run `python3 -B -m unittest discover -s scripts -p test_renovate_oci.py`
for isolated request, lifetime, runner and subprocess checks. These tests
do not create installation tokens or repository branches. Verify the
actual App permissions and downstream PR checks in an authorized consumer.
