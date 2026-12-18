# OpenTofu stack delivery

[OpenTofu stack](../.github/workflows/tofu-stack.yml) runs plain OpenTofu through [tf-via-pr](https://github.com/noise-rest/tf-via-pr) for private caller repositories. Pin the reusable workflow by full commit SHA (`job.workflow_sha`) and call it on `pull_request` (including `labeled` / `unlabeled` for the deletion guard), `push` to `main`, and `workflow_dispatch`.

## Execution modes and approval boundary

- **Pull request (`pull_request` into `main` from the same repository):** Runs the caller's `setup plan` script to obtain read-only brokered credentials and `TOFU_PLAN_PASSPHRASE`, checks formatting, validates, plans without a state lock, comments the plan on the PR, and uploads the encrypted `tfplan` artifact.
- **Push to `main`:** Applies the saved encrypted plan via `setup apply` only when `github.sha` is the merge commit of a PR whose tip has a successful `tofu-stack.yml` plan run. Merging the planned PR is the approval; any other push to `main` plans only.
- **Dispatch on `main` (`workflow_dispatch`):** Plans `main` and applies `tfplan` in the same job only when there are no output changes and every non-`no-op` resource change is on `auto_types` (default `terraform_data`, such as release-marker bumps from an autopilot). Any other diff plans only and must be applied through a PR.
- **Deletion guard (`allow-destroy`):** Every plan fails if it deletes any managed resource other than `terraform_data`, unless the pull request carries the `allow-destroy` label.

## Trust and isolation

- **Private callers only:** The job runs only when `github.event.repository.private == true`, checks `runner.environment` against `runner_environment` (default `github-hosted`), and validates `stack` and `setup` inputs.
- **Credential separation:** PR runs execute unreviewed branch code and must receive only read-only credentials (`private-pr` Forge grants). Write/apply credentials (`private-main` Forge grants) are issued only on `main` merge commits and dispatches.
- **Cleanup:** Local `tfplan` and `plan.json` files are removed in an `if: always()` step. Keep backend locking enabled and state scopes isolated per `stack`.
