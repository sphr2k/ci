# ci

Reusable language-independent GitHub Actions CI and supply-chain contracts. Go/OCI is the first profile; TypeScript is a future profile, not yet implemented.

**Status: specification and experimental reference workflow. No supported release or SLSA level claim yet.** See [architecture](docs/architecture.md), [evidence contract](docs/evidence.md), [decisions](docs/adr/README.md), [agent workflow](AGENTS.md) and [GitHub Issues](https://github.com/sphr2k/ci/issues).

See [scheduled OCI discovery](docs/renovate-oci.md) for private and public release-pin updates.

## Bootstrap a Go project

[Copier](https://copier.readthedocs.io/) renders the project files; the CI implementation remains central. Use a reviewed full commit SHA (both for the template and workflow reference):

```sh
REF=$(gh api repos/sphr2k/ci/commits/main --jq .sha)
uvx copier copy --vcs-ref "$REF" \
  -d language=go -d profile=image -d module=github.com/OWNER/PROJECT \
  -d ci_ref="$REF" gh:sphr2k/ci ./project
cd project
mise trust
mise install
mise lock
mise run check
```

Review the generated files, commit the lockfile, then create the public project with `gh repo create OWNER/PROJECT --public --source=. --push` after initializing and committing Git. The reference workflow publishes only candidate images from trusted main pushes; stable promotion is deliberately not enabled yet. PRs run source checks only. Protect main before publishing. The standard profile uses public callers, GitHub-hosted runners and signed GHCR referrers. Check package visibility separately.

The initial template is a minimal Go executable with a --version smoke contract. For existing projects, render into a temporary directory with `-d target=./cmd/PROJECT` and adopt the caller workflow and Copier answers. Reuse the generated mise tasks and ko configuration where applicable, keeping the project-owned module and command sources. No custom scaffolding CLI is needed. Copier updates should be reviewed; production workflow refs must be immutable and updated deliberately.

Public repository does not imply an open-source license; license selection remains pending.


## Native CLI distribution

See [CLI artifact contract](docs/cli.md). Use Copier with `-d profile=cli` or call the experimental go-cli workflow; production support requires end-to-end acceptance.

## OCI installer for mise

The [mise-oci backend](mise-oci.md) installs CLI artifacts from the OCI profile.
Its Lua entry points live at the repository root so mise can install it from
a pinned Git commit. Plugin tools and tasks use a separate mise environment.

```sh
mise -E plugin install --locked lua stylua lua-language-server oras gh shellcheck actionlint
mise -E plugin run plugin-ci
```

The [MIT license](LICENSE.mise-oci) applies to the imported plugin.
