package main

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"

	"github.com/sphr2k/ci/internal/build"
	"github.com/sphr2k/ci/internal/forge"
	"github.com/sphr2k/ci/internal/gitops"
	"github.com/sphr2k/ci/internal/rollout"
	"github.com/sphr2k/ci/internal/updates"
)

// runGitOps works in the checkout of a deployment repository. Everything the tools print goes to the log.
func runGitOps(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	if len(args) != 1 || args[0] != "plan" && args[0] != "apply" {
		return errors.New("usage: cictl gitops plan|apply")
	}
	root, err := filepath.Abs(".")
	if err != nil {
		return err
	}
	api, err := githubClient(getenv)
	if err != nil {
		return err
	}
	repository := getenv("GITHUB_REPOSITORY")
	owner, name, _ := strings.Cut(repository, "/")
	_, workflow, _ := strings.Cut(getenv("GITHUB_WORKFLOW_REF"), "/.github/workflows/")
	workflow, _, _ = strings.Cut(workflow, "@")
	client := forge.FromActions(getenv, stdout)
	run := build.Exec(stderr)
	d := gitops.Deployment{Root: root, Commit: getenv("GITHUB_SHA"), Mask: client.Mask,
		Run: func(ctx context.Context, c build.Command) ([]byte, error) {
			output, err := run(ctx, c)
			// The plan and the checks are what a person reads in the log.
			if c.Name == "mise" {
				_, _ = stderr.Write(output)
			}
			return output, err
		},
		Lease: func(ctx context.Context, work func(string) error) error {
			return client.With(ctx, forge.Selection{Types: []string{forge.GitHub}}, func(values map[string]string) error { return work(values["GH_TOKEN"]) })
		},
		Tip: func(ctx context.Context) (string, error) {
			branch, _, err := api.Repositories.GetBranch(ctx, owner, name, "main", 0)
			return branch.GetCommit().GetSHA(), err
		},
		Healthy: func(ctx context.Context) error { return gitops.LastRollout(ctx, api, repository, workflow) },
		Monitor: rollout.Monitor{URL: getenv("ARGOCD_STATUS_URL"), Identity: client.Identity, Log: stderr}}
	if args[0] == "apply" {
		return d.Apply(ctx)
	}
	event, err := readDeployment(getenv)
	if err != nil {
		return err
	}
	return d.Plan(ctx, strings.HasPrefix(event.PullRequest.Head.Ref, updates.Branch))
}
