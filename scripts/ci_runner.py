#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.12"
# dependencies = ["PyGithub==2.11.0"]
# ///
"""Switch the runner provider of private repositories without a commit.

Workflows select a runner by size: `runs-on: ${{ vars.RUNNER_SMALL || '…' }}`.
RUNNER_PROVIDER names the provider, for steps that only work with one of them.
`use` sets those variables, then restarts runs that still wait for a runner of
another provider. A repository takes part once it has a RUNNER_* variable;
`use --repo NAME` adds one.
"""

import argparse
import os
import subprocess
import sys
import time
from concurrent.futures import ThreadPoolExecutor

from github import Auth, Github, GithubException

SIZES = {"RUNNER_SMALL": 2, "RUNNER_MEDIUM": 4, "RUNNER_LARGE": 8, "RUNNER_XLARGE": 16}
PROVIDERS = {
    "groundbox": {name: f"groundbox-{cpus}vcpu" for name, cpus in SIZES.items()},
    "runcloud": {name: f"runcloud-standard-{cpus}" for name, cpus in SIZES.items()},
    "github": {name: "ubuntu-24.04" for name in SIZES},
}
for provider, variables in PROVIDERS.items():
    variables["RUNNER_PROVIDER"] = provider
NAMES = {*SIZES, "RUNNER_PROVIDER"}


def provider_of(variables):
    """Name the provider that set all the variables."""
    for provider, expected in PROVIDERS.items():
        if variables == expected:
            return provider
    return "mixed" if variables else "workflow defaults"


def runner_variables(repo):
    return {v.name: v.value for v in repo.get_variables() if v.name in NAMES}


def set_provider(repo, provider):
    current = runner_variables(repo)
    for name, value in PROVIDERS[provider].items():
        if name not in current:
            repo.create_variable(name, value)
        elif current[name] != value:
            repo.get_variable(name).edit(value)


def open_runs(repo):
    """Runs that have not finished, each with its latest jobs."""
    runs = {run.id: run for status in ("queued", "in_progress") for run in repo.get_workflow_runs(status=status)}
    return [(run, list(run.jobs())) for run in runs.values()]


def waiting(jobs, labels=()):
    """Jobs without a runner whose label is not among `labels`."""
    return [job for job in jobs if job.status == "queued" and not set(job.labels) & set(labels)]


def restart(repo, run, labels, timeout=60):
    """Cancel a run that only waits and start its unfinished jobs again.

    Cancelling ends the whole run, so a run with a working job is left alone.
    """
    jobs = list(run.jobs())
    if not waiting(jobs, labels):
        return "no longer waiting"
    if any(job.status == "in_progress" for job in jobs):
        return "left alone, another job is running; run `use` again when it is done"
    if not run.cancel():
        return "could not be cancelled"
    deadline = time.monotonic() + timeout
    while repo.get_workflow_run(run.id).status != "completed":
        if time.monotonic() > deadline:
            return "cancelled, but did not stop in time; restart it by hand"
        time.sleep(2)
    # Finished jobs keep their result: a completed apply does not run twice.
    return "restarted" if run.rerun_failed_jobs() else "cancelled, but could not be restarted"


def private_repositories(client, names):
    owner = client.get_user()
    if names:
        repos = [client.get_repo(name if "/" in name else f"{owner.login}/{name}") for name in names]
        public = [repo.full_name for repo in repos if not repo.private]
        if public:
            sys.exit(f"Only private repositories: {', '.join(public)}")
        return repos
    repos = [r for r in owner.get_repos(visibility="private", affiliation="owner") if not r.archived]
    with ThreadPoolExecutor(8) as pool:
        taking_part = list(pool.map(runner_variables, repos))
    return [repo for repo, variables in zip(repos, taking_part) if variables]


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest="command", required=True)
    use = commands.add_parser("use", help="switch the provider and restart waiting runs")
    use.add_argument("provider", choices=PROVIDERS)
    status = commands.add_parser("status", help="show providers and waiting jobs")
    for command in (use, status):
        command.add_argument("--repo", action="append", help="only this repository; repeatable")
    args = parser.parse_args()

    token = os.environ.get("GH_TOKEN") or subprocess.check_output(["gh", "auth", "token"], text=True).strip()
    repos = private_repositories(Github(auth=Auth.Token(token)), args.repo)
    if not repos:
        sys.exit("No repository has RUNNER_* variables yet. Add one with `use PROVIDER --repo NAME`.")

    failed = False
    for repo in repos:
        try:
            if args.command == "use":
                set_provider(repo, args.provider)
            print(f"{repo.name}: {provider_of(runner_variables(repo))}")
            for run, jobs in open_runs(repo):
                labels = PROVIDERS[args.provider].values() if args.command == "use" else ()
                stuck = waiting(jobs, labels)
                if not stuck:
                    continue
                result = restart(repo, run, labels) if args.command == "use" else "waiting"
                names = ", ".join(f"{job.name} ({' '.join(job.labels)})" for job in stuck)
                print(f"  {run.name}: {names}: {result}\n    {run.html_url}")
        except GithubException as error:
            failed = True
            print(f"{repo.name}: {error}", file=sys.stderr)
    sys.exit(failed)


if __name__ == "__main__":
    main()
