package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/sphr2k/ci/internal/build"
	"github.com/sphr2k/ci/internal/forge"
	"github.com/sphr2k/ci/internal/gitops"
	"github.com/sphr2k/ci/internal/rollout"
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
	return d.Plan(ctx, strings.HasPrefix(event.PullRequest.Head.Ref, updates))
}

const dispatch = "https://api.github.com/repos/sphr2k/ci/actions/workflows/updates.yml/dispatches"

// announce starts the update run after a release or a rollout. It is a job of its own: if it fails, the release and the
// rollout stay as they are, the job can be repeated alone, and the hourly run finds the update as well.
func announce(ctx context.Context, client *forge.Client, transport http.RoundTripper) error {
	return client.With(ctx, forge.Selection{Types: []string{forge.GitHub}}, func(values map[string]string) error {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, dispatch, bytes.NewReader([]byte(`{"ref":"main"}`)))
		if err != nil {
			return err
		}
		request.Header.Set("Authorization", "Bearer "+values["GH_TOKEN"])
		request.Header.Set("Accept", "application/vnd.github+json")
		response, err := (&http.Client{Transport: transport}).Do(request)
		if err != nil {
			return errors.New("the update run was not started: no connection to GitHub")
		}
		defer response.Body.Close()
		if response.StatusCode < 200 || response.StatusCode > 299 {
			return fmt.Errorf("the update run was not started: HTTP %d", response.StatusCode)
		}
		return nil
	})
}

const (
	renovate       = "ghcr.io/renovatebot/renovate:45.49.6@sha256:912af70bc66d1204339576df0100dede11b13dad290f748544c4f2afd23697b6"
	renovateConfig = ".github/renovate/config.json"
)

// runUpdates runs in the checkout of sphr2k/ci. A pull request that is opened with a job's own token would start no checks.
func runUpdates(ctx context.Context, getenv func(string) string, stdout, stderr io.Writer) error {
	config, err := filepath.Abs(renovateConfig)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 55*time.Minute)
	defer cancel()
	return forge.FromActions(getenv, stdout).With(ctx, forge.Selection{}, func(values map[string]string) error {
		command := exec.CommandContext(ctx, "docker", "run", "--rm", "--env", "RENOVATE_TOKEN", "--env", "RENOVATE_CONFIG_FILE=/config.json",
			"--volume", config+":/config.json:ro", renovate)
		command.Env = append(os.Environ(), "RENOVATE_TOKEN="+values["GH_TOKEN"])
		command.Stdout, command.Stderr = stdout, stderr
		return command.Run()
	})
}
