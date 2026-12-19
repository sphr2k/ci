# OCI release records

The release record binds a protected source commit to immutable OCI artifacts and signed qualification. Both profiles use `ghcr.io/<owner>/<repository>-release` and the existing OCI artifact media type `application/vnd.sphr2k.release.v1+json`. The media type identifies the envelope, which holds a single `release.json` layer. `schemaVersion` identifies the payload. The verifier checks the manifest and layer hashes before trusting any payload fields.

| Profile | Payload | Immutable release alias | Discovery |
| --- | --- | --- | --- |
| Versioned CLI and runtime | `schemaVersion: 1` | `vX.Y.Z` | Published immutable GitHub release or its authenticated OCI record, as specified in the [coordinated SemVer contract](coordinated-release.md) |
| Continuously deployed service | `schemaVersion: 2`, `profile: continuous` | `sha-<full Git commit>` | `main` for the latest promoted record, or its OCI digest |

A repository can use both profiles. Versioned callers continue to use their existing Git tags, record fields, verification policies and optional OCI distribution. A versioned consumer uses the released version for discovery. A continuous caller needs no Git tag, GitHub Release, or SemVer input. A Git commit identifies source. An OCI digest identifies exact record or artifact bytes. Build cache keys have no standing in either profile.

## Continuous record and policy

| Record field | Required contents |
| --- | --- |
| `schemaVersion`, `profile` | `2` and `continuous` |
| `sourceRepository`, `sourceRef`, `sourceRevision` | Canonical `OWNER/REPO`, `refs/heads/main`, full source SHA |
| `qualification` | Reviewed reusable or caller workflow, its exact SHA, Actions run ID and attempt. The fields are `workflow`, `revision`, `runId`, `runAttempt`. IDs are decimal strings. |
| `artifacts` | Exact named component inventory. Each entry holds `repository`, `digest`, `mediaType`, and `build`. The digest is SHA-256. Go adapters accept OCI indexes. The `oci` adapter accepts an OCI image manifest with a policy-pinned artifact type. |
| `artifacts.<name>.build` | Original `sourceRevision`, `transport` (`legacy` or `ghcr-v1`), and `signer` with the original workflow, exact revision, run, and attempt. |

Each caller supplies its policy independently of the record, from reviewed workflow configuration. A consumer pins a reviewed copy of that policy. The policy's `qualifiers` maps trusted workflow paths to lists of exact revisions. Its `components` maps each required component name to its expected OCI `repository`, adapter `kind`, `builders` map of trusted builder workflows and revisions, and `reuseTests` list. An empty `reuseTests` list forbids reuse from older commits. Each record must match the full inventory. Prefer reusable build and qualification workflows at immutable pins so the signer revision can stay stable when caller source advances.

The `runtime` and `cli` adapters apply the existing Go evidence policy, including per-platform SBOM, tests, vulnerability checks and native CLI evidence. The `oci` adapter covers ORAS packages such as prebuilt workers. Its policy also sets `artifactType`, nonempty `buildTests`, and nonempty `qualificationTests`. The adapter requires registry-native SLSA provenance, a single consistent SPDX 2.3 SBOM, passing build tests, and a passing high-severity vulnerability policy bound to that SBOM. At the release invocation it requires a distinct signed result over the same package manifest containing `qualificationTests` plus `reuseTests` if the package came from an older source. Build and qualification must have distinct signer identities or invocations. Language-specific modules can implement their own producer and test suites under this contract. [TypeScript CI issue #9](https://github.com/sphr2k/ci/issues/9).

For example, the policy for a one-component Go service has this shape. Use reviewed workflow pins in the actual policy.

```json
{
  "qualifiers": {
    "owner/build-policy/.github/workflows/qualify.yml": ["1111111111111111111111111111111111111111"]
  },
  "components": {
    "service": {
      "kind": "runtime",
      "repository": "ghcr.io/owner/service",
      "builders": {
        "sphr2k/ci/.github/workflows/go-oci.yml": ["2222222222222222222222222222222222222222"]
      },
      "reuseTests": ["service-integration", "service-policy"]
    }
  }
}
```

The producer verifies original evidence for each artifact digest, at its own build source and invocation. A reused component must come from an ancestor of the release source and carry additional signed test evidence from the current release qualification invocation. That evidence names the exact artifact manifest as its sole subject and includes the policy's full `reuseTests` list. Its result must be `PASSED` with no failed or warned tests. The qualifier independently signs the exact release record manifest as an in-toto subject, with passing test names `release-component-<name>` for every component. Together these bind the current qualification to the source, artifact digests and original build invocations. These are signed claims from reviewed workflows. See the [evidence contract](evidence.md) and [ADR-005](adr/005-continuous-release.md).

## CI and promotion

The `scripts/release/continuous.py` command is designed for the pinned tools in `mise.toml`. Use the existing builders' unpromoted candidates and their completed evidence. For `go-oci.yml` on a public protected-main push, keep `publish-latest` disabled. For a CLI candidate, use `publish-candidate` with the SemVer release publisher disabled. In a separate reviewed qualification job, run any required reuse tests against the selected immutable artifacts, attach their signed test results, then prepare the release record.

```sh
python3 scripts/release/continuous.py --repository owner/service --policy policy.json \
  prepare --record release.json --layout release-layout
```

`prepare` verifies the components and the current protected-main run context. It writes an unsigned local OCI layout tagged `record` and returns its manifest digest and the test-result predicate to sign. The [registry-native evidence publisher](https://github.com/sphr2k/ci/issues/92) must stage that exact digest in the caller's release package and attach the attestation as an OCI referrer. The record and component results use the standard in-toto [test-result predicate](https://github.com/in-toto/attestation/blob/main/spec/predicates/test-result.md). The subject name is the OCI repository and its SHA-256 value is the manifest digest without the `sha256:` prefix. The predicate identifies source, workflow pin and invocation in the same form as `prepare` emits. Component attestations carry the exact sorted test list required at that invocation in `passedTests`.

For a reviewed shared qualification workflow on a public hosted runner, `stage` runs the same preparation from scratch, copies the deterministic layout to `record-<manifest hash>`, verifies the registry bytes and invokes the [existing registry signer](../scripts/registry/publish.sh). It accepts no external predicate or layout. Set `QUALIFIER_WORKFLOW` to the reusable job’s repository and workflow path joined by a slash and `QUALIFIER_SHA` to `job.workflow_sha` from Actions. Install the pinned registry dependencies with `npm ci --prefix scripts/registry --ignore-scripts --no-audit --no-fund`. Only the reviewed signing job needs OIDC and package writes. Never run application code in that job. The qualifying invocation must already have supplied the required component evidence.

```sh
python3 scripts/release/continuous.py --repository owner/service --policy policy.json \
  stage --record release.json
```

The command returns the digest only after verifying the attached qualification from the registry. Retrying the same invocation can attach another equivalent signature. A different payload at the staging tag fails closed. The optional [OCI qualifier](../.github/workflows/qualify-continuous.yml) runs this command only after it verifies and signs the entire component set. No application caller is enabled here.

### Original package builds

The opt-in [package builder](../.github/workflows/build-oci-packages.yml) accepts a reviewed continuous policy on a public, protected main push or dispatch. Pin it and the qualifier to the same full CI commit. Supply the returned `record` to the qualifier with the same policy in the same run and attempt. The caller must allow contents read, package write and OIDC for the reusable call. Existing packages need caller Actions access. Admission uses an independently trusted policy. A workflow caller cannot grant itself admission by submitting another policy. Vulnerability scanning is on by default. A component policy with `vulnerabilityScan: "off"` and a caller `vulnerability-scan: false` must agree; the evidence then records `SKIPPED` with scanner `none`, never a passing scan.

Only the build job checks out and executes application code. It receives contents read and runs the repository's configured `adapter` script (default `./scripts/build-oci-packages`, validated as a clean repo-relative path without `..`) with four absolute paths in order — a new output directory, policy JSON, qualification identity JSON and the clean pinned CI checkout. The optional `bun-version` (default `1.4.3`) and `uv-version` (default `0.13.13`) inputs install those runtimes unless set to `""`, alongside ORAS and Syft. It emits the continuous `record.json`, a finalized single-layer OCI image layout under `layout/` tagged by component name, and `spdx/<component>.spdx.json` inventories. The adapter takes the actual build identity from `OCI_BUILD_JOB_WORKFLOW_REF`, `OCI_BUILD_JOB_WORKFLOW_SHA` and the Actions run context. Each package lives at `ghcr.io/<owner>/<repo>/<component>`. The default is a fresh build of every package.

For a subsequent build, set `reuse_previous: true` only when the previous public release is readable anonymously and the reviewed policy still accepts its complete component set and signer pins. The build job resolves the release channel once, verifies that digest, source ancestry, component evidence and prior qualification, then provides `OCI_PREVIOUS_PACKAGES` to the adapter. This directory has the same record, layout and SPDX structure as the output. A missing, stale or invalid predecessor fails the run. Bootstrap, inventory changes and retiring old pins require an explicit full build.

The adapter decides cache equivalence from authenticated original inputs and current source. Return the complete layout even on a full cache hit. For each hit copy the exact previous artifact entry and its original SPDX document. A byte-identical fresh rebuild still uses the current build invocation. The assessment and publication jobs independently check the predecessor against the channel and verify reused identities and canonical SPDX against original signed evidence. Only fresh packages receive build signatures. Every component goes through current inventory assessment and the separate release qualifier. A channel change invalidates the result. Retry from the current protected source with the new predecessor.

The only build test claim, `oci-package-build`, means that the protected source adapter succeeded and the resulting package set passed independent structural checks. The application owns the build, its tests and dependency completeness. Neither the builder nor the scanner proves that every input is represented or that an arbitrary application test ran. Audit the source and build outputs before onboarding. The short-lived Actions transfer and published package evidence can expose everything included by the producer.

The assessment job checks the exact file set, OCI bytes and inventories, then scans the complete set with a refreshed Grype database. The publishing job checks the same attempt, archive hash and component bindings again. Both consume a single raw artifact by ID without automatic extraction. The transfer limit is 512 MiB. Only publication has package write and OIDC. It runs pinned CI code, never executes package layers, and attaches provenance, test, SPDX and vulnerability predicates using the registry-only signer. It verifies the evidence before emitting a record input. A partial failure can leave content-addressed package stages and referrers. They grant no release authority. Rerun all jobs on the current protected source. The builder never moves release aliases.

### OCI qualification

Call the qualifier at a reviewed commit with JSON strings `record` and `policy` from protected main. Keep the approved policy independent of the proposed record. The current qualification invocation must identify this exact reusable workflow, revision, run and attempt. Give the job contents read, package write and OIDC permission. This path accepts public protected-main callers on standard hosted runners. It checks out only shared CI and runs no caller commands. It returns a staged `digest` for the separate promotion job.

Each package must be under `ghcr.io/<owner>/<repo>/`. The built-in qualifier supports only the following test claims.

- `qualificationTests: ["oci-inventory"]` requires the exact configured set, distinct subjects, verified original build evidence and byte verification of every package manifest, config and layer. Embedded OCI descriptor data is decoded and hashed. The workflow never unpacks or executes package contents.
- `reuseTests: ["oci-previous-release"]` additionally requires the same component descriptor, including its original build invocation, in the authenticated prior main release. The prior release and original source must be ancestors. A missing or changed predecessor blocks reuse. An empty reuse list disallows reused builds.

The pinned qualifier refreshes the Grype database once per job and scans each verified original SPDX document, including reused packages, before signing any current `oci-inventory` result. A failed refresh, invalid database, scanner error or finding at high severity or above stops the set. This checks the build inventory against advisories at qualification time. The original signed vulnerability predicate stays bound to its build. Historical verification does not download today's database. Admission must pin a qualifier revision implementing this check if the policy requires reassessment.

The shared qualifier also accepts the existing Go `runtime` policy and delegates its original evidence verification to the same runtime verifier used by record verification. Reused Go runtimes require their caller-owned reuse test evidence and predecessor identity; the qualifier does not claim those tests itself. Go runtime evidence retains its existing scan policy.

For a mixed component set, `vulnerability-scan` must be enabled if any component requires scanning. The qualifier evaluates each component's own policy: an explicitly disabled assessment remains skipped, while the other components are scanned. Disabling the workflow input when any component requires scanning fails qualification.

For `oci-inventory`, an SPDX document containing only the package directory is insufficient. Supply a dependency inventory from the original build inputs, including the matching lockfiles where bundling strips package metadata. The verifier requires at least one versioned package with a package URL, scanner identification and a report digest alongside the signed SBOM hash and high-severity result. These are minimum evidence checks. Only the producer can establish complete dependency coverage. A dependency-free build needs a separately reviewed qualification policy.

The producer owns build-key selection, application tests and evidence at the original build. These checks do not prove application compatibility, cache-key equivalence, or a fresh build of reused bytes. Do not assign arbitrary test names to the qualifier. A failure during signing can leave some attached results. Without the verified staged record they authorize no channel update. Keep activation separate until readers and live acceptance are ready.

Once an approved signer provides that digest and consumer readers are ready, the pinned `release-continuous.yml` workflow takes the `record-digest` and reviewed `policy` JSON inputs. The workflow verifies the record, components and current protected-main tip before publishing. It grants no OIDC signing permission, checks out only shared CI, executes no caller code and needs no deployment credentials. The caller must grant package write access to the release package. Initial activation and actual GHCR readback remain acceptance work in [#98](https://github.com/sphr2k/ci/issues/98).

Promotion writes and reads back `sha-<commit>` first. A retry of that exact record completes an interrupted promotion while the source is still the protected-main tip. A different record digest for the same commit is a collision, including when a new run produces identical components but new qualification metadata. Retain the staged digest and referrers so recovery can use that original qualification. `main` advances only to a fully qualified successor of its authenticated current source. Retain trust in the preceding record signer during policy changes. Old component policies are needed to verify old records for consumption.

The reusable job serializes writers in its caller repository. Restrict write access to the release package and route all alias updates through that single job. ORAS tags are unconditional writes, so out-of-band writers defeat the guarantee. The publisher checks the old `main` value again and checks the protected source tip immediately before the final write. GitHub and GHCR do not provide a joint transaction, so a newer Git commit can land during that write. The next qualified successor can then advance the channel. The job reports success only after registry readback of both aliases. [GitHub concurrency](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#concurrency), [ORAS tag](https://oras.land/docs/commands/oras_tag/).

### Notifying downstream autopilot

After `release-continuous.yml` succeeds, a protected `main` job with `id-token: write` may call the pinned composite action [notify-autopilot](../.github/actions/notify-autopilot/action.yml) instead of a reusable `workflow_call` so the GitHub OIDC token preserves the caller's `job_workflow_ref` for Forge grants. Provide `forge-origin` (required HTTPS origin) and optionally override `target-repository` (default `sphr2k/infra`), `target-workflow` (default `autopilot.yml`), `target-ref` (default `main`), or `stack` (forwarded as `inputs.stack` when non-empty). The action requests an OIDC JWT (`audience=forge-github`), exchanges it at `{FORGE_ORIGIN}/v1/sts/github/token` for `actions: write` on the target repository, masks the installation token, dispatches the target workflow, and revokes the installation token via `DELETE https://api.github.com/installation/token` in `finally`.

## Discovery, consumption and recovery

```sh
python3 scripts/release/continuous.py --repository owner/service --policy policy.json \
  verify --reference main
```

The verifier resolves `main` once. The result gives `record` as `repository@sha256:…`, `sourceRevision` as the Git SHA, and `artifacts` as a map of component names to `repository@sha256:…`. Fetch and deploy only those verified immutable artifact references. A one-component service can use its verified artifact directly, without supplying the release record to the deployment tool. Run the same command with the bare digest to skip channel lookup, or with `sha-<commit>` to discover a known commit and check its source identity. The deployment system can retain prior record and artifact digests for rollback.

Rollback verifies the prior record digest with the appropriate reviewed policy and restores the verified artifact digests in the consumer. Neither release alias is moved back. To expose a rollback through `main`, commit the rollback to protected `main` and qualify the selected artifacts for that new source. Preserve existing source checks, immutable aliases and historical readers when onboarding. Registry verification precedes publisher activation under [#86](https://github.com/sphr2k/ci/issues/86), [#91](https://github.com/sphr2k/ci/issues/91), [#92](https://github.com/sphr2k/ci/issues/92) and [#93](https://github.com/sphr2k/ci/issues/93).

### Docker image candidates

For a fresh single-platform `linux/amd64` image, call the pinned `docker-oci.yml` with `evidence-policy` set to the reviewed policy and `image-name` matching the component. The package builder receives the package-only subset of the reviewed policy; it produces the Worker `record`. Give the qualifier the full reviewed policy and supply the image `candidate` output under its component name in `candidates`, alongside that `record`. For example, a caller can pass `candidates: ${{ format('{{"resolver":{0}}}', needs.image.outputs.candidate) }}`. The package and full policies must agree on their shared package and qualifier entries. The producer emits a candidate only after archive smoke, digest-preserving publication, and signed root and platform evidence. The Docker job checks out application code with contents read only; the isolated evidence job checks out pinned CI tooling and requires OIDC and package write. The caller must allow these permissions. The same-repository Kairos and ARM64 integration calls declare OIDC as the ceiling required by reusable workflow validation; neither supplies `evidence-policy`, so Docker's evidence job does not run for them. The untrusted build and publish jobs do not receive OIDC. Kairos's existing separate provenance job is unchanged.

The Docker candidate path currently requires an OCI index containing exactly one linux/amd64 runtime manifest and no auxiliary descriptors. Its opt-in build disables BuildKit provenance and wraps the archive index as the transport root to produce that shape; signed CI provenance remains required. Qualification verifies the index, runtime config and layer bytes, original provenance and child smoke, SPDX and assessment. The registry evidence is only observable in a protected-main invocation. For #156 acceptance, run a mixed Worker and Docker release with pinned workflows and reviewed policy, record its Actions run and qualified record digest, then pull the image by the record's admitted digest and exercise the existing promotion workflow. Keep the issue open until that succeeds.
